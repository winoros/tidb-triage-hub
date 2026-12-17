package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/winoros/tidb-triage-hub/internal/model"
)

// Membership follows the issue identity across queue moves and archival.
const issueRelationsSchema = `
CREATE TABLE IF NOT EXISTS issue_relations (
 repo TEXT NOT NULL, relation_key TEXT NOT NULL, reason TEXT NOT NULL,
 PRIMARY KEY(repo,relation_key)
);
CREATE TABLE IF NOT EXISTS issue_relation_members (
 repo TEXT NOT NULL, relation_key TEXT NOT NULL, number INTEGER NOT NULL,
 PRIMARY KEY(repo,relation_key,number),
 FOREIGN KEY(repo,relation_key) REFERENCES issue_relations(repo,relation_key),
 FOREIGN KEY(repo,number) REFERENCES issue_versions(repo,number)
);
CREATE INDEX IF NOT EXISTS issue_relation_by_member ON issue_relation_members(repo,number);
`

func scanIssueRelations(rows *sql.Rows, err error) ([]model.IssueRelation, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := []model.IssueRelation{}
	for rows.Next() {
		var key, reason string
		var n int
		if err := rows.Scan(&key, &reason, &n); err != nil {
			return nil, err
		}
		if len(groups) == 0 || groups[len(groups)-1].Key != key {
			groups = append(groups, model.IssueRelation{Key: key, Reason: reason})
		}
		group := &groups[len(groups)-1]
		group.Issues = append(group.Issues, n)
	}
	return groups, rows.Err()
}

type relationIndex struct {
	groups   []model.IssueRelation
	byNumber map[int][]model.IssueRelation
}

// A nil visible set includes all members for maintainer snapshots. Public
// snapshots omit the entire group if its reason could describe a hidden member.
func (q *snapshotReader) readIssueRelations(visible map[int]bool) (*relationIndex, error) {
	groups, err := scanIssueRelations(q.Query(`SELECT g.relation_key,g.reason,m.number FROM issue_relations g
 JOIN issue_relation_members m USING(repo,relation_key)
 WHERE g.repo=? ORDER BY g.relation_key,m.number`, DefaultRepo))
	if err != nil {
		return nil, err
	}
	if visible != nil {
		groups = slices.DeleteFunc(groups, func(group model.IssueRelation) bool {
			return slices.ContainsFunc(group.Issues, func(n int) bool { return !visible[n] })
		})
	}
	index := &relationIndex{groups: groups, byNumber: make(map[int][]model.IssueRelation)}
	for _, group := range groups {
		for _, n := range group.Issues {
			index.byNumber[n] = append(index.byNumber[n], group)
		}
	}
	return index, nil
}

func planIssueRelations(q sqlExecQuerier, dec model.BatchTriageDecisions, conflicts []model.TriageConflict, opts BatchApplyOptions) ([]model.IssueRelation, []model.TriageConflict, error) {
	if len(dec.IssueRelations) == 0 {
		return nil, conflicts, nil
	}
	keys := make([]string, 0, len(dec.IssueRelations))
	for _, g := range dec.IssueRelations {
		keys = append(keys, g.Key)
	}
	keyList, err := json.Marshal(keys)
	if err != nil {
		return nil, nil, err
	}
	existing, err := scanIssueRelations(q.Query(`SELECT g.relation_key,g.reason,m.number FROM issue_relations g
 JOIN issue_relation_members m USING(repo,relation_key)
 WHERE g.repo=? AND g.relation_key IN (SELECT value FROM json_each(?))
 ORDER BY g.relation_key,m.number`, DefaultRepo, string(keyList)))
	if err != nil {
		return nil, nil, err
	}
	byKey := map[string]model.IssueRelation{}
	for _, g := range existing {
		byKey[g.Key] = g
	}
	skipped := map[int]bool{}
	for _, c := range conflicts {
		skipped[c.Issue] = true
	}
	var planned []model.IssueRelation
	var blocked []model.IssueRelation
	for _, g := range dec.IssueRelations {
		old := byKey[g.Key]
		members := relationMembers(g, old)
		conflict, err := checkRelationMembers(q, g, old, members, dec, skipped)
		if err != nil {
			return nil, nil, err
		}
		if conflict == nil && old.Key != "" && g.Op == "" {
			// Disjoint memberships indicate two independent creations using one key.
			if !slices.ContainsFunc(old.Issues, func(n int) bool { return slices.Contains(g.Issues, n) }) {
				conflict = &model.TriageConflict{Issue: g.Issues[0], Kind: "key_in_use", Message: fmt.Sprintf("relation key %q already belongs to issues %v; choose another key", g.Key, old.Issues)}
			} else {
				for _, n := range old.Issues {
					if _, found := slices.BinarySearch(g.Issues, n); !found {
						return nil, nil, fmt.Errorf("%w: relation %q already includes #%d; include all existing members", ErrInvalidInput, g.Key, n)
					}
				}
			}
		}
		if conflict != nil {
			if !opts.SkipConflicts {
				return nil, nil, fmt.Errorf("%w: %s", ErrBatchConflict, conflict.Message)
			}
			conflict.Action = "issue_relations"
			conflict.RelationKey = g.Key
			conflicts = append(conflicts, *conflict)
			blocked = append(blocked, g)
			continue
		}
		// A concurrent expansion may have added a deferred issue. Never
		// let TODO filtering hide a conflict with the reviewed snapshot.
		if slices.ContainsFunc(members, func(n int) bool { return dec.DeferredRelationMembers[n] }) {
			blocked = append(blocked, g)
			continue
		}
		if old.Reason != g.Reason || !slices.Equal(old.Issues, g.Issues) {
			planned = append(planned, g)
		}
	}
	if dec.HasRelationEdits() && len(blocked) > 0 && len(planned) > 0 {
		return filterDependentRelations(planned, blocked, byKey, conflicts, opts)
	}
	return planned, conflicts, nil
}

// A merge or split can span multiple keys. Follow shared members from
// skipped groups so input order cannot leave just one side committed.
func filterDependentRelations(planned, blocked []model.IssueRelation, old map[string]model.IssueRelation, conflicts []model.TriageConflict, opts BatchApplyOptions) ([]model.IssueRelation, []model.TriageConflict, error) {
	byMember := map[int][]model.IssueRelation{}
	for _, g := range planned {
		for _, n := range relationMembers(g, old[g.Key]) {
			byMember[n] = append(byMember[n], g)
		}
	}
	dependent := map[string]bool{}
	for len(blocked) > 0 {
		source := blocked[0]
		blocked = blocked[1:]
		for _, n := range relationMembers(source, old[source.Key]) {
			for _, group := range byMember[n] {
				key := group.Key
				if dependent[key] {
					continue
				}
				message := fmt.Sprintf("relation %q shares #%d with skipped relation %q; review both groups together", key, n, source.Key)
				if !opts.SkipConflicts {
					return nil, nil, fmt.Errorf("%w: %s", ErrBatchConflict, message)
				}
				dependent[key] = true
				conflicts = append(conflicts, model.TriageConflict{Issue: n, RelationKey: key, Action: "issue_relations", Kind: "related_group_skipped", Message: message})
				blocked = append(blocked, group)
			}
			delete(byMember, n)
		}
	}
	return slices.DeleteFunc(planned, func(g model.IssueRelation) bool { return dependent[g.Key] }), conflicts, nil
}

func relationMembers(group, old model.IssueRelation) []int {
	if group.Op == "" {
		return group.Issues
	}
	members := slices.Concat(old.Issues, group.Issues)
	slices.Sort(members)
	return slices.Compact(members)
}

// Compare the reviewed evidence before applying any actions in this batch.
func checkRelationMembers(q sqlExecQuerier, group, old model.IssueRelation, members []int, dec model.BatchTriageDecisions, skipped map[int]bool) (*model.TriageConflict, error) {
	if group.Op != "" && old.Key == "" {
		return &model.TriageConflict{Kind: "relation_missing", Message: fmt.Sprintf("relation %q no longer exists; export and review again", group.Key)}, nil
	}
	for _, n := range members {
		current, err := issueVersion(q, n)
		absent := slices.Contains(dec.ExpectedAbsentIssues, n)
		if err != nil {
			if errors.Is(err, ErrIssueNotFound) && absent {
				continue
			}
			return nil, err
		}
		expected, guarded := dec.ExpectedVersions[strconv.Itoa(n)]
		if absent || skipped[n] || (group.Op != "" && !guarded) || (guarded && expected != current) {
			return &model.TriageConflict{Issue: n, Kind: "version_changed", Message: fmt.Sprintf("skipped entire relation %q because issue #%d changed; export and review again", group.Key, n)}, nil
		}
	}
	return nil, nil
}

func writeIssueRelation(tx *sql.Tx, group model.IssueRelation) error {
	if group.Op != "" {
		// Invalidate removed members here. Retained and new members are bumped
		// once by the normal write below. Keep reference identities for future CAS.
		members, err := json.Marshal(group.Issues)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE issue_versions SET review_version=review_version+1
   WHERE repo=? AND number IN (
    SELECT number FROM issue_relation_members WHERE repo=? AND relation_key=?
    EXCEPT SELECT value FROM json_each(?)
   )`, DefaultRepo, DefaultRepo, group.Key, string(members)); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM issue_relation_members WHERE repo=? AND relation_key=?`, DefaultRepo, group.Key); err != nil {
			return err
		}
		if group.Op == "delete" {
			_, err := tx.Exec(`DELETE FROM issue_relations WHERE repo=? AND relation_key=?`, DefaultRepo, group.Key)
			return err
		}
	}
	_, err := tx.Exec(`INSERT INTO issue_relations(repo,relation_key,reason) VALUES(?,?,?)
 ON CONFLICT(repo,relation_key) DO UPDATE SET reason=excluded.reason`, DefaultRepo, group.Key, group.Reason)
	if err != nil {
		return err
	}
	for _, n := range group.Issues {
		if _, err := tx.Exec(`INSERT INTO issue_versions(repo,number) VALUES (?,?) ON CONFLICT(repo,number) DO NOTHING`, DefaultRepo, n); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO issue_relation_members(repo,relation_key,number) VALUES(?,?,?)
  ON CONFLICT(repo,relation_key,number) DO NOTHING`, DefaultRepo, group.Key, n); err != nil {
			return err
		}
		// Every member sees the whole group. The issue_versions trigger also advances the workbench revision.
		if _, err := tx.Exec(`UPDATE issue_versions SET review_version=review_version+1 WHERE repo=? AND number=?`, DefaultRepo, n); err != nil {
			return err
		}
	}
	return nil
}

// A dataset repeats a group on each visible member. Historical members may
// have no exported record; restore their identity without creating a queue item.
func restoreSeedRelations(tx *sql.Tx, records []model.IssueRecord) error {
	seen := make(map[string]model.IssueRelation)
	for _, r := range records {
		for _, raw := range r.IssueRelations {
			group, err := raw.Normalized()
			if err != nil {
				return err
			}
			if _, member := slices.BinarySearch(group.Issues, r.Number); !member {
				return fmt.Errorf("seed relation %q does not include issue #%d", group.Key, r.Number)
			}
			if old, ok := seen[group.Key]; ok {
				if old.Reason != group.Reason || !slices.Equal(old.Issues, group.Issues) {
					return fmt.Errorf("inconsistent seed relation %q", group.Key)
				}
				continue
			}
			if err := writeIssueRelation(tx, group); err != nil {
				return err
			}
			seen[group.Key] = group
		}
	}
	return nil
}

type relationFact struct {
	member        RelationMember
	version       model.ReviewVersion
	archiveReason string
	archivedAt    string
}

// Read one effective state per identity for both the board and CLI review.
// An archive is historical evidence, not proof that a reopened issue is closed.
func readRelationFacts(ctx context.Context, tx *sql.Tx, numbers []int) (map[int]relationFact, error) {
	facts := make(map[int]relationFact, len(numbers))
	if len(numbers) == 0 {
		return facts, nil
	}
	ids, err := json.Marshal(numbers)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `WITH recheck AS (
 SELECT value FROM json_each((SELECT NULLIF(val_json,'') FROM kv_meta WHERE key='restored_recheck_nums'))
)
SELECT v.number,v.review_version,v.note_version,
 CASE WHEN i.number IS NOT NULL THEN 'active'
      WHEN p.number IS NOT NULL THEN 'pending'
      WHEN e.number IS NOT NULL THEN 'excluded'
      WHEN v.number IN (SELECT value FROM recheck) THEN 'recheck'
      WHEN a.number IS NOT NULL THEN 'archived'
      ELSE 'reference' END,
 COALESCE(i.title,json_extract(p.payload_json,'$.title'),NULLIF(e.title,''),
          a.title,''),
 COALESCE(notes.note_zh,''),COALESCE(notes.note_en,''),
 COALESCE(a.archive_reason,''),COALESCE(a.archived_at,'')
 FROM issue_versions v
 LEFT JOIN issues i USING(repo,number)
 LEFT JOIN pending_candidates p USING(repo,number)
 LEFT JOIN excluded_issues e USING(repo,number)
 LEFT JOIN archived_issues a USING(repo,number)
 LEFT JOIN issue_notes notes USING(repo,number)
 WHERE v.repo=? AND v.number IN (SELECT value FROM json_each(?))`, DefaultRepo, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f relationFact
		m := &f.member
		if err := rows.Scan(&m.Number, &f.version.Review, &f.version.Notes, &m.State, &m.Title,
			&m.Note.ZhCN, &m.Note.En, &f.archiveReason, &f.archivedAt); err != nil {
			return nil, err
		}
		facts[m.Number] = f
	}
	return facts, rows.Err()
}

type RelationMember struct {
	Number int                 `json:"number"`
	State  string              `json:"state"`
	Title  string              `json:"title,omitempty"`
	Note   model.LocalizedNote `json:"note,omitempty"`
}

type RelationReview struct {
	Members   []RelationMember           `json:"members"`
	Groups    []model.IssueRelation      `json:"groups"`
	Decisions model.BatchTriageDecisions `json:"decisions_template"`
}

// RelationReview returns direct groups touching the requested issues, plus the
// evidence and preconditions of every member of those groups in one snapshot.
func (s *Store) RelationReview(ctx context.Context, numbers []int) (RelationReview, error) {
	var result RelationReview
	// The transaction pins the snapshot. Waiting for the connection through
	// BeginTx also lets a canceled request leave the queue.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	// Bind the requested numbers as one array, including for large exports.
	requested, err := json.Marshal(numbers)
	if err != nil {
		return result, err
	}
	// Without ANALYZE, SQLite can prefer scanning all memberships for the repo
	// over probing the member index for the requested numbers.
	result.Groups, err = scanIssueRelations(tx.QueryContext(ctx, `SELECT g.relation_key,g.reason,m.number
 FROM issue_relations g JOIN issue_relation_members m USING(repo,relation_key)
 WHERE g.repo=? AND g.relation_key IN (
   SELECT relation_key FROM issue_relation_members INDEXED BY issue_relation_by_member
   WHERE repo=? AND number IN (SELECT value FROM json_each(?))
 ) ORDER BY g.relation_key,m.number`, DefaultRepo, DefaultRepo, string(requested)))
	if err != nil {
		return result, err
	}
	members := slices.Clone(numbers)
	for _, group := range result.Groups {
		members = append(members, group.Issues...)
	}
	slices.Sort(members)
	members = slices.Compact(members)
	facts, err := readRelationFacts(ctx, tx, members)
	if err != nil {
		return result, err
	}
	result.Decisions.ExpectedVersions = map[string]model.ReviewVersion{}
	for _, n := range members {
		f, ok := facts[n]
		if ok {
			result.Decisions.ExpectedVersions[strconv.Itoa(n)] = f.version
		} else {
			f.member = RelationMember{Number: n, State: "unsynced"}
			result.Decisions.ExpectedAbsentIssues = append(result.Decisions.ExpectedAbsentIssues, n)
		}
		result.Members = append(result.Members, f.member)
	}
	return result, nil
}
