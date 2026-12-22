package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"firefik/internal/controlplane"
)

const backupMagic = "firefik-cp-backup"

const backupSchemaVersion = 1

const maxBackupManifestBytes = 1 << 20

const backupDBEntry = "db/firefik.db"

type backupManifest struct {
	Magic         string    `json:"magic"`
	SchemaVersion int       `json:"schema_version"`
	CreatedAt     time.Time `json:"created_at"`
	DBPath        string    `json:"db_path"`
	CAPath        string    `json:"ca_path"`
	DBSHA256      string    `json:"db_sha256"`
}

func runBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "sqlite path to back up")
	caStateDir := fs.String("ca-state-dir", defaultCAStateDir(), "mini-CA state dir to back up (optional)")
	out := fs.String("out", "", "output tar.gz path (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("--out is required")
	}
	if _, err := os.Stat(*dbPath); err != nil {
		return fmt.Errorf("db file %s: %w", *dbPath, err)
	}

	snapDir, err := os.MkdirTemp(filepath.Dir(*out), ".firefik-backup-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(snapDir) }()
	snapshot := filepath.Join(snapDir, "firefik.db")
	if err := controlplane.SnapshotSQLite(context.Background(), *dbPath, snapshot); err != nil {
		return err
	}

	tmp := *out + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	dbHash, err := writeFileToTar(tw, snapshot, backupDBEntry)
	if err != nil {
		_ = closeAll(tw, gz, f)
		_ = os.Remove(tmp)
		return err
	}
	if *caStateDir != "" {
		if err := writeDirToTar(tw, *caStateDir, "ca"); err != nil {
			_ = closeAll(tw, gz, f)
			_ = os.Remove(tmp)
			return err
		}
	}

	mf := backupManifest{
		Magic:         backupMagic,
		SchemaVersion: backupSchemaVersion,
		CreatedAt:     time.Now().UTC(),
		DBPath:        *dbPath,
		CAPath:        *caStateDir,
		DBSHA256:      dbHash,
	}
	mfBytes, err := json.MarshalIndent(mf, "", "  ")
	if err != nil {
		_ = closeAll(tw, gz, f)
		_ = os.Remove(tmp)
		return err
	}
	if err := writeBytesToTar(tw, "manifest.json", mfBytes); err != nil {
		_ = closeAll(tw, gz, f)
		_ = os.Remove(tmp)
		return err
	}

	if err := closeAll(tw, gz, f); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, *out); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	fmt.Fprintf(os.Stderr, "backup written: %s (db sha256=%s)\n", *out, dbHash)
	return nil
}

func runRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	src := fs.String("from", "", "backup tar.gz to restore (required)")
	dbPath := fs.String("db", defaultDBPath(), "destination sqlite path")
	caStateDir := fs.String("ca-state-dir", defaultCAStateDir(), "destination mini-CA state dir")
	dryRun := fs.Bool("dry-run", false, "validate manifest and db checksum only, do not write")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" {
		return errors.New("--from is required")
	}

	mf, dbHash, err := readManifest(*src)
	if err != nil {
		return err
	}
	if mf.Magic != backupMagic {
		return fmt.Errorf("not a firefik backup: magic=%q", mf.Magic)
	}
	if mf.SchemaVersion > backupSchemaVersion {
		return fmt.Errorf("backup schema %d is newer than supported (%d)", mf.SchemaVersion, backupSchemaVersion)
	}
	if dbHash == "" {
		return fmt.Errorf("%s missing in backup", backupDBEntry)
	}
	if !strings.EqualFold(dbHash, mf.DBSHA256) {
		return fmt.Errorf("db checksum mismatch: manifest has %q, archive has %q", mf.DBSHA256, dbHash)
	}
	if *dryRun {
		fmt.Fprintf(os.Stderr, "manifest ok: created=%s schema=%d\n", mf.CreatedAt.Format(time.RFC3339), mf.SchemaVersion)
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o700); err != nil {
		return err
	}
	if *caStateDir != "" {
		if err := os.MkdirAll(*caStateDir, 0o700); err != nil {
			return err
		}
	}
	return extractBackup(*src, *dbPath, *caStateDir)
}

func writeFileToTar(tw *tar.Writer, srcPath, name string) (string, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	hdr := &tar.Header{
		Name:    name,
		Mode:    0o600,
		Size:    stat.Size(),
		ModTime: stat.ModTime(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return "", err
	}
	if _, err := io.Copy(io.MultiWriter(tw, hash), f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func writeDirToTar(tw *tar.Writer, srcDir, baseName string) error {
	return filepath.Walk(srcDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(srcDir, p)
		_, herr := writeFileToTar(tw, p, filepath.ToSlash(filepath.Join(baseName, rel)))
		return herr
	})
}

func writeBytesToTar(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{
		Name:    name,
		Mode:    0o600,
		Size:    int64(len(data)),
		ModTime: time.Now(),
	}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func readManifest(src string) (*backupManifest, string, error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, "", err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var found *backupManifest
	var dbHash string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if found == nil {
				return nil, "", errors.New("manifest.json missing in backup")
			}
			return found, dbHash, nil
		}
		if err != nil {
			return nil, "", err
		}
		if _, _, err := caEntryPath(hdr.Name); err != nil {
			return nil, "", err
		}
		if hdr.Name == backupDBEntry {
			if dbHash != "" {
				return nil, "", fmt.Errorf("more than one %s in backup", backupDBEntry)
			}
			hash := sha256.New()
			if _, err := io.CopyN(hash, tr, hdr.Size); err != nil {
				return nil, "", err
			}
			dbHash = hex.EncodeToString(hash.Sum(nil))
			continue
		}
		if hdr.Name != "manifest.json" || found != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(tr, maxBackupManifestBytes))
		if err != nil {
			return nil, "", err
		}
		var mf backupManifest
		if err := json.Unmarshal(body, &mf); err != nil {
			return nil, "", err
		}
		found = &mf
	}
}

func caEntryPath(name string) (string, bool, error) {
	rel, ok := strings.CutPrefix(name, "ca/")
	if !ok {
		return "", false, nil
	}
	local := filepath.FromSlash(rel)
	if !filepath.IsLocal(local) {
		return "", true, fmt.Errorf("backup entry %q has an unsafe path", name)
	}
	return local, true, nil
}

func extractBackup(src, dbDest, caDest string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		rel, isCA, err := caEntryPath(hdr.Name)
		if err != nil {
			return err
		}
		switch {
		case hdr.Name == backupDBEntry:
			if err := restoreDB(tr, dbDest); err != nil {
				return err
			}
		case isCA && caDest != "":
			dest := filepath.Join(caDest, rel)
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			if err := writeStream(tr, dest); err != nil {
				return err
			}
		}
	}
}

func restoreDB(r io.Reader, dest string) error {
	staged := dest + ".restored"
	if err := writeStream(r, staged); err != nil {
		return err
	}
	if err := controlplane.RemoveSQLiteSidecars(dest); err != nil {
		os.Remove(staged)
		return err
	}
	if err := os.Rename(staged, dest); err != nil {
		os.Remove(staged)
		return err
	}
	return nil
}

func writeStream(r io.Reader, dest string) error {
	tmp := dest + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}

func closeAll(closers ...io.Closer) error {
	var first error
	for _, c := range closers {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
