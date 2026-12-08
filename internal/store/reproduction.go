package store

import (
	"database/sql"
	"fmt"

	"github.com/winoros/tidb-triage-hub/internal/model"
)

const effectiveIssueReviewView = `CREATE VIEW IF NOT EXISTS effective_issue_review AS
SELECT i.repo, i.number, ts.triaged_at, ts.retriage_updated_at,
  (coalesce(ts.needs_retriage,0) OR ro.number IS NOT NULL) AS needs_retriage,
  CASE WHEN ro.number IS NULL THEN ts.retriage_reasons_json ELSE
    json_insert(coalesce(ts.retriage_reasons_json,'[]'),'$[#]','reproduction_steps_conflict') END AS retriage_reasons_json,
  CASE WHEN ro.number IS NULL THEN ts.retriage_details_json ELSE
    json_insert(coalesce(ts.retriage_details_json,'[]'),'$[#]',json_object('code','reproduction_steps_conflict',
      'reproduction_steps',json_object('stored',ro.manual,'proposed',ro.candidate))) END AS retriage_details_json
FROM issues i
LEFT JOIN issue_triage_state ts USING(repo,number)
LEFT JOIN reproduction_overrides ro ON ro.repo=i.repo AND ro.number=i.number
  AND ro.reviewed=0 AND ro.manual != ro.candidate;`

// Classification acknowledgements only change issue_triage_state. The view
// adds the current field conflict at read time, including edits made in SQLite.
func migrateReproductionReview(tx *sql.Tx) error {
	// Zero means no observed GitHub body. Each body refresh advances the marker.
	// A direct edit can then include body and steps together without looking like sync.
	if _, err := ensureColumn(tx, "issues", "steps_sync_revision", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if _, err := tx.Exec(`
CREATE TABLE IF NOT EXISTS reproduction_overrides (
  repo TEXT NOT NULL, number INTEGER NOT NULL, manual TEXT NOT NULL,
  candidate TEXT, reviewed INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(repo, number)
);
CREATE TRIGGER IF NOT EXISTS manual_reproduction_steps AFTER UPDATE OF reproduction_steps ON issues
WHEN OLD.steps_sync_revision = NEW.steps_sync_revision AND OLD.reproduction_steps IS NOT NEW.reproduction_steps
BEGIN
  INSERT INTO reproduction_overrides(repo, number, manual, candidate)
  VALUES(NEW.repo, NEW.number, NEW.reproduction_steps, CASE WHEN OLD.steps_sync_revision > 0 AND OLD.body IS NEW.body THEN OLD.reproduction_steps END)
  ON CONFLICT(repo, number) DO UPDATE SET manual=excluded.manual, reviewed=0;
END;
CREATE TRIGGER IF NOT EXISTS version_reproduction_insert AFTER INSERT ON reproduction_overrides
BEGIN
  UPDATE issue_versions SET review_version=review_version+1 WHERE repo=NEW.repo AND number=NEW.number;
END;
CREATE TRIGGER IF NOT EXISTS version_reproduction_update AFTER UPDATE ON reproduction_overrides
WHEN OLD.manual IS NOT NEW.manual OR OLD.candidate IS NOT NEW.candidate OR OLD.reviewed != NEW.reviewed
BEGIN
  UPDATE issue_versions SET review_version=review_version+1 WHERE repo=NEW.repo AND number=NEW.number;
END;
` + effectiveIssueReviewView); err != nil {
		return err
	}

	// Earlier schemas cannot distinguish a fetched empty body from a seed row.
	// Start those rows as unknown until the first observed GitHub body.
	if _, err := tx.Exec("UPDATE issues SET steps_sync_revision = (body != '')"); err != nil {
		return err
	}
	// Capture legacy edits before an exclude/archive can remove the live row.
	rows, err := tx.Query("SELECT repo, number, body, reproduction_steps FROM issues")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var repo, body, stored string
		var number int
		if err := rows.Scan(&repo, &number, &body, &stored); err != nil {
			return err
		}
		candidate := model.ReproductionSteps(body)
		if stored == candidate {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO reproduction_overrides(repo, number, manual, candidate)
			VALUES (?, ?, ?, ?)`, repo, number, stored, sql.NullString{String: candidate, Valid: body != ""}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func reconcileReproductionSteps(tx *sql.Tx, number int, body string, hasBody bool) (string, error) {
	candidate := model.ReproductionSteps(body)
	var manual string
	err := tx.QueryRow("SELECT manual FROM reproduction_overrides WHERE repo=? AND number=?", DefaultRepo, number).Scan(&manual)
	if err == sql.ErrNoRows {
		return candidate, nil
	}
	if err != nil {
		return "", err
	}
	if hasBody {
		_, err = tx.Exec(`UPDATE reproduction_overrides SET candidate=?, reviewed=0 WHERE repo=? AND number=? AND candidate IS NOT ?`, candidate, DefaultRepo, number, candidate)
	}
	return manual, err
}

func (s *Store) ResolveReproductionSteps(number int, decision model.ReproductionDecision) error {
	if decision.ExpectedVersion == nil {
		return fmt.Errorf("%w: expected_version is required", ErrInvalidInput)
	}
	if decision.Action != "keep" && decision.Action != "accept" && decision.Action != "edit" || (decision.Action == "edit") != (decision.Steps != nil) {
		return fmt.Errorf("%w: choose keep, accept, or edit with a steps string", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkReviewVersion(tx, number, decision.ExpectedVersion, true, false); err != nil {
		return err
	}
	var stored, proposed string
	err = tx.QueryRow(`SELECT ro.manual,ro.candidate FROM reproduction_overrides ro JOIN issues i USING(repo,number)
		WHERE ro.repo=? AND ro.number=? AND reviewed=0 AND manual!=candidate`, DefaultRepo, number).Scan(&stored, &proposed)
	if err == sql.ErrNoRows {
		return fmt.Errorf("%w: no pending reproduction steps for #%d", ErrOverrideConflict, number)
	}
	if err != nil {
		return err
	}
	switch decision.Action {
	case "accept":
		stored = proposed
	case "edit":
		stored = *decision.Steps
	}
	// The manual-edit trigger records the final text, in the same transaction.
	if _, err := tx.Exec("UPDATE issues SET reproduction_steps=? WHERE repo=? AND number=?", stored, DefaultRepo, number); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE reproduction_overrides SET reviewed=1 WHERE repo=? AND number=?", DefaultRepo, number); err != nil {
		return err
	}
	return tx.Commit()
}
