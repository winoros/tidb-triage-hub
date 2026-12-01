package store

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/winoros/tidb-triage-hub/internal/issuesync"
	"github.com/winoros/tidb-triage-hub/internal/model"
)

func TestV6UpgradeAndStoredReproductionSteps(t *testing.T) {
	st := reviewTestStore(t)
	body := "### Steps to reproduce\nSELECT 1;"
	if _, err := st.db.Exec(`DROP TRIGGER manual_reproduction_steps; DROP TABLE issue_verifications; ALTER TABLE issues DROP COLUMN reproduction_steps; UPDATE issues SET body=? WHERE number=100; PRAGMA user_version=6`, body); err != nil {
		t.Fatal(err)
	}
	if err := st.ensureSchema(false); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("unexpected schema version, got %d (%v)", version, err)
	}
	_, err := st.db.Exec(`INSERT INTO issue_verifications(repo,number,issue_updated_at,scenario,status,environment,tidb_version,case_sql,expected,actual,reason,case_steps_json,step_results_json)
	 VALUES ('pingcap/tidb',100,'rev','check','reproduced','UniStore','build','','one','zero','','{}','[]')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, assignment := range []string{"case_steps_json='{steps:[]}'", "step_results_json='[{ok:true}]'"} {
		if _, err := st.db.Exec("UPDATE issue_verifications SET " + assignment); err == nil {
			t.Fatalf("accepted JSON5: %s", assignment)
		}
	}
	check := func(want string) {
		t.Helper()
		rows, err := st.ListRetriageCandidates(false, []int{100})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ReproductionSteps != want {
			t.Fatalf("wanted %q in retriage export, got %+v", want, rows)
		}
	}
	check("SELECT 1;")
	for _, tc := range []struct {
		hasBody    bool
		body, want string
	}{
		{false, "", "SELECT 1;"},
		{true, "## Reproduce\nSELECT 2;", "SELECT 2;"},
		{true, "", ""},
	} {
		_, err := st.ApplyIssueSync(issuesync.SyncPlan{UpdatedIssues: []issuesync.LiveIssueUpdate{{Number: 100, HasBody: tc.hasBody, Body: tc.body}}})
		if err != nil {
			t.Fatal(err)
		}
		check(tc.want)
	}
}

func TestSyncPreservesManualReproductionSteps(t *testing.T) {
	st := reviewTestStore(t)
	// Simulate an existing v7 database with manually backfilled steps.
	if _, err := st.db.Exec(`DROP VIEW effective_issue_review; DROP TRIGGER manual_reproduction_steps; DROP TABLE reproduction_overrides; ALTER TABLE issues DROP COLUMN steps_sync_revision;
		UPDATE issues SET reproduction_steps='from comments' WHERE number=100; PRAGMA user_version=7`); err != nil {
		t.Fatal(err)
	}
	if err := st.ensureSchema(false); err != nil {
		t.Fatal(err)
	}
	syncBody := func(body string) {
		t.Helper()
		_, err := st.ApplyIssueSync(issuesync.SyncPlan{UpdatedIssues: []issuesync.LiveIssueUpdate{{Number: 100, HasBody: true, Body: body}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(conflict bool, proposed string) {
		t.Helper()
		rows, err := st.ListRetriageCandidates(false, []int{100})
		if err != nil || len(rows) != 1 {
			t.Fatalf("export: %v, %v", rows, err)
		}
		if rows[0].ReproductionSteps != "from comments" {
			t.Fatal(rows[0].ReproductionSteps)
		}
		for _, d := range rows[0].Details {
			if d.ReproductionSteps != nil {
				if !conflict || d.ReproductionSteps.Stored != "from comments" || d.ReproductionSteps.Proposed != proposed {
					t.Fatalf("unexpected review: %+v", d.ReproductionSteps)
				}
				return
			}
		}
		if conflict {
			t.Fatal("missing review")
		}
	}
	check(false, "")
	if err := st.ResolveReproductionSteps(100, model.ReproductionDecision{Action: "accept", ExpectedVersion: reviewRecord(t, st, 100).Version}); !errors.Is(err, ErrOverrideConflict) {
		t.Fatalf("accepted unknown body: %v", err)
	}
	syncBody("")
	check(true, "")
	if _, err := st.AcknowledgeIssueRetriage(100, "human"); err != nil {
		t.Fatal(err)
	}
	check(true, "")
	if err := st.ResolveReproductionSteps(100, model.ReproductionDecision{Action: "keep", ExpectedVersion: reviewRecord(t, st, 100).Version}); err != nil {
		t.Fatal(err)
	}
	syncBody("")
	check(false, "")
	syncBody("## Reproduce\nfrom comments")
	check(false, "")
	syncBody("## Reproduce\nnew steps")
	check(true, "new steps")
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{ClosedRemovals: []model.DeltaClosedIssue{{Number: 100, Reason: "closed"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{RestoredIssues: []issuesync.LiveIssueUpdate{{Number: 100, HasBody: true, Body: "## Reproduce\nreopened steps"}}}); err != nil {
		t.Fatal(err)
	}
	check(true, "reopened steps")
}

func TestLegacyReproductionSurvivesReadmissionWithEmptyBody(t *testing.T) {
	st := reviewTestStore(t)
	_, err := st.db.Exec(`DROP VIEW effective_issue_review; DROP TRIGGER manual_reproduction_steps; DROP TABLE reproduction_overrides; ALTER TABLE issues DROP COLUMN steps_sync_revision;
		UPDATE issues SET body='## Reproduce' || char(10) || 'old', reproduction_steps='manual' WHERE number=100; PRAGMA user_version=7`)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ensureSchema(false); err != nil {
		t.Fatal(err)
	}
	if err := st.ExcludeExistingIssue(100, "out of scope", false); err != nil {
		t.Fatal(err)
	}
	if err := st.RestoreExcludedIssue(100); err != nil {
		t.Fatal(err)
	}
	pc := model.PendingCandidate{Number: 100, BodyFetched: true, Labels: []string{"type/bug"}}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{UpsertPending: []model.PendingCandidate{pc}}); err != nil {
		t.Fatal(err)
	}
	pending, err := st.ListPendingCandidates()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range pending {
		if item.Number == 100 {
			found = item.ReproductionSteps == "manual"
		}
	}
	if !found {
		t.Fatal("missing manual steps during readmission review")
	}
	if err := st.ResolvePendingCandidate(100, model.PendingResolveRequest{Action: "accept", Cat: "MEDIUM", Severity: "MAJOR", Subsystem: "logical_rewrite"}); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListRetriageCandidates(true, nil)
	if err != nil || len(rows) != 1 || rows[0].ReproductionSteps != "manual" || len(rows[0].Details) != 1 {
		t.Fatalf("readmitted review: %+v %v", rows, err)
	}
	pair := rows[0].Details[0].ReproductionSteps
	if pair == nil || pair.Stored != "manual" || pair.Proposed != "" {
		t.Fatalf("unexpected pair: %+v", pair)
	}
}

func TestReproductionDecisionUsesCurrentPairAndPreservesOtherReasons(t *testing.T) {
	st := reviewTestStore(t)
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{UpdatedIssues: []issuesync.LiveIssueUpdate{{Number: 100, HasBody: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE issues SET reproduction_steps='first' WHERE number=100;
		UPDATE issue_triage_state SET needs_retriage=1,retriage_reasons_json='["customer_reported"]',
		retriage_details_json='[{"code":"customer_reported"}]' WHERE number=100`); err != nil {
		t.Fatal(err)
	}
	check := func(manual string) *model.ReviewVersion {
		t.Helper()
		rows, err := st.ListRetriageCandidates(true, nil)
		if err != nil || len(rows) != 1 {
			t.Fatalf("queue: %+v %v", rows, err)
		}
		r := rows[0]
		if r.ReproductionSteps != manual || len(r.Details) != 2 || r.Details[1].ReproductionSteps == nil || r.Details[1].ReproductionSteps.Stored != manual {
			t.Fatalf("inconsistent snapshot: %+v", r)
		}
		return r.Version
	}
	old := check("first")
	if _, err := st.db.Exec("UPDATE issues SET reproduction_steps='second' WHERE number=100"); err != nil {
		t.Fatal(err)
	}
	v := check("second")
	if err := st.ResolveReproductionSteps(100, model.ReproductionDecision{Action: "accept", ExpectedVersion: old}); !errors.Is(err, ErrOverrideConflict) {
		t.Fatalf("stale decision: %v", err)
	}
	if err := st.ResolveReproductionSteps(100, model.ReproductionDecision{Action: "accept", ExpectedVersion: v}); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListRetriageCandidates(true, nil)
	if err != nil || len(rows) != 1 || len(rows[0].Reasons) != 1 || rows[0].Reasons[0] != "customer_reported" || rows[0].ReproductionSteps != "" {
		t.Fatalf("field decision altered classification or lost empty value: %+v %v", rows, err)
	}
}

func TestSyncAfterManualBodyAndStepsEdit(t *testing.T) {
	st := reviewTestStore(t)
	if _, err := st.db.Exec("UPDATE issues SET body='cached report', reproduction_steps='manual' WHERE number=100"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{UpdatedIssues: []issuesync.LiveIssueUpdate{{Number: 100, HasBody: true, Body: "## Reproduce\nnew"}}}); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListRetriageCandidates(true, nil)
	if err != nil || len(rows) != 1 || rows[0].ReproductionSteps != "manual" || len(rows[0].Details) != 1 {
		t.Fatalf("sync lost manual edit: %+v %v", rows, err)
	}
	if pair := rows[0].Details[0].ReproductionSteps; pair == nil || pair.Proposed != "new" {
		t.Fatal(pair)
	}
}

func TestMetadataOnlySyncCannotProposeEmptySteps(t *testing.T) {
	st := reviewTestStore(t)
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{UpdatedIssues: []issuesync.LiveIssueUpdate{{Number: 100}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("UPDATE issues SET reproduction_steps='manual' WHERE number=100"); err != nil {
		t.Fatal(err)
	}
	v := reviewRecord(t, st, 100).Version
	if err := st.ResolveReproductionSteps(100, model.ReproductionDecision{Action: "accept", ExpectedVersion: v}); !errors.Is(err, ErrOverrideConflict) {
		t.Fatalf("accepted unknown body: %v", err)
	}
	var candidate sql.NullString
	if err := st.db.QueryRow("SELECT candidate FROM reproduction_overrides WHERE number=100").Scan(&candidate); err != nil || candidate.Valid {
		t.Fatalf("expected unknown candidate, got %v (%v)", candidate, err)
	}
}

func TestFetchedEmptyBodyOnInsertIsKnown(t *testing.T) {
	st := reviewTestStore(t)
	pc := model.PendingCandidate{Number: 102, BodyFetched: true, Labels: []string{"type/bug"}}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{UpsertPending: []model.PendingCandidate{pc}}); err != nil {
		t.Fatal(err)
	}
	if err := st.ResolvePendingCandidate(102, model.PendingResolveRequest{Action: "accept", Cat: "MEDIUM", Severity: "MAJOR", Subsystem: "logical_rewrite"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{ClosedRemovals: []model.DeltaClosedIssue{{Number: 100, Reason: "closed"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{RestoredIssues: []issuesync.LiveIssueUpdate{{Number: 100, HasBody: true}}}); err != nil {
		t.Fatal(err)
	}
	state, err := st.LoadSyncState()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{100, 102} {
		row, ok := state.TrackedIssues[n]
		if !ok || row.MissingBody {
			t.Fatalf("#%d lost observed empty body", n)
		}
		if _, err := st.db.Exec("UPDATE issues SET reproduction_steps='from comments' WHERE number=?", n); err != nil {
			t.Fatal(err)
		}
		records, err := st.ListRetriageCandidates(false, []int{n})
		if err != nil || len(records) != 1 {
			t.Fatalf("#%d export: %v %v", n, records, err)
		}
		found := false
		for _, detail := range records[0].Details {
			if pair := detail.ReproductionSteps; pair != nil && pair.Stored == "from comments" && pair.Proposed == "" {
				found = true
			}
		}
		if !found {
			t.Fatalf("#%d missing empty proposal: %+v", n, records[0].Details)
		}
	}
}
