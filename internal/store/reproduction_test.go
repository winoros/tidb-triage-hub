package store

import (
	"testing"

	"github.com/winoros/tidb-triage-hub/internal/issuesync"
)

func TestV6UpgradeAndStoredReproductionSteps(t *testing.T) {
	st := reviewTestStore(t)
	body := "### Steps to reproduce\nSELECT 1;"
	if _, err := st.db.Exec(`DROP TABLE issue_verifications; ALTER TABLE issues DROP COLUMN reproduction_steps; UPDATE issues SET body=? WHERE number=100; PRAGMA user_version=6`, body); err != nil {
		t.Fatal(err)
	}
	if err := st.ensureSchema(false); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := st.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 7 {
		t.Fatalf("expected v7, got %d (%v)", version, err)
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
