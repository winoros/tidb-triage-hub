package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsDBPaths(t *testing.T) {
	// Encode UNC names as paths with an empty authority, as required by
	// the SQLite build used by the workbench. This check needs no share.
	for _, path := range []string{`C:\triage\a #%.db`, `\\server\share\triage.db`} {
		if got := ResolveLocalDBPath(SQLiteFileURI(path, "mode=ro")); got != path {
			t.Fatalf("URI round trip for %q returned %q", path, got)
		}
	}

	st := reviewTestStore(t)
	backup := filepath.Join(t.TempDir(), "backup #%.db")
	if err := st.BackupTo(backup); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(backup))
	volume := filepath.VolumeName(backup)
	if len(volume) != 2 || volume[1] != ':' {
		t.Skip("drive-relative and current-drive-root paths require a drive-letter test directory")
	}
	want, err := os.Stat(backup)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{
		strings.TrimPrefix(backup, volume), // \path\backup.db (current drive's root)
		volume + filepath.Base(backup),     // C:backup.db (C's working directory)
		SQLiteFileURI(backup, "mode=ro"),   // file:///C:/path/backup.db
	} {
		db, err := Open(spec)
		if err != nil {
			t.Fatalf("open %q: %v", spec, err)
		}
		got, err := os.Stat(db.DBPath())
		db.Close()
		if err != nil || !os.SameFile(got, want) {
			t.Fatalf("%q opened %q instead of %q: %v", spec, db.DBPath(), backup, err)
		}
	}

	// Start with a fresh detached backup; earlier writable opens enabled WAL.
	detached := filepath.Join(t.TempDir(), "detached.db")
	if err := st.BackupTo(detached); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "public #%.db")
	if err := ExportPublicBackup(context.Background(), detached, out); err != nil {
		t.Fatal(err)
	}
	db, err := Open(SQLiteFileURI(out, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if n, err := db.IssueCount(); err != nil || n != 2 {
		t.Fatalf("read public snapshot: count=%d err=%v", n, err)
	}
}
