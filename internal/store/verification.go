package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Attempts remain available when an issue is archived, and when a newer run disagrees.
const verificationSchema = `
CREATE TABLE IF NOT EXISTS issue_verifications (
 id INTEGER PRIMARY KEY, repo TEXT NOT NULL, number INTEGER NOT NULL,
 issue_updated_at TEXT NOT NULL, recorded_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
 scenario TEXT NOT NULL CHECK(trim(scenario) <> ''),
 status TEXT NOT NULL CHECK(status IN ('reproduced','not_reproduced','blocked')),
 environment TEXT NOT NULL CHECK(trim(environment) <> ''), tidb_version TEXT NOT NULL,
 case_sql TEXT NOT NULL, expected TEXT NOT NULL, actual TEXT NOT NULL, reason TEXT NOT NULL,
 case_steps_json TEXT CHECK(case_steps_json IS NULL OR (json_valid(case_steps_json) AND json_type(case_steps_json)='object')),
 step_results_json TEXT CHECK(step_results_json IS NULL OR (case_steps_json IS NOT NULL AND json_valid(step_results_json) AND json_type(step_results_json)='array')),
 CHECK(case_steps_json IS NULL OR trim(case_sql)=''),
 CHECK(status = 'blocked' OR (trim(tidb_version) <> '' AND (trim(case_sql) <> '' OR case_steps_json IS NOT NULL) AND trim(expected) <> '' AND trim(actual) <> '')),
 CHECK(status = 'reproduced' OR trim(reason) <> '')
);
CREATE INDEX IF NOT EXISTS issue_verifications_lookup ON issue_verifications(repo,number,id);
`

type Verification struct {
	Case           *ReplayCase  `json:"case_steps_json,omitempty"`
	Results        []StepResult `json:"step_results_json"`
	Number         int          `json:"number"`
	IssueUpdatedAt string       `json:"issue_updated_at"`
	Scenario       string       `json:"scenario"`
	Status         string       `json:"status"`
	Environment    string       `json:"environment"`
	TiDBVersion    string       `json:"tidb_version"`
	CaseSQL        string       `json:"case_sql"`
	Expected       string       `json:"expected"`
	Actual         string       `json:"actual"`
	Reason         string       `json:"reason"`
}

// DecodeVerification reads the single JSON object shared by CLI and HTTP clients.
func DecodeVerification(r io.Reader) (Verification, error) {
	var v *Verification
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return Verification{}, err
	}
	if err := dec.Decode(new(any)); v == nil || err != io.EOF {
		return Verification{}, errors.New("expected exactly one verification object")
	}
	return *v, nil
}

func (v Verification) validate() error {
	if v.Number <= 0 {
		return errors.New("number must be positive")
	}
	switch v.Status {
	case "blocked", "reproduced", "not_reproduced":
	default:
		return errors.New("status must be reproduced, not_reproduced or blocked")
	}
	completed := v.Status != "blocked"
	for _, field := range []struct {
		name, value string
		required    bool
	}{
		{"issue_updated_at", v.IssueUpdatedAt, true},
		{"scenario", v.Scenario, true},
		{"environment", v.Environment, true},
		{"tidb_version", v.TiDBVersion, completed},
		{"case_sql", v.CaseSQL, completed && v.Case == nil},
		{"expected", v.Expected, completed},
		{"actual", v.Actual, completed},
		{"reason", v.Reason, v.Status != "reproduced"},
	} {
		if field.required && strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%s must contain non-whitespace text", field.name)
		}
	}
	return v.validateReplay()
}

func (s *Store) RecordVerification(v Verification) (int64, error) {
	if err := v.validate(); err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	var steps, results any
	if v.Case != nil {
		b, err := json.Marshal(v.Case)
		if err != nil {
			return 0, err
		}
		steps = string(b)
	}
	if v.Results != nil {
		b, err := json.Marshal(v.Results)
		if err != nil {
			return 0, err
		}
		results = string(b)
	}
	result, err := s.db.Exec(`INSERT INTO issue_verifications
 (repo,number,issue_updated_at,scenario,status,environment,tidb_version,case_sql,expected,actual,reason,case_steps_json,step_results_json)
 SELECT repo,number,updated_at,?,?,?,?,?,?,?,?,?,? FROM issues WHERE repo=? AND number=? AND updated_at=?`,
		v.Scenario, v.Status, v.Environment, v.TiDBVersion, v.CaseSQL, v.Expected, v.Actual, v.Reason, steps, results, DefaultRepo, v.Number, v.IssueUpdatedAt)
	if err != nil {
		var se *sqlite.Error
		if errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_CHECK {
			return 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, fmt.Errorf("%w: issue #%d is missing or its updated_at differs from the reviewed report", ErrOverrideConflict, v.Number)
	}
	return result.LastInsertId()
}

type ReplayCase struct {
	Version       int           `json:"format_version"`
	Prerequisites string        `json:"prerequisites"`
	Steps         []ReplayStep  `json:"steps"`
	Checks        []ReplayCheck `json:"checks"`
}
type ReplayStep struct {
	ID      string `json:"id"`
	Session string `json:"session"`
	SQL     string `json:"sql"`
}
type ReplayCheck struct {
	Kind        string   `json:"kind"`
	StepIDs     []string `json:"step_ids"`
	Description string   `json:"description"`
	Reported    string   `json:"reported_behavior,omitempty"`
}
type StepResult struct {
	StepID      string `json:"step_id"`
	Outcome     string `json:"outcome"`
	Observation string `json:"observation"`
	ErrorCode   int    `json:"error_code,omitempty"`
}

func (v Verification) validateReplay() error {
	c := v.Case
	if c == nil {
		if v.Results != nil {
			return fmt.Errorf("step_results_json requires case_steps_json")
		}
		return nil
	}
	if strings.TrimSpace(v.CaseSQL) != "" {
		return fmt.Errorf("provide only one of case_sql and case_steps_json")
	}
	if c.Version != 1 || strings.TrimSpace(c.Prerequisites) == "" || len(c.Steps) == 0 {
		return fmt.Errorf("a replay requires format_version 1, prerequisites and steps")
	}
	ids := make(map[string]bool, len(c.Steps))
	for i, step := range c.Steps {
		if strings.TrimSpace(step.ID) == "" || ids[step.ID] || strings.TrimSpace(step.Session) == "" || strings.TrimSpace(step.SQL) == "" {
			return fmt.Errorf("invalid or duplicate replay step at index %d", i)
		}
		ids[step.ID] = true
	}
	symptoms := 0
	for _, check := range c.Checks {
		if len(check.StepIDs) == 0 || strings.TrimSpace(check.Description) == "" {
			return fmt.Errorf("check requires step_ids and description")
		}
		switch check.Kind {
		case "symptom":
			symptoms++
			if strings.TrimSpace(check.Reported) == "" {
				return fmt.Errorf("symptom check requires reported_behavior")
			}
		case "prerequisite":
		default:
			return fmt.Errorf("unknown check kind %q", check.Kind)
		}
		for _, id := range check.StepIDs {
			if !ids[id] {
				return fmt.Errorf("check references unknown step %q", id)
			}
		}
	}
	if symptoms != 1 {
		return fmt.Errorf("expected one symptom check, got %d", symptoms)
	}
	if len(v.Results) > len(c.Steps) || (v.Status != "blocked" && len(v.Results) != len(c.Steps)) {
		return fmt.Errorf("result count does not match the attempted steps")
	}
	for i, r := range v.Results {
		if r.StepID != c.Steps[i].ID || strings.TrimSpace(r.Observation) == "" {
			return fmt.Errorf("missing or out-of-order observation at step %q", c.Steps[i].ID)
		}
		if (r.Outcome == "sql_error" && r.ErrorCode <= 0) || (r.Outcome != "sql_error" && r.ErrorCode != 0) {
			return fmt.Errorf("invalid error_code at %q", r.StepID)
		}
		switch r.Outcome {
		case "ok", "sql_error":
		case "interrupted":
			if v.Status != "blocked" || i != len(v.Results)-1 {
				return fmt.Errorf("interrupted must end a blocked attempt")
			}
		default:
			return fmt.Errorf("unknown outcome %q", r.Outcome)
		}
	}
	return nil
}
