package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/winoros/tidb-triage-hub/internal/issuesync"
	"github.com/winoros/tidb-triage-hub/internal/model"
)

func TestOverlappingIssueRelations(t *testing.T) {
	st := reviewTestStore(t)
	a := model.IssueRelation{Key: "projection", Issues: []int{200, 100, 101}, Reason: "Shared projection logic, distinct triggers"}
	b := model.IssueRelation{Key: "cache", Issues: []int{101, 100}, Reason: "Independent cache invalidation defects"}
	pending, err := st.ListPendingCandidates()
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]model.ReviewVersion{"100": *reviewRecord(t, st, 100).Version, "101": *reviewRecord(t, st, 101).Version, "200": *pending[0].Version}
	batch := model.BatchTriageDecisions{IssueRelations: []model.IssueRelation{a, b}, ExpectedVersions: versions}
	plan, _, err := st.PlanBatchDecisionsWithOptions(batch, BatchApplyOptions{})
	if err != nil || len(plan.IssueRelations) != 2 || len(reviewRecord(t, st, 100).IssueRelations) != 0 {
		t.Fatalf("preview %+v: %v", plan, err)
	}
	applied, err := st.ApplyBatchTriageDecisions(batch)
	if err != nil || applied.IssueRelationsWritten != 2 {
		t.Fatalf("apply %+v: %v", applied, err)
	}
	for _, tc := range []struct {
		numbers []int
		keys    []string
	}{
		{[]int{200}, []string{"projection"}},
		{[]int{101, 200, 101}, []string{"cache", "projection"}},
	} {
		r, err := st.RelationReview(t.Context(), tc.numbers)
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, group := range r.Groups {
			keys = append(keys, group.Key)
		}
		if !slices.Equal(keys, tc.keys) || !slices.Equal(r.Groups[len(keys)-1].Issues, []int{100, 101, 200}) {
			t.Fatalf("lookup %v returned %+v", tc.numbers, r.Groups)
		}
	}
	snapshot, err := st.LoadReviewSnapshot(true, true, []int{100, 101})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Retriage) != 2 || len(snapshot.Pending) != 1 {
		t.Fatal(snapshot)
	}
	for _, rec := range snapshot.Retriage {
		if len(rec.IssueRelations) != 2 || rec.IssueRelations[1].Reason != a.Reason || !slices.Equal(rec.IssueRelations[1].Issues, []int{100, 101, 200}) {
			t.Fatalf("reverse lookup #%d: %+v", rec.Number, rec.IssueRelations)
		}
	}
	if len(snapshot.Pending[0].IssueRelations) != 1 {
		t.Fatal(snapshot.Pending)
	}
	batch.IssueRelations[0].Reason = "Changed reason"
	skipped, err := st.ApplyBatchTriageDecisionsWithOptions(batch, BatchApplyOptions{SkipConflicts: true})
	if err != nil || skipped.IssueRelationsWritten != 0 || len(skipped.SkippedConflicts) != 2 {
		t.Fatalf("stale group %+v: %v", skipped, err)
	}
	batch.ExpectedVersions = nil
	applied, err = st.ApplyBatchTriageDecisions(batch)
	if err != nil || applied.IssueRelationsWritten != 1 {
		t.Fatalf("update %+v: %v", applied, err)
	}
	applied, err = st.ApplyBatchTriageDecisions(batch)
	if err != nil || applied.IssueRelationsWritten != 0 {
		t.Fatalf("retry %+v: %v", applied, err)
	}
	batch.IssueRelations[0].Issues = []int{100, 101}
	if _, err := st.ApplyBatchTriageDecisions(batch); !errors.Is(err, ErrInvalidInput) {
		t.Fatal(err)
	}
}

func TestWorkbenchRelationsAcrossQueues(t *testing.T) {
	st := reviewTestStore(t)
	group := model.IssueRelation{Key: "projection", Issues: []int{100, 101, 200}, Reason: "Related projection failures"}
	if _, err := st.ApplyBatchTriageDecisions(model.BatchTriageDecisions{IssueRelations: []model.IssueRelation{group}}); err != nil {
		t.Fatal(err)
	}
	if err := st.ExcludeExistingIssue(101, "out of scope", false); err != nil {
		t.Fatal(err)
	}
	snapshot, err := st.LoadWorkbenchSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Dataset.Records) != 1 || len(snapshot.PendingCandidates) != 1 || len(snapshot.ExcludedIssues) != 1 {
		t.Fatal("expected one active, one pending and one excluded member")
	}
	if c := snapshot.RelationCatalog; c == nil || c.Members[101].State != "excluded" || c.Members[200].State != "pending" {
		t.Fatal(c)
	}
	for _, groups := range [][]model.IssueRelation{
		snapshot.Dataset.Records[0].IssueRelations,
		snapshot.PendingCandidates[0].IssueRelations,
		snapshot.ExcludedIssues[0].IssueRelations,
	} {
		if !reflect.DeepEqual(groups, []model.IssueRelation{group}) {
			t.Fatalf("expected complete group, got %+v", groups)
		}
	}
}

func TestRelationSeedRoundTripAndPublicVisibility(t *testing.T) {
	st := reviewTestStore(t)
	groups := []model.IssueRelation{
		{Key: "public", Issues: []int{100, 101}, Reason: "Shared visible evidence"},
		{Key: "pending", Issues: []int{100, 200}, Reason: "Contains pending evidence"},
	}
	if _, err := st.ApplyBatchTriageDecisions(model.BatchTriageDecisions{IssueRelations: groups}); err != nil {
		t.Fatal(err)
	}
	public, err := st.BuildDataset(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range public.Records {
		if len(rec.IssueRelations) != 1 || rec.IssueRelations[0].Key != "public" {
			t.Fatalf("unexpected public groups for #%d: %+v", rec.Number, rec.IssueRelations)
		}
	}
	full, err := st.BuildDataset(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		dataset model.Dataset
		want    int
	}{{"public", public, 1}, {"maintainer", full, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			dst, err := Open(filepath.Join(t.TempDir(), "restored.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			seed, err := json.Marshal(tc.dataset)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := dst.BootstrapIfEmptyWithFallback("", seed); err != nil || !ok {
				t.Fatalf("bootstrap: %t %v", ok, err)
			}
			got := reviewRecord(t, dst, 100).IssueRelations
			if len(got) != tc.want {
				t.Fatalf("restored groups: %+v", got)
			}
			if !reflect.DeepEqual(reviewRecord(t, dst, 101).IssueRelations, []model.IssueRelation{groups[0]}) {
				t.Fatal("public group lost on second member")
			}
			if tc.want == 2 && !reflect.DeepEqual(got[0], groups[1]) {
				t.Fatalf("missing group on historical identity: %+v", got)
			}
		})
	}
}

func TestRelationTimestampPrecondition(t *testing.T) {
	st := reviewTestStore(t)
	batch := model.BatchTriageDecisions{IssueRelations: []model.IssueRelation{{Key: "g", Issues: []int{100, 101}, Reason: "independent triggers"}}, BaseExportedAt: "2001-01-01T00:00:00Z"}
	if _, err := st.ApplyBatchTriageDecisions(batch); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("timestamp-only write: %v", err)
	}
	if len(reviewRecord(t, st, 100).IssueRelations) != 0 {
		t.Fatal("rejected group persisted")
	}
	batch.ExpectedVersions = map[string]model.ReviewVersion{"100": *reviewRecord(t, st, 100).Version, "101": *reviewRecord(t, st, 101).Version}
	if _, err := st.ApplyBatchTriageDecisions(batch); err != nil {
		t.Fatal(err)
	}
}

func TestRelationReviewCancellationWhileStoreBusy(t *testing.T) {
	st := reviewTestStore(t)
	// Model a triage operation holding the store lock and its sole connection.
	conn, err := st.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st.mu.Lock()
	defer st.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	waitCount := st.db.Stats().WaitCount
	go func() {
		_, err := st.RelationReview(ctx, []int{100})
		done <- err
	}()
	deadline := time.After(5 * time.Second)
	for st.db.Stats().WaitCount == waitCount {
		select {
		case <-deadline:
			t.Fatal("relation review did not reach the connection queue")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled relation review returned %v", err)
		}
	case <-deadline:
		t.Fatal("canceled relation review waited for the busy store")
	}
}

func TestRelationReviewAcrossIssueLifecycle(t *testing.T) {
	st := reviewTestStore(t)
	review := func(nums ...int) RelationReview {
		t.Helper()
		r, err := st.RelationReview(t.Context(), nums)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	initial := review(100, 300)
	if len(initial.Groups) != 0 || !slices.Equal(initial.Decisions.ExpectedAbsentIssues, []int{300}) || initial.Members[1].State != "unsynced" {
		t.Fatal(initial)
	}
	g := model.IssueRelation{Key: "root", Issues: []int{100, 300}, Reason: "Shared invariant, different paths"}
	initial.Decisions.IssueRelations = []model.IssueRelation{g}
	if _, _, err := st.PlanBatchDecisionsWithOptions(initial.Decisions, BatchApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := issueVersion(st.db, 300); !errors.Is(err, ErrIssueNotFound) {
		t.Fatalf("preview created external member: %v", err)
	}
	result, err := st.ApplyBatchTriageDecisions(initial.Decisions)
	if err != nil || !reflect.DeepEqual(result.WrittenIssueRelations, []model.IssueRelation{g}) {
		t.Fatalf("create: %+v %v", result, err)
	}
	if r := review(300); len(r.Groups) != 1 || r.Members[1].State != "reference" {
		t.Fatal(r)
	}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{ClosedRemovals: []model.DeltaClosedIssue{{Number: 100, Reason: "closed"}}}); err != nil {
		t.Fatal(err)
	}
	r := review(300, 200)
	if len(r.Members) != 3 || r.Members[0].State != "archived" || r.Members[0].Note.En == "" || r.Members[1].State != "pending" || len(r.Decisions.ExpectedVersions) != 3 {
		t.Fatal(r)
	}
	g.Issues = []int{100, 200, 300}
	r.Decisions.IssueRelations = []model.IssueRelation{g}
	if _, err := st.ApplyBatchTriageDecisions(r.Decisions); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{UpsertPending: []model.PendingCandidate{{Number: 300, Title: "now synced"}}}); err != nil {
		t.Fatal(err)
	}
	r = review(100)
	if len(r.Groups) != 1 || !slices.Equal(r.Groups[0].Issues, g.Issues) || r.Members[2].State != "pending" {
		t.Fatal(r)
	}
}

func TestRelationConflictsAreScopedToGroup(t *testing.T) {
	st := reviewTestStore(t)
	r, err := st.RelationReview(t.Context(), []int{100, 101, 200, 300, 400, 500})
	if err != nil {
		t.Fatal(err)
	}
	stale := r.Decisions
	stale.IssueRelations = []model.IssueRelation{
		{Key: "notes-changed", Issues: []int{100, 101}, Reason: "Based on old notes"},
		{Key: "taken", Issues: []int{300, 400}, Reason: "Disjoint group"},
		{Key: "new", Issues: []int{200, 500}, Reason: "Still current"},
	}
	if _, err := st.ApplyBatchTriageDecisions(model.BatchTriageDecisions{Notes: map[string]model.NotePatchRequest{"100": {En: "New cause", ZhCN: "新根因"}}}); err != nil {
		t.Fatal(err)
	}
	// Occupy the key without touching members of either independent creation.
	other, err := st.RelationReview(t.Context(), []int{600, 700})
	if err != nil {
		t.Fatal(err)
	}
	other.Decisions.IssueRelations = []model.IssueRelation{{Key: "taken", Issues: []int{600, 700}, Reason: "Existing group"}}
	if _, err := st.ApplyBatchTriageDecisions(other.Decisions); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyBatchTriageDecisions(stale); !errors.Is(err, ErrBatchConflict) {
		t.Fatalf("strict mode: %v", err)
	}
	result, err := st.ApplyBatchTriageDecisionsWithOptions(stale, BatchApplyOptions{SkipConflicts: true})
	if err != nil || len(result.SkippedConflicts) != 2 || result.SkippedConflicts[0].RelationKey != "notes-changed" || result.SkippedConflicts[1].Kind != "key_in_use" || len(result.WrittenIssueRelations) != 1 || result.WrittenIssueRelations[0].Key != "new" {
		t.Fatalf("partial apply: %+v %v", result, err)
	}
	if _, err := issueVersion(st.db, 300); !errors.Is(err, ErrIssueNotFound) {
		t.Fatalf("skipped group created identity: %v", err)
	}
	// A different writer registered 500 since the original absent precondition.
	stale.IssueRelations = []model.IssueRelation{{Key: "raced", Issues: []int{400, 500}, Reason: "Original snapshot"}}
	if _, err := st.ApplyBatchTriageDecisions(stale); !errors.Is(err, ErrBatchConflict) {
		t.Fatalf("expected absence conflict: %v", err)
	}
}

func TestEditIssueRelation(t *testing.T) {
	st := reviewTestStore(t)
	review := func(nums ...int) RelationReview {
		t.Helper()
		r, err := st.RelationReview(t.Context(), nums)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	original := model.IssueRelation{Key: "g", Issues: []int{100, 101}, Reason: "original"}
	if _, err := st.ApplyBatchTriageDecisions(model.BatchTriageDecisions{IssueRelations: []model.IssueRelation{original}}); err != nil {
		t.Fatal(err)
	}
	replace := model.IssueRelation{Op: "replace", Key: "g", Issues: []int{101, 200}, Reason: "corrected"}
	del := model.IssueRelation{Op: "delete", Key: "g"}
	before := review(100, 200)
	dec := before.Decisions
	dec.IssueRelations = []model.IssueRelation{replace}
	plan, _, err := st.PlanBatchDecisionsWithOptions(dec, BatchApplyOptions{})
	if err != nil || !reflect.DeepEqual(plan.IssueRelations, dec.IssueRelations) || !reflect.DeepEqual(review(100, 200), before) {
		t.Fatalf("preview: %+v %v", plan, err)
	}
	for _, op := range []model.IssueRelation{replace, del} {
		bad := review(100, 200).Decisions
		bad.IssueRelations = []model.IssueRelation{op}
		delete(bad.ExpectedVersions, "100")
		if _, err := st.ApplyBatchTriageDecisions(bad); !errors.Is(err, ErrBatchConflict) {
			t.Fatalf("unguarded removal: %v", err)
		}
		stale := before.Decisions.ExpectedVersions["100"]
		stale.Review++
		bad.ExpectedVersions["100"] = stale
		got, err := st.ApplyBatchTriageDecisionsWithOptions(bad, BatchApplyOptions{SkipConflicts: true})
		if err != nil || len(got.SkippedConflicts) != 1 || got.SkippedConflicts[0].Issue != 100 || got.IssueRelationsWritten != 0 {
			t.Fatalf("stale removal: %+v %v", got, err)
		}
	}
	if _, err := st.ApplyBatchTriageDecisions(dec); err != nil {
		t.Fatal(err)
	}
	after := review(100, 101, 200)
	if len(review(100).Groups) != 0 || len(after.Groups) != 1 || after.Groups[0].Op != "" || after.Groups[0].Reason != "corrected" || !slices.Equal(after.Groups[0].Issues, replace.Issues) {
		t.Fatal(after)
	}
	for k, v := range before.Decisions.ExpectedVersions {
		v.Review++
		if after.Decisions.ExpectedVersions[k] != v {
			t.Fatalf("wrong version for #%s: %+v", k, after)
		}
	}
	dec = after.Decisions
	dec.IssueRelations = []model.IssueRelation{replace}
	if got, err := st.ApplyBatchTriageDecisions(dec); err != nil || got.IssueRelationsWritten != 0 {
		t.Fatalf("no-op: %+v %v", got, err)
	}
	dec.IssueRelations = []model.IssueRelation{del}
	if got, err := st.ApplyBatchTriageDecisions(dec); err != nil || !reflect.DeepEqual(got.WrittenIssueRelations, dec.IssueRelations) {
		t.Fatalf("delete: %+v %v", got, err)
	}
	final := review(100, 101, 200)
	if len(final.Groups) != 0 {
		t.Fatal(final)
	}
	for k, v := range after.Decisions.ExpectedVersions {
		if k != "100" {
			v.Review++
		}
		if final.Decisions.ExpectedVersions[k] != v {
			t.Fatalf("wrong version after delete for #%s: %+v", k, final)
		}
	}
	for _, op := range []model.IssueRelation{del, replace} {
		dec.IssueRelations = []model.IssueRelation{op}
		if _, err := st.ApplyBatchTriageDecisions(dec); !errors.Is(err, ErrBatchConflict) {
			t.Fatalf("missing group: %v", err)
		}
	}
}

func TestInvalidRelationEdits(t *testing.T) {
	st := reviewTestStore(t)
	review, err := st.RelationReview(t.Context(), []int{100, 101})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []model.IssueRelation{
		{Op: "remove", Key: "g", Issues: []int{100, 101}, Reason: "unknown"},
		{Op: "replace", Key: "g", Issues: []int{100}, Reason: "singleton"},
		{Op: "delete", Key: "g", Issues: []int{100, 101}},
		{Op: "delete", Key: "g", Reason: "unexpected"},
	} {
		dec := review.Decisions
		dec.IssueRelations = []model.IssueRelation{g}
		if _, err := st.ApplyBatchTriageDecisions(dec); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%+v: %v", g, err)
		}
	}
	for _, g := range []model.IssueRelation{
		{Op: "delete", Key: "g"},
		{Op: "replace", Key: "g", Issues: []int{100, 101}, Reason: "unguarded"},
	} {
		if _, err := st.ApplyBatchTriageDecisions(model.BatchTriageDecisions{IssueRelations: []model.IssueRelation{g}}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%+v: %v", g, err)
		}
	}
}

func TestRelationEditRollbackAndDependentGroups(t *testing.T) {
	st := reviewTestStore(t)
	seed := []model.IssueRelation{
		{Key: "a", Issues: []int{100, 101}, Reason: "source"},
		{Key: "b", Issues: []int{101, 200}, Reason: "middle"},
		{Key: "c", Issues: []int{200, 300}, Reason: "target"},
	}
	review := func() RelationReview {
		t.Helper()
		r, err := st.RelationReview(t.Context(), []int{100, 101, 200, 300})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	initial := review().Decisions
	initial.IssueRelations = seed
	if _, err := st.ApplyBatchTriageDecisions(initial); err != nil {
		t.Fatal(err)
	}
	before := review()
	dec := before.Decisions
	dec.IssueRelations = []model.IssueRelation{{Op: "delete", Key: "a"}, {Op: "delete", Key: "b"}, {Op: "delete", Key: "c"}}
	dec.DeferredRelationMembers = map[int]bool{300: true}
	result, err := st.ApplyBatchTriageDecisionsWithOptions(dec, BatchApplyOptions{SkipConflicts: true})
	if err != nil || result.IssueRelationsWritten != 0 || len(result.SkippedConflicts) != 2 || !reflect.DeepEqual(before, review()) {
		t.Fatalf("transitive skip: %+v %v", result, err)
	}
	dec.DeferredRelationMembers = nil
	if _, err := st.db.Exec(`CREATE TRIGGER fail_relation_delete BEFORE DELETE ON issue_relations WHEN OLD.relation_key='c' BEGIN SELECT RAISE(ABORT,'late delete failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyBatchTriageDecisions(dec); err == nil || !strings.Contains(err.Error(), "late delete failed") {
		t.Fatalf("expected late SQL failure: %v", err)
	}
	if !reflect.DeepEqual(before, review()) {
		t.Fatal("partial deletion or version change survived rollback")
	}
}

func TestWorkbenchCatalogDoesNotChangeSeedOrReopen(t *testing.T) {
	st := reviewTestStore(t)
	groups := []model.IssueRelation{
		{Key: "history", Issues: []int{101, 300}, Reason: "Past evidence"},
		{Key: "mixed", Issues: []int{100, 101}, Reason: "Reopen evidence"},
	}
	initial, err := st.RelationReview(t.Context(), []int{100, 101, 300})
	if err != nil {
		t.Fatal(err)
	}
	initial.Decisions.IssueRelations = groups
	if _, err := st.ApplyBatchTriageDecisions(initial.Decisions); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{ClosedRemovals: []model.DeltaClosedIssue{{Number: 101, Reason: "Closed (COMPLETED)"}}}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := st.LoadWorkbenchSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	c := snapshot.RelationCatalog
	if c == nil || !reflect.DeepEqual(c.Groups, groups) || len(c.Members) != 2 || c.Members[101].State != "archived" || c.Members[101].ArchiveReason != "Closed (COMPLETED)" || c.Members[300].State != "reference" {
		t.Fatalf("catalog: %+v", c)
	}
	seed, err := json.Marshal(snapshot.Dataset)
	if err != nil || strings.Contains(string(seed), "relation_catalog") || strings.Contains(string(seed), "Past evidence") {
		t.Fatalf("catalog entered seed: %v", err)
	}
	dst, err := Open(filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if ok, err := dst.BootstrapIfEmptyWithFallback("", seed); !ok || err != nil {
		t.Fatal(err)
	}
	review, err := dst.RelationReview(t.Context(), []int{101})
	if err != nil || len(review.Groups) != 1 || review.Members[1].State != "reference" {
		t.Fatalf("seed fabricated archive: %+v %v", review, err)
	}
	for _, s := range []*Store{st, dst} {
		pub, err := s.BuildDataset(false)
		if err != nil || len(pub.Records[0].IssueRelations) != 0 {
			t.Fatal("history leaked to public records", err)
		}
	}
	// Reading the catalog must not acknowledge new evidence on native reopen.
	if _, err := st.ApplyIssueSync(issuesync.SyncPlan{RestoredIssues: []issuesync.LiveIssueUpdate{{
		Number: 101, Title: "Reopened", Author: "alice", Labels: []string{"type/bug"}, UpdatedAt: "2027-01-02T00:00:00Z", HasComments: true,
		RecentComments: []model.PendingComment{{Author: "reviewer", CreatedAt: "2027-01-01T00:00:00Z", Body: "This is a regression caused by the latest optimizer change and should be investigated immediately."}},
	}}}); err != nil {
		t.Fatal(err)
	}
	var reasons string
	if err := st.db.QueryRow("SELECT retriage_reasons_json FROM issue_triage_state WHERE number=101").Scan(&reasons); err != nil || !strings.Contains(reasons, "substantive_new_comments") {
		t.Fatal(reasons, err)
	}
}

func TestRelationRecheckVersion(t *testing.T) {
	st := reviewTestStore(t)
	g := model.IssueRelation{Key: "queue", Issues: []int{100, 101}, Reason: "Old"}
	if _, err := st.ApplyBatchTriageDecisions(model.BatchTriageDecisions{IssueRelations: []model.IssueRelation{g}}); err != nil {
		t.Fatal(err)
	}
	if err := st.ExcludeExistingIssue(101, "out of scope", false); err != nil {
		t.Fatal(err)
	}
	if err := st.RestoreExcludedIssue(101); err != nil {
		t.Fatal(err)
	}
	check := func(state string) model.BatchTriageDecisions {
		t.Helper()
		s, err := st.LoadWorkbenchSnapshot()
		if err != nil || s.RelationCatalog.Members[101].State != state {
			t.Fatal(state, err)
		}
		r, err := st.RelationReview(t.Context(), []int{100})
		if err != nil || r.Members[1].State != state {
			t.Fatal(r, err)
		}
		g.Op = "replace"
		g.Reason = "New"
		r.Decisions.IssueRelations = []model.IssueRelation{g}
		return r.Decisions
	}
	clear := issuesync.SyncPlan{ClearedRecheckNums: []int{101}}
	before := check("recheck")
	if _, err := st.ApplyIssueSync(clear); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyBatchTriageDecisions(before); !errors.Is(err, ErrBatchConflict) {
		t.Fatalf("stale review accepted: %v", err)
	}
	current := check("reference")
	if _, err := st.ApplyIssueSync(clear); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyBatchTriageDecisions(current); err != nil {
		t.Fatalf("no-op clear invalidated current review: %v", err)
	}
}

func TestRelationIndexVisibilityInSameSnapshot(t *testing.T) {
	st := reviewTestStore(t)
	groups := []model.IssueRelation{
		{Key: "public", Issues: []int{100, 101}, Reason: "Visible"},
		{Key: "pending", Issues: []int{100, 200}, Reason: "Pending"},
	}
	if _, err := st.ApplyBatchTriageDecisions(model.BatchTriageDecisions{IssueRelations: groups}); err != nil {
		t.Fatal(err)
	}
	q, err := st.beginReviewRead()
	if err != nil {
		t.Fatal(err)
	}
	defer q.Rollback()
	for _, public := range []bool{true, false, true, false} {
		var visible map[int]bool
		want := 2
		if public {
			visible = map[int]bool{100: true, 101: true}
			want = 1
		}
		idx, err := q.issueRelations(visible)
		if err != nil {
			t.Fatal(err)
		}
		if len(idx.groups) != want || len(idx.byNumber[100]) != want || len(idx.byNumber[200]) != want-1 {
			t.Fatalf("inconsistent relation index (public=%t): %+v", public, idx)
		}
	}
}
