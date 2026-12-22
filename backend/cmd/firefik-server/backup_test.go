package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"firefik/internal/controlplane"
)

func TestBackup_IncludesServerKeypairFromCaStateDir(t *testing.T) {
	dir := t.TempDir()
	caDir := filepath.Join(dir, "ca")
	if err := os.MkdirAll(caDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"root.crt", "root.key", "issuing.crt", "issuing.key", "cp-server.crt", "cp-server.key"} {
		if err := os.WriteFile(filepath.Join(caDir, f), []byte("X"+f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := filepath.Join(dir, "firefik.db")
	writeDB(t, dbPath)
	out := filepath.Join(dir, "backup.tar.gz")
	if err := runBackup([]string{"--db", dbPath, "--ca-state-dir", caDir, "--out", out}); err != nil {
		t.Fatalf("backup: %v", err)
	}

	restoreDir := t.TempDir()
	dbDest := filepath.Join(restoreDir, "firefik.db")
	caDest := filepath.Join(restoreDir, "ca")
	if err := runRestore([]string{"--from", out, "--db", dbDest, "--ca-state-dir", caDest}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	for _, f := range []string{"cp-server.crt", "cp-server.key"} {
		got, err := os.ReadFile(filepath.Join(caDest, f))
		if err != nil {
			t.Fatalf("missing %s after restore: %v", f, err)
		}
		want := "X" + f
		if string(got) != want {
			t.Fatalf("%s mismatch: got %q want %q", f, got, want)
		}
	}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func openStore(t *testing.T, path string) controlplane.Store {
	t.Helper()
	s, err := controlplane.NewSQLiteStore(context.Background(), path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func addPolicies(t *testing.T, s controlplane.Store, dsls ...string) {
	t.Helper()
	for _, dsl := range dsls {
		if _, err := s.SetPolicyVersion(context.Background(), "p", dsl, "author", "comment"); err != nil {
			t.Fatal(err)
		}
	}
}

func policyDSLs(t *testing.T, path string) string {
	t.Helper()
	versions, err := openStore(t, path).ListPolicyVersions(context.Background(), "p", 100)
	if err != nil {
		t.Fatal(err)
	}
	dsls := make([]string, 0, len(versions))
	for _, v := range versions {
		dsls = append(dsls, v.DSL)
	}
	slices.Sort(dsls)
	return strings.Join(dsls, ",")
}

func writeDB(t *testing.T, path string, dsls ...string) {
	t.Helper()
	s := openStore(t, path)
	addPolicies(t, s, dsls...)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBackup_IncludesUncheckpointedWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "firefik.db")
	live := openStore(t, dbPath)
	addPolicies(t, live, "one", "two")
	if st, err := os.Stat(dbPath + "-wal"); err != nil || st.Size() == 0 {
		t.Fatalf("test needs data in the WAL: %v", err)
	}

	outDir := t.TempDir()
	out := filepath.Join(outDir, "out.tar.gz")
	if err := runBackup([]string{"--db", dbPath, "--ca-state-dir", "", "--out", out}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	addPolicies(t, live, "three")

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("temporary files left next to the backup: %v", entries)
	}

	dst := filepath.Join(t.TempDir(), "firefik.db")
	if err := runRestore([]string{"--from", out, "--db", dst, "--ca-state-dir", ""}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := policyDSLs(t, dst); got != "one,two" {
		t.Errorf("restored policies: got %q want %q", got, "one,two")
	}
}

func TestBackup_ArchiveReadableByOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows has no unix permission bits")
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "firefik.db")
	writeDB(t, dbPath)
	out := filepath.Join(dir, "out.tar.gz")
	for _, p := range []string{out, out + ".part"} {
		if err := os.WriteFile(p, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := runBackup([]string{"--db", dbPath, "--ca-state-dir", "", "--out", out}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	st, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Mode().Perm(); got != 0o600 {
		t.Errorf("archive mode: got %o want 600", got)
	}
}

func TestBackup_RejectsNonSQLiteFile(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "firefik.db")
	writeFile(t, dbPath, []byte("not a database"))
	out := filepath.Join(t.TempDir(), "out.tar.gz")
	if err := runBackup([]string{"--db", dbPath, "--ca-state-dir", "", "--out", out}); err == nil {
		t.Fatal("expected error for a file that is not a database")
	}
	entries, err := os.ReadDir(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("files left after a failed backup: %v", entries)
	}
}

func TestRestore_DiscardsStaleWAL(t *testing.T) {
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	writeDB(t, srcDB, "backup")
	out := filepath.Join(dir, "out.tar.gz")
	if err := runBackup([]string{"--db", srcDB, "--ca-state-dir", "", "--out", out}); err != nil {
		t.Fatalf("backup: %v", err)
	}

	crashed := filepath.Join(dir, "crashed.db")
	addPolicies(t, openStore(t, crashed), "stale-one", "stale-two")
	dst := filepath.Join(t.TempDir(), "firefik.db")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(crashed + suffix)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, dst+suffix, data)
	}
	writeFile(t, dst+"-shm", []byte("stale"))

	if err := runRestore([]string{"--from", out, "--db", dst, "--ca-state-dir", ""}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("unexpected files next to the restored db: %v", entries)
	}
	if got := policyDSLs(t, dst); got != "backup" {
		t.Errorf("restored policies: got %q want %q", got, "backup")
	}
}

func TestBackupRestore_Roundtrip(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()

	dbPath := filepath.Join(srcDir, "firefik.db")
	caDir := filepath.Join(srcDir, "ca")
	writeDB(t, dbPath, "roundtrip")
	writeFile(t, filepath.Join(caDir, "root.crt"), []byte("ROOT"))
	writeFile(t, filepath.Join(caDir, "issuing", "ca.key"), []byte("KEY"))

	out := filepath.Join(srcDir, "out.tar.gz")
	if err := runBackup([]string{"--db", dbPath, "--ca-state-dir", caDir, "--out", out}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("output missing: %v", err)
	}

	dstDB := filepath.Join(dstDir, "firefik.db")
	dstCA := filepath.Join(dstDir, "ca")
	if err := runRestore([]string{"--from", out, "--db", dstDB, "--ca-state-dir", dstCA}); err != nil {
		t.Fatalf("restore: %v", err)
	}

	if got := policyDSLs(t, dstDB); got != "roundtrip" {
		t.Errorf("db mismatch: %q", got)
	}
	rootData, err := os.ReadFile(filepath.Join(dstCA, "root.crt"))
	if err != nil {
		t.Fatalf("read root: %v", err)
	}
	if string(rootData) != "ROOT" {
		t.Errorf("root mismatch: %q", rootData)
	}
	keyData, err := os.ReadFile(filepath.Join(dstCA, "issuing", "ca.key"))
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	if string(keyData) != "KEY" {
		t.Errorf("key mismatch: %q", keyData)
	}
}

func TestBackup_MissingOut(t *testing.T) {
	if err := runBackup(nil); err == nil {
		t.Fatal("expected error when --out missing")
	}
}

func TestBackup_DBNotFound(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.tar.gz")
	err := runBackup([]string{"--db", filepath.Join(t.TempDir(), "absent.db"), "--out", out, "--ca-state-dir", ""})
	if err == nil {
		t.Fatal("expected error for missing db")
	}
}

func TestRestore_MissingFrom(t *testing.T) {
	if err := runRestore(nil); err == nil {
		t.Fatal("expected error when --from missing")
	}
}

func TestRestore_DryRunValidatesManifest(t *testing.T) {
	srcDir := t.TempDir()
	dbPath := filepath.Join(srcDir, "firefik.db")
	writeDB(t, dbPath)
	out := filepath.Join(srcDir, "out.tar.gz")
	if err := runBackup([]string{"--db", dbPath, "--ca-state-dir", "", "--out", out}); err != nil {
		t.Fatal(err)
	}
	if err := runRestore([]string{"--from", out, "--dry-run"}); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
}

func TestRestore_RejectsBadMagic(t *testing.T) {
	src := filepath.Join(t.TempDir(), "bad.tar.gz")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	mf := backupManifest{Magic: "not-firefik", SchemaVersion: 1}
	body, _ := json.Marshal(mf)
	tw.WriteHeader(&tar.Header{Name: "manifest.json", Size: int64(len(body)), Mode: 0o600})
	tw.Write(body)
	tw.Close()
	gz.Close()
	f.Close()

	dst := filepath.Join(t.TempDir(), "db")
	err = runRestore([]string{"--from", src, "--db", dst, "--ca-state-dir", ""})
	if err == nil || !strings.Contains(err.Error(), "not a firefik backup") {
		t.Fatalf("expected magic mismatch, got %v", err)
	}
}

func TestRestore_RejectsNewerSchema(t *testing.T) {
	src := filepath.Join(t.TempDir(), "new.tar.gz")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	mf := backupManifest{Magic: backupMagic, SchemaVersion: 99}
	body, _ := json.Marshal(mf)
	tw.WriteHeader(&tar.Header{Name: "manifest.json", Size: int64(len(body)), Mode: 0o600})
	tw.Write(body)
	tw.Close()
	gz.Close()
	f.Close()

	err = runRestore([]string{"--from", src, "--db", filepath.Join(t.TempDir(), "x"), "--ca-state-dir", ""})
	if err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("expected schema mismatch, got %v", err)
	}
}

func writeBackupArchive(t *testing.T, names ...string) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "crafted.tar.gz")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		body := []byte("payload")
		if name == "manifest.json" {
			body, err = json.Marshal(backupManifest{Magic: backupMagic, SchemaVersion: backupSchemaVersion})
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := writeBytesToTar(tw, name, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := closeAll(tw, gz, f); err != nil {
		t.Fatal(err)
	}
	return src
}

func TestRestore_RejectsEntriesOutsideCADir(t *testing.T) {
	cases := map[string][]string{
		"parent":                {"db/firefik.db", "ca/../escaped", "manifest.json"},
		"nested parent":         {"db/firefik.db", "ca/issuing/../../escaped", "manifest.json"},
		"after manifest":        {"manifest.json", "db/firefik.db", "ca/../escaped"},
		"after valid ca entry":  {"db/firefik.db", "ca/root.crt", "ca/../escaped", "manifest.json"},
		"absolute path in tree": {"db/firefik.db", "ca//escaped", "manifest.json"},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			src := writeBackupArchive(t, entries...)
			base := t.TempDir()
			dbDest := filepath.Join(base, "state", "firefik.db")
			caDest := filepath.Join(base, "state", "ca")

			for _, extra := range [][]string{{"--dry-run"}, nil} {
				args := append([]string{"--from", src, "--db", dbDest, "--ca-state-dir", caDest}, extra...)
				err := runRestore(args)
				if err == nil || !strings.Contains(err.Error(), "unsafe path") {
					t.Errorf("args %v: expected unsafe path error, got %v", extra, err)
				}
			}
			for _, p := range []string{filepath.Join(base, "state", "escaped"), dbDest, filepath.Join(caDest, "root.crt")} {
				if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s must not be written, stat err: %v", p, err)
				}
			}
		})
	}
}

func writeBackupWithHash(t *testing.T, dbHash string, dbBodies ...string) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "hashed.tar.gz")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := writeBytesToTar(tw, "ca/root.crt", []byte("NEWROOT")); err != nil {
		t.Fatal(err)
	}
	for _, body := range dbBodies {
		if err := writeBytesToTar(tw, "db/firefik.db", []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	mf, err := json.Marshal(backupManifest{Magic: backupMagic, SchemaVersion: backupSchemaVersion, DBSHA256: dbHash})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeBytesToTar(tw, "manifest.json", mf); err != nil {
		t.Fatal(err)
	}
	if err := closeAll(tw, gz, f); err != nil {
		t.Fatal(err)
	}
	return src
}

func TestRestore_VerifiesDBChecksum(t *testing.T) {
	sum := sha256.Sum256([]byte("good"))
	good := hex.EncodeToString(sum[:])
	cases := map[string]struct {
		hash    string
		bodies  []string
		wantErr string
	}{
		"match":               {hash: good, bodies: []string{"good"}},
		"match upper case":    {hash: strings.ToUpper(good), bodies: []string{"good"}},
		"mismatch":            {hash: good, bodies: []string{"evil"}, wantErr: "checksum mismatch"},
		"no hash in manifest": {bodies: []string{"good"}, wantErr: "checksum mismatch"},
		"db missing":          {hash: good, wantErr: "db/firefik.db missing"},
		"duplicate db":        {hash: good, bodies: []string{"evil", "good"}, wantErr: "more than one db/firefik.db"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			src := writeBackupWithHash(t, tc.hash, tc.bodies...)
			base := t.TempDir()
			dbDest := filepath.Join(base, "firefik.db")
			caRoot := filepath.Join(base, "ca", "root.crt")
			writeFile(t, dbDest, []byte("current"))
			writeFile(t, caRoot, []byte("CURRENT"))

			for _, extra := range [][]string{{"--dry-run"}, nil} {
				args := append([]string{"--from", src, "--db", dbDest, "--ca-state-dir", filepath.Dir(caRoot)}, extra...)
				err := runRestore(args)
				if tc.wantErr == "" && err != nil {
					t.Errorf("args %v: unexpected error: %v", extra, err)
				}
				if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Errorf("args %v: expected error containing %q, got %v", extra, tc.wantErr, err)
				}
			}

			wantDB, wantRoot := "good", "NEWROOT"
			if tc.wantErr != "" {
				wantDB, wantRoot = "current", "CURRENT"
			}
			for path, want := range map[string]string{dbDest: wantDB, caRoot: wantRoot} {
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != want {
					t.Errorf("%s: got %q want %q", path, got, want)
				}
			}
		})
	}
}

func TestReadManifest_NotGzip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "raw.txt")
	writeFile(t, p, []byte("not a gzip file at all"))
	if _, _, err := readManifest(p); err == nil {
		t.Fatal("expected gzip error")
	}
}

func TestReadManifest_NoManifest(t *testing.T) {
	src := filepath.Join(t.TempDir(), "empty.tar.gz")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "other.txt", Size: 0, Mode: 0o600})
	tw.Close()
	gz.Close()
	f.Close()
	if _, _, err := readManifest(src); err == nil {
		t.Fatal("expected manifest-missing error")
	}
}

func TestBackup_BadFlag(t *testing.T) {
	if err := runBackup([]string{"--bogus"}); err == nil {
		t.Errorf("expected error")
	}
}

func TestRestore_BadFlag(t *testing.T) {
	if err := runRestore([]string{"--bogus"}); err == nil {
		t.Errorf("expected error")
	}
}

func TestRestore_FromMissingFile(t *testing.T) {
	if err := runRestore([]string{"--from", "/no/such/file"}); err == nil {
		t.Errorf("expected error")
	}
}

func TestWriteStreamSuccess(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "out.bin")
	if err := writeStream(strings.NewReader("hello"), dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Errorf("got %q", got)
	}
}

func TestWriteStreamCreateError(t *testing.T) {
	if err := writeStream(strings.NewReader("x"), "/no/such/path/dir/file"); err == nil {
		t.Errorf("expected error")
	}
}

func TestCloseAllNoCloser(t *testing.T) {
	if err := closeAll(); err != nil {
		t.Errorf("err: %v", err)
	}
}

type errCloser struct{ err error }

func (e errCloser) Close() error { return e.err }

func TestCloseAllReturnsFirstError(t *testing.T) {
	want := os.ErrPermission
	got := closeAll(errCloser{}, errCloser{err: want}, errCloser{err: os.ErrInvalid})
	if !errors.Is(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestBackup_SHA256Recorded(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db")
	writeDB(t, dbPath, "hello")
	out := filepath.Join(dir, "out.tar.gz")
	if err := runBackup([]string{"--db", dbPath, "--ca-state-dir", "", "--out", out}); err != nil {
		t.Fatal(err)
	}
	mf, _, err := readManifest(out)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "restored")
	if err := runRestore([]string{"--from", out, "--db", dst, "--ca-state-dir", ""}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(data)
	if mf.DBSHA256 != hex.EncodeToString(want[:]) {
		t.Errorf("sha mismatch: %s", mf.DBSHA256)
	}
}
