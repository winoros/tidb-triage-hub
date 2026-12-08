package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/winoros/tidb-triage-hub/internal/model"
	"github.com/winoros/tidb-triage-hub/internal/store"
)

func copyFileContents(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func createTestPublishDB(t *testing.T, path string) {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = st.IngestSyncedDataset(model.Dataset{Records: []model.IssueRecord{{Number: 100}, {Number: 101}}}, nil)
	closeErr := st.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
PRAGMA journal_mode=DELETE;
INSERT INTO issue_relations VALUES ('pingcap/tidb', 'group', 'related cases');
INSERT INTO issue_relation_members VALUES ('pingcap/tidb', 'group', 100), ('pingcap/tidb', 'group', 101);
INSERT INTO issue_verifications(repo,number,issue_updated_at,scenario,status,environment,tidb_version,case_sql,expected,actual,reason)
 SELECT 'pingcap/tidb',100,'','test','blocked','test','','','','','unavailable' FROM (VALUES (1),(2),(3));
INSERT INTO pull_requests(repo,number,state,is_cherry_pick,updated_at,status_json) VALUES ('pingcap/tidb',200,'OPEN',0,'','{"repo":"pingcap/tidb","num":200,"state":"OPEN"}');
INSERT OR REPLACE INTO kv_meta VALUES ('sync_meta', '{"snapshot_utc":"2026-12-08T11:45:26Z","pr_snapshot_utc":"2026-11-12T11:51:13Z"}');
INSERT OR REPLACE INTO kv_meta VALUES ('pr_sync_meta', '{"pr_snapshot_utc":"2026-12-08T11:46:05Z"}');
`)
	if err != nil {
		t.Fatal(err)
	}
}

func fixedPublishDeps(run publishCmdRunner) publishDeps {
	return publishDeps{
		runCmd: run,
		now:    func() time.Time { return time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC) },
	}
}

func TestParseGitHubRemoteURL(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"https://github.com/winoros/tidb-triage-hub.git", "winoros/tidb-triage-hub", true},
		{"https://github.com/winoros/tidb-triage-hub/", "winoros/tidb-triage-hub", true},
		{"https://x-access-token:tok@github.com/owner/foo.bar.git", "owner/foo.bar", true},
		{"git@github.com:owner/foo.bar.git", "owner/foo.bar", true},
		{"ssh://git@github.com/owner/repo.git", "owner/repo", true},
		{"https://gitlab.com/owner/repo.git", "", false},
		{"not-a-url", "", false},
	}
	for _, tc := range cases {
		got, ok := parseGitHubRemoteURL(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseGitHubRemoteURL(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestResolveGitHubRepoPrecedence(t *testing.T) {
	ctx := context.Background()

	t.Setenv("GITHUB_SERVER_URL", "https://enterprise.example")
	t.Setenv("GITHUB_REPOSITORY", "env/repo")
	deps := fixedPublishDeps(func(ctx context.Context, dir, name string, args ...string) (string, string, error) {
		t.Fatalf("unexpected external command %s %v", name, args)
		return "", "", nil
	})

	repo, err := resolveGitHubRepo(ctx, "explicit/repo", true, deps)
	if err != nil || repo != "explicit/repo" {
		t.Fatalf("explicit repo = (%q, %v), want explicit/repo", repo, err)
	}

	if _, err := resolveGitHubRepo(ctx, "", true, deps); err == nil {
		t.Fatal("accepted a repository inferred from enterprise Actions")
	}
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	repo, err = resolveGitHubRepo(ctx, "", true, deps)
	if err != nil || repo != "env/repo" {
		t.Fatalf("env repo = (%q, %v), want env/repo", repo, err)
	}

	t.Setenv("GITHUB_REPOSITORY", "")
	depsOrigin := fixedPublishDeps(func(ctx context.Context, dir, name string, args ...string) (string, string, error) {
		if name == "git" {
			return "git@github.com:origin/repo.git\n", "", nil
		}
		t.Fatalf("unexpected command %s", name)
		return "", "", nil
	})
	repo, err = resolveGitHubRepo(ctx, "", true, depsOrigin)
	if err != nil || repo != "origin/repo" {
		t.Fatalf("origin repo = (%q, %v), want origin/repo", repo, err)
	}

	fallbackURL := "https://github.com/gh/repo"
	depsNoOrigin := fixedPublishDeps(func(ctx context.Context, dir, name string, args ...string) (string, string, error) {
		if name == "git" {
			return "", "no remote", errors.New("exit 2")
		}
		if name == "gh" {
			if !slices.Equal(args, []string{"repo", "view", "--json", "url", "-q", ".url"}) {
				t.Fatalf("missing host in discovery: %v", args)
			}
			return fallbackURL, "", nil
		}
		return "", "", errors.New("unexpected")
	})
	if _, err := resolveGitHubRepo(ctx, "", true, depsNoOrigin); err == nil {
		t.Fatalf("expected dry-run repo resolution without origin to fail without calling gh")
	}

	repo, err = resolveGitHubRepo(ctx, "", false, depsNoOrigin)
	if err != nil || repo != "gh/repo" {
		t.Fatalf("live gh fallback = (%q, %v), want gh/repo", repo, err)
	}
	fallbackURL = "https://enterprise.example/gh/repo"
	if _, err := resolveGitHubRepo(ctx, "", false, depsNoOrigin); err == nil {
		t.Fatal("accepted a repository inferred from a different host")
	}
}

func TestPublishDBDryRunFromFileIsolationAndWatermarks(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "good.db")
	createTestPublishDB(t, dbPath)

	// Prove --from-file ignores bad ambient TRIAGE_HUB_URL and broken credentials.json
	// AND accepts --timeout.
	t.Setenv("TRIAGE_HUB_URL", "not-a-valid-url")
	badCfgDir := filepath.Join(dir, "bad-xdg")
	if err := os.MkdirAll(filepath.Join(badCfgDir, "triage-hub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badCfgDir, "triage-hub", "credentials.json"), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", badCfgDir)
	t.Setenv("GITHUB_REPOSITORY", "example/triage")

	forbidGH := fixedPublishDeps(func(ctx context.Context, dir, name string, args ...string) (string, string, error) {
		t.Fatalf("dry-run must not invoke %s %v", name, args)
		return "", "", nil
	})

	var out bytes.Buffer
	if err := executePublishDBWithDeps([]string{"--from-file", dbPath, "--timeout", "90s", "--dry-run"}, &out, forbidGH); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}

	var res publishDBResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("decode json: %v\n%s", err, out.String())
	}
	if !res.DryRun || res.Action != "dry-run" || res.Repo != "example/triage" || res.Tag != "data-latest" {
		t.Fatalf("unexpected header fields: %+v", res)
	}
	if res.Watermarks.IssuesUTC != "2026-12-08T11:45:26Z" || res.Watermarks.PRsUTC != "2026-12-08T11:46:05Z" {
		t.Fatalf("unexpected watermarks: %+v", res.Watermarks)
	}
	if res.Counts.Issues != 2 || res.Counts.IssueRelations != 1 || res.Counts.IssueVerifications != 3 || res.Counts.PullRequests != 1 {
		t.Fatalf("unexpected counts: %+v", res.Counts)
	}
	if len(res.Assets) != 2 || res.Assets[0].Name != "tidb_triage.db" || res.Assets[1].Name != "tidb_triage.db.gz" {
		t.Fatalf("unexpected assets: %+v", res.Assets)
	}
	if !strings.Contains(res.ReleaseNotes, "https://github.com/example/triage/blob/main/docs/DATABASE_GUIDE.md") {
		t.Fatalf("release notes missing DATABASE_GUIDE link:\n%s", res.ReleaseNotes)
	}

	t.Run("pr_sync_meta_fallback_to_sync_meta", func(t *testing.T) {
		noPRMeta := filepath.Join(dir, "no_pr_meta.db")
		if err := copyFileContents(dbPath, noPRMeta, 0o644); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", noPRMeta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DELETE FROM kv_meta WHERE key = 'pr_sync_meta'`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := executePublishDBWithDeps([]string{"--from-file", noPRMeta, "--repo", "example/triage", "--dry-run"}, &buf, forbidGH); err != nil {
			t.Fatalf("no-pr-meta dry-run failed: %v", err)
		}
		var r publishDBResult
		if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Watermarks.PRsUTC != "2026-11-12T11:51:13Z" {
			t.Fatalf("expected fallback pr_snapshot_utc from sync_meta, got %q", r.Watermarks.PRsUTC)
		}
	})

	t.Run("empty_kv_meta_uses_unknown", func(t *testing.T) {
		emptyMeta := filepath.Join(dir, "empty_meta.db")
		if err := copyFileContents(dbPath, emptyMeta, 0o644); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", emptyMeta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DELETE FROM kv_meta`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := executePublishDBWithDeps([]string{"--from-file", emptyMeta, "--repo", "example/triage", "--dry-run"}, &buf, forbidGH); err != nil {
			t.Fatalf("empty-meta dry-run failed: %v", err)
		}
		var r publishDBResult
		if err := json.Unmarshal(buf.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Watermarks.IssuesUTC != "unknown" || r.Watermarks.PRsUTC != "unknown" {
			t.Fatalf("expected unknown watermarks, got %+v", r.Watermarks)
		}
	})

	t.Run("malformed_kv_meta_json_errors", func(t *testing.T) {
		badMeta := filepath.Join(dir, "bad_meta.db")
		if err := copyFileContents(dbPath, badMeta, 0o644); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", badMeta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE kv_meta SET val_json = '{not-json' WHERE key = 'sync_meta'`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		err = executePublishDBWithDeps([]string{"--from-file", badMeta, "--repo", "example/triage", "--dry-run"}, io.Discard, forbidGH)
		if err == nil || !strings.Contains(err.Error(), "parse kv_meta sync_meta") {
			t.Fatalf("expected parse kv_meta error, got %v", err)
		}
	})
}

func TestPublishDBValidationRejectsUnsafeSnapshotsAndFlags(t *testing.T) {
	dir := t.TempDir()
	goodDB := filepath.Join(dir, "good.db")
	createTestPublishDB(t, goodDB)
	deps := fixedPublishDeps(func(ctx context.Context, dir, name string, args ...string) (string, string, error) {
		t.Fatalf("unexpected external command %s %v", name, args)
		return "", "", nil
	})

	t.Run("regular_file_required", func(t *testing.T) {
		err := executePublishDBWithDeps([]string{"--from-file", os.DevNull, "--repo", "example/triage", "--dry-run"}, io.Discard, deps)
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("expected special file rejection, got %v", err)
		}
	})

	t.Run("local_source_never_migrated", func(t *testing.T) {
		path := filepath.Join(dir, "unrelated.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE unrelated(value TEXT)"); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := executePublishDBWithDeps([]string{"--db", path, "--repo", "example/triage", "--dry-run"}, io.Discard, deps); err == nil {
			t.Fatal("accepted unrelated SQLite database")
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("publication modified its input: %v", err)
		}
	})

	t.Run("non_empty_github_sessions", func(t *testing.T) {
		leakyDB := filepath.Join(dir, "leaky.db")
		if err := copyFileContents(goodDB, leakyDB, 0o644); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", leakyDB)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO github_sessions VALUES ('secret','aud',1,'alice',42)`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		err = executePublishDBWithDeps([]string{"--from-file", leakyDB, "--repo", "example/triage", "--dry-run"}, io.Discard, deps)
		if err == nil || !strings.Contains(err.Error(), "github_sessions") {
			t.Fatalf("expected github_sessions error, got %v", err)
		}
	})

	t.Run("sidecar_files_and_symlink", func(t *testing.T) {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			p := filepath.Join(dir, "sidecar"+suffix+".db")
			if err := copyFileContents(goodDB, p, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p+suffix, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			err := executePublishDBWithDeps([]string{"--from-file", p, "--repo", "example/triage", "--dry-run"}, io.Discard, deps)
			if err == nil || !strings.Contains(err.Error(), suffix) {
				t.Fatalf("expected %s sidecar rejection, got %v", suffix, err)
			}
		}
		walTarget := filepath.Join(dir, "sidecar-wal.db")
		symPath := filepath.Join(dir, "symlink.db")
		if err := os.Symlink(walTarget, symPath); err != nil {
			t.Fatal(err)
		}
		err := executePublishDBWithDeps([]string{"--from-file", symPath, "--repo", "example/triage", "--dry-run"}, io.Discard, deps)
		if err == nil || !strings.Contains(err.Error(), "-wal") {
			t.Fatalf("expected symlink target -wal rejection, got %v", err)
		}
	})

	t.Run("wal_mode_header_without_sidecars", func(t *testing.T) {
		walHeaderDB := filepath.Join(dir, "wal_header.db")
		if err := copyFileContents(goodDB, walHeaderDB, 0o644); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", walHeaderDB)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`PRAGMA journal_mode=WAL; UPDATE issues SET title='changed' WHERE number=100;`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(walHeaderDB + "-wal")
		_ = os.Remove(walHeaderDB + "-shm")
		err = executePublishDBWithDeps([]string{"--from-file", walHeaderDB, "--repo", "example/triage", "--dry-run"}, io.Discard, deps)
		if err == nil || !strings.Contains(err.Error(), "WAL-mode") {
			t.Fatalf("expected WAL-mode header rejection, got %v", err)
		}
	})

	t.Run("corrupt_and_missing_issues_table", func(t *testing.T) {
		tiny := filepath.Join(dir, "tiny.db")
		if err := os.WriteFile(tiny, []byte("not sqlite"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := executePublishDBWithDeps([]string{"--from-file", tiny, "--repo", "example/triage", "--dry-run"}, io.Discard, deps); err == nil || !strings.Contains(err.Error(), "not a valid SQLite") {
			t.Fatalf("expected tiny file rejection, got %v", err)
		}

		garbage := filepath.Join(dir, "garbage.db")
		if err := os.WriteFile(garbage, bytes.Repeat([]byte("X"), 200), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := executePublishDBWithDeps([]string{"--from-file", garbage, "--repo", "example/triage", "--dry-run"}, io.Discard, deps); err == nil || !strings.Contains(err.Error(), "SQLite header") {
			t.Fatalf("expected invalid header error, got %v", err)
		}

		corruptPage := filepath.Join(dir, "corrupt_page.db")
		raw, err := os.ReadFile(goodDB)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) <= 4200 {
			t.Fatalf("expected test DB > 4200 bytes, got %d", len(raw))
		}
		for i := 4096; i < 4160; i++ {
			raw[i] = 0xFF
		}
		if err := os.WriteFile(corruptPage, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := executePublishDBWithDeps([]string{"--from-file", corruptPage, "--repo", "example/triage", "--dry-run"}, io.Discard, deps); err == nil || (!strings.Contains(err.Error(), "quick_check") && !strings.Contains(err.Error(), "integrity check")) {
			t.Fatalf("expected quick_check integrity error, got %v", err)
		}

		noIssues := filepath.Join(dir, "no_issues.db")
		db, err := sql.Open("sqlite", noIssues)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE other (x INTEGER);`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := executePublishDBWithDeps([]string{"--from-file", noIssues, "--repo", "example/triage", "--dry-run"}, io.Discard, deps); err == nil || !strings.Contains(err.Error(), "github_sessions") {
			t.Fatalf("expected missing workbench schema error, got %v", err)
		}
	})

	flagCases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"empty_from_file", []string{"--from-file", "", "--repo", "example/triage", "--dry-run"}, "--from-file must not be empty"},
		{"blank_from_file", []string{"--from-file", "   ", "--repo", "example/triage", "--dry-run"}, "--from-file must not be empty"},
		{"from_file_with_db", []string{"--from-file", goodDB, "--db", goodDB, "--repo", "example/triage", "--dry-run"}, "cannot be combined with --db"},
		{"from_file_with_remote", []string{"--from-file", goodDB, "--remote", "https://example.com", "--repo", "example/triage", "--dry-run"}, "cannot be combined with --remote"},
		{"invalid_repo", []string{"--from-file", goodDB, "--repo", "invalid-repo", "--dry-run"}, "<owner/repo>"},
		{"tag_leading_dash", []string{"--from-file", goodDB, "--repo", "example/triage", "--tag", "-bad", "--dry-run"}, "--tag contains invalid"},
		{"tag_dot", []string{"--from-file", goodDB, "--repo", "example/triage", "--tag", ".", "--dry-run"}, "--tag contains invalid"},
		{"tag_dot_prefix", []string{"--from-file", goodDB, "--repo", "example/triage", "--tag", "./bad", "--dry-run"}, "--tag contains invalid"},
		{"tag_dot_middle", []string{"--from-file", goodDB, "--repo", "example/triage", "--tag", "a/./b", "--dry-run"}, "--tag contains invalid"},
		{"tag_dot_suffix", []string{"--from-file", goodDB, "--repo", "example/triage", "--tag", "a/.", "--dry-run"}, "--tag contains invalid"},
		{"tag_hidden", []string{"--tag", ".hidden", "--dry-run"}, "--tag contains invalid"},
		{"tag_hidden_segment", []string{"--tag", "r/.bad", "--dry-run"}, "--tag contains invalid"},
		{"tag_lock", []string{"--tag", "foo.lock/stable", "--dry-run"}, "--tag contains invalid"},
		{"tag_trailing_dot", []string{"--tag", "trailing.", "--dry-run"}, "--tag contains invalid"},
		{"tag_double_slash", []string{"--from-file", goodDB, "--repo", "example/triage", "--tag", "a//b", "--dry-run"}, "--tag contains invalid"},
		{"blank_title", []string{"--from-file", goodDB, "--repo", "example/triage", "--title", "   ", "--dry-run"}, "--title must not be empty"},
		{"zero_timeout", []string{"--from-file", goodDB, "--repo", "example/triage", "--timeout", "0s", "--dry-run"}, "--timeout must be > 0"},
		{"positional_arg", []string{"--from-file", goodDB, "--repo", "example/triage", "extra-pos"}, "unexpected positional"},
	}
	for _, tc := range flagCases {
		t.Run("flag_"+tc.name, func(t *testing.T) {
			err := executePublishDBWithDeps(tc.args, io.Discard, deps)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("args %v: got err=%v, want substring %q", tc.args, err, tc.wantErr)
			}
		})
	}
}

func TestPublishDBLocalBackupAndRemoteBackup(t *testing.T) {
	// Use a TMPDIR containing spaces and '#' to verify URI encoding & staging isolation.
	specialTmp := filepath.Join(t.TempDir(), "tmp with #hash")
	if err := os.MkdirAll(specialTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", specialTmp)

	localDB := filepath.Join(t.TempDir(), "live.db")
	st, err := store.Open(localDB)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.CreateGitHubSession(context.Background(), "raw-token", "", "aud", store.GitHubSession{
		UserID:  1,
		Login:   "alice",
		Expires: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	deps := fixedPublishDeps(func(ctx context.Context, dir, name string, args ...string) (string, string, error) {
		t.Fatalf("unexpected external command %s %v", name, args)
		return "", "", nil
	})

	var out bytes.Buffer
	if err := executePublishDBWithDeps([]string{"--db", localDB, "--repo", "example/triage", "--dry-run"}, &out, deps); err != nil {
		t.Fatalf("local backup dry-run failed: %v", err)
	}
	var res publishDBResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Source, "local:") {
		t.Fatalf("expected local source, got %q", res.Source)
	}

	// Remote backup via httptest.Server: verify bearer auth and non-leakage of token.
	snapPath := filepath.Join(t.TempDir(), "remote_snap.db")
	createTestPublishDB(t, snapPath)
	snapBytes, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	const secretToken = "super-secret-publish-token-999"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/backup.db" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+secretToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.sqlite3")
		_, _ = w.Write(snapBytes)
	}))
	defer srv.Close()

	out.Reset()
	err = executePublishDBWithDeps([]string{
		"--remote", srv.URL,
		"--token", secretToken,
		"--repo", "example/triage",
		"--dry-run",
	}, &out, deps)
	if err != nil {
		t.Fatalf("remote backup dry-run failed: %v", err)
	}
	if strings.Contains(out.String(), secretToken) {
		t.Fatalf("secret token leaked into output")
	}
	res = publishDBResult{}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Source != "remote:"+srv.URL || res.Counts.Issues != 2 {
		t.Fatalf("unexpected remote dry-run result: %+v", res)
	}
}

func TestOpenEmptyReadOnlySnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	dsn := store.SQLiteFileURI(path, "mode=ro")
	reader, _, err := openStoreAndSyncerWithFallback(dsn, "", []byte(`{"records":[{"number":1}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	count, err := reader.IssueCount()
	if err != nil || count != 0 {
		t.Fatalf("expected empty read-only workbench, got count=%d err=%v", count, err)
	}
}

func TestPublishDBRelativeSQLiteURI(t *testing.T) {
	t.Chdir(t.TempDir())
	createTestPublishDB(t, "two words.db")
	// Both paths are valid DBs. Selecting the literal %20 would silently publish zero issues.
	other, err := store.Open("two%20words.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = executePublishDB([]string{"--db", "file:two%20words.db?mode=ro", "--repo", "example/triage", "--dry-run"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	var result publishDBResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Counts.Issues != 2 {
		t.Fatalf("relative URI selected wrong database: issues=%d err=%v", result.Counts.Issues, err)
	}
}

func TestPublishDBSQLiteFilenameDecoding(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	createTestPublishDB(t, "seed.db")
	for _, tc := range []struct{ name, uri string }{
		{":memory:archive.db", "file::memory:archive.db?mode=ro"},
		{"100%.db", strings.Replace(store.SQLiteFileURI(filepath.Join(dir, "100%.db"), "mode=ro"), "100%25.db?", "100%.db?", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if filepath.Separator != '/' && strings.Contains(tc.name, ":") {
				t.Skip("colon in a filename requires POSIX")
			}
			// Reading the public format also proves that mode=ro was recognized.
			if err := store.ExportPublicBackup(context.Background(), "seed.db", tc.name); err != nil {
				t.Fatal(err)
			}
			var status, published bytes.Buffer
			if err := executeStatus([]string{"--db", tc.uri, "--skip-quota"}, &status); err != nil {
				t.Fatal(err)
			}
			var state struct {
				Database struct {
					Count int `json:"total_candidates"`
				} `json:"database"`
			}
			if err := json.Unmarshal(status.Bytes(), &state); err != nil || state.Database.Count != 2 {
				t.Fatalf("status returned %d issues, err=%v", state.Database.Count, err)
			}
			if err := executePublishDB([]string{"--db", tc.uri, "--dry-run", "--repo", "example/test"}, &published); err != nil {
				t.Fatal(err)
			}
			var result publishDBResult
			if err := json.Unmarshal(published.Bytes(), &result); err != nil || result.Counts.Issues != state.Database.Count {
				t.Fatalf("publication returned %d issues, err=%v", result.Counts.Issues, err)
			}
		})
	}
	for _, memory := range []string{"file::memory:", "file:%3Amemory%3A", "file:seed.db?mode=memory"} {
		if err := executePublishDB([]string{"--db", memory, "--dry-run", "--repo", "example/test"}, io.Discard); err == nil {
			t.Fatalf("accepted in-memory source %q", memory)
		}
	}
}

func TestPublishDBSourceIdentity(t *testing.T) {
	t.Chdir(t.TempDir())
	createTestPublishDB(t, "source.db")
	// Win32 removes trailing spaces from ordinary filenames. A leading
	// space exercises literal filename selection there.
	spacedName := "source.db "
	if filepath.Separator != '/' {
		spacedName = " source.db"
	}
	createTestPublishDB(t, "other.db")
	db, err := sql.Open("sqlite", "other.db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM issues"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("other.db", spacedName); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--db", "--from-file"} {
		var out bytes.Buffer
		if err := executePublishDB([]string{flag, spacedName, "--dry-run", "--repo", "example/test"}, &out); err != nil {
			t.Fatal(err)
		}
		var result publishDBResult
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Counts.Issues != 0 {
			t.Fatalf("%s selected wrong file: issues=%d err=%v", flag, result.Counts.Issues, err)
		}
	}
	for _, query := range []string{"vfs=memdb", "vfs=unknown", "mode=memory", "mode=invalid", "mode=ro&mode=rw", "immutable=1"} {
		var out bytes.Buffer
		err := executePublishDB([]string{"--db", "file:source.db?" + query, "--dry-run", "--repo", "example/test"}, &out)
		if err == nil || out.Len() != 0 {
			t.Fatalf("export silently accepted %s", query)
		}
	}
	// Fragments are ignored by SQLite. An escaped # in the filename is literal.
	if err := os.Rename("source.db", "source#one.db"); err != nil {
		t.Fatal(err)
	}
	const spec = "file:source%23one.db?mode=rw#local-100%"
	if err := executeBackup([]string{"--db", spec, "--out", "backup.db"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--db", spec}, {"--from-file", "backup.db"}} {
		var out bytes.Buffer
		if err := executePublishDB(append(args, "--dry-run", "--repo", "example/test"), &out); err != nil {
			t.Fatal(err)
		}
		var result publishDBResult
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Counts.Issues != 2 {
			t.Fatalf("unexpected snapshot: issues=%d err=%v", result.Counts.Issues, err)
		}
	}
}

func TestPublishDBStagingUsesConfiguredTempDirectory(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("tests POSIX symlink/.. traversal")
	}
	base := t.TempDir()
	t.Chdir(base)
	if err := os.MkdirAll("configured/child", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("configured/child", "link"); err != nil {
		t.Fatal(err)
	}
	createTestPublishDB(t, "configured/source.db")
	want, err := os.Stat("configured")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ cwd, temp, source string }{
		{base, "link/..", "configured/source.db"},
		{filepath.Join(base, "link"), "..", "../source.db"},
	} {
		t.Run(tc.temp, func(t *testing.T) {
			t.Chdir(tc.cwd)
			t.Setenv("PWD", tc.cwd)
			t.Setenv("TMPDIR", tc.temp)
			interrupted := errors.New("interrupted release lookup")
			called := false
			deps := fixedPublishDeps(func(ctx context.Context, dir, name string, args ...string) (string, string, error) {
				called = true
				parent, err := os.Stat(filepath.Dir(filepath.Dir(dir)))
				if err != nil || !os.SameFile(parent, want) {
					t.Fatalf("staged in %q, outside configured TMPDIR: %v", dir, err)
				}
				return "", "", interrupted
			})
			err := executePublishDBWithDeps([]string{"--from-file", tc.source, "--repo", "example/test"}, io.Discard, deps)
			if !called || !errors.Is(err, interrupted) {
				t.Fatalf("failed to exercise cleanup after staging: %v", err)
			}
			entries, err := os.ReadDir(filepath.Join(base, "configured"))
			if err != nil || len(entries) != 2 || entries[0].Name() != "child" || entries[1].Name() != "source.db" {
				t.Fatalf("temporary directory was not cleaned up: %v, %v", entries, err)
			}
		})
	}
}

func TestPublishDBPathFromRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.db")
	createTestPublishDB(t, path)
	root := filepath.VolumeName(path) + string(filepath.Separator)
	t.Chdir(root)
	relative, err := filepath.Rel(root, path)
	if err != nil {
		t.Fatal(err)
	}
	specs := []string{relative}
	if root == "/" {
		specs = append(specs, "/"+path)
	}
	for _, spec := range specs {
		st, err := store.Open(spec)
		if err != nil {
			t.Fatal(err)
		}
		n, err := st.IssueCount()
		st.Close()
		if err != nil || n != 2 {
			t.Fatalf("open %q from root: count=%d err=%v", spec, n, err)
		}
	}
}

func TestPublishDBSymlinkBeforeParent(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("tests POSIX symlink/.. traversal")
	}
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("real/subdir", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/subdir", "link"); err != nil {
		t.Fatal(err)
	}
	// Both interpretations are complete, publishable workbenches.
	for _, p := range []string{"sample.db", "real/sample.db"} {
		createTestPublishDB(t, p)
	}
	decoy, err := sql.Open("sqlite", "sample.db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decoy.Exec("DELETE FROM issues"); err != nil {
		t.Fatal(err)
	}
	if err := decoy.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ flag, value string }{
		{"--from-file", "link/../sample.db"},
		{"--db", "link/../sample.db"},
		{"--db", "file:link/../sample.db?mode=ro"},
	} {
		var out bytes.Buffer
		if err := executePublishDB([]string{tc.flag, tc.value, "--dry-run", "--repo", "example/triage"}, &out); err != nil {
			t.Fatal(err)
		}
		var res publishDBResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Counts.Issues != 2 {
			t.Fatalf("%s %s selected wrong database: issues=%d err=%v", tc.flag, tc.value, res.Counts.Issues, err)
		}
	}

	// The normal workbench must open the same database the publisher selects.
	for _, spec := range []string{"link/../sample.db", "file:link/../sample.db?mode=ro"} {
		st, err := store.Open(spec)
		if err != nil {
			t.Fatal(err)
		}
		n, err := st.IssueCount()
		st.Close()
		if err != nil || n != 2 {
			t.Fatalf("workbench opened wrong database for %q: count=%d err=%v", spec, n, err)
		}
	}
}

func TestBuildPublishAssetsHonorsCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, publishDBName), []byte("snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := buildPublishAssets(ctx, dir, dir, "example/test", "", publishSnapshotInfo{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled packaging returned %v", err)
	}
	// Also catch compression that does all the work and only then reports cancellation.
	info, err := os.Stat(filepath.Join(dir, publishGzipName))
	if !errors.Is(err, os.ErrNotExist) && (err != nil || info.Size() != 0) {
		t.Fatalf("wrote gzip data after cancellation: stat=%v err=%v", info, err)
	}
}
