const test = require('node:test');
const assert = require('node:assert/strict');
const { openReport } = require('./report-fixture.cjs');

const openPr = num => ({
  repo: 'pingcap/tidb',
  num,
  label: '#' + num,
  title: 'Fix #' + num,
  state: 'OPEN',
  url: 'https://github.com/pingcap/tidb/pull/' + num,
});

function makeIssue(overrides) {
  return {
    number: 1,
    version: { review: 1, notes: 1 },
    sev_rank: { CRITICAL: 4, MAJOR: 3, MODERATE: 2, MINOR: 1 }[overrides.severity || 'MAJOR'],
    title: 'Issue',
    cat: 'MEDIUM',
    severity: 'MAJOR',
    gh_severity: 'major',
    subsystem: 'statistics',
    author: 'tester',
    is_canonical: true,
    has_open_pr: false,
    prs: [],
    note: '',
    issue_relations: [],
    updated_at: '2026-06-01T00:00:00Z',
    updated_display: '2026-06-01',
    created_at: '2026-05-01T00:00:00Z',
    ...overrides,
  };
}

function makeClustersFixture() {
  const relA = {
    key: 'stats-auto-analyze-oom',
    reason: 'Repeated OOM during auto analyze on wide tables.',
    issues: [101, 102, 103, 901, 902],
  };
  const relB = {
    key: 'stats-hist-feedback-drift',
    reason: 'Stats feedback drifts after DDL.',
    issues: [102, 104],
  };
  const relPair = {
    key: 'join-hash-join-spill',
    reason: 'Hash join spill race condition.',
    issues: [201, 202],
  };
  const dataset = {
    sync_meta: { snapshot_utc: '2026-06-01T00:00:00Z' },
    enums: {
      categories: ['EASY', 'MEDIUM', 'HARD', 'ENHANCEMENT'],
      severities: ['CRITICAL', 'MAJOR', 'MODERATE', 'MINOR'],
      subsystems: ['statistics', 'logical_rewrite'],
    },
    records: [
      makeIssue({ number: 101, title: 'Auto analyze OOM on partitioned table', severity: 'CRITICAL', gh_severity: 'critical', subsystem: 'statistics', issue_relations: [relA] }),
      makeIssue({ number: 102, title: 'Auto analyze OOM with feedback enabled', severity: 'MAJOR', subsystem: 'statistics', has_open_pr: true, prs: [openPr(5001)], issue_relations: [relA, relB] }),
      makeIssue({ number: 103, title: 'Auto analyze memory spike', severity: 'MODERATE', gh_severity: 'moderate', subsystem: 'statistics', issue_relations: [relA] }),
      makeIssue({ number: 104, title: 'Feedback stale after drop column', severity: 'CRITICAL', gh_severity: 'critical', subsystem: 'statistics', issue_relations: [relB] }),
      makeIssue({ number: 201, title: 'Hash join spill panic', severity: 'MODERATE', gh_severity: 'moderate', subsystem: 'logical_rewrite', issue_relations: [relPair] }),
      makeIssue({ number: 202, title: 'Hash join spill hang', severity: 'MINOR', gh_severity: 'minor', subsystem: 'logical_rewrite', has_open_pr: true, prs: [openPr(5002)], issue_relations: [relPair] }),
      makeIssue({ number: 301, title: 'Standalone planner issue', severity: 'MAJOR', subsystem: 'statistics', issue_relations: [] }),
    ],
  };
  const catalog = {
    groups: [relA, relB, relPair],
    members: {
      '901': { title: 'Earlier auto analyze OOM fixed in 8.1', state: 'archived', archive_reason: 'closed', archived_at: '2026-04-01T00:00:00Z' },
      '902': { state: 'reference' },
    },
  };
  return {dataset, catalog};
}

function openClusters(t, query, {dataset, catalog} = makeClustersFixture(), session) {
  return openReport(t, dataset, query, [], session, catalog);
}

const auto = 'stats-auto-analyze-oom';
const hist = 'stats-hist-feedback-drift';
const selected = '#clusterStreamList [aria-selected="true"]';
test('sibling jump asks before discarding edits and cancel keeps the original binding', async t => {
  const page = await openClusters(t, 'lang=en');
  await page.click('#tbody [data-edit-issue="101"]');
  await page.fill('#edNoteEn', 'draft');
  const sibling = '#editIssueRelations [data-edit-issue="102"]';
  let message;
  page.once('dialog', async d => { message = d.message(); await d.dismiss(); });
  await page.click(sibling);
  assert.match(message, /#101/);
  assert.equal(await page.inputValue('#edNoteEn'), 'draft');
  assert.match(await page.innerText('#editDrawerTitle'), /101/);
  page.once('dialog', d => d.accept());
  await page.click(sibling);
  assert.match(await page.innerText('#editDrawerTitle'), /102/);
  assert.equal(await page.inputValue('#edNoteEn'), '');
});

test('PR navigation leaves the modal stack and focuses the located row', async t => {
  const page = await openClusters(t, 'lang=en');
  await page.click('#tbody [data-open-cluster="' + auto + '"]');
  await page.click('#clusterDetailPane [data-jump-pr]');
  await page.waitForSelector('#viewPrsSection:not([hidden])');
  assert.equal(await page.locator('dialog[open]').count(), 0);
  await page.waitForSelector('#prTbody tr.row-flash :focus', { timeout: 2000 });
});

test('logout replaces private clusters with the public catalog and relation strip', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  catalog.members['902'] = { state: 'pending', title: 'Private pending' };
  const page = await openClusters(t, 'lang=en&view=clusters&cluster=' + auto, {dataset: ds, catalog}, {
    authenticated: true, auth_required: true, permissions: { can_triage: true },
  });
  await page.route('**/api/session/logout', r => r.fulfill({ json: { permissions: {}, authenticated: false } }));
  for (const r of ds.records) r.issue_relations = r.issue_relations.filter(g => g.key !== auto);
  let release;
  const gate = new Promise(resolve => { release = resolve; });
  await page.route('**/api/dataset.json', async r => {
    await gate;
    await r.fulfill({ json: ds });
  });
  assert.match(await page.textContent('#clusterDetailPane'), /Private pending/);
  await page.click('#authLogoutBtn');
  await page.waitForSelector('#emptyResetClustersBtn', { timeout: 2500 });
  assert.doesNotMatch(await page.textContent('#viewClustersSection'), /Private pending|Repeated OOM/);
  release();
  await page.waitForSelector('.cl-stream-item[data-select-cluster="' + hist + '"]');
  assert.doesNotMatch(await page.textContent('#viewClustersSection'), /Private pending|Repeated OOM/);
  await page.click('#clusterDetailPane [data-edit-issue="102"]');
  assert.match(await page.textContent('#editIssueRelations'), /Feedback Drift/);
  assert.doesNotMatch(await page.textContent('#editIssueRelations'), /Auto Analyze OOM|#902/);
  assert.equal(await page.isVisible('#editFormWrap'), false);
});

test('logout drops a private relation filter immediately, before the public response', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  catalog.members['902'].state = 'pending';
  const page = await openClusters(t, 'lang=en&view=clusters&cluster=' + auto, {dataset: ds, catalog}, {
    authenticated: true, auth_required: true, permissions: { can_triage: true },
  });
  await page.click('#clusterDetailPane [data-filter-rel]:not([data-only-gaps])');
  assert.equal(new URL(page.url()).searchParams.get('rel'), auto);
  await page.route('**/api/session/logout', r => r.fulfill({ json: { permissions: {}, authenticated: false } }));
  await page.route('**/api/dataset.json', r => r.abort());
  await page.click('#authLogoutBtn');
  await page.waitForFunction(() => !new URL(location.href).searchParams.has('rel'));
  assert.equal(await page.locator('#issuesActiveChips [data-clear-filter="rel"]').count(), 0);
  assert.equal(await page.locator('#tbody [data-edit-issue]').count(), ds.records.length);
  await page.waitForSelector('#retryPublic');
  assert.equal(await page.locator('#clusterDetailPane').getAttribute('data-key'), null);
  for (const row of ds.records) row.issue_relations = row.issue_relations.filter(g => g.key !== auto);
  await page.route('**/api/dataset.json', r => r.fulfill({json: ds}));
  await page.click('#retryPublic');
  await page.click('#tabClustersBtn');
  await page.waitForSelector('[data-select-cluster="' + hist + '"]');
  assert.equal(await page.isVisible('#retryPublic'), false);
  assert.doesNotMatch(await page.innerText('#viewClustersSection'), /Repeated OOM/);
});

test('changing to a canonical record releases the previous exclusion draft', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  ds.records[0].is_canonical = false;
  const page = await openClusters(t, 'lang=en&cat=ALL', {dataset: ds, catalog});
  await page.click('#tbody [data-edit-issue="101"]');
  await page.click('#editExcludeZone summary');
  await page.fill('#edExcludeReason', 'draft exclusion');
  const messages = [];
  page.on('dialog', async d => { messages.push(d.message()); await d.accept(); });
  await page.click('#editIssueRelations [data-edit-issue="102"]');
  assert.equal(await page.inputValue('#edExcludeReason'), '');
  await page.click('#editIssueRelations [data-edit-issue="103"]');
  assert.equal(messages.length, 1);
  assert.match(messages[0], /101/);
});

test('background sync refreshes the editor from a cluster without changing focus or losing drafts', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  const page = await openClusters(t, 'lang=en', {dataset: ds, catalog}, { permissions: { can_triage: true, can_sync: true } });
  let release;
  const gate = new Promise(resolve => { release = resolve; });
  await page.route('**/api/sync/prs', async route => {
    await gate;
    await route.fulfill({ json: { snapshot_revision: 10, dataset: ds, relation_catalog: catalog, pending_candidates: [] } });
  });
  await page.click('#syncDetails summary');
  await page.click('#syncPrsBtn');
  await page.click('#syncDetails summary');
  await page.click('#tbody [data-open-cluster="' + auto + '"]');
  await page.click('#clusterDetailPane .cl-mem-row [data-edit-issue="101"]');
  await page.fill('#edNoteEn', 'unsaved');

  ds.records[0].title = 'Updated during sync';
  release();
  await page.waitForSelector('#syncPrsBtn:enabled', { state: 'attached' });
  assert.equal(await page.textContent('#editIssueHeading'), ds.records[0].title);
  assert.equal(await page.evaluate(() => document.activeElement.id), 'edNoteEn');
  assert.equal(await page.isVisible('#editDrawer'), true);
  assert.equal(await page.inputValue('#edNoteEn'), 'unsaved');
});

test('catalog drives list, history, same-member filters, coverage and distinct jumps', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  ds.records.forEach(r => { delete r.issue_relations; });
  ds.records[2].cat = 'ENHANCEMENT';
  ds.records[1].subsystem = 'logical_rewrite';
  ds.records[0].prs = [{...openPr(5002), is_cherry_pick:true}];
  ds.records[0].has_any_open_pr = true;
  catalog.groups.push({key:'history', issues:[901,902], reason:'Archive only'});
  catalog.members[902] = {state:'recheck', title:'Recheck target'};
  const page = await openClusters(t, 'lang=zh-CN&view=clusters&cluster=' + auto, {dataset: ds, catalog});
  const detail = page.locator('#clusterDetailPane');
  assert.match(await detail.innerText(), /2 个活跃 Bug · 3 个其他成员/);
  assert.match(await detail.innerText(), /主干 PR 1\/2/);
  assert.match(await detail.innerText(), /#5002/);
  assert.match(await detail.innerText(), /待复查/);
  await page.click('[data-only-gaps]');
  assert.equal(await page.locator('#tbody [data-edit-issue]').count(), 1);
  assert.equal(await page.locator('#tbody [data-edit-issue]').first().getAttribute('data-edit-issue'), '101');
  await page.goBack();
  await page.click('[data-filter-rel]:not([data-only-gaps])');
  assert.equal(await page.locator('#tbody [data-edit-issue]').count(), 3);
  await page.goBack();
  await page.selectOption('#clusterScopeSel', 'all');
  await page.click('[data-select-cluster="history"]');
  assert.equal(await detail.locator('[data-filter-rel]').count(), 0);
  assert.match(await detail.innerText(), /覆盖不适用/);
  await page.click('#clQuickZeroPr');
  assert.equal(await page.locator('[data-select-cluster="history"]').count(), 0);
});

test('public stream and subsystem counts use the same overlapping groups and mainline gaps', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  ds.records[2].subsystem = 'logical_rewrite';
  Object.assign(ds.records[5], {has_open_pr:false, prs:[]});
  // Public responses contain only groups with fully visible membership.
  catalog.groups[0].issues = [101, 102, 103];
  const page = await openReport(t, ds, 'lang=en&view=clusters', [], {permissions: {}});
  assert.equal(await page.locator('.cl-stream-item').count(), 3);
  assert.match(await page.innerText('#pageSub'), /6 active bugs · 5 without/);
  await page.click('.cl-status-strip summary');
  const sub = page.locator('[data-cl-sub="logical_rewrite"]');
  assert.match(await sub.innerText(), /2 groups/);
  await sub.click();
  assert.equal(await page.locator('.cl-stream-item').count(), 2);
  await page.click('#clQuickHigh');
  assert.equal(await page.locator('.cl-stream-item').count(), 0);
  await page.click('#emptyResetClustersBtn');
  await page.click('[data-cl-quick="gap"]');
  assert.equal(await page.locator('.cl-stream-item').count(), 3);
  await page.click('#clQuickZeroPr');
  assert.equal(await page.locator('.cl-stream-item').count(), 1);
  await page.reload();
  assert.equal(await page.locator('.cl-stream-item').count(), 1);
  await page.fill('#clusterQ', '#102');
  await page.waitForSelector('#searchAllClusters');
  await page.click('#searchAllClusters');
  assert.equal(await page.locator('.cl-stream-item').count(), 2);
});

test('desktop preview is local, explicit navigation and overlap survive browser history', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  assert.equal(new URL(page.url()).searchParams.has('cluster'), false);
  await page.click('[data-select-cluster="' + auto + '"]');
  await page.click('[data-hop-cluster="' + hist + '"]');
  assert.equal(new URL(page.url()).searchParams.get('cluster'), hist);
  await page.goBack();
  assert.equal(await page.getAttribute(selected,'data-select-cluster'), auto);
  await page.goForward();
  assert.equal(await page.getAttribute(selected,'data-select-cluster'), hist);
  await page.fill('#clusterQ', 'nothing matches');
  await page.waitForSelector('#clusterEmpty');
  assert.equal(await page.textContent('#clusterDetailPane'), '');
  assert.equal(new URL(page.url()).searchParams.has('cluster'), false);
});

test('mobile list, detail, direct links and back preserve query, cursor and scroll', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  const page = await openClusters(t, 'lang=en', {dataset: ds, catalog});
  await page.setViewportSize({width:390,height:640});
  await page.goto('https://triage.test/?view=clusters&lang=en&cq=stats');
  await page.reload();
  assert.equal(await page.isVisible('#clusterDetailPane'), false);
  await page.click('[data-select-cluster="' + hist + '"]');
  assert.equal(await page.isVisible('#clusterStreamList'), false);
  await page.reload();
  assert.equal(await page.isVisible('#clusterDetailPane'), true);
  await page.click('[data-cl-back]');
  await page.waitForSelector('#clusterStreamList');
  assert.equal(await page.inputValue('#clusterQ'), 'stats');
  assert.equal(new URL(page.url()).searchParams.has('cluster'), false);
  await page.reload();
  assert.equal(await page.isVisible('#clusterDetailPane'), false);
  await page.goto('https://triage.test/?view=clusters&lang=en&cq=partitioned&cluster=' + hist);
  assert.equal(await page.isVisible('.cl-dos-outside'), true);
  await page.click('[data-show-in-stream]');
  assert.equal(await page.isVisible('#clusterStreamList'), true);
  assert.equal(await page.inputValue('#clusterQ'), '');
  assert.equal(await page.getAttribute('.cl-stream-item:focus', 'data-select-cluster'), hist);
  await page.goto('https://triage.test/?view=clusters&lang=en&cluster=hidden-record');
  assert.equal(await page.isVisible('#clusterNotice'), true);
  assert.equal(new URL(page.url()).searchParams.has('cluster'), false);
});

test('one keyboard stop, sticky header clearance and long titles at narrow widths', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  const groups = Array.from({length:36}, (_,i) => ({key:'a'.repeat(68)+'-'+i, issues:[101,102],reason:'b'.repeat(420)}));
  catalog.groups = groups;
  const page = await openClusters(t, 'lang=en&view=clusters', {dataset: ds, catalog});
  const rows = page.locator('.cl-stream-item');
  await rows.nth(20).focus();
  for (let i=0;i<9;i++) await page.keyboard.press('ArrowUp');
  assert.equal(await page.locator('.cl-stream-item[tabindex="0"]').count(),1);
  assert.ok(await page.evaluate(()=>document.activeElement.getBoundingClientRect().top >= document.querySelector('header').getBoundingClientRect().bottom));
  await page.keyboard.press('Tab');
  assert.equal(await page.evaluate(()=>document.activeElement.closest('#clusterDetailPane')?.id),'clusterDetailPane');
  assert.equal(new URL(page.url()).searchParams.has('cluster'), false);
  await page.setViewportSize({width:390, height:750});
  await page.waitForSelector('#clusterDetailPane', {state:'hidden'});
  await page.locator('.cl-stream-item[tabindex="0"]').press('Enter');
  for (const width of [320,390,1024,1280]) {
    await page.setViewportSize({width,height:750});
    await page.waitForSelector('#clusterDetailPane');
    assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth <= innerWidth), 'overflow at '+width);
  }
});

test('canceling cluster navigation preserves editor, failed save stays visible in the only modal', async t => {
  const page = await openClusters(t, 'lang=en');
  await page.route('**/api/issues/101/triage', r=>r.fulfill({status:400,json:{error:'saving failed'}}));
  await page.click('#tbody [data-edit-issue="101"]');
  await page.fill('#edNoteEn','change');
  page.once('dialog', d=>d.dismiss());
  await page.click('#editIssueRelations [data-open-cluster]');
  assert.equal(await page.inputValue('#edNoteEn'),'change');
  page.once('dialog', d=>d.accept());
  await page.click('#editIssueRelations [data-open-cluster]');
  assert.equal(await page.locator('dialog[open]').count(), 0);
  await page.click('#clusterDetailPane .cl-mem-row [data-edit-issue="101"]');
  await page.fill('#edNoteEn','new draft');
  await page.click('#saveOverrideBtn');
  await page.waitForSelector('#editDrawer #toastBox:not([hidden])');
  assert.match(await page.innerText('#toastBox'), /saving failed/);
  assert.equal(await page.inputValue('#edNoteEn'),'new draft');
  assert.equal(await page.locator('dialog[open]').count(),1);
});

async function openLongMobileList(t) {
  const groups = Array.from({length: 36}, (_, i) => ({key: 'group-' + i, issues: [101, 102], reason: 'Related'}));
  const page = await openClusters(t, 'lang=en&view=clusters', {dataset: makeClustersFixture().dataset, catalog: {groups, members: {}}});
  await page.setViewportSize({width: 390, height: 640});
  await page.waitForSelector('#clusterDetailPane', {state: 'hidden'});
  assert.equal(await page.locator(selected).count(), 0);
  assert.equal(await page.locator('.cl-stream-item[tabindex="0"]').count(), 1);
  return page;
}

test('manual scrolling supersedes the old list cursor on Back and reload', async t => {
  const page = await openLongMobileList(t);
  await page.locator('.cl-stream-item').nth(20).click();
  await page.click('[data-cl-back]');
  await page.waitForSelector('.cl-stream-item:focus');
  await page.evaluate(() => scrollTo(0, 0));
  await page.click('#tabIssuesBtn');
  await page.goBack();
  for (const reload of [false, true]) {
    if (reload) await page.reload();
    assert.equal(await page.evaluate(() => scrollY), 0);
    assert.equal(await page.locator('.cl-stream-item:focus').count(), 0);
    assert.equal(await page.locator('.cl-stream-item').nth(20).getAttribute('tabindex'), '0');
  }
});

test('return from a mobile detail restores the clicked row deep in the results', async t => {
  const page = await openLongMobileList(t);
  const row = page.locator('.cl-stream-item').nth(20);
  const key = await row.getAttribute('data-select-cluster');
  await row.evaluate(el => el.scrollIntoView({block: 'center'}));
  const y = await page.evaluate(() => window.scrollY);
  await row.click();
  await page.click('[data-cl-back]');
  await page.waitForSelector('.cl-stream-item:focus');
  assert.equal(await page.getAttribute('.cl-stream-item:focus', 'data-select-cluster'), key);
  assert.ok(Math.abs(await page.evaluate(() => window.scrollY) - y) < 3);
  await page.goForward();
  await page.waitForSelector('#clusterDetailPane');
  assert.equal(new URL(page.url()).searchParams.get('cluster'), key);
});

test('successful save replaces selected detail with the new authoritative empty catalog', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  const page = await openClusters(t, 'lang=en&view=clusters&cluster=' + auto, {dataset: ds, catalog});
  await page.route('**/api/issues/101/triage', r => r.fulfill({json: {
    dataset: ds, snapshot_revision: 2, relation_catalog: {groups: [], members: {}},
  }}));
  await page.click('#clusterDetailPane .cl-mem-row [data-edit-issue="101"]');
  await page.fill('#edNoteEn', 'updated');
  await page.click('#saveOverrideBtn');
  await page.waitForSelector('#emptyResetClustersBtn');
  assert.equal(await page.isVisible('#editDrawer'), false);
  assert.equal(new URL(page.url()).searchParams.has('cluster'), false);
  assert.equal(await page.locator('.cl-stream-item').count(), 0);
});

test('collapsed reason never leaves hidden references in the keyboard order', async t => {
  const {dataset: ds, catalog} = makeClustersFixture();
  catalog.groups[0].reason = 'Related issue '.repeat(26) + '#74555';
  const page = await openClusters(t, 'lang=en&view=clusters&cluster=' + auto, {dataset: ds, catalog});
  const ref = page.locator('.cl-reason-text a[href$="/74555"]');
  assert.equal(await ref.count(), 0);
  await page.click('[data-toggle-reason]');
  assert.equal(await ref.isVisible(), true);
  await page.click('[data-toggle-reason]');
  assert.equal(await ref.count(), 0);
});

test('keyboard preview preserves list and deep-link history until activation', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  const listURL = page.url();
  const currentKey = () => new URL(page.url()).searchParams.get('cluster');
  const rows = page.locator('.cl-stream-item');
  await rows.first().press('ArrowDown');
  const key = await rows.nth(1).getAttribute('data-select-cluster');
  assert.equal(page.url(), listURL);
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), key);
  await page.keyboard.press('Enter');
  assert.equal(currentKey(), key);
  await rows.nth(1).press('Enter');
  await page.goBack();
  assert.equal(page.url(), listURL);
  assert.equal(await page.getAttribute('.cl-stream-item:focus', 'data-select-cluster'), key);
  await page.goForward();
  await rows.nth(1).press('ArrowUp');
  assert.equal(currentKey(), key);
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), auto);
  await page.keyboard.press('Enter');
  assert.equal(currentKey(), auto);
  await page.goBack();
  assert.equal(currentKey(), key);
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), key);
});

test('show in list keeps the target and compatible filters on desktop', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters&cq=partitioned&csub=statistics&cq_high=1&cluster=' + hist);
  await page.click('[data-show-in-stream]');
  assert.equal(await page.getAttribute(selected, 'data-select-cluster'), hist);
  assert.equal(await page.getAttribute('.cl-stream-item:focus', 'data-select-cluster'), hist);
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), hist);
  const params = new URL(page.url()).searchParams;
  assert.equal(params.get('cluster'), hist);
  assert.equal(params.get('csub'), 'statistics');
  assert.equal(params.get('cq_high'), '1');
  assert.equal(params.has('cq'), false);
  assert.equal(await page.inputValue('#clusterScopeSel'), 'multi_real');
  await page.reload();
  assert.equal(await page.getAttribute(selected, 'data-select-cluster'), hist);
});

test('cross-board navigation reveals the matching row and owns focus after editor close', async t => {
  const fixture = makeClustersFixture();
  for (let i = 0; i < 65; i++) {
    const group = {key: 'extra-' + i, issues: [201, 202], reason: 'Another pair'};
    fixture.catalog.groups.push(group);
    fixture.dataset.records.push(makeIssue({number: 500 + i}));
  }
  const page = await openClusters(t, 'lang=en', fixture);
  const issue = page.locator('#tbody [data-issue-row="101"]');
  for (const viaEditor of [false, true]) {
    if (viaEditor) await issue.locator('[data-edit-issue="101"]').click();
    const source = viaEditor ? page.locator('#editIssueRelations') : issue;
    await source.locator('[data-open-cluster="' + auto + '"]').click();
    assert.equal(await page.evaluate(() => document.activeElement.className), 'cl-dos-title');
    assert.equal(await page.getAttribute(selected, 'data-select-cluster'), auto);
    assert.ok(await page.locator(selected).evaluate(el => {
      const rect = el.getBoundingClientRect();
      return rect.top >= document.querySelector('header').getBoundingClientRect().bottom && rect.bottom <= innerHeight;
    }));
    await page.goBack();
    await issue.waitFor();
  }
});

test('draft backport without PR status is marked CP and remains a mainline gap', async t => {
  const fixture = makeClustersFixture();
  const [missing, covered] = fixture.dataset.records;
  missing.prs = [{...openPr(5100), state: 'DRAFT', is_cherry_pick: true}];
  missing.has_any_open_pr = true;
  covered.prs[0].state = 'DRAFT';
  const page = await openClusters(t, 'lang=en&view=clusters&cluster=' + auto, fixture);
  const detail = page.locator('#clusterDetailPane');
  assert.match(await detail.innerText(), /Mainline PRs 1\/3/);
  assert.match(await detail.innerText(), /#5100 · CP · DRAFT/);
  assert.match(await detail.innerText(), /#5001 · DRAFT/);
  await detail.locator('[data-only-gaps]').click();
  assert.equal(await page.locator('#tbody [data-issue-row="101"]').count(), 1);
  assert.equal(await page.locator('#tbody [data-issue-row="102"]').count(), 0);
});

test('pending search cannot repaint another tab or invalidate a restored deep link', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters&cq=partitioned&cluster=' + hist);
  const deepLink = page.url();
  await page.clock.install({time: new Date('2026-06-01T00:00:00Z')});
  await page.clock.pauseAt(new Date('2026-06-01T00:01:00Z'));
  await page.click('[data-select-cluster="' + auto + '"]');
  await page.fill('#clusterQ', 'nothing');
  await page.goBack();
  await page.clock.runFor(200);
  assert.equal(page.url(), deepLink);
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), hist);
  assert.equal(await page.isVisible('.cl-dos-outside'), true);
  await page.fill('#clusterQ', 'nothing');
  await page.click('#tabIssuesBtn');
  await page.clock.runFor(200);
  assert.match(await page.innerText('#pageSub'), /canonical issues/);
});

test('a jump from a preview returns to its source, both with and without an explicit selection', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  const rows = page.locator('.cl-stream-item');
  for (const opened of [false, true]) {
    if (opened) await rows.first().click();
    const source = page.url();
    await rows.first().press('ArrowDown');
    assert.equal(await page.getAttribute(selected, 'data-select-cluster'), hist);
    if (opened) await page.click('#clusterDetailPane [data-filter-rel]:not([data-only-gaps])');
    else await page.click('[data-hop-cluster="' + auto + '"]');
    await page.goBack();
    assert.equal(page.url(), source);
    assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), hist);
    assert.equal(await page.getAttribute(selected, 'data-select-cluster'), hist);
    assert.equal(await page.getAttribute('.cl-stream-item:focus', 'data-select-cluster'), hist);
  }
});

test('canceling Back and Forward keeps the draft and both neighboring pages intact', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  await page.click('[data-select-cluster="' + auto + '"]');
  await page.click('#clusterDetailPane [data-filter-rel]:not([data-only-gaps])');
  const issues = new URL(page.url());
  await page.goBack();
  await page.click('[data-lang-opt="zh-CN"]');
  const source = page.url();
  const length = await page.evaluate(() => history.length);
  await page.click('#clusterDetailPane .cl-mem-row [data-edit-issue="101"]');
  await page.fill('#edNoteEn', 'draft');
  for (const direction of ['goForward', 'goBack']) {
    page.once('dialog', dialog => dialog.dismiss());
    await page[direction]();
    await page.waitForURL(source);
    assert.equal(await page.evaluate(() => history.length), length);
    assert.equal(await page.inputValue('#edNoteEn'), 'draft');
    assert.equal(await page.isVisible('#editDrawer'), true);
    assert.equal(await page.evaluate(() => document.activeElement.id), 'edNoteEn');
  }
  await page.click('#cancelEditBtn');
  await page.goForward();
  issues.searchParams.set('lang', 'zh');
  await page.waitForURL(issues.href);
  await page.goBack();
  assert.equal(page.url(), source);
  await page.goBack();
  assert.equal(new URL(page.url()).searchParams.has('cluster'), false);
});

test('saving from a cluster restores the member button across a snapshot redraw', async t => {
  const fixture = makeClustersFixture();
  fixture.catalog.groups[0].reason = 'See #12345 for context.';
  const rec = fixture.dataset.records[0];
  rec.number = 12345;
  fixture.catalog.groups[0].issues[0] = rec.number;
  const page = await openClusters(t, 'lang=en', fixture);
  await page.click('#tbody [data-open-cluster="' + auto + '"]');
  const member = '#clusterDetailPane .cl-mem-title-btn[data-edit-issue="12345"]';
  await page.click(member);
  await page.fill('#edNoteEn', 'updated');
  await page.route('**/api/issues/12345/triage', r => r.fulfill({json: {
    dataset: fixture.dataset, relation_catalog: fixture.catalog, snapshot_revision: 2,
  }}));
  await page.click('#saveOverrideBtn');
  await page.waitForSelector('#editDrawer', {state: 'hidden'});
  assert.equal(await page.locator(member + ':focus').count(), 1);
});

test('saving after the default preview changes returns focus to the list, not a shared member', async t => {
  const fixture = makeClustersFixture();
  const page = await openClusters(t, 'lang=en&view=clusters', fixture);
  const member = '#clusterDetailPane .cl-mem-title-btn[data-edit-issue="102"]';
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), auto);
  await page.click(member);
  await page.fill('#edNoteEn', 'updated');
  // Only the shared member remains a bug in the original group.
  fixture.dataset.records[0].cat = fixture.dataset.records[2].cat = 'ENHANCEMENT';
  await page.route('**/api/issues/102/triage', r => r.fulfill({json: {
    dataset: fixture.dataset, relation_catalog: fixture.catalog, snapshot_revision: 2,
  }}));
  await page.click('#saveOverrideBtn');
  await page.waitForSelector('#editDrawer', {state: 'hidden'});
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), hist);
  assert.equal(await page.isVisible(member), true);
  assert.equal(await page.locator('.cl-stream-item[tabindex="0"]:focus').count(), 1);
});

test('Back restores the originating member when several members share a PR or group', async t => {
  const fixture = makeClustersFixture();
  fixture.dataset.records[0].prs = [openPr(5001)];
  fixture.dataset.records[0].has_open_pr = true;
  fixture.catalog.groups[1].issues.push(101);
  const page = await openClusters(t, 'lang=en&view=clusters&cluster=' + auto, fixture);
  await page.setViewportSize({width: 390, height: 620});
  for (const selector of ['[data-jump-pr="#5001"]', '[data-hop-cluster="' + hist + '"]']) {
    const buttons = page.locator('#clusterDetailPane ' + selector);
    assert.equal(await buttons.count(), 2);
    await buttons.last().click();
    await page.goBack();
    assert.equal(await buttons.last().evaluate(el => el === document.activeElement), true);
  }
});

test('browser Back follows the edited list while Return uses the detail query', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters&cq=stats');
  await page.setViewportSize({width: 390, height: 640});
  await page.click('[data-select-cluster="' + hist + '"]');
  await page.goBack();
  await page.fill('#clusterQ', 'partitioned');
  await page.waitForURL(/cq=partitioned/);
  await page.goForward();
  await page.goBack();
  assert.equal(await page.inputValue('#clusterQ'), 'partitioned');
  await page.goForward();
  await page.click('[data-cl-back]');
  await page.waitForSelector('#clusterStreamList');
  assert.equal(await page.inputValue('#clusterQ'), 'stats');
  assert.equal(await page.getAttribute('.cl-stream-item:focus', 'data-select-cluster'), hist);
});

test('Forward after reloading another entry restores the explicit route', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters&cq=stats');
  await page.click('[data-select-cluster="' + auto + '"]');
  await page.locator('.cl-stream-item').first().press('ArrowDown');
  assert.equal(await page.getAttribute(selected, 'data-select-cluster'), hist);
  await page.click('#clusterDetailPane [data-filter-rel]:not([data-only-gaps])');
  await page.goBack();
  await page.goBack();
  await page.reload();
  await page.goForward();
  assert.equal(await page.inputValue('#clusterQ'), 'stats');
  assert.equal(new URL(page.url()).searchParams.get('cluster'), auto);
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), auto);
});

test('return to results uses the current filters after desktop detail becomes mobile', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  await page.click('[data-select-cluster="' + auto + '"]');
  await page.fill('#clusterQ', 'partitioned');
  await page.waitForURL(/cq=partitioned/);
  await page.setViewportSize({width: 390, height: 844});
  await page.click('[data-cl-back]');
  await page.waitForSelector('#clusterStreamList');
  assert.equal(await page.inputValue('#clusterQ'), 'partitioned');
  assert.equal(await page.locator('.cl-stream-item').count(), 1);
  assert.equal(await page.getAttribute('.cl-stream-item:focus', 'data-select-cluster'), auto);
  assert.equal(new URL(page.url()).searchParams.has('cluster'), false);
});

test('English scope distinguishes an active bug from an active enhancement', async t => {
  const fixture = makeClustersFixture();
  fixture.dataset.records[4].cat = fixture.dataset.records[5].cat = 'ENHANCEMENT';
  const page = await openClusters(t, 'lang=en&view=clusters', fixture);
  await page.selectOption('#clusterScopeSel', 'any_real');
  assert.match(await page.innerText('#clusterScopeSel option:checked'), /active bug/i);
  assert.equal(await page.locator('.cl-stream-item').count(), 2);
  await page.selectOption('#clusterScopeSel', 'all');
  assert.equal(await page.locator('.cl-stream-item').count(), 3);
});

test('returning from Issues restores a scrolled mobile detail and its action', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  await page.setViewportSize({width: 390, height: 480});
  await page.click('[data-select-cluster="' + auto + '"]');
  const button = page.locator('#clusterDetailPane [data-only-gaps]');
  await button.scrollIntoViewIfNeeded();
  const before = await page.evaluate(() => scrollY);
  assert.ok(before > 0);
  await button.click();
  await page.waitForSelector('#viewIssuesSection');
  await page.goBack();
  await button.waitFor();
  assert.ok(Math.abs(await page.evaluate(() => scrollY) - before) < 3);
  assert.equal(await button.evaluate(el => document.activeElement === el), true);
});

test('native traversal restores the last mobile reading position without leaking it into a new branch', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  await page.setViewportSize({width: 390, height: 480});
  await page.click('[data-select-cluster="' + auto + '"]');
  const action = page.locator('#clusterDetailPane [data-only-gaps]');
  await action.scrollIntoViewIfNeeded();
  const y = await page.evaluate(() => scrollY);
  assert.ok(y > 0);
  await page.goBack();
  await page.goForward();
  assert.ok(Math.abs(await page.evaluate(() => scrollY) - y) < 3);
  await page.goBack();
  await page.click('[data-select-cluster="' + hist + '"]');
  assert.equal(await page.evaluate(() => scrollY), 0);
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), hist);
  await page.goForward();
  assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), hist);
});

test('reload resumes the current reading without adding a history entry', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  await page.setViewportSize({width: 390, height: 480});
  await page.click('[data-select-cluster="' + auto + '"]');
  await page.locator('#clusterDetailPane [data-only-gaps]').scrollIntoViewIfNeeded();
  const before = await page.evaluate(() => ({y: scrollY, length: history.length}));
  assert.ok(before.y > 0);
  await page.reload();
  const after = await page.evaluate(() => ({y: scrollY, length: history.length}));
  assert.ok(Math.abs(after.y - before.y) < 3);
  assert.equal(after.length, before.length);
  await page.goBack();
  assert.equal(await page.isVisible('#clusterStreamList'), true);
});

test('latest preview supersedes the earlier push position on repeated Back and Forward', async t => {
  const page = await openClusters(t, 'lang=en&view=clusters');
  const rows = page.locator('.cl-stream-item');
  await rows.first().click();
  await rows.first().press('ArrowDown');
  await page.click('#clusterDetailPane [data-filter-rel]:not([data-only-gaps])');
  await page.goBack();
  assert.equal(await page.getAttribute(selected, 'data-select-cluster'), hist);
  for (const key of ['End', 'Home', 'End']) {
    await page.keyboard.press(key);
    const preview = await page.getAttribute(selected, 'data-select-cluster');
    await page.goBack();
    assert.equal(await page.evaluate(() => new URL(location.href).searchParams.has('cluster')), false);
    await page.goForward();
    assert.equal(await page.evaluate(() => new URL(location.href).searchParams.get('cluster')), auto);
    assert.equal(await page.getAttribute('#clusterDetailPane', 'data-key'), preview);
    assert.equal(await page.getAttribute('.cl-stream-item:focus', 'data-select-cluster'), preview);
  }
});

test('locale preference survives traversal and agrees with the share link after reload', async t => {
  const page = await openClusters(t, 'lang=zh-CN&view=clusters');
  await page.click('[data-select-cluster="' + auto + '"]');
  await page.click('[data-lang-opt="en"]');
  await page.goBack();
  await page.waitForURL(url => url.searchParams.get('lang') === 'en' && !url.searchParams.has('cluster'));
  assert.equal(await page.innerText('#workspaceTitle'), 'Issue clusters');
  await page.reload();
  assert.equal(await page.innerText('#workspaceTitle'), 'Issue clusters');
});

for (const scenario of ['unchanged', 'updated', 'reference', 'removed']) {
  const changed = scenario !== 'unchanged';
  const reference = scenario === 'reference' || scenario === 'removed';
  test('relation strip refresh preserves draft and restores focus (' + scenario + ')', async t => {
    const fixture = makeClustersFixture();
    if (reference) {
      fixture.dataset.records[0].number = 12345;
      fixture.catalog.groups[0].issues[0] = 12345;
      for (const group of fixture.catalog.groups) group.reason = 'See #12345 now';
    }
    const page = await openClusters(t, 'lang=en', fixture, {permissions: {can_triage: true, can_sync: true}});
    let release;
    const wait = new Promise(resolve => { release = resolve; });
    await page.route('**/api/sync/prs', async route => {
      await wait;
      await route.fulfill({json: {snapshot_revision: 10, dataset: fixture.dataset, relation_catalog: fixture.catalog}});
    });
    await page.click('#syncDetails summary');
    await page.click('#syncPrsBtn');
    await page.click('#syncDetails summary');
    await page.click('#tbody [data-edit-issue="102"]');
    await page.fill('#edNoteEn', 'draft');
    const strip = page.locator('#editIssueRelations');
    await strip.locator('summary').click();
    const button = reference ? strip.locator('details [data-edit-issue="12345"]').first() : strip.locator('[data-open-cluster="' + hist + '"]');
    await button.focus();
    const original = await button.elementHandle();
    if (changed) {
      fixture.catalog.groups[1].reason = 'Updated evidence #12345';
      if (scenario === 'removed') fixture.catalog.groups[0].reason = 'No reference';
      fixture.catalog.groups.reverse();
    }
    release();
    await page.waitForSelector('#syncPrsBtn:enabled', {state: 'attached'});
    assert.equal(await strip.locator('details[open]').count(), 1);
    if (reference) {
      const target = scenario === 'removed' ? strip.locator('summary') : strip.locator('details [data-edit-issue="12345"]').last();
      assert.equal(await target.evaluate(el => el === document.activeElement), true);
    } else assert.equal(await button.evaluate(el => el === document.activeElement), true);
    if (changed) assert.match(await strip.innerText(), /Updated evidence/);
    else assert.equal(await original.evaluate(el => el.isConnected), true);
    assert.equal(await page.inputValue('#edNoteEn'), 'draft');
    page.once('dialog', dialog => dialog.accept());
    await strip.locator('.ed-rel-line [data-edit-issue="' + (reference ? 12345 : 101) + '"]').click();
    assert.equal(await strip.locator('details[open]').count(), 0);
  });
}
