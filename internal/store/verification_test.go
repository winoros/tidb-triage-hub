package store

import (
	"strings"
	"testing"
)

func TestReplayContract(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Verification)
		valid  bool
	}{
		{"complete", func(*Verification) {}, true},
		{"mixed", func(v *Verification) { v.CaseSQL = "SELECT 1" }, false},
		{"unknown format", func(v *Verification) { v.Case.Version++ }, false},
		{"duplicate step", func(v *Verification) { v.Case.Steps[1].ID = "a" }, false},
		{"broken reference", func(v *Verification) { v.Case.Checks[0].StepIDs = []string{"c"} }, false},
		{"two symptoms", func(v *Verification) { v.Case.Checks = append(v.Case.Checks, v.Case.Checks[0]) }, false},
		{"wrong order", func(v *Verification) { v.Results[0].StepID = "b" }, false},
		{"completed prefix", func(v *Verification) { v.Results = v.Results[:1] }, false},
		{"blocked prefix", func(v *Verification) { v.Results = v.Results[:1]; v.Status = "blocked" }, true},
		{"missing code", func(v *Verification) { v.Results[0].ErrorCode = 0 }, false},
		{"interrupted at end", func(v *Verification) { v.Results[1].Outcome = "interrupted" }, false},
		{"terminal blocked", func(v *Verification) { v.Status = "blocked"; v.Results[1].Outcome = "interrupted" }, true},
		{"continued after interruption", func(v *Verification) {
			v.Status = "blocked"
			v.Results[0].Outcome = "interrupted"
			v.Results[0].ErrorCode = 0
		}, false},
		{"orphan results", func(v *Verification) { v.Case = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Verification{Status: "reproduced", Case: &ReplayCase{Version: 1, Prerequisites: "empty database", Steps: []ReplayStep{{"a", "A", "SELECT * FROM missing"}, {"b", "A", "SHOW WARNINGS"}}, Checks: []ReplayCheck{{Kind: "symptom", StepIDs: []string{"a", "b"}, Description: "query succeeds", Reported: "missing table"}}}, Results: []StepResult{{"a", "sql_error", "missing table", 1146}, {"b", "ok", "observed warning", 0}}}
			tc.change(&v)
			if err := v.validateReplay(); (err == nil) != tc.valid {
				t.Fatalf("valid=%t, err=%v", tc.valid, err)
			}
		})
	}
}

func TestVerificationRequiredEvidence(t *testing.T) {
	const blank = "\n\t\u3000"
	for _, tc := range []struct {
		field  string
		change func(*Verification)
	}{
		{"number", func(v *Verification) { v.Number = 0 }},
		{"issue_updated_at", func(v *Verification) { v.IssueUpdatedAt = blank }},
		{"scenario", func(v *Verification) { v.Scenario = blank }},
		{"environment", func(v *Verification) { v.Environment = blank }},
		{"tidb_version", func(v *Verification) { v.TiDBVersion = blank }},
		{"case_sql", func(v *Verification) { v.CaseSQL = blank }},
		{"expected", func(v *Verification) { v.Expected = blank }},
		{"actual", func(v *Verification) { v.Actual = blank }},
		{"reason", func(v *Verification) { v.Reason = blank }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			v := Verification{Number: 1, IssueUpdatedAt: "2026-11-30T00:00:00Z", Scenario: "comparison", Environment: "UniStore", Status: "not_reproduced", TiDBVersion: "v8.5.8", CaseSQL: "SELECT 1", Expected: "one", Actual: "one", Reason: "matched expectation"}
			tc.change(&v)
			if err := v.validate(); err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("want error for %s, got %v", tc.field, err)
			}
		})
	}
	if _, err := DecodeVerification(strings.NewReader("null")); err == nil {
		t.Fatal("accepted null observation")
	}
}
