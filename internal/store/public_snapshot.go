package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/winoros/tidb-triage-hub/internal/localpath"
	"github.com/winoros/tidb-triage-hub/internal/model"
)

// These declarations are the public export contract. The copy selects only the
// columns declared here. Source DDL, triggers, indexes and free pages never
// become part of the output. JSON columns contain their complete values.
var publicSnapshotTables = []struct {
	name   string
	schema string
}{
	{"kv_meta", `key TEXT, val_json TEXT, PRIMARY KEY(key)`},
	{"issues", `repo TEXT, number INTEGER, title TEXT, body TEXT, author TEXT, assignees_json TEXT,
  created TEXT, created_at TEXT, updated_at TEXT, labels_json TEXT, is_canonical INTEGER,
  is_customer INTEGER, gh_severity TEXT, auto_cat TEXT, auto_severity TEXT,
  auto_subsystem TEXT, auto_is_borderline INTEGER, auto_force_keep INTEGER,
  reproduction_steps TEXT, steps_sync_revision INTEGER, PRIMARY KEY(repo,number)`},
	{"issue_overrides", `repo TEXT, number INTEGER, cat TEXT, severity TEXT, subsystem TEXT,
  is_borderline_kept INTEGER, force_keep INTEGER, has_force_keep_override INTEGER,
  updated_at TEXT, PRIMARY KEY(repo,number)`},
	{"issue_notes", `repo TEXT, number INTEGER, note_zh TEXT, note_en TEXT, updated_at TEXT,
  PRIMARY KEY(repo,number)`},
	{"issue_pr_links", `issue_repo TEXT, issue_num INTEGER, pr_repo TEXT, pr_num INTEGER, label TEXT, url TEXT,
  state TEXT, title TEXT, is_cherry_pick INTEGER, updated_at TEXT, merged_at TEXT, ack_at TEXT,
  source TEXT, PRIMARY KEY(issue_repo,issue_num,pr_repo,pr_num)`},
	{"pull_requests", `repo TEXT, number INTEGER, state TEXT, is_cherry_pick INTEGER, updated_at TEXT,
  status_json TEXT, status_complete INTEGER, PRIMARY KEY(repo,number)`},
	{"pr_lookup_failures", `repo TEXT, number INTEGER, observed_at TEXT, reason TEXT, PRIMARY KEY(repo,number)`},
	{"pr_details", `repo TEXT, number INTEGER, detail_json TEXT, PRIMARY KEY(repo,number)`},
	{"pending_candidates", `repo TEXT, number INTEGER, payload_json TEXT, updated_at TEXT, revision INTEGER,
  PRIMARY KEY(repo,number)`},
	{"excluded_issues", `repo TEXT, number INTEGER, title TEXT, reason TEXT, excluded_labels_json TEXT, source TEXT,
  excluded_at TEXT, PRIMARY KEY(repo,number)`},
	{"archived_issues", `repo TEXT, number INTEGER, title TEXT, auto_cat TEXT, auto_severity TEXT,
  auto_subsystem TEXT, auto_is_borderline INTEGER, auto_force_keep INTEGER,
  archive_reason TEXT, archived_at TEXT, PRIMARY KEY(repo,number)`},
	{"issue_triage_state", `repo TEXT, number INTEGER, triaged_at TEXT, baseline_labels_json TEXT,
  baseline_gh_severity TEXT, baseline_is_customer INTEGER, baseline_open_prs_json TEXT,
  baseline_merged_prs_json TEXT, unverified_open_prs_json TEXT, comment_watermark_utc TEXT,
  recent_comments_json TEXT, needs_retriage INTEGER, retriage_reasons_json TEXT,
  retriage_details_json TEXT, retriage_updated_at TEXT, PRIMARY KEY(repo,number)`},
	{"pr_annotations", `repo TEXT, number INTEGER, starred INTEGER, snoozed_until TEXT, note_zh TEXT, note_en TEXT,
  updated_at TEXT, PRIMARY KEY(repo,number)`},
	{"issue_versions", `repo TEXT, number INTEGER, review_version INTEGER, note_version INTEGER,
  PRIMARY KEY(repo,number)`},
	{"workbench_revision", `id INTEGER, revision INTEGER, PRIMARY KEY(id)`},
	{"bug_history", `day TEXT, count INTEGER, PRIMARY KEY(day)`},
	{"issue_verifications", `id INTEGER, repo TEXT, number INTEGER, issue_updated_at TEXT, recorded_at TEXT,
  scenario TEXT, status TEXT, environment TEXT, tidb_version TEXT, case_sql TEXT,
  expected TEXT, actual TEXT, reason TEXT, case_steps_json TEXT, step_results_json TEXT,
  PRIMARY KEY(id)`},
	{"reproduction_overrides", `repo TEXT, number INTEGER, manual TEXT, candidate TEXT, reviewed INTEGER,
  PRIMARY KEY(repo,number)`},
	{"issue_relations", `repo TEXT, relation_key TEXT, reason TEXT, PRIMARY KEY(repo,relation_key)`},
	{"issue_relation_members", `repo TEXT, relation_key TEXT, number INTEGER, PRIMARY KEY(repo,relation_key,number)`},
}

// ExportPublicSnapshot writes a standalone, read-only workbench snapshot to a
// new file. The read transaction also sees commits still in the source WAL.
func ExportPublicSnapshot(ctx context.Context, dbSpec, destPath string) error {
	path, query, err := localDBSource(dbSpec)
	if err != nil {
		return err
	}
	if path == "" {
		return fmt.Errorf("snapshot source must refer to a local SQLite file")
	}
	// Projection attaches an ordinary filesystem database read-only. Accept
	// only URI options whose meaning survives that conversion.
	for key, values := range query {
		if key != "mode" || len(values) != 1 {
			return fmt.Errorf("unsupported SQLite URI option %q for public export", key)
		}
		switch values[0] {
		case "ro", "rw", "rwc":
		default:
			return fmt.Errorf("unsupported SQLite URI mode %q for public export", values[0])
		}
	}
	return exportPublicSnapshot(ctx, path, destPath, false)
}

// ExportPublicBackup takes a detached, session-stripped backup as its source.
func ExportPublicBackup(ctx context.Context, path, destPath string) error {
	return exportPublicSnapshot(ctx, path, destPath, true)
}

func exportPublicSnapshot(ctx context.Context, path, destPath string, detached bool) (err error) {
	source, err := localpath.Existing(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("snapshot source must be a regular file: %s", source)
	}
	if detached {
		if err := checkDetachedFile(path, source); err != nil {
			return err
		}
	}
	dest, err := localpath.Abs(destPath)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(dest)
		}
	}()
	if err = f.Close(); err != nil {
		return err
	}

	if err = writePublicSnapshot(ctx, source, dest, detached); err != nil {
		return err
	}
	readonly, err := Open(sqliteFileURI(dest, "mode=ro"))
	if err != nil {
		return fmt.Errorf("open exported snapshot read-only: %w", err)
	}
	defer readonly.Close()
	if err = readonly.validatePublicSnapshot(ctx); err != nil {
		return fmt.Errorf("read exported workbench snapshot: %w", err)
	}
	return ctx.Err()
}

// Some public rows are consumed only by explicit issue lookups or direct SQL.
// Validate the stored JSON independently of which rows appear in today's board.
var publicJSONFields = []struct {
	table, column, filter string
	decode                func([]byte) error
}{
	{"issues", "assignees_json", "", decodePublicJSON[[]string]},
	{"issues", "labels_json", "", decodePublicJSON[[]string]},
	{"pull_requests", "status_json", "", decodePublicJSON[model.PRStatus]},
	{"pr_details", "detail_json", "", decodePublicJSON[model.PendingPRDetail]},
	{"pending_candidates", "payload_json", "", decodePublicJSON[model.PendingCandidate]},
	{"excluded_issues", "excluded_labels_json", "", decodePublicJSON[[]string]},
	{"issue_triage_state", "baseline_labels_json", "", decodePublicJSON[[]string]},
	{"issue_triage_state", "baseline_open_prs_json", "", decodePublicJSON[[]string]},
	{"issue_triage_state", "baseline_merged_prs_json", "", decodePublicJSON[[]string]},
	{"issue_triage_state", "unverified_open_prs_json", "", decodePublicJSON[[]json.RawMessage]},
	{"issue_triage_state", "recent_comments_json", "", decodePublicJSON[[]model.PendingComment]},
	{"issue_triage_state", "retriage_reasons_json", "", decodePublicJSON[[]string]},
	{"issue_triage_state", "retriage_details_json", "", decodePublicJSON[[]model.RetriageTrigger]},
	{"issue_verifications", "case_steps_json", " WHERE case_steps_json IS NOT NULL", decodePublicJSON[ReplayCase]},
	{"issue_verifications", "step_results_json", " WHERE step_results_json IS NOT NULL", decodePublicJSON[[]StepResult]},
	{"kv_meta", "val_json", " WHERE key='sync_meta'", decodePublicJSON[model.SyncMeta]},
	{"kv_meta", "val_json", " WHERE key='pr_sync_meta'", decodePublicJSON[map[string]string]},
	{"kv_meta", "val_json", " WHERE key IN ('removed_pending_nums','restored_recheck_nums') AND val_json!=''", decodePublicJSON[[]int]},
}

func (s *Store) validatePublicSnapshot(ctx context.Context) error {
	for _, field := range publicJSONFields {
		key := "repo || '#' || number"
		switch field.table {
		case "kv_meta":
			key = "key"
		case "issue_verifications":
			key = "id"
		}
		query := "SELECT " + key + ", " + field.column + " FROM " + field.table + field.filter
		if err := validateJSONRows(ctx, s.db, query, field.decode); err != nil {
			return fmt.Errorf("parse %s %w (%s)", field.table, err, field.column)
		}
	}
	_, err := s.loadWorkbenchSnapshot(ctx)
	return err
}

func decodePublicJSON[T any](raw []byte) error {
	var value T
	return json.Unmarshal(raw, &value)
}

func validateJSONRows(ctx context.Context, db *sql.DB, query string, decode func([]byte) error) error {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return err
		}
		if err := decode(raw); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	return rows.Err()
}

// Check the file header before SQLite opens the backup, so an accidentally
// supplied WAL source cannot create sidecars. SQLite checks the contents in
// the same read transaction used for the public projection below.
func checkDetachedFile(input, source string) error {
	for _, base := range []string{input, source} {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Stat(base + suffix); err == nil {
				return fmt.Errorf("snapshot has a %s sidecar; use --db for a live database", suffix)
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		if input == source {
			break
		}
	}
	f, err := os.Open(source)
	if err != nil {
		return err
	}
	defer f.Close()
	var hdr [100]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return fmt.Errorf("not a valid SQLite database: %w", err)
	}
	if string(hdr[:16]) != "SQLite format 3\x00" {
		return fmt.Errorf("invalid SQLite header")
	}
	if hdr[18] == 2 || hdr[19] == 2 {
		return fmt.Errorf("WAL-mode snapshot; use --db for a live database")
	}
	return nil
}

func writePublicSnapshot(ctx context.Context, source, dest string, detached bool) error {
	db, err := sql.Open("sqlite", sqliteFileURI(dest, "mode=rw&_pragma=trusted_schema(OFF)&_pragma=busy_timeout(15000)"))
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS source", sqliteFileURI(source, "mode=ro")); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if detached {
		var check string
		if err := tx.QueryRowContext(ctx, "PRAGMA source.quick_check(1)").Scan(&check); err != nil {
			return fmt.Errorf("sqlite quick_check failed: %w", err)
		}
		if check != "ok" {
			return fmt.Errorf("sqlite integrity check failed: %s", check)
		}
		var sessions bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM source.github_sessions)").Scan(&sessions); err != nil {
			return fmt.Errorf("check snapshot github_sessions: %w", err)
		}
		if sessions {
			return fmt.Errorf("github_sessions contains login sessions; export a clean backup or use --db")
		}
	}
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA source.user_version").Scan(&version); err != nil {
		return err
	}
	if version != schemaVersion && version != publicSnapshotVersion {
		return fmt.Errorf("unsupported workbench schema version %d (expected %d or public format %d)", version, schemaVersion, publicSnapshotVersion)
	}
	for _, table := range publicSnapshotTables {
		if err := copyPublicTable(ctx, tx, table.name, table.schema); err != nil {
			return fmt.Errorf("export %s: %w", table.name, err)
		}
	}

	// Read-only startup and status queries use these two tables. Their rows are private.
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE github_sessions(token_hash TEXT PRIMARY KEY, audience TEXT, user_id INTEGER, login TEXT, expires_at INTEGER);
CREATE TABLE sync_runs(id INTEGER PRIMARY KEY, kind TEXT, started_at TEXT, finished_at TEXT, summary_json TEXT);
CREATE INDEX idx_issue_pr_links_pr ON issue_pr_links(pr_repo,pr_num);
CREATE INDEX issue_verifications_lookup ON issue_verifications(repo,number,id);
CREATE INDEX issue_relation_by_member ON issue_relation_members(repo,number);`+effectiveIssueReviewView); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA main.user_version = %d", publicSnapshotVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func copyPublicTable(ctx context.Context, tx *sql.Tx, name, definition string) error {
	// Only ordinary tables qualify. A view with the same name could project data
	// from a table outside the public schema.
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_list
 WHERE schema='source' AND name=? AND type='table'`, name).Scan(&count); err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("missing required workbench table %s", name)
	}

	if _, err := tx.ExecContext(ctx, "CREATE TABLE main."+name+"("+definition+")"); err != nil {
		return err
	}
	// Derive both sides of the projection from the freshly created destination.
	// Qualified source columns ensure missing columns are SQL errors.
	var columns, sourceColumns string
	if err := tx.QueryRowContext(ctx, `SELECT group_concat(name,','), group_concat('s.' || name,',')
 FROM (SELECT name FROM pragma_table_info(?, 'main') ORDER BY cid)`, name).Scan(&columns, &sourceColumns); err != nil {
		return err
	}
	query := "INSERT INTO main." + name + "(" + columns + ") SELECT " + sourceColumns + " FROM source." + name + " AS s"
	if name == "kv_meta" {
		query += " WHERE s.key IN ('sync_meta','pr_sync_meta','removed_pending_nums','restored_recheck_nums')"
	}
	_, err := tx.ExecContext(ctx, query)
	return err
}
