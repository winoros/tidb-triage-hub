const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const loadClusterModel = require('./cluster-test-helpers.cjs');

function loadClusterHelpers(dataset) {
  const ctx = vm.createContext({
    window: { TRIAGE_RELATION_CATALOG: dataset.catalog },
    DATA: dataset.records,
  });
  loadClusterModel(ctx);
  ctx.rebuildClusterIndexes();
  return ctx;
}

test('humanizeClusterKey preserves optimizer acronyms and lowers mid-phrase prepositions', () => {
  const ctx = loadClusterHelpers({ records: [], catalog: { groups: [], members: {} } });
  assert.equal(ctx.humanizeClusterKey('analyze-sampling-oom-unbounded'), 'Analyze Sampling OOM Unbounded');
  assert.equal(ctx.humanizeClusterKey('isolation-read-tikv-filter-bypass'), 'Isolation Read TiKV Filter Bypass');
  assert.equal(ctx.humanizeClusterKey('point-update-buildorderedlist-cast'), 'Point Update BuildOrderedList Cast');
  assert.equal(ctx.humanizeClusterKey('cbo-cost-and-cte-in-sql'), 'CBO Cost and CTE IN SQL');
});

test('queries use distinct bugs, same-member filters, exact numbers and mainline coverage', () => {
  const rec = (number, cat, severity, subsystem, has_open_pr = false) => ({
    number, title: 'Issue ' + number, cat, severity, subsystem,
    sev_rank: { CRITICAL: 4, MAJOR: 3, MODERATE: 2, MINOR: 1, 'N/A': 0 }[severity] || 0,
    has_open_pr, is_customer: false, updated_at: '2026-12-16T00:00:00Z', updated_display: '2026-12-16 08:00', prs: [],
  });
  const dataset = {
    records: [
      rec(10, 'HARD', 'CRITICAL', 'access_path_partition_lock', false),
      rec(11, 'MEDIUM', 'MAJOR', 'access_path_partition_lock', false),
      rec(12, 'EASY', 'MODERATE', 'logical_rewrite', true),
      rec(13, 'EASY', 'MODERATE', 'logical_rewrite', true),
      rec(14, 'ENHANCEMENT', 'N/A', 'logical_rewrite', false),
    ],
    catalog: { groups: [
      { key: 's0-pair-with-history', issues: [10, 11, 90, 91], reason: 'Critical pair + archived + ref' },
      { key: 'routine-pair-overlap', issues: [11, 12, 13, 14], reason: 'Shares #11 with s0 pair' },
      { key: 'non-s0-pair', issues: [12, 13], reason: 'Two S2 bugs' },
    ],
    members: {
      '90': { number: 90, state: 'archived', title: 'Old fixed', archive_kind: 'completed', archive_reason: 'Closed (COMPLETED)' },
      '91': { number: 91, state: 'reference' },
    } },
  };
  const ctx = loadClusterHelpers(dataset);
  const query = filters => ctx.queryClusters(ctx.CLUSTER_ITEMS, {scope:'multi_real', ...filters}, ['logical_rewrite']);
  const result = query({});
  assert.equal(result.rows[0].key, 's0-pair-with-history');
  assert.equal(result.rows[0].history.length, 2);
  assert.deepEqual({...result.summary}, {groups:3, bugs:4, missing:2});
  assert.equal(result.distribution[0].groups, 2);
  assert.equal(result.distribution[0].missing, 1);
  assert.equal(result.gaps, 2);
  assert.equal(result.zero, 1);
  assert.equal(query({high:true, sub:'logical_rewrite'}).rows.length, 0);
  assert.equal(query({q:'#1'}).rows.length, 0);
  assert.equal(query({q:'#11'}).rows.length, 2);
  assert.equal(query({q:'old fixed'}).rows.length, 1);
  assert.equal(query({q:'#14'}).rows[0].activeOther.length, 1);
  assert.equal(query({gap:true}).rows.length, 2);
  assert.equal(query({zero_pr:true}).rows.length, 1);
  assert.equal(ctx.CLUSTERS_BY_MEMBER[11].length, 2);
  ctx.window.TRIAGE_RELATION_CATALOG = {groups:[], members:{}};
  ctx.DATA[0].issue_relations = dataset.catalog.groups;
  ctx.rebuildClusterIndexes();
  assert.equal(ctx.CLUSTER_ITEMS.length, 0);
});

test('rebuildClusterIndexes falls back to records[].issue_relations for legacy datasets', () => {
  const dataset = {
    records: [
      { number: 1, title: 'A', cat: 'EASY', severity: 'MAJOR', sev_rank: 3, subsystem: 'statistics', prs: [],
        issue_relations: [{ key: 'legacy-group', issues: [1, 2], reason: 'Legacy inline group' }] },
      { number: 2, title: 'B', cat: 'MEDIUM', severity: 'MODERATE', sev_rank: 2, subsystem: 'statistics', prs: [],
        issue_relations: [{ key: 'legacy-group', issues: [1, 2], reason: 'Legacy inline group' }] },
    ],
  };
  const ctx = loadClusterHelpers(dataset);
  assert.equal(ctx.CLUSTER_ITEMS.length, 1);
  assert.equal(ctx.CLUSTER_BY_KEY['legacy-group'].activeReal.length, 2);
});

test('cluster keys and title tokens never resolve inherited object properties', () => {
  const group = { key: 'constructor', issues: [1, 2], reason: 'Row constructor' };
  const ctx = loadClusterHelpers({ records: [1, 2].map(number => ({ number, issue_relations: [group] })) });
  assert.equal(ctx.humanizeClusterKey('row-constructor-null'), 'Row Constructor NULL');
  assert.equal(ctx.CLUSTER_ITEMS.length, 1);
  assert.equal(ctx.CLUSTER_BY_KEY.constructor.title, 'Constructor');
});

test('recent activity compares instants within and across groups, with history last', () => {
  const records = ['2026-06-01T10:00:00+08:00', '2026-06-01T03:00:00Z', '2026-06-01T02:30:00Z']
    .map((updated_at, i) => ({number: i+1, updated_at, cat: 'EASY'}));
  const groups = [[1, 2], [3, 4], [1, 5], [6, 7]].map((issues, i) => ({key: 'group-' + i, issues}));
  const ctx = loadClusterHelpers({records, catalog: {groups: groups.reverse(), members: {}}});
  const {rows} = ctx.queryClusters(ctx.CLUSTER_ITEMS, {scope: 'all', sort: 'updated_desc'}, []);
  assert.deepEqual(Array.from(rows, c => c.key), ['group-0', 'group-1', 'group-2', 'group-3']);
});
