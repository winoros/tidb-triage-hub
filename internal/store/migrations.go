package store

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/winoros/tidb-triage-hub/internal/model"
)

const schemaVersion = 9

// Public snapshots have their own schema sequence. Its high prefix also makes
// older workbench binaries reject these files as newer than their schema.
const publicSnapshotVersion = 0x54530001

func checkStoreVersion(version int, readOnly bool) error {
	if version == publicSnapshotVersion {
		if readOnly {
			return nil
		}
		return fmt.Errorf("public snapshot requires a read-only SQLite URI (mode=ro)")
	}
	if version > schemaVersion {
		return fmt.Errorf("database schema %d is newer than supported schema %d", version, schemaVersion)
	}
	return nil
}

// Opening an up-to-date database is read-only. Repairs and trigger replacement
// run once, atomically with the schema version, rather than on every CLI read.
func (s *Store) ensureSchema(readOnly bool) error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if err := checkStoreVersion(version, readOnly); err != nil {
		return err
	}
	if version == schemaVersion || version == publicSnapshotVersion {
		return nil
	}
	if readOnly {
		return fmt.Errorf("database schema upgrade required; open it writable once before using mode=ro")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Another process may have completed the migration while we waited.
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version == schemaVersion {
		return tx.Commit()
	}
	if version > schemaVersion {
		return fmt.Errorf("database schema %d is newer than supported schema %d", version, schemaVersion)
	}
	if version < 4 {
		rows, err := tx.Query(`SELECT name FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'version_%'`)
		if err != nil {
			return err
		}
		var names []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			names = append(names, name)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, name := range names {
			if _, err := tx.Exec(`DROP TRIGGER "` + strings.ReplaceAll(name, `"`, `""`) + `"`); err != nil {
				return err
			}
		}
		if err := s.migrate(tx); err != nil {
			return err
		}
		if err := migratePRFactsInTx(tx); err != nil {
			return err
		}
		if err := invalidatePRAssessmentsInTx(tx); err != nil {
			return err
		}
		// Existing versioned exports must be re-reviewed after a protocol upgrade.
		if _, err := tx.Exec(`UPDATE issue_versions SET review_version = review_version + 1, note_version = note_version + 1`); err != nil {
			return err
		}
		if err := migrateWorkbenchRevision(tx); err != nil {
			return err
		}
	}
	if version < 5 {
		if _, err := tx.Exec(authSessionSchema); err != nil {
			return err
		}
	}
	if version < 6 {
		if err := migrateBugHistory(tx); err != nil {
			return err
		}
	}
	if version < 7 {
		if err := migrateReproductionSteps(tx); err != nil {
			return err
		}
		if _, err := tx.Exec(verificationSchema); err != nil {
			return err
		}
	}
	if version < 8 {
		if err := migrateReproductionReview(tx); err != nil {
			return err
		}
	}
	if version < 9 {
		if _, err := tx.Exec(issueRelationsSchema); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateReproductionSteps(tx *sql.Tx) error {
	if _, err := ensureColumn(tx, "issues", "reproduction_steps", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT repo, number, body FROM issues WHERE body != ''")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var repo, body string
		var number int
		if err := rows.Scan(&repo, &number, &body); err != nil {
			return err
		}
		if steps := model.ReproductionSteps(body); steps != "" {
			if _, err := tx.Exec("UPDATE issues SET reproduction_steps=? WHERE repo=? AND number=?", steps, repo, number); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}
