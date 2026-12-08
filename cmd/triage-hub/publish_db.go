package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"

	"github.com/winoros/tidb-triage-hub/internal/localpath"
	"github.com/winoros/tidb-triage-hub/internal/store"
)

const (
	snapshotTagPrefix     = "triage-snapshot-"
	defaultPublishTag     = "data-latest"
	defaultPublishTitle   = "TiDB Triage Database Snapshot (latest)"
	publishDBName         = "tidb_triage.db"
	publishGzipName       = publishDBName + ".gz"
	publishManifestName   = "SHA256SUMS"
	defaultPublishTimeout = 2 * time.Minute
)

var (
	validGitHubSegmentRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	validReleaseTagRe    = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

	publishReleaseNotesTmpl = template.Must(template.New("publish_release_notes").Parse(
		`Rolling SQLite database snapshot for ` + "`tidb-triage-hub`" + ` (single SQLite file containing issues, triage decisions, root-cause notes, issue relations, TiDB verifications, and PR status metadata; ` + "`github_sessions`" + ` stripped).

For table schema, effective-field gotchas, and ready-to-run SQL queries, see [` + "`docs/DATABASE_GUIDE.md`" + `](https://github.com/{{.Repo}}/blob/main/docs/DATABASE_GUIDE.md).

Snapshot tag: {{.Tag}}

[Download SQLite](https://github.com/{{.Repo}}/releases/download/{{.Tag}}/{{.AssetName}}) · [Download gzip](https://github.com/{{.Repo}}/releases/download/{{.Tag}}/{{.GZName}}) · [SHA256SUMS](https://github.com/{{.Repo}}/releases/download/{{.Tag}}/SHA256SUMS)

### Snapshot Summary
- **Published (UTC)**: ` + "`{{.PublishedUTC}}`" + `
- **Issue sync watermark (UTC)**: ` + "`{{.IssuesUTC}}`" + `
- **PR sync watermark (UTC)**: ` + "`{{.PRsUTC}}`" + `
- **Rows**: ` + "`{{.Counts.Issues}}`" + ` tracked issues · ` + "`{{.Counts.IssueRelations}}`" + ` issue relations · ` + "`{{.Counts.IssueVerifications}}`" + ` verifications · ` + "`{{.Counts.PullRequests}}`" + ` PRs · ` + "`{{.Counts.PendingCandidates}}`" + ` pending · ` + "`{{.Counts.ArchivedIssues}}`" + ` archived · ` + "`{{.Counts.ExcludedIssues}}`" + ` excluded

### Assets
| File | Size | SHA-256 |
| :--- | :--- | :--- |
| ` + "`{{.AssetName}}`" + ` | {{.DBSizeHuman}} ({{.DBBytes}} bytes) | ` + "`{{.DBSHA256}}`" + ` |
| ` + "`{{.GZName}}`" + ` | {{.GZSizeHuman}} ({{.GZBytes}} bytes) | ` + "`{{.GZSHA256}}`" + ` |
| ` + "`SHA256SUMS`" + ` | Checksums for both assets | — |

### Download & Inspect
` + "```bash" + `
# Download into a fresh directory in the current working directory.
set -e
snapshot_dir=$(mktemp -d ./triage-snapshot.XXXXXXXX)
gh release download {{.Tag}} --repo github.com/{{.Repo}} --pattern '{{.AssetName}}' --dir "$snapshot_dir"

# Query read-only or open in local dashboard
sqlite3 -readonly "$snapshot_dir/{{.AssetName}}" 'SELECT count(*) FROM issues;'
./bin/triage-hub serve --db "file:$snapshot_dir/{{.AssetName}}?mode=ro" --readonly
` + "```" + `
`))
)

type publishCmdRunner func(ctx context.Context, dir, name string, args ...string) (stdout, stderr string, err error)

type publishDeps struct {
	runCmd publishCmdRunner
	now    func() time.Time
}

func defaultPublishDeps() publishDeps {
	return publishDeps{
		runCmd: execPublishCmd,
		now:    func() time.Time { return time.Now().UTC() },
	}
}

func execPublishCmd(ctx context.Context, dir, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

type publishWatermarks struct {
	IssuesUTC string `json:"issues_utc"`
	PRsUTC    string `json:"prs_utc"`
}

type publishCounts struct {
	Issues             int `json:"issues"`
	IssueRelations     int `json:"issue_relations"`
	IssueVerifications int `json:"issue_verifications"`
	PullRequests       int `json:"pull_requests"`
	PendingCandidates  int `json:"pending_candidates"`
	ArchivedIssues     int `json:"archived_issues"`
	ExcludedIssues     int `json:"excluded_issues"`
}

type publishSnapshotInfo struct {
	Watermarks publishWatermarks
	Counts     publishCounts
}

type publishAssetSummary struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type stagedPublishBundle struct {
	Assets     []publishAssetSummary
	Manifest   publishAssetSummary
	VersionTag string
	NotesText  string
	NotesPath  string
}

type publishDBResult struct {
	DryRun       bool                  `json:"dry_run"`
	Action       string                `json:"action"`
	Repo         string                `json:"repo"`
	Tag          string                `json:"tag"`
	Title        string                `json:"title"`
	ReleaseURL   string                `json:"release_url,omitempty"`
	Source       string                `json:"source"`
	PublishedUTC string                `json:"published_utc"`
	Watermarks   publishWatermarks     `json:"watermarks"`
	Counts       publishCounts         `json:"counts"`
	Assets       []publishAssetSummary `json:"assets"`
	ReleaseNotes string                `json:"release_notes,omitempty"`
}

type releaseNotesTemplateData struct {
	Repo         string
	Tag          string
	AssetName    string
	GZName       string
	PublishedUTC string
	IssuesUTC    string
	PRsUTC       string
	Counts       publishCounts
	DBBytes      int64
	DBSizeHuman  string
	DBSHA256     string
	GZBytes      int64
	GZSizeHuman  string
	GZSHA256     string
}

func executePublishDB(args []string, stdout io.Writer) error {
	return executePublishDBWithDeps(args, stdout, defaultPublishDeps())
}

func executePublishDBWithDeps(args []string, stdout io.Writer, deps publishDeps) error {
	fs := flag.NewFlagSet("publish-db", flag.ContinueOnError)
	repoFlag := fs.String("repo", "", "Target github.com repository <owner/repo> (default: $GITHUB_REPOSITORY, git origin, or gh)")
	tagFlag := fs.String("tag", defaultPublishTag, "GitHub Release tag")
	titleFlag := fs.String("title", defaultPublishTitle, "GitHub Release title")
	fromFileFlag := fs.String("from-file", "", "Publish an existing clean SQLite snapshot instead of running backup")
	dryRunFlag := fs.Bool("dry-run", false, "Stage, verify, and preview release notes without touching GitHub")
	dbPath := fs.String("db", envOrDefault("TRIAGE_HUB_DB", "data/tidb_triage.db"), "Local source path or file: URI (optional mode=ro, rw, or rwc)")
	timeout := fs.Duration("timeout", defaultPublishTimeout, "Backup and publish command timeout")
	rem := bindRemoteFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional argument(s) for publish-db: %v", fs.Args())
	}
	if *timeout <= 0 {
		return errors.New("--timeout must be > 0")
	}

	tag := strings.TrimSpace(*tagFlag)
	if err := validateReleaseTag(tag); err != nil {
		return err
	}
	title := strings.TrimSpace(*titleFlag)
	if title == "" {
		return errors.New("--title must not be empty")
	}
	fromFile := *fromFileFlag
	if isFlagExplicit(fs, "from-file") {
		if strings.TrimSpace(fromFile) == "" {
			return errors.New("--from-file must not be empty")
		}
		for _, conflictFlag := range []string{"db", "remote", "token", "allow-insecure-http"} {
			if isFlagExplicit(fs, conflictFlag) {
				return fmt.Errorf("--from-file cannot be combined with --%s", conflictFlag)
			}
		}
		// Skip workbench binding and credentials.json lookup when publishing an explicit local file.
		rem = &remoteConfig{}
	} else {
		if err := rem.resolve(fs); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	repo, err := resolveGitHubRepo(ctx, strings.TrimSpace(*repoFlag), *dryRunFlag, deps)
	if err != nil {
		return err
	}

	// Resolve the existing parent before creating anything. All later paths,
	// including the uploader's working directory, use this same directory.
	tempParent, err := localpath.Existing(os.TempDir())
	if err != nil {
		return fmt.Errorf("resolve temporary directory: %w", err)
	}
	tmpDir, err := os.MkdirTemp(tempParent, "triage-publish-db-*")
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	assetsDir := filepath.Join(tmpDir, "assets")
	workDir := filepath.Join(tmpDir, "work")
	if err := os.Mkdir(assetsDir, 0o700); err != nil {
		return fmt.Errorf("create assets dir: %w", err)
	}
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return fmt.Errorf("create work dir: %w", err)
	}

	stageDB := filepath.Join(assetsDir, publishDBName)
	source, err := stagePublishSnapshot(ctx, fromFile, *dbPath, *rem, *timeout, workDir, stageDB)
	if err != nil {
		return err
	}

	snapInfo, err := inspectPublishSnapshot(ctx, stageDB)
	if err != nil {
		return err
	}

	publishedUTC := deps.now().UTC().Format(time.RFC3339)
	bundle, err := buildPublishAssets(ctx, assetsDir, workDir, repo, publishedUTC, snapInfo)
	if err != nil {
		return err
	}

	res := publishDBResult{
		DryRun:       *dryRunFlag,
		Action:       "dry-run",
		Repo:         repo,
		Tag:          tag,
		Title:        title,
		Source:       source,
		PublishedUTC: publishedUTC,
		Watermarks:   snapInfo.Watermarks,
		Counts:       snapInfo.Counts,
		Assets:       bundle.Assets,
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if *dryRunFlag {
		res.ReleaseNotes = bundle.NotesText
		return writePrettyJSONTo(stdout, res)
	}

	action, releaseURL, err := publishGitHubRelease(ctx, deps.runCmd, assetsDir, repo, tag, title, bundle)
	if err != nil {
		return err
	}
	res.Action = action
	res.ReleaseURL = releaseURL
	return writePrettyJSONTo(stdout, res)
}

func validateGitHubRepo(repo string) error {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return fmt.Errorf("--repo must be in <owner/repo> format: %q", repo)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, "-") || !validGitHubSegmentRe.MatchString(seg) {
			return fmt.Errorf("--repo must be in <owner/repo> format: %q", repo)
		}
	}
	return nil
}

func validateReleaseTag(tag string) error {
	if strings.HasPrefix(tag, snapshotTagPrefix) {
		return fmt.Errorf("--tag prefix %q is reserved for versioned snapshots", snapshotTagPrefix)
	}
	// Git ref rules remaining after restricting tags to the CLI-safe ASCII alphabet.
	if !validReleaseTagRe.MatchString(tag) || strings.HasPrefix(tag, "-") || strings.HasSuffix(tag, ".") || strings.Contains(tag, "..") {
		return fmt.Errorf("--tag contains invalid characters: %q", tag)
	}
	for _, seg := range strings.Split(tag, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("--tag contains invalid path segment: %q", tag)
		}
	}
	return nil
}

func escapeURLPathSegments(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

func parseGitHubRemoteURL(raw string) (string, bool) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return "", false
	}
	var path string
	switch {
	case strings.HasPrefix(s, "git@github.com:"):
		path = strings.TrimPrefix(s, "git@github.com:")
	case strings.HasPrefix(s, "http://"), strings.HasPrefix(s, "https://"), strings.HasPrefix(s, "ssh://"):
		u, err := url.Parse(s)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
			return "", false
		}
		path = strings.TrimPrefix(u.Path, "/")
	default:
		return "", false
	}
	path = strings.TrimSuffix(path, ".git")
	if err := validateGitHubRepo(path); err != nil {
		return "", false
	}
	return path, true
}

func resolveGitHubRepo(ctx context.Context, explicit string, dryRun bool, deps publishDeps) (string, error) {
	if explicit != "" {
		if err := validateGitHubRepo(explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}
	if envRepo := strings.TrimSpace(os.Getenv("GITHUB_REPOSITORY")); envRepo != "" {
		if server := strings.TrimRight(os.Getenv("GITHUB_SERVER_URL"), "/"); server != "" && !strings.EqualFold(server, "https://github.com") {
			return "", errors.New("GITHUB_REPOSITORY refers to a different host; pass --repo for an explicit github.com target")
		}
		if err := validateGitHubRepo(envRepo); err != nil {
			return "", fmt.Errorf("invalid GITHUB_REPOSITORY %q: %w", envRepo, err)
		}
		return envRepo, nil
	}
	if out, _, err := deps.runCmd(ctx, "", "git", "remote", "get-url", "origin"); err == nil {
		if repo, ok := parseGitHubRemoteURL(out); ok {
			return repo, nil
		}
	}
	if !dryRun {
		if out, _, err := deps.runCmd(ctx, "", "gh", "repo", "view", "--json", "url", "-q", ".url"); err == nil {
			if repo, ok := parseGitHubRemoteURL(out); ok {
				return repo, nil
			}
		}
	}
	return "", errors.New("could not determine GitHub repository; pass --repo <owner/repo> or set GITHUB_REPOSITORY")
}

func stagePublishSnapshot(ctx context.Context, fromFile, dbPath string, rem remoteConfig, timeout time.Duration, workDir, stageDB string) (string, error) {
	var sourcePath, source string
	switch {
	case fromFile != "":
		sourcePath = fromFile
		source = "file:" + fromFile
	case rem.enabled():
		sourcePath = filepath.Join(workDir, "workbench-backup.db")
		rc, err := newRemoteClient(rem, timeout)
		if err != nil {
			return "", err
		}
		if _, err := rc.downloadBackup(ctx, sourcePath, dbPath); err != nil {
			return "", err
		}
		source = "remote:" + rc.baseURL
	default:
		if err := store.ExportPublicSnapshot(ctx, dbPath, stageDB); err != nil {
			return "", fmt.Errorf("export local database: %w", err)
		}
		return "local:" + dbPath, nil
	}
	if err := store.ExportPublicBackup(ctx, sourcePath, stageDB); err != nil {
		return "", fmt.Errorf("export public backup: %w", err)
	}
	return source, nil
}

func readOnlySQLiteURI(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return store.SQLiteFileURI(abs, "mode=ro&_pragma=query_only(1)"), nil
}

func inspectPublishSnapshot(ctx context.Context, path string) (publishSnapshotInfo, error) {
	dsn, err := readOnlySQLiteURI(path)
	if err != nil {
		return publishSnapshotInfo{}, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return publishSnapshotInfo{}, err
	}
	defer db.Close()

	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&check); err != nil {
		return publishSnapshotInfo{}, fmt.Errorf("check public database: %w", err)
	}
	if check != "ok" {
		return publishSnapshotInfo{}, fmt.Errorf("public database failed quick_check: %s", check)
	}

	info := publishSnapshotInfo{
		Watermarks: publishWatermarks{
			IssuesUTC: "unknown",
			PRsUTC:    "unknown",
		},
	}

	countTargets := []struct {
		table string
		dest  *int
	}{
		{"issues", &info.Counts.Issues},
		{"issue_relations", &info.Counts.IssueRelations},
		{"issue_verifications", &info.Counts.IssueVerifications},
		{"pull_requests", &info.Counts.PullRequests},
		{"pending_candidates", &info.Counts.PendingCandidates},
		{"archived_issues", &info.Counts.ArchivedIssues},
		{"excluded_issues", &info.Counts.ExcludedIssues},
	}
	for _, ct := range countTargets {
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+ct.table).Scan(ct.dest); err != nil {
			return publishSnapshotInfo{}, fmt.Errorf("count %s: %w", ct.table, err)
		}
	}

	var rawSync string
	err = db.QueryRowContext(ctx, `SELECT val_json FROM kv_meta WHERE key = 'sync_meta'`).Scan(&rawSync)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return publishSnapshotInfo{}, fmt.Errorf("read kv_meta sync_meta: %w", err)
	}
	if err == nil {
		var sm struct {
			SnapshotUTC   string `json:"snapshot_utc"`
			PRSnapshotUTC string `json:"pr_snapshot_utc"`
		}
		if uErr := json.Unmarshal([]byte(rawSync), &sm); uErr != nil {
			return publishSnapshotInfo{}, fmt.Errorf("parse kv_meta sync_meta: %w", uErr)
		}
		if sm.SnapshotUTC != "" {
			info.Watermarks.IssuesUTC = sm.SnapshotUTC
		}
		if sm.PRSnapshotUTC != "" {
			info.Watermarks.PRsUTC = sm.PRSnapshotUTC
		}
	}

	var rawPR string
	err = db.QueryRowContext(ctx, `SELECT val_json FROM kv_meta WHERE key = 'pr_sync_meta'`).Scan(&rawPR)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return publishSnapshotInfo{}, fmt.Errorf("read kv_meta pr_sync_meta: %w", err)
	}
	if err == nil {
		var pm struct {
			PRSnapshotUTC string `json:"pr_snapshot_utc"`
		}
		if uErr := json.Unmarshal([]byte(rawPR), &pm); uErr != nil {
			return publishSnapshotInfo{}, fmt.Errorf("parse kv_meta pr_sync_meta: %w", uErr)
		}
		if pm.PRSnapshotUTC != "" {
			info.Watermarks.PRsUTC = pm.PRSnapshotUTC
		}
	}

	return info, nil
}

func buildPublishAssets(ctx context.Context, assetsDir, workDir, repo, publishedUTC string, snap publishSnapshotInfo) (stagedPublishBundle, error) {
	stageDB := filepath.Join(assetsDir, publishDBName)
	stageGZ := filepath.Join(assetsDir, publishGzipName)
	stageSums := filepath.Join(assetsDir, publishManifestName)

	dbAsset, gzAsset, err := gzipAndHashDB(ctx, stageDB, stageGZ)
	if err != nil {
		return stagedPublishBundle{}, err
	}

	sumsContent := fmt.Sprintf("%s  %s\n%s  %s\n", dbAsset.SHA256, publishDBName, gzAsset.SHA256, publishGzipName)
	if err := os.WriteFile(stageSums, []byte(sumsContent), 0o644); err != nil {
		return stagedPublishBundle{}, fmt.Errorf("write SHA256SUMS: %w", err)
	}

	manifestDigest := sha256.Sum256([]byte(sumsContent))
	manifestSHA := hex.EncodeToString(manifestDigest[:])
	notes := releaseNotesTemplateData{
		Repo:         repo,
		AssetName:    publishDBName,
		Tag:          snapshotTagPrefix + manifestSHA,
		GZName:       publishGzipName,
		PublishedUTC: publishedUTC,
		IssuesUTC:    snap.Watermarks.IssuesUTC,
		PRsUTC:       snap.Watermarks.PRsUTC,
		Counts:       snap.Counts,
		DBBytes:      dbAsset.SizeBytes,
		DBSizeHuman:  formatByteSize(dbAsset.SizeBytes),
		DBSHA256:     dbAsset.SHA256,
		GZBytes:      gzAsset.SizeBytes,
		GZSizeHuman:  formatByteSize(gzAsset.SizeBytes),
		GZSHA256:     gzAsset.SHA256,
	}

	bundle := stagedPublishBundle{
		Assets:     []publishAssetSummary{dbAsset, gzAsset},
		Manifest:   publishAssetSummary{Name: publishManifestName, SizeBytes: int64(len(sumsContent)), SHA256: manifestSHA},
		VersionTag: notes.Tag,
		NotesPath:  filepath.Join(workDir, "release_notes.md"),
	}
	var buf bytes.Buffer
	if err := publishReleaseNotesTmpl.Execute(&buf, notes); err != nil {
		return stagedPublishBundle{}, err
	}
	bundle.NotesText = buf.String()
	if err := os.WriteFile(bundle.NotesPath, buf.Bytes(), 0600); err != nil {
		return stagedPublishBundle{}, err
	}
	return bundle, nil
}

// Checking between reads bounds the amount of compression work after cancellation.
type contextReader struct {
	ctx context.Context
	src io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

func gzipAndHashDB(ctx context.Context, srcDB, dstGZ string) (raw, compressed publishAssetSummary, err error) {
	in, err := os.Open(srcDB)
	if err != nil {
		return raw, compressed, err
	}
	defer in.Close()
	out, err := os.Create(dstGZ)
	if err != nil {
		return raw, compressed, err
	}
	defer func() {
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
	}()

	rawHash, gzHash := sha256.New(), sha256.New()
	gz, err := gzip.NewWriterLevel(io.MultiWriter(out, gzHash), gzip.BestCompression)
	if err != nil {
		return raw, compressed, err
	}
	n, err := io.Copy(io.MultiWriter(gz, rawHash), contextReader{ctx, in})
	if err != nil {
		return raw, compressed, fmt.Errorf("compress staged db: %w", err)
	}
	if err := gz.Close(); err != nil {
		return raw, compressed, fmt.Errorf("finalize gzip: %w", err)
	}
	info, err := out.Stat()
	if err != nil {
		return raw, compressed, err
	}
	raw = publishAssetSummary{Name: filepath.Base(srcDB), SizeBytes: n, SHA256: hex.EncodeToString(rawHash.Sum(nil))}
	compressed = publishAssetSummary{Name: filepath.Base(dstGZ), SizeBytes: info.Size(), SHA256: hex.EncodeToString(gzHash.Sum(nil))}
	return raw, compressed, ctx.Err()
}

func formatByteSize(b int64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.2f MiB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func formatGHCommandError(action string, err error, stderr string) error {
	if msg := strings.TrimSpace(stderr); msg != "" {
		return fmt.Errorf("%s: %w: %s", action, err, msg)
	}
	return fmt.Errorf("%s: %w", action, err)
}
