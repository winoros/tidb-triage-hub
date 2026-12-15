package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

func normalizeReviewKeys[V any](input map[string]V) (map[string]V, error) {
	if input == nil {
		return nil, nil
	}
	out := make(map[string]V, len(input))
	for key, value := range input {
		n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(key), "#"))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid issue number key %q", key)
		}
		canonical := strconv.Itoa(n)
		if _, exists := out[canonical]; exists {
			return nil, fmt.Errorf("duplicate issue #%d", n)
		}
		out[canonical] = value
	}
	return out, nil
}

// UnmarshalJSON keeps legacy group reads permissive. For explicit edits we
// must check the original keys before a CLI round trip drops unknown fields
// (e.g. "issue" on a delete) or conflates null with an omitted field.
func (group *IssueRelation) UnmarshalJSON(data []byte) error {
	type plain IssueRelation
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	// Inspect op even if the final value is empty: accepting the last of
	// two op fields could turn a guarded replacement into a creation.
	if !bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		edit := decoded.Op == "delete" || decoded.Op == "replace"
		d := json.NewDecoder(bytes.NewReader(data))
		if _, err := d.Token(); err != nil {
			return err
		}
		seen := map[string]bool{}
		for d.More() {
			token, err := d.Token()
			if err != nil {
				return err
			}
			name := token.(string)
			if strings.EqualFold(name, "op") {
				if seen["op"] {
					return fmt.Errorf("issue_relations: repeated op field")
				}
				name = "op"
			}
			allowed := name == "key" || name == "op" || (decoded.Op == "replace" && (name == "issues" || name == "reason"))
			if edit && (!allowed || seen[name]) {
				return fmt.Errorf("issue_relations %s: unexpected or repeated field %q", decoded.Op, name)
			}
			seen[name] = true
			var value json.RawMessage
			if err := d.Decode(&value); err != nil {
				return err
			}
		}
	}
	*group = IssueRelation(decoded)
	return nil
}

func (dec BatchTriageDecisions) HasRelationEdits() bool {
	return slices.ContainsFunc(dec.IssueRelations, func(g IssueRelation) bool { return g.Op != "" })
}

// Normalized validates a stored group. Seed imports must never execute edits.
func (group IssueRelation) Normalized() (IssueRelation, error) {
	if group.Op != "" {
		return group, fmt.Errorf("unexpected relation operation %q in stored group", group.Op)
	}
	return group.normalizeGroup()
}

func (group IssueRelation) normalizeGroup() (IssueRelation, error) {
	group.Key = strings.TrimSpace(group.Key)
	group.Reason = strings.TrimSpace(group.Reason)
	if group.Key == "" || group.Reason == "" || len(group.Issues) < 2 {
		return group, fmt.Errorf("issue_relations requires a key, a reason and at least two issues (key %q)", group.Key)
	}
	group.Issues = slices.Clone(group.Issues)
	slices.Sort(group.Issues)
	for i, n := range group.Issues {
		if n <= 0 || (i > 0 && n == group.Issues[i-1]) {
			return group, fmt.Errorf("issue_relations %q: invalid or repeated issue #%d", group.Key, n)
		}
	}
	return group, nil
}

func (group IssueRelation) normalizeDecision() (IssueRelation, error) {
	switch group.Op {
	case "delete":
		group.Key = strings.TrimSpace(group.Key)
		if group.Key == "" || group.Issues != nil || group.Reason != "" {
			return group, fmt.Errorf("issue_relations delete requires only op and a nonempty key")
		}
		return group, nil
	case "", "replace":
		return group.normalizeGroup()
	default:
		return group, fmt.Errorf("unknown issue_relations operation %q", group.Op)
	}
}

// NormalizeBatchReviewProtocol is the compatibility boundary. Any explicit
// version opts the whole batch into CAS; legacy timestamps never coexist with
// version guards internally. All keys are canonical before store planning.
func NormalizeBatchReviewProtocol(dec BatchTriageDecisions) (BatchTriageDecisions, error) {
	var err error
	if dec.NewIssues, err = normalizeReviewKeys(dec.NewIssues); err != nil {
		return dec, err
	}
	if dec.Overrides, err = normalizeReviewKeys(dec.Overrides); err != nil {
		return dec, err
	}
	if dec.Notes, err = normalizeReviewKeys(dec.Notes); err != nil {
		return dec, err
	}
	if dec.ExcludeIssues, err = normalizeReviewKeys(dec.ExcludeIssues); err != nil {
		return dec, err
	}
	if dec.ManualPRLinks, err = normalizeReviewKeys(dec.ManualPRLinks); err != nil {
		return dec, err
	}
	dec.IssueRelations = slices.Clone(dec.IssueRelations)
	keys := map[string]bool{}
	for i, group := range dec.IssueRelations {
		group, err = group.normalizeDecision()
		if err != nil {
			return dec, err
		}
		if keys[group.Key] {
			return dec, fmt.Errorf("duplicate issue_relations key %q", group.Key)
		}
		keys[group.Key] = true
		dec.IssueRelations[i] = group
	}
	if dec.ExpectedVersions, err = normalizeReviewKeys(dec.ExpectedVersions); err != nil {
		return dec, err
	}
	add := func(key string, v *ReviewVersion) error {
		if v == nil {
			return nil
		}
		if dec.ExpectedVersions == nil {
			dec.ExpectedVersions = make(map[string]ReviewVersion)
		}
		if old, exists := dec.ExpectedVersions[key]; exists && old != *v {
			return fmt.Errorf("issue #%s: expected_version disagrees with expected_versions", key)
		}
		dec.ExpectedVersions[key] = *v
		return nil
	}
	for key, p := range dec.NewIssues {
		if err := add(key, p.ExpectedVersion); err != nil {
			return dec, err
		}
	}
	for key, p := range dec.Overrides {
		if err := add(key, p.ExpectedVersion); err != nil {
			return dec, err
		}
	}
	for key, p := range dec.Notes {
		if err := add(key, p.ExpectedVersion); err != nil {
			return dec, err
		}
	}
	absent := make(map[int]bool, len(dec.ExpectedAbsentIssues))
	for _, n := range dec.ExpectedAbsentIssues {
		_, known := dec.ExpectedVersions[strconv.Itoa(n)]
		if n <= 0 || known || absent[n] {
			return dec, fmt.Errorf("invalid, duplicate or already versioned expected_absent_issues member #%d", n)
		}
		absent[n] = true
	}
	if len(absent) > 0 && dec.ExpectedVersions == nil {
		dec.ExpectedVersions = map[string]ReviewVersion{}
	}
	if dec.ExpectedVersions == nil {
		for _, group := range dec.IssueRelations {
			if group.Op != "" {
				return dec, fmt.Errorf("issue_relations %s requires expected_versions for existing members", group.Op)
			}
		}
		if len(dec.IssueRelations) > 0 && strings.TrimSpace(dec.BaseExportedAt) != "" {
			return dec, fmt.Errorf("issue_relations requires expected_versions for each member when base_exported_at is supplied")
		}
		return dec, nil
	}
	for key, v := range dec.ExpectedVersions {
		if v.Review <= 0 || v.Notes <= 0 {
			return dec, fmt.Errorf("issue #%s: expected_versions requires positive review and notes counters", key)
		}
	}
	check := func(key string) error {
		if _, exists := dec.ExpectedVersions[key]; !exists {
			return fmt.Errorf("issue #%s: missing expected_versions entry; export and review this issue before adding it to the batch", key)
		}
		return nil
	}
	for _, patches := range []map[string]TriagePatchRequest{dec.NewIssues, dec.Overrides} {
		for key, p := range patches {
			if err := check(key); err != nil {
				return dec, err
			}
			p.ExpectedVersion, p.IfUnmodifiedSince = nil, ""
			patches[key] = p
		}
	}
	for key, p := range dec.Notes {
		if err := check(key); err != nil {
			return dec, err
		}
		p.ExpectedVersion, p.IfUnmodifiedSince = nil, ""
		dec.Notes[key] = p
	}
	for key := range dec.ExcludeIssues {
		if err := check(key); err != nil {
			return dec, err
		}
	}
	for _, group := range dec.IssueRelations {
		for _, n := range group.Issues {
			if absent[n] {
				continue
			}
			if err := check(strconv.Itoa(n)); err != nil {
				return dec, err
			}
		}
	}
	for key := range dec.ManualPRLinks {
		if err := check(key); err != nil {
			return dec, err
		}
	}
	for _, n := range dec.AckRetriage {
		if n <= 0 {
			return dec, fmt.Errorf("invalid issue number %d", n)
		}
		if err := check(strconv.Itoa(n)); err != nil {
			return dec, err
		}
	}
	dec.BaseExportedAt = ""
	return dec, nil
}
