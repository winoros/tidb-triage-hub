# SQLite Database Guide

`tidb-triage-hub` stores all workbench state—tracked issues, triage classifications, bilingual root-cause notes, related issue groups, TiDB reproduction/verification logs, linked PRs, and historical archives—in a **single SQLite database file** (`tidb_triage.db`).

For classification definitions (`cat`, `severity`, `subsystem`) and lifecycle rules, see [`docs/AI_TRIAGE_PLAYBOOK.md`](AI_TRIAGE_PLAYBOOK.md).

## 1. Download & Open Read-Only

The [data-latest release](https://github.com/winoros/tidb-triage-hub/releases/tag/data-latest) links to one complete version. The publisher uploads the gzip file and checksum manifest to a versioned release, checks their GitHub SHA-256 digests, then updates the rolling release notes. A saved version tag continues to address that same set of files. Older fixed asset URLs under `releases/download/data-latest/` may still serve a previous snapshot. Use the links in the rolling release notes for the current version.

New versions contain exactly `tidb_triage.db.gz` and `SHA256SUMS`, which lists the gzip checksum. The first version also provides the uncompressed database at its original download URL. The publisher reuses a published version only when the asset names and both GitHub digests match. An existing draft at either tag requires maintainer inspection. An interrupted upload can leave a draft. The previous rolling links stay active until the update succeeds. If multiple publishers update the index, the last successful update sets the links.

The public SQLite file is rebuilt using an explicit table and column allowlist. It includes pending candidates, complete issue relations, current manual classifications and notes, verification observations, and the daily aggregate bug count. Login sessions are empty. Historical batch results in `sync_runs`, legacy note copies, and newly introduced tables and columns are excluded from the export. JSON columns selected for publication retain their complete values. Store future private audit fields in a separate table or column outside the allowlist.

```bash
# Resolve the rolling pointer once so all downloads refer to the same version.
set -e
repo=github.com/winoros/tidb-triage-hub
snapshot_tag=$(gh release view data-latest --repo "$repo" --json body \
  --jq '.body | capture("(?m)^Snapshot tag: (?<tag>triage-snapshot-[a-f0-9]{64})").tag')
test -n "$snapshot_tag"
snapshot_dir=$(mktemp -d ./triage-snapshot.XXXXXXXX)
gh release download "$snapshot_tag" --repo "$repo" --pattern tidb_triage.db.gz --pattern SHA256SUMS --dir "$snapshot_dir"

# Verify the gzip entry (also present in the first version), then unpack for SQLite.
(cd "$snapshot_dir" && grep -E '^[0-9a-f]{64}  tidb_triage\.db\.gz$' SHA256SUMS | if command -v sha256sum >/dev/null 2>&1; then sha256sum -c -; else shasum -a 256 -c -; fi)
gzip -dk "$snapshot_dir/tidb_triage.db.gz"
```

The workbench recognizes the public format and opens it only in read-only mode. Use a workbench backup for writable recovery.

```bash
# SQLite CLI
sqlite3 -readonly "$snapshot_dir/tidb_triage.db"

# Local web dashboard (read-only)
./bin/triage-hub serve --db "file:$snapshot_dir/tidb_triage.db?mode=ro" --readonly

# Python stdlib
(cd "$snapshot_dir" && python3 -c "import sqlite3; con = sqlite3.connect('file:tidb_triage.db?mode=ro', uri=True); print(con.execute('SELECT count(*) FROM issues').fetchone())")
```

## 2. Key Gotchas (Read First)

1. **Effective classification requires `LEFT JOIN issue_overrides`**:
   `issues.auto_cat`, `issues.auto_severity`, `issues.auto_subsystem`, `issues.auto_is_borderline`, and `issues.auto_force_keep` hold the baseline values. Manual/re-triage overrides live in `issue_overrides`:
   - `cat` / `severity` / `subsystem`: `COALESCE(NULLIF(o.cat, ''), i.auto_cat)` (same for `severity` and `subsystem`)
   - `is_borderline_kept`: `COALESCE(o.is_borderline_kept, i.auto_is_borderline)` (only applies to real-bug categories `EASY` / `MEDIUM` / `HARD`; non-bug categories treat it as `0`)
   - `force_keep`: `CASE WHEN COALESCE(o.has_force_keep_override, 0) = 1 THEN o.force_keep ELSE i.auto_force_keep END`
2. **Root-cause notes live in `issue_notes`**:
   For the current bilingual notes, read `issue_notes.note_zh` and `issue_notes.note_en`.
3. **Use the `effective_issue_review` view for re-triage status**:
   It merges `issue_triage_state` with unreviewed `reproduction_overrides` (`reproduction_steps_conflict`).
4. **Related issue members can span multiple lifecycle tables**:
   `issue_relation_members` references `issue_versions(repo, number)`. Resolve membership in order from active (`issues`), pending (`pending_candidates`), excluded (`excluded_issues`), awaiting recheck (the `restored_recheck_nums` key in `kv_meta`), then archived (`archived_issues`). A recheck takes precedence over an older archive. For a `reference` member, only its number is confirmed. This can also happen after a JSON import and does not establish whether the issue was previously synced.
5. **Two SQL formats in `issue_verifications`**:
   Single-session cases store SQL in `case_sql`; multi-connection cases leave `case_sql = ''` and store structured steps/outputs in `case_steps_json` and `step_results_json`.

## 3. Schema Reference

### Issues & Triage

| Table / View | Primary Key | Purpose & Key Columns |
| :--- | :--- | :--- |
| `issues` | `(repo, number)` | Currently tracked open issues: metadata (`title`, `body`, `author`, `labels_json`, `assignees_json`, `created_at`, `updated_at`), flags (`is_canonical`, `is_customer`, `gh_severity`), baseline classification (`auto_cat`, `auto_severity`, `auto_subsystem`, `auto_is_borderline`, `auto_force_keep`), and extracted `reproduction_steps`. |
| `issue_overrides` | `(repo, number)` | Active classification overrides (`cat`, `severity`, `subsystem`, `is_borderline_kept`, `force_keep`, `has_force_keep_override`, `updated_at`). |
| `issue_notes` | `(repo, number)` | Sole authoritative store for bilingual root-cause notes (`note_zh`, `note_en`, `updated_at`). Persists across archive/restore; deleted on exclusion. |
| `issue_triage_state` | `(repo, number)` | Triage baseline & sync watermarks (`triaged_at`, `recent_comments_json`, `needs_retriage`, `retriage_reasons_json`, `retriage_details_json`). |
| `reproduction_overrides` | `(repo, number)` | Tracks manually edited `reproduction_steps` (`manual`) vs. newly extracted `candidate` and `reviewed` flag. |
| `effective_issue_review` *(view)* | `(repo, number)` | Effective review status merging `issue_triage_state` with unreviewed `reproduction_overrides` conflicts. |
| `issue_versions` | `(repo, number)` | Optimistic concurrency counters (`review_version`, `note_version`); also holds reference rows for unsynced relation members. |

### Relations & Verifications

| Table | Primary Key | Purpose & Key Columns |
| :--- | :--- | :--- |
| `issue_relations` | `(repo, relation_key)` | Related-but-distinct issue groups (`relation_key`, `reason`). |
| `issue_relation_members` | `(repo, relation_key, number)` | Membership join table linking `(repo, relation_key)` to issue numbers. |
| `issue_verifications` | `id` | Append-only TiDB execution observations: `(repo, number, scenario, status, environment, tidb_version, case_sql, expected, actual, reason, case_steps_json, step_results_json, issue_updated_at, recorded_at)`. `status` is `reproduced`, `not_reproduced`, or `blocked`. |

### Pull Requests

| Table | Primary Key | Purpose & Key Columns |
| :--- | :--- | :--- |
| `issue_pr_links` | `(issue_repo, issue_num, pr_repo, pr_num)` | Issue-to-PR links (`state`, `title`, `url`, `is_cherry_pick`, `merged_at`, `source` = `timeline`, `pr_ref`, or `manual`). |
| `pull_requests` | `(repo, number)` | PR blocker/CI status snapshot (`state`, `is_cherry_pick`, `updated_at`, `status_json`, `status_complete`). |
| `pr_details` | `(repo, number)` | Cached PR file-diff metadata (`detail_json`: changed non-test files, additions/deletions, body excerpt). |
| `pr_annotations` | `(repo, number)` | Maintainer PR board annotations (`starred`, `snoozed_until`, `note_zh`, `note_en`). |
| `pr_lookup_failures` | `(repo, number)` | Transient/missing PR fetch failures (`observed_at`, `reason`). |

### Archives, Queues & Metadata

| Table | Primary Key | Purpose & Key Columns |
| :--- | :--- | :--- |
| `archived_issues` | `(repo, number)` | Closed or graduated previously-tracked issues (`title`, `auto_*`, `archive_reason`, `archived_at`). |
| `excluded_issues` | `(repo, number)` | Rejected supplemental issues (`title`, `reason`, `excluded_labels_json`, `source`, `excluded_at`). |
| `pending_candidates` | `(repo, number)` | Untriaged candidate queue awaiting review (`payload_json`, `updated_at`, `revision`). |
| `bug_history` | `day` | Daily time series of confirmed open optimizer bugs (`day`, `count`). |
| `kv_meta` | `key` | Sync watermarks and metadata JSON (`sync_meta`, `pr_sync_meta`, `removed_pending_nums`, `restored_recheck_nums`). |
| `workbench_revision` | `id` (`= 1`) | Workbench revision at the time the snapshot was taken. |
| `github_sessions` | `token_hash` | OAuth session table (always `0` rows in published snapshots). |

## 4. Common Read-Only SQL Recipes

### Effective Open Real Bugs with Root-Cause Notes

```sql
SELECT
  i.number,
  COALESCE(NULLIF(o.cat, ''), i.auto_cat) AS cat,
  COALESCE(NULLIF(o.severity, ''), i.auto_severity) AS severity,
  COALESCE(NULLIF(o.subsystem, ''), i.auto_subsystem) AS subsystem,
  COALESCE(o.is_borderline_kept, i.auto_is_borderline) AS is_borderline,
  i.title,
  COALESCE(n.note_en, '') AS note_en,
  COALESCE(n.note_zh, '') AS note_zh
FROM issues i
LEFT JOIN issue_overrides o ON o.repo = i.repo AND o.number = i.number
LEFT JOIN issue_notes n ON n.repo = i.repo AND n.number = i.number
WHERE COALESCE(NULLIF(o.cat, ''), i.auto_cat) IN ('EASY', 'MEDIUM', 'HARD')
ORDER BY i.number DESC
LIMIT 20;
```

### Related Issue Groups & Member Lifecycle State

```sql
SELECT
  r.relation_key,
  m.number,
  CASE
    WHEN i.number IS NOT NULL THEN 'active'
    WHEN p.number IS NOT NULL THEN 'pending'
    WHEN e.number IS NOT NULL THEN 'excluded'
    WHEN m.number IN (SELECT value FROM json_each(
      (SELECT NULLIF(val_json, '') FROM kv_meta WHERE key = 'restored_recheck_nums')
    )) THEN 'recheck'
    WHEN a.number IS NOT NULL THEN 'archived'
    ELSE 'reference'
  END AS member_state,
  COALESCE(i.title, json_extract(p.payload_json, '$.title'), NULLIF(e.title, ''), a.title, '') AS title,
  r.reason
FROM issue_relations r
JOIN issue_relation_members m
  ON m.repo = r.repo AND m.relation_key = r.relation_key
LEFT JOIN issues i ON i.repo = m.repo AND i.number = m.number
LEFT JOIN pending_candidates p ON p.repo = m.repo AND p.number = m.number
LEFT JOIN excluded_issues e ON e.repo = m.repo AND e.number = m.number
LEFT JOIN archived_issues a ON a.repo = m.repo AND a.number = m.number
ORDER BY r.relation_key, m.number;
```

### Latest TiDB Verification Observations for an Issue

```sql
SELECT
  id,
  number,
  scenario,
  status,
  environment,
  tidb_version,
  recorded_at,
  reason
FROM issue_verifications
WHERE number = 73030
ORDER BY id DESC;
```

### Open Issues Linked to Open PRs (with Blocker Stage)

```sql
SELECT
  l.issue_num,
  l.pr_repo || '#' || l.pr_num AS pr,
  COALESCE(p.state, l.state) AS state,
  json_extract(p.status_json, '$.blocker_stage') AS blocker_stage,
  json_extract(p.status_json, '$.ball_owner') AS ball_owner,
  l.title
FROM issue_pr_links l
JOIN issues i ON i.repo = l.issue_repo AND i.number = l.issue_num
LEFT JOIN pull_requests p ON p.repo = l.pr_repo AND p.number = l.pr_num
WHERE COALESCE(p.state, l.state) IN ('OPEN', 'DRAFT')
ORDER BY l.issue_num DESC
LIMIT 20;
```

### Search Across Active, Archived, and Excluded History

```sql
SELECT 'active' AS state, i.number, i.title, COALESCE(n.note_en, '') AS detail
FROM issues i
LEFT JOIN issue_notes n ON n.repo = i.repo AND n.number = i.number
WHERE i.title LIKE '%plan cache%' OR n.note_en LIKE '%plan cache%'
UNION ALL
SELECT 'archived', a.number, a.title, a.archive_reason
FROM archived_issues a
WHERE a.title LIKE '%plan cache%'
UNION ALL
SELECT 'excluded', e.number, e.title, e.reason
FROM excluded_issues e
WHERE e.title LIKE '%plan cache%' OR e.reason LIKE '%plan cache%'
ORDER BY number DESC
LIMIT 20;
```

### Snapshot Watermarks & Recent Open-Bug Trend

```sql
SELECT key, val_json FROM kv_meta WHERE key IN ('sync_meta', 'pr_sync_meta');
SELECT day, count FROM bug_history ORDER BY day DESC LIMIT 14;
```
