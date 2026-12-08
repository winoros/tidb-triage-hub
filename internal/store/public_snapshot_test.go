package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/winoros/tidb-triage-hub/internal/model"
)

func TestExportPublicSnapshot(t *testing.T) {
	st := reviewTestStore(t)
	if _, err := st.ApplyBatchTriageDecisions(model.BatchTriageDecisions{
		IssueRelations: []model.IssueRelation{{Key: "mixed", Issues: []int{100, 200}, Reason: "Both touch the pending change"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyIssueOverride(100, reviewPatch("HARD", reviewRecord(t, st, 100).Version)); err != nil {
		t.Fatal(err)
	}
	_, err := st.db.Exec(`
PRAGMA secure_delete=OFF;
PRAGMA wal_autocheckpoint=0;
CREATE TABLE future_audit_log(msg TEXT);
INSERT INTO future_audit_log VALUES ('private active audit entry'), ('private erased audit entry');
DELETE FROM future_audit_log WHERE msg='private erased audit entry';
ALTER TABLE issues ADD COLUMN future_audit_info TEXT;
UPDATE issues SET future_audit_info='private future field',auto_note_zh='private obsolete note';
INSERT INTO sync_runs(kind,started_at,finished_at,summary_json) VALUES('triage_apply','','','"private previous calibration"');
INSERT INTO kv_meta VALUES('new_private_key','"private future metadata"');
INSERT INTO github_sessions VALUES('private hash','aud',1,'private session login',0);
PRAGMA wal_checkpoint(TRUNCATE);`)
	if err != nil {
		t.Fatal(err)
	}
	sourceBytes, err := os.ReadFile(st.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(sourceBytes, []byte("private erased audit entry")) {
		t.Fatal("fixture must contain the deleted SQLite payload")
	}
	// This commit is still in the live WAL when the exporter opens its reader.
	if _, err := st.db.Exec("UPDATE issue_notes SET note_en='current WAL note' WHERE number=100"); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "public #1.db")
	if err := ExportPublicSnapshot(context.Background(), st.DBPath(), out); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"future_audit_log", "future_audit_info", "private active audit entry", "private erased audit entry", "private future field", "private obsolete note", "private previous calibration", "private future metadata", "private hash", "private session login"} {
		if bytes.Contains(b, []byte(text)) {
			t.Errorf("published private bytes %q", text)
		}
	}
	public, err := Open(sqliteFileURI(out, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer public.Close()
	snapshot, err := public.LoadWorkbenchSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.PendingCandidates) != 1 || snapshot.PendingCandidates[0].Number != 200 {
		t.Fatalf("missing pending candidate: %+v", snapshot.PendingCandidates)
	}
	r := reviewRecord(t, public, 100)
	if r.Cat != "HARD" || r.Note == nil || r.Note.En != "current WAL note" || len(r.IssueRelations) != 1 || len(r.IssueRelations[0].Issues) != 2 {
		t.Fatalf("missing calibration or full relation: %+v", r)
	}
	var rows int
	if err := public.db.QueryRow("SELECT (SELECT count(*) FROM github_sessions)+(SELECT count(*) FROM sync_runs)").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("private rows=%d, error=%v", rows, err)
	}
}

func TestExportPublicSnapshotRejectsWrongSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "foreign.db")
	db, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE unrelated(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "public.db")
	if err := ExportPublicSnapshot(context.Background(), src, dst); err == nil || !strings.Contains(err.Error(), "workbench schema version") {
		t.Fatalf("unrelated DB: %v", err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("source tables=%d err=%v", count, err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		t.Fatal(err)
	}
	if err := ExportPublicSnapshot(context.Background(), src, dst); err == nil || !strings.Contains(err.Error(), "missing required workbench table") {
		t.Fatalf("invalid workbench: %v", err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected partial output: %v", err)
	}
}

func TestPublicSnapshotRequiresReadOnlyOpen(t *testing.T) {
	st := reviewTestStore(t)
	out := filepath.Join(t.TempDir(), "public.db")
	if err := ExportPublicSnapshot(context.Background(), st.DBPath(), out); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	// The old binary rejects user_version > schemaVersion before migration.
	if version := binary.BigEndian.Uint32(before[60:64]); version != publicSnapshotVersion || version <= schemaVersion {
		t.Fatalf("unexpected public user_version %d", version)
	}
	for _, spec := range []string{out, sqliteFileURI(out, "mode=rw&_pragma=user_version(9)&_journal_mode=WAL")} {
		db, err := Open(spec)
		if err == nil {
			db.Close()
			t.Fatalf("opened %q writable", spec)
		}
		if !strings.Contains(err.Error(), "public snapshot") {
			t.Fatal(err)
		}
	}
	after, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("writable open changed public database bytes")
	}
	entries, err := os.ReadDir(filepath.Dir(out))
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected journal sidecars: %v, err=%v", entries, err)
	}
}

func TestPublicSnapshotRejectsUnreadablePendingQueue(t *testing.T) {
	st := reviewTestStore(t)
	if _, err := st.db.Exec("UPDATE pending_candidates SET payload_json='invalid JSON' WHERE number=200"); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "public.db")
	err := ExportPublicSnapshot(context.Background(), st.DBPath(), dst)
	if err == nil || !strings.Contains(err.Error(), "read exported workbench snapshot") {
		t.Fatalf("export with unreadable pending queue: %v", err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected partial output: %v", err)
	}
}

func TestPublicSnapshotRetriagePRDetails(t *testing.T) {
	st := reviewTestStore(t)
	_, err := st.db.Exec(`
INSERT INTO issue_pr_links (issue_repo,issue_num,pr_repo,pr_num,label,url,state,title,is_cherry_pick,updated_at)
VALUES('pingcap/tidb',100,'pingcap/tidb',321,'#321','','OPEN','Fix planner',0,'');
INSERT INTO pr_details(repo,number,detail_json) VALUES
 ('pingcap/tidb',321,'{"repo":"pingcap/tidb","num":321,"state":"OPEN","body_excerpt":"planner evidence"}'),
 ('pingcap/tidb',322,'{}')`)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "public.db")
	if err := ExportPublicSnapshot(context.Background(), st.DBPath(), path); err != nil {
		t.Fatal(err)
	}
	public, err := Open(sqliteFileURI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := public.ListRetriageCandidates(false, []int{100})
	public.Close()
	if err != nil || len(candidates) != 1 || len(candidates[0].PRDetails) != 1 || candidates[0].PRDetails[0].BodyExcerpt != "planner evidence" {
		t.Fatalf("exported active review: %+v, err=%v", candidates, err)
	}

	for _, tc := range []struct {
		name    string
		number  int
		badJSON string
	}{
		{"active", 321, "invalid JSON"},
		{"unlinked", 322, `{"changed_files":"unreadable"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var original string
			if err := st.db.QueryRow("SELECT detail_json FROM pr_details WHERE number=?", tc.number).Scan(&original); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.Exec("UPDATE pr_details SET detail_json=? WHERE number=?", tc.badJSON, tc.number); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := st.db.Exec("UPDATE pr_details SET detail_json=? WHERE number=?", original, tc.number); err != nil {
					t.Error(err)
				}
			})
			dst := filepath.Join(t.TempDir(), "public.db")
			if err := ExportPublicSnapshot(context.Background(), st.DBPath(), dst); err == nil || !strings.Contains(err.Error(), "pr_details") {
				t.Fatalf("export accepted unreadable PR details: %v", err)
			}
			if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial output left on disk: %v", err)
			}
		})
	}
}

// Every JSON column in the public contract needs a consumer model, including
// columns that aren't visited by the workbench snapshot or a specific issue.
func TestPublicSnapshotJSONCoverage(t *testing.T) {
	st := reviewTestStore(t)
	path := filepath.Join(t.TempDir(), "public.db")
	if err := ExportPublicSnapshot(context.Background(), st.DBPath(), path); err != nil {
		t.Fatal(err)
	}
	public, err := Open(sqliteFileURI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer public.Close()
	models := make(map[string]bool)
	for _, field := range publicJSONFields {
		models[field.table+"."+field.column] = true
	}
	rows, err := public.db.Query(`SELECT t.name || '.' || c.name FROM sqlite_schema t, pragma_table_info(t.name) c
WHERE t.type='table' AND t.name != 'sync_runs' AND substr(c.name, -5)='_json'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			t.Fatal(err)
		}
		if !models[column] {
			t.Errorf("missing consumer model for %s", column)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
