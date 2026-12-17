---
name: tidb-optimizer-triage
description: Incrementally sync, inspect, deduplicate, triage, re-triage, and backfill root-cause notes for TiDB SQL Optimizer open issues and in-flight PRs in tidb-triage-hub.
---

# TiDB Optimizer Issue Triage SOP

Use this workflow when syncing GitHub issues/PRs or performing triage, deduplication, dynamic re-triage, or root-cause note backfill in `tidb-triage-hub`. For domain rules and state lifecycle details, see [`docs/AI_TRIAGE_PLAYBOOK.md`](../../../docs/AI_TRIAGE_PLAYBOOK.md).

## Prerequisites

- **CLI & GitHub auth**: Ensure `gh` is authenticated (used for `gh pr diff` / `gh issue view` / `gh issue list` / `gh issue edit`, and by `triage-hub` when neither `GH_TOKEN` nor `GITHUB_TOKEN` is set) and `./bin/triage-hub` is built (`go build -o bin/triage-hub ./cmd/triage-hub`).
- **Local vs. remote mode**: Run `./bin/triage-hub bind` to inspect the project binding. Non-`serve` commands use the bound workbench by default. Explicit `--remote`, explicit local `--db`, and `TRIAGE_HUB_URL` take precedence in that order. Unbound checkouts default to SQLite. If the workbench rejects authentication, report the target and error; running locally cannot update it. Protected remote commands authenticate via `TRIAGE_HUB_TOKEN` (`--token`), and non-loopback `http://` URLs require `--allow-insecure-http` (`TRIAGE_HUB_ALLOW_INSECURE_HTTP=1`) when sending a token. Remote `triage` defaults to `--skip-conflicts=true` and saves `data/remote_backup.db` whenever a batch commits changes (`--auto-backup=false` disables intermediate backups).
- **Execution hygiene**: Keep file access scoped to this repository, its configured `data/` and `/tmp` scratch files, local TiDB checkouts (check `TIDB_REPO` or standard local Go/workspace locations), and standard TiDB verification toolchains (such as `tiup` TiDB binaries and the shared Go build cache). Do not scan unrelated sibling projects or caches, other `/tmp` sockets, or host `/proc` / `/sys` paths. Prefer direct shell/Python scripts over nested dynamic code evaluation (such as storing runner snippets as strings and invoking them via `eval`), and remove temporary `/tmp` working directories when finished.

## 1. Triage Workflow

### Step 1: Sync issues and open PRs

```bash
./bin/triage-hub sync-issues
```

- `sync-issues` checks GraphQL quota automatically and prints updated watermarks plus `pending_count` / `retriage_count` and their issue numbers (use `./bin/triage-hub status` for a 0-point read-only check when not syncing).
- Pass `--skip-prs` for a fast issue-only sync, `--dry-run` to preview without writing, or `--full` after long gaps.
- Always sync *before* exporting: `triage` never fetches from GitHub. If both `pending_count` and `retriage_count` are `0`, no routine review export is needed.

### Step 2: Export the review bundle

```bash
./bin/triage-hub pending --out /tmp/triage_bundle.json
```

- Omit `--compact` on the first batch so `triage_rubric` includes all 12 few-shot calibration examples; add `--compact` on subsequent sliced batches or `--backfill-notes` runs to save context tokens.
- **Slice large queues**: For pending candidates, use `--only-pending`, `--number <n>` / `--numbers 73100,73101` (pending-only), or `--only-pending --scope <substr>` (`--scope` alone still exports re-triage items). For re-triage, use `--only-retriage` or `--re-triage 73063,73040`.
- On a read-only database, `pending` exports persisted facts without fetching missing PR file stats; run sync/export against the writable store when fresh enrichment is needed.

### Step 3: Judge candidates and construct decisions

Use `triage_rubric` and `valid_enums` in the `pending` output (`cat`, `severity`, `subsystem`, `decision_steps`, `difficulty_guide`, `severity_guide`, `retriage_guide`, `subsystems`, `note_style_guide`) and enforce these rules when building the decision payload:

- **Do not trust `suggested_triage` or template pre-fills**: Pre-filled `cat`, `severity`, `subsystem`, and `is_borderline_kept` values are rough heuristics (see `triage_rubric.boundary_rules.ai_judge_priority` and `decision_steps`); verify the SQL, PR diff, and `severity_guide` independently.
- **Judge the SQL, not just labels**: Unlabelled external issues can still be synthetic fuzzer/audit edge cases. Set `is_borderline_kept: true` only when `triage_rubric.boundary_rules.is_borderline_kept` holds (`true` on non-bugs warns, or fails under `--strict-notes`).
- **Inspect code and discussion when exported clues are insufficient**:
  - Regular `pending` exports embed `pr_details[].non_test_files` + `body_excerpt` plus fetched `body` and latest 15 `recent_comments`, though seed-bootstrapped issues may omit `body` / `recent_comments` until `sync-issues` refreshes them (and `--backfill-notes` always omits both).
  - When a linked PR's source diff is needed, target `pr_details[].repo` (`pingcap/tidb`, `pingcap/tiflash`, etc.) and exclude test and golden files by basename (`gh pr diff` does not accept positional file paths or `**` globs):
    ```bash
    gh pr diff <pr> --repo <owner/repo> --exclude '*_test.go' --exclude '*.test' --exclude '*.json' --exclude '*.result' --exclude '*.out'
    ```
  - Run `gh issue view <num> --repo pingcap/tidb --comments` when `body` / `recent_comments` is absent or has 15 items and earlier context is needed. If a local TiDB checkout is available (`tidb-triage-hub` does not contain TiDB source), inspect `pkg/planner/`, `pkg/statistics/`, `pkg/bindinfo/`, or `pkg/util/ranger/`.
- **Fast duplicate pre-check**: While scanning the exported bundle and comments, flag obvious in-batch duplicates or explicit `duplicate of #<num>` references early so you do not deeply grade the same bug twice.
- **Route Canonical vs. Supplemental issues**:
  - **Canonical (`sig/planner` + `type/bug` in `labels` — exposed as `is_canonical: true` on `retriage_candidates[]`/`backfill_issues[]`/`issues`, or `"canonical_planner_bug"` in `pending_candidates[].matched_scopes`; note `pending_candidates[]` has no `is_canonical` field)**: Never place in `exclude_issues`. Classify noise, flaky tests, confirmed duplicates (Step 4), already-fixed bugs, or non-optimizer root causes under `FILTER_*` (`severity: "N/A"`, `is_borderline_kept: false`) in `new_issues` or `overrides`.
  - **Supplemental (lacks `sig/planner` + `type/bug`)**: Accept only genuine optimizer bugs (`EASY`/`MEDIUM`/`HARD`) or core optimizer `ENHANCEMENT`s; put non-optimizer, unreachable-fuzz, or confirmed-duplicate (Step 4) items into `exclude_issues`. Set `"force_keep": true` in `new_issues` or `overrides` when an open supplemental issue must stay tracked despite graduation labels, such as recalibrating an open `type/enhancement` issue to `FILTER_NON_OPT_OR_FIXED` (see [`docs/AI_TRIAGE_PLAYBOOK.md`](../../../docs/AI_TRIAGE_PLAYBOOK.md#retention-graduation--re-admission)).
- For `reproduction_steps_conflict`, compare `retriage_details[].reproduction_steps.stored` and `.proposed` with the issue and comments. Show the reviewer both values and your recommendation. Leave the item pending until a human decides. After confirmation, submit `triage-hub review-steps NUMBER < decision.json` with the exported `expected_version` and the human’s `action` (`keep`, `accept`, or `edit` with the exact `steps` string). A changed version requires reviewing the new pair.
- **Resolve `retriage_candidates` (`decisions_template.overrides` starts empty)**:
  - For classification reasons, place each flagged item (`needs_retriage = 1`) into `overrides`, `ack_retriage`, or `exclude_issues` (`!is_canonical` only; inspect the full PR diff first if `files_truncated` is `true`). Never use standalone `notes` to resolve re-triage: it leaves `needs_retriage = 1` unchanged and cannot combine with `ack_retriage`.
  - When an already-tracked supplemental bug triggers `fix_pr_merged_still_open`, use `ack_retriage` if waiting for `release-*` backports, keep an active bug category (via `ack_retriage` or `overrides`) for partial fixes, or recalibrate via `overrides` to `FILTER_NON_OPT_OR_FIXED` once fully fixed on `master` and awaiting closure (prefer this over `exclude_issues`, which deletes its note).
  - In `overrides`, **omit `"note"`** to preserve the existing note (checking only `version.review`); include `"note"` when updating prose while clearing `needs_retriage`. Passing empty strings `{"zh-CN": "", "en": ""}` fails validation, or clears the stored note under `--allow-empty-note`. Omitting `"is_borderline_kept"` or `"force_keep"` likewise preserves their stored values, except non-bug categories clear `"is_borderline_kept"`.
  - When comments mention an unlinked PR on a retained issue, add `"manual_pr_links": {"73100": ["pingcap/tidb#73200"]}`. Re-exporting kernel PRs on a writable DB (`pending --re-triage <num> --compact`) fetches `pr_details` directly; run `sync-prs` for non-kernel repos or full blocker refresh, and pass `--pr '<spec>'` only to retry a `NOT_FOUND` lookup or pin an isolated PR to the PR Status Board.
- **Write concise bilingual notes**: Follow `triage_rubric.note_style_guide` (`zh-CN` and `en`, wrapping Go symbols, SQL clauses, hints, and sysvars in paired backticks). Length checks count **total UTF-8 runes including backticked ASCII identifiers** on `notes` and real bugs (`EASY`/`MEDIUM`/`HARD`): length outliers emit warnings unless `--strict-notes` is passed, while empty fields, `TODO:` prefixes, identical `zh-CN`/`en`, missing Chinese characters in `zh-CN`, and unmatched backticks always fail.

#### Verify a bug on TiDB

1. Read the cached issue body, reproduction steps and relevant comments. If extraction returned no steps, inspect the body and comments for a case. Identify the reported symptom, expected result and any required settings, data, storage engine or topology. For a dry run, describe the targets, setup and comparison without executing the case or recording an outcome.
2. By default, run the issue's steps on **both current upstream TiDB master and the latest published stable 8.5.x release**. Resolve the master commit and release tag at verification time. If the issue specifies a special build, upgrade path or environment, follow those instructions and document how they change the targets or setup. A version listed as reporter metadata alone does not override the default pair.
3. Start each target with fresh equivalent test data and the required configuration. Capture the actual build using `SELECT tidb_version()`. Run the original case and compare its rows, error or plan with the issue's stated expectation on each target independently.
4. If the symptom reproduces, simplify the case and replay it from a clean database. Compare the same reduced case on both applicable targets and keep the original observations if the reduction changes either outcome.
5. Prepare a separate observation for each target and scenario with its exact build, environment, executed case, expected and actual result. Use `reproduced` for an observed match to the reported symptom, `not_reproduced` for a completed run where the symptom was absent, and `blocked` (explaining the evidence gap in `reason`) when a prerequisite is missing, a control check fails, or the outcome is only a partial match. Before recording or summarizing an issue as `not_reproduced` on a build, compare the executed SQL, inputs, and environment against the original report to confirm every step able to independently trigger the symptom was run and key trigger conditions were met; if only part of the case was verified, keep that scoped observation and state which scenarios remain untested or which conditions were missing. For a blocked target, distinguish the intended build from any build actually started.

For cases spanning multiple connections, follow the [structured replay format](../../../docs/AI_TRIAGE_PLAYBOOK.md#tidb-execution-during-bug-triage). Review the per-step observations against the individual SQL statements. Keep the exported `updated_at` in the payload as `issue_updated_at`. A tracked issue can be recorded immediately. For a pending candidate, keep the payload until Step 5.

### Step 4: Deduplicate surviving new issues

Run full deduplication on surviving real-bug (`EASY`/`MEDIUM`/`HARD`) and `ENHANCEMENT` candidates (plus any item with explicit duplicate clues). Skip external dedup lookups for items already ruled out as non-optimizer `exclude_issues`, `FILTER_RANDOM_FUZZ`, `FILTER_AI_OBSCURE`, or already fixed on `master`.

1. **Tiered lookup (0-API sources first, GitHub Search API last)**:
   - **Current pending batch (0 API)**: Compare stack traces, error signatures, SQL patterns, and root causes across the exported bundle. When two pending items share the same root cause, pick the primary by strict precedence: **(1) canonical (`sig/planner` + `type/bug` in `labels`, or `"canonical_planner_bug"` in `matched_scopes`) over supplemental**, **(2) active/linked fix PR or higher customer impact**, **(3) earlier issue number / clearer reproducer**.
   - **Tracked `tidb-triage-hub` SQLite DB (0 API)**: Query `data/tidb_triage.db` locally—or in remote mode, first run `./bin/triage-hub backup` to pull a fresh snapshot to `data/remote_backup.db`. Search `issues` (`title`, `body`), `issue_notes` (`note_zh`, `note_en`), `pending_candidates` (`payload_json`, to catch untriaged duplicates outside partial-batch exports), and `archived_issues` / `excluded_issues` when checking recently closed or excluded history. (Do not rely on legacy `issues.auto_note_*` columns, which are empty for newly triaged issues.)
   - **GitHub (`pingcap/tidb`) — Search API (30 req/min, use selectively)**: Only for surviving candidates with distinctive anchors (exact error message, panic frame, function name, hint/sysvar), run at most 1 focused open-issue search (adding a date-bounded closed search such as `--state closed --search "<keywords> closed:>=YYYY-MM-DD"` only when suspecting a recently fixed duplicate):
     ```bash
     gh issue list --repo pingcap/tidb --state open --search "<keywords>" --limit 20
     ```
2. **Confirm root-cause equivalence & guard against regressions / filtered primaries**:
   - Never mark an issue as a duplicate based solely on a similar title, shared subsystem, or generic symptom (e.g., two unrelated `ERROR 1105` or wrong-result bugs). Confirm the same code path, panic stack, invariant violation, or fix PR.
   - **Closed / fixed-on-master regression guard**: If `#<orig>` is **closed** (or open and already marked `FILTER_NON_OPT_OR_FIXED` as fixed on `master`), do **not** mark the new issue as a duplicate unless `#<orig>`'s fix PR actually resolves it on current `master` (already fixed). If the bug still reproduces on `master` (regression, partial fix, or distinct trigger path), triage it as a real bug and note the relation (`回归/关联 #<orig>` / `Regression / follow-up to #<orig>`).
   - **Filtered / excluded primary guard**: If `#<orig>` is itself a duplicate, resolve to and cite the active primary `#<root>`. If an open `#<orig>` was previously `FILTER_RANDOM_FUZZ` / `FILTER_AI_OBSCURE` or in `excluded_issues` while the new report demonstrates realistic/customer triggerability, do not leave both filtered out—either promote `#<orig>` via `./bin/triage-hub pending --re-triage <orig>` + `overrides` (if actively tracked) or keep the new issue as the active real bug.
3. **Record the decision**:
   - **Confirmed duplicate — Canonical (`sig/planner` + `type/bug` in `labels`)**: Keep in `new_issues` with `cat: "FILTER_NON_OPT_OR_FIXED"`, `severity: "N/A"`, `is_borderline_kept: false`, matching `subsystem`, and a bilingual `note` passing Step 3's hard-block note checks that cites `#<orig>` (e.g., `与 #<orig> 重复：...` / `Duplicate of #<orig>: ...`).
   - **Confirmed duplicate — Supplemental (lacks `sig/planner` + `type/bug`)**: Move to `exclude_issues` with a clear reason citing the primary issue (e.g., `"Duplicate of #<orig> (<brief root cause>)"`).
   - **Suspected (unconfirmed) duplicate**: Do **not** filter it out. Triage normally and mention the possible relation in `note` (e.g., `疑似与 #<orig> 同因` / `possibly related to #<orig>`).
   - **Related but distinct issues**: Confirm the issue numbers and shared evidence, including the original `pingcap/tidb` report for an unsynced member. Run `./bin/triage-hub relations A,B` on the same workbench. Its snapshot lists direct groups and all their members, including archived, excluded and reference-only issues. Start with its `decisions_template`; add `issue_relations` with a stable `key`, full `issues` membership and a `reason` explaining the commonality and distinction. For expansion, query any current member plus the new numbers, reuse the key and include all old members. For corrections, use `"op":"replace"` with the complete desired group (at least two members and a reason), or `"op":"delete"` with only the key to dissolve a group. Keep both `expected_versions` and `expected_absent_issues`, including guards for removed members. Use `--skip-conflicts=false` for interdependent changes on both preview and apply. A successful write registers unsynced numbers as references without queueing them. When combining with a pending decision, retain its reviewed guards; if overlapping guards differ, re-export and review. See the [worked example](../../../docs/AI_TRIAGE_PLAYBOOK.md#related-issues). No GitHub comment is needed.
   - **Cross-update `#<orig>` when relevant** (only when `#<orig>` is actively tracked in `tidb-triage-hub` or accepted in the current pending batch):
     - If `#<orig>` is already exported in the current `pending` bundle (present in `expected_versions`) and not in `exclude_issues`, attach an unlinked fix PR via `manual_pr_links` and/or reflect escalated customer impact (`severity`/`note`) directly in `new_issues` or `overrides`. For an in-batch pending `#<orig>`, submit `manual_pr_links` in the same batch that accepts `#<orig>` in `new_issues` (otherwise `--skip-todo` drops the link and standalone `manual_pr_links` fails validation).
     - Otherwise, export `#<orig>` first with `./bin/triage-hub pending --re-triage <orig> --compact --out /tmp/retriage.json` and apply `manual_pr_links` / `overrides` / `notes`.

### Step 5: Dry-run and apply decisions

Before running `triage`, verify these batch protocol rules:

- **Preserve version bindings**: Keep `decisions_template.expected_versions` and any pre-filled `expected_version` fields intact and matching for every issue in the payload, including untouched `TODO:` entries and items moved to `exclude_issues`, `ack_retriage`, `notes`, or `manual_pr_links`. For relations copy the exported member and absence guards. Version protocol checks run before `--skip-todo` filtering.
- **Never invent versions**: Copy exact `{"review": N, "notes": M}` values from the reviewed export. To include an issue outside the current export, export and review it first.
- **Bucket exclusivity**: Place each issue in at most one of `new_issues`, `exclude_issues`, `overrides`, `notes`, or `ack_retriage`. `manual_pr_links` cannot combine with `exclude_issues`; use it standalone on a tracked issue or alongside an active `new_issues`, `overrides`, `notes`, or `ack_retriage` entry (`--skip-todo` also skips companion `manual_pr_links` on skipped `new_issues` entries).
- **Partial batches**: Pass `--skip-todo` to **both** `--dry-run` and the live `triage` command whenever unreviewed `"TODO: ..."` template entries remain in the payload. If a member has a skipped TODO and no other retained action, the whole relation group is deferred. Check the dry-run output in `prepared_decisions.issue_relations`. To record an independently reviewed group while classification is pending, submit it separately with fresh guards from `relations`.

Save the payload to a JSON file so `--dry-run` and the live apply reuse the exact same file without regenerating JSON (`--stdin` is also supported):

```json
{
  "expected_versions": {
    "73100": {"review": 7, "notes": 1},
    "73101": {"review": 3, "notes": 1},
    "73063": {"review": 12, "notes": 2}
  },
  "new_issues": {
    "73100": {
      "cat": "EASY",
      "severity": "MAJOR",
      "subsystem": "plan_cache_spm_hint",
      "is_borderline_kept": false,
      "expected_version": {"review": 7, "notes": 1},
      "note": {
        "zh-CN": "`planCacheKey` 漏编码影响常量折叠的会话变量导致 Prepared Plan Cache 返回过期结果",
        "en": "`planCacheKey` omits session variable affecting constant folding, causing stale Prepared Plan Cache results"
      }
    }
  },
  "exclude_issues": {
    "73101": "Vectorized builtin cast bug in pkg/expression without optimizer involvement"
  },
  "overrides": {},
  "notes": {},
  "ack_retriage": [73063]
}
```

```bash
./bin/triage-hub triage --file /tmp/decisions.json --dry-run
./bin/triage-hub triage --file /tmp/decisions.json
```

- Verify zero errors **and** inspect `skipped_conflicts` in the JSON output: remote mode defaults to `--skip-conflicts=true` and exits `0` when conflicts are skipped; pass `--skip-conflicts=false` to fail the batch instead.
- `--dry-run` never reserves versions. Without an existing local SQLite file or explicit `--seed-json`, local `--dry-run` checks syntax and rubric rules only (`db_validated: false`), while the live run validates against the initialized DB.
- After a live acceptance, submit that issue’s prepared payloads to the same workbench with `triage-hub record-verification < attempt.json` (explicit `--db PATH` for local tests). Excluded, skipped or conflicted candidates have no successful acceptance in this batch. If the reviewed timestamp is stale, re-export and check the changed evidence before submitting.
- After `record-verification`, apply any applicable GitHub labels on newly accepted `pingcap/tidb` issues per [Update GitHub labels on accepted new issues](#update-github-labels-on-accepted-new-issues), then report the run outcome following [Section 3](#3-reporting-triage-results).

#### Update GitHub labels on accepted new issues

On live runs only (never on `--dry-run`, and never for excluded, skipped, or conflicted candidates), check the issue's current labels (from the exported bundle or `gh issue view`) and update newly accepted `pingcap/tidb` issues with `gh issue edit <num> --repo pingcap/tidb` (combining `--add-label` / `--remove-label` in one call per issue when both rules apply; if `gh` lacks triage/maintain permission, note the recommended labels in the report instead of failing the run):

- **`affects-8.5`**: For a newly accepted bug issue (excluding `ENHANCEMENT` and confirmed duplicates) whose Step 3 verification on the latest published stable `8.5.x` release recorded `reproduced`, add `affects-8.5` if not already present, and pass `--remove-label may-affects-8.5` when `may-affects-8.5` is present. Do **not** add `affects-8.5` on `not_reproduced`, `blocked`, or unverified assumptions, and do not auto-remove `may-affects-8.5` or edit other release labels unless separately verified.
- **`fuzz/*`**: When a newly accepted issue's body or comments **explicitly state** it was found by fuzzing / a fuzzer and it does not already carry any `fuzz/*` label, add the matching existing `pingcap/tidb` label (`fuzz/sqlancer`, `fuzz/shiro`, `fuzz/randomtest`, `fuzz/schrddl`, `fuzz/comp`, or `fuzz/contribution`). Do **not** infer a `fuzz/*` label solely from suspicious-looking SQL or static/AI code audit, and never invent new labels; if no existing `fuzz/*` label fits, leave it unlabeled and note it in the report.

## 2. Targeted Operations

Report backfill, re-triage, and quick exclude runs below following [Section 3](#3-reporting-triage-results).

- **Refresh local SQLite snapshot from remote server** (default `data/remote_backup.db`) before local deduplication or SQL inspection:

  ```bash
  ./bin/triage-hub backup
  ```

- **Publish SQLite snapshot to GitHub Releases** (**human-triggered only** — run only when the user asks to publish the DB): pulls a fresh backup from the bound workbench, builds and verifies a public SQLite database from allowlisted tables and columns, and uploads `tidb_triage.db.gz` and `SHA256SUMS` to a versioned release. Once GitHub reports matching asset digests, it updates the `data-latest` release notes with the download links:

  ```bash
  ./bin/triage-hub publish-db --dry-run   # optional preview without touching GitHub
  ./bin/triage-hub publish-db             # publish/update rolling data-latest release
  ```

  If the version or rolling tag already has a draft, the command stops. An interrupted publication can leave a draft for maintainer inspection.

  Report the `release_url`, `action` (`created` / `updated`), `watermarks`, `counts`, and asset SHA-256 checksums from the JSON output.

- **Backfill root-cause notes** for active real bugs missing `zh-CN` or `en`. Exports compact metadata without issue `body`, `recent_comments`, or partial note text, and enriches missing PR details when the returned batch has `<= 30` issues. Submitting `notes` requires both locales (replacing any partial note) without changing classification or `needs_retriage`:

  ```bash
  ./bin/triage-hub pending --backfill-notes 10 --cat HARD --compact --out /tmp/backfill.json
  ```

- **Re-inspect specific tracked issues** with live PR file stats (`decisions_template.overrides` starts empty: use `overrides`, `ack_retriage`, or `exclude_issues` for flagged items, `notes` for note-only edits on unflagged items, or omit unflagged items that need no change):

  ```bash
  ./bin/triage-hub pending --re-triage 73063,73040 --compact --out /tmp/retriage.json
  ```

- **Quickly exclude non-canonical noise** without JSON (skips version counters):

  ```bash
  ./bin/triage-hub triage --exclude 72985 --reason "TiDB Dashboard UI issue"
  ```

## 3. Reporting Triage Results

After completing a triage, backfill, or re-triage pass (Section 1 or Section 2), output a concise status summary followed by structured Markdown sections whenever at least one issue or relation group was processed. Omit any section that has no rows. Use only values already in context—never run extra queries solely to populate the report, and match the user's language (keeping enum values, CLI actions, and GitHub labels/close reasons verbatim).

- **When to report**: Report once per user-facing checkpoint. When Step 5 runs `--dry-run` and live apply back-to-back in one turn, output one report for the final apply (show the dry-run report only when stopping for review or when live apply fails). Empty queues print only a `no-op` status line; all-`no_change` `--re-triage` passes print a `no-op` status line with the matching section table(s). Merge follow-up batches from the same turn (e.g., Step 4 cross-updating `#<orig>`) into one report unless target or outcome differs.
- **Status & Open Real-Bug Impact**:
  - **Status line**: State target (`local` vs `remote`), outcome (`dry-run`, `applied`, `no-op` when no mutations commit, or `failed` with the error if a command aborts), action counts across merged batches (counting each written relation group once, plus `no_change`, `record-verification`, and GitHub label edits when non-zero), final `remaining_pending` / `remaining_retriage` when returned, and any `--skip-todo`, `db_validated: false`, `skipped_conflicts`, `reproduction_steps_conflict`, or command/stderr warnings.
  - **Open real-bug impact** (include whenever `accept`, `exclude`, or a category-changing `override` occurred): Explicitly separate **open real bugs (`EASY`/`MEDIUM`/`HARD`)**—the only categories counted in the tracker's open real-bug metric—from **`ENHANCEMENT`**, **`FILTER_*`**, and **`exclude`**, stating clearly that those non-bug/filtered categories are **not** counted in open real bugs. Show the batch's net real-bug delta (`+N` new / `-M` moved out) when prior categories are in context (include `before -> after` total only if the baseline `real_bugs` count is already in context; never invent totals), and summarize closable GitHub follow-up counts when non-zero (duplicates, fixed on `master`, not a bug).
- **Section layout** (render only non-empty sections in this order; place each processed issue in exactly one table by its **effective post-action category**):
  1. **Skipped Conflicts** (only when issue-level `skipped_conflicts`—those without `relation_key`—are non-empty): List each conflicted issue (`Issue`, `Attempted Action`, `Conflict`) first while keeping independent successful actions visible in the sections below.
  2. **Active Real Bugs (`EASY` / `MEDIUM` / `HARD`)**: Columns `Issue | Action | Category | Severity | Subsystem | Note / Reason`. Sort by `Severity` (`CRITICAL` to `MINOR`), then `HARD`/`MEDIUM`/`EASY`, with `no_change` last.
  3. **Enhancements (Not Counted in Open Real Bugs)**: Columns `Issue | Action | Category | Subsystem | Note / Reason` (omitting always-`N/A` `Severity`), with `no_change` last.
  4. **Related Issue Groups**: Compact table `Group Key | Status | Members | Reason` listing each group once from `written_issue_relations` (`written`), `prepared_decisions.issue_relations` (`planned` on dry-run), or `skipped_conflicts` entries with `relation_key` (`skipped_conflict`, sorted first with conflict details in `Status` or `Reason` while keeping independent successful actions visible). Keep per-issue `Note / Reason` cells compact by citing only the group key(s) (e.g., `rel: group-key`) rather than repeating full group prose across member rows. For explicit edits show `planned delete`, `planned replace`, `deleted` or `replaced` according to the operation and outcome. Use — for omitted members and reason on a deletion. Groups directly deferred by `--skip-todo` are absent from both the planned writes and conflict list. Standalone `issue_relations` batches need only the Status line and this table.
  5. **Filtered & Excluded (Not Counted in Open Real Bugs)**: Covers every effective `FILTER_*` and `exclude` item—whether canonical or supplemental—so filtered items are never mistaken for active real bugs. Columns `Issue | Disposition | Triage Action / Category | Suggested GitHub Action | Evidence / Summary`.
     - **Disposition & ordering** (group `FILTER_*` and `exclude` items together by GitHub actionability, with `no_change` last):
       1. `Duplicate` — `Comment + close as duplicate (+duplicate)` (close via `--duplicate-of #<orig>`, not `not planned`; cite primary `[#<orig>](...)` and any in-flight fix PR).
       2. `Fixed on master` — `Comment + close (completed)` (or `Keep open (awaiting backport)` when applicable; cite fix PR(s) and `master`/`8.5.x` verification status).
       3. `Not a bug` — `Comment + close (not planned)` (expected behavior / aligns with MySQL or TiDB design; mark *(see rationale below)*).
       4. `Obscure / Fuzz` (`FILTER_AI_OBSCURE` / `FILTER_RANDOM_FUZZ`) — `Keep open (filtered only)`.
       5. `Non-optimizer` — `Keep open (<component/SIG>)` (other component bug, flaky test, or non-optimizer policy; mark *(see rationale below)* for subtle works-as-designed / non-optimizer behavior cases).
     - **Triage Action / Category**: Show the CLI action plus effective category and subsystem for `FILTER_*` (e.g., `` `accept` (`FILTER_AI_OBSCURE`, `cbo_cost_join_reorder`) `` or `` `override` (`MEDIUM` -> `FILTER_NON_OPT_OR_FIXED`, `logical_rewrite`) ``), or `` `exclude` `` for excluded items.
  6. **Rationale for "Not a Bug" & Subtle Non-Optimizer Decisions**: Immediately below Filtered & Excluded whenever any issue is judged `Not a bug` or excluded as a non-obvious non-optimizer / works-as-designed behavior (such as a reported `planner:` regression caused by another subsystem's policy rather than an obvious executor/parser crash). For each such issue, provide 2–3 concise bullets using evidence already gathered during triage: (1) reported claim/scenario, (2) concrete code path, MySQL/TiDB spec, or plan/metric evidence, and (3) why it is expected behavior or belongs to another component, with an explicit GitHub recommendation (`comment + close as not planned` vs `keep open for <component>`). Obvious other-component bugs (clear executor/parser crashes or fixes) need only their one-line table row.
  7. **Needs Human Decision / GitHub Follow-ups**: Immediately at the end whenever there are pending human decisions (`reproduction_steps_conflict` showing `stored` vs `proposed` + recommendation, or unapplied GitHub labels due to missing permission) or closable GitHub candidates on a live run. End with one concise confirmation line grouping closable issue numbers by bucket (`Duplicate`, `Fixed on master`, `Not a bug`) so the user can approve GitHub comments/closures in a single reply. Never comment on or close GitHub issues during the triage pass without explicit user confirmation.
- **Shared cell conventions**:
  - **Issue**: Clickable GitHub link `[#<num>](https://github.com/pingcap/tidb/issues/<num>)` followed by a concise title (truncated if long) when available in context.
  - **Action**: `accept`, `exclude`, `override`, `notes`, `ack_retriage`, `manual_pr_links`, `issue_relations`, `no_change` (inspected unflagged `--re-triage` items omitted from JSON), or `skipped_conflict`; append `+ manual_pr_links` or `+ issue_relations` when combined on the same issue.
  - **Category / Severity / Subsystem**: Show effective normalized values (use `—` for inapplicable or unknown fields), annotating known active flags such as `(borderline)` or `(force_keep)` (omitting unknown flags). On `override`, show `old -> new` for changed fields or flags when prior values are in context (especially transitions into or out of real bugs).
  - **Note / Reason & Evidence / Summary**: Echo the concise root-cause note, exclusion reason, `override` rationale (noting when `"note"` was omitted to preserve stored prose), or `ack_retriage` / `no_change` rationale (citing trigger when relevant). Show both `zh-CN` and `en` on `--backfill-notes` `--dry-run` previews. Cite duplicate `#<orig>`, linked PRs (`#<pr>` for `pingcap/tidb`, `owner/repo#<pr>` otherwise), TiDB verification outcomes (`master=...`, `8.5.x=...`), applied or unmatched GitHub labels (`+affects-8.5`, `-may-affects-8.5`, `+fuzz/contribution`), and relation keys (`rel: key`) when relevant. Keep cells single-line with `|` escaped as `\|`, and keep full coverage unless the user asks for a subset or summary.

### Example Report

```markdown
> **Status**: `remote` · `applied` · 3 `accept`, 2 `exclude`, 1 `override`, 1 `ack_retriage`, 1 `manual_pr_links`, 1 `issue_relations`, 4 `record-verification` (2 issues), 1 GitHub label edit (`remaining_pending: 0`, `remaining_retriage: 0`)
> **Open real-bug impact**: `+0` (`+1` new `EASY`/`MEDIUM`/`HARD`, `-1` moved to `FILTER_*`) · **Not counted in open real bugs**: 3 `FILTER_*` (1 `FILTER_AI_OBSCURE`, 2 `FILTER_NON_OPT_OR_FIXED`), 2 `exclude` · **GitHub follow-ups**: 1 duplicate, 1 fixed on `master`, 1 not a bug

### Active Real Bugs

| Issue | Action | Category | Severity | Subsystem | Note / Reason |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [#73063](https://github.com/pingcap/tidb/issues/73063) Partition pruning misses dynamic lock key | `ack_retriage` | `MEDIUM` | `MAJOR` | `access_path_partition_lock` | `fix_pr_merged_still_open`: fix merged on `master`; kept open for `release-*` backports |
| [#73100](https://github.com/pingcap/tidb/issues/73100) Plan cache stale result with constant folding | `accept` + `issue_relations` | `EASY` | `MAJOR` | `plan_cache_spm_hint` | `planCacheKey` omits session variable affecting constant folding; verified: `master=reproduced`, `8.5.8=reproduced`; labels: `+affects-8.5`; `rel: plan-cache-key-guards` |

### Related Issue Groups

| Group Key | Status | Members | Reason |
| :--- | :--- | :--- | :--- |
| `plan-cache-key-guards` | `written` | [#73010](https://github.com/pingcap/tidb/issues/73010), [#73100](https://github.com/pingcap/tidb/issues/73100) | Both omit session state from `planCacheKey`, through distinct sysvars requiring separate guards |

### Filtered & Excluded (Not Counted in Open Real Bugs)

| Issue | Disposition | Triage Action / Category | Suggested GitHub Action | Evidence / Summary |
| :--- | :--- | :--- | :--- | :--- |
| [#74679](https://github.com/pingcap/tidb/issues/74679) Subquery noop FOR SHARE clears outer lock | Duplicate | `exclude` | Comment + close as duplicate (`+duplicate`) | Duplicate of [#74111](https://github.com/pingcap/tidb/issues/74111) (PR #74125): noop `FOR SHARE` clears outer lock |
| [#74038](https://github.com/pingcap/tidb/issues/74038) Skew distinct agg panics on constant | Fixed on `master` | `override` + `manual_pr_links` (`MEDIUM` -> `FILTER_NON_OPT_OR_FIXED`, `logical_rewrite`) | Comment + close (`completed`) | `substantive_new_comments`: fixed on `master` by #69680; 8.5 backport #74047 closed unmerged |
| [#74614](https://github.com/pingcap/tidb/issues/74614) CREATE VIEW strips top-level FOR UPDATE | Not a bug | `accept` (`FILTER_NON_OPT_OR_FIXED`, `name_resolution_group_by`) | Comment + close (`not planned`) *(see below)* | `checkCreateViewWithSelect` strips top-level `FOR UPDATE` per MySQL 8.0 (#26254) |
| [#74691](https://github.com/pingcap/tidb/issues/74691) NaN cost factor panics under Cascades | Obscure / Fuzz | `accept` (`FILTER_AI_OBSCURE`, `cbo_cost_join_reorder`) | Keep open (filtered only) | Requires non-default `tidb_enable_cascades_planner` + `'NaN'` cost factor; verified: `master=reproduced`, `8.5.8=not_reproduced` |
| [#73101](https://github.com/pingcap/tidb/issues/73101) Vectorized cast panic on invalid literal | Non-optimizer | `exclude` | Keep open (expression) | Vectorized builtin cast bug in `pkg/expression` without optimizer involvement |

#### Rationale for "Not a Bug" & Subtle Non-Optimizer Decisions

- **[#74614](https://github.com/pingcap/tidb/issues/74614) `CREATE VIEW` strips top-level `FOR UPDATE` (Not a bug)**:
  - **Reported claim**: Stale read on the view omits the `FOR UPDATE` lock specified in `CREATE VIEW`.
  - **Code & spec**: `checkCreateViewWithSelect` (`pkg/planner/core/preprocess.go`) clears top-level `LockInfo.LockType`, matching MySQL 8.0, which strips `FOR UPDATE` from stored view definitions (#26254).
  - **Recommendation**: Comment with MySQL 8.0 rationale and close as `not planned`.

**GitHub follow-ups**: Suggested closes — Duplicate: `#74679`; Fixed on `master`: `#74038`; Not a bug: `#74614`. Reply to confirm which to comment and close.
```
