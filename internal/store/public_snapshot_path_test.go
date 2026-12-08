package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPublicSnapshotDestinationThroughSymlink(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("tests Unix symlink/.. traversal")
	}
	st := reviewTestStore(t)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("actual/child", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("actual/child", "link"); err != nil {
		t.Fatal(err)
	}
	if err := ExportPublicSnapshot(context.Background(), st.DBPath(), "link/../public.db"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("public.db"); !os.IsNotExist(err) {
		t.Fatalf("unexpected lexical destination: %v", err)
	}
	db, err := Open("file:actual/public.db?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if n, err := db.IssueCount(); err != nil || n != 2 {
		t.Fatalf("read public snapshot: count=%d err=%v", n, err)
	}
}
