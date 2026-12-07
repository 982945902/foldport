import assert from 'node:assert/strict';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { registerHandoff, requestBranch } from './handoff.mjs';
import { runTaskCheckpoint } from './task-checkpoint.mjs';

const fold = { ref: 'fp_AAAAAAAAAAAAAAAAAAAAAA', text: 'A completed decision.' };
const timestamp = '2026-01-02T00:00:00.000Z';
const summary = { role: 'compactionSummary', summary: 'Native summary.', timestamp: Date.parse(timestamp) };
const messages = [summary, { role: 'user', content: 'Continue.' }];

function session() {
  const entries = new Map([
    ['tip', { type: 'message', id: 'tip' }],
    ['compact', { type: 'compaction', id: 'compact', parentId: 'tip', timestamp }],
    ['sibling', { type: 'message', id: 'sibling' }],
    ['other', { type: 'compaction', id: 'other', parentId: 'sibling', timestamp }],
  ]);
  let leaf = 'compact';
  let owner = 'omp-owner';
  const manager = {
    getLeafEntry: () => entries.get(leaf),
    getEntry: id => entries.get(id),
    getChildren: id => [...entries.values()].filter(entry => entry.parentId === id),
    getEntries: () => [...entries.values()],
    getSessionId: () => owner,
  };
  const ctx = { model: 'foldport', agent: { kind: 'main' }, sessionManager: manager };
  function install(sourceFor, { checkpointTool, cwd, jobs } = {}) {
    const handlers = new Map();
    const pi = {
      on: (event, fn) => handlers.set(event, fn),
      appendEntry(customType, data) {
        const id = `write-${entries.size}`;
        entries.set(id, { type: 'custom', id, parentId: leaf, customType, data });
        leaf = id;
      },
    };
    registerHandoff(pi, {
      isOurModel: model => model === 'foldport', sessionId: ({ sessionManager }) => sessionManager.getSessionId(),
      sourceFor, toolName: (_owner, name) => checkpointTool
        ? (name === 'foldport_task_checkpoint' ? checkpointTool : undefined)
        : (name === 'foldport_expand' ? 'foldport_expand_2' : undefined),
    });
    return {
      compact: () => handlers.get('session_compact')({ compactionEntry: entries.get(leaf) }, ctx),
      context: () => handlers.get('context')({ messages }, ctx),
      run: async (action, snapshot) => JSON.parse((await runTaskCheckpoint(pi, { action, snapshot }, undefined,
        { ...ctx, cwd, getAsyncJobSnapshot: () => jobs }, owner)).content[0].text),
    };
  }
  function addEntry(entry) {
    entries.set(entry.id, { parentId: leaf, ...entry });
    leaf = entry.id;
  }
  return { install, manager, addEntry, branch: id => { leaf = id; }, fork: id => { owner = id; } };
}

test('request lineage survives appends, compaction and branch switches', () => {
  const omp = session();
  assert.deepEqual(requestBranch(omp.manager), { tip: 'compact', boundary: 'compact', lineage: 'tip' });
  omp.addEntry({ type: 'message', id: 'main-tail' });
  assert.deepEqual(requestBranch(omp.manager), { tip: 'main-tail', boundary: 'compact', lineage: 'tip' });
  omp.branch('tip');
  omp.addEntry({ type: 'message', id: 'fork' });
  omp.addEntry({ type: 'reset_boundary', id: 'reset' });
  assert.deepEqual(requestBranch(omp.manager), { tip: 'reset', boundary: 'reset', lineage: 'fork' });
  omp.branch('fork');
  omp.addEntry({ type: 'message', id: 'nested-fork' });
  assert.deepEqual(requestBranch(omp.manager), { tip: 'nested-fork', lineage: 'nested-fork' });
  omp.branch('main-tail');
  assert.deepEqual(requestBranch(omp.manager), { tip: 'main-tail', boundary: 'compact', lineage: 'tip' });
  omp.branch('other');
  assert.deepEqual(requestBranch(omp.manager), { tip: 'other', boundary: 'other', lineage: 'sibling' });
  const { getChildren: _getChildren, ...legacyManager } = omp.manager;
  assert.deepEqual(requestBranch(legacyManager), { tip: 'other', boundary: 'other' });
});

test('the first request waits for the detached compact event and resume reads its journal entry', async () => {
  const omp = session();
  let resolveSource;
  const source = new Promise(resolve => { resolveSource = resolve; });
  const handler = omp.install(() => source);
  const committing = handler.compact();
  const first = handler.context();
  resolveSource({ tip: 'tip', folds: [fold, fold] });
  const result = await first;
  await committing;
  assert.deepEqual(result.messages[0], summary);
  assert.match(result.messages[1].content[0].text, /foldport_expand_2/);
  assert.equal(result.messages[1].content[0].text.split(fold.ref).length, 2);
  assert.deepEqual(result.messages[2], messages[1]);

  omp.branch('compact'); // The custom entry is present even when the leaf is the checkpoint itself.
  const resumed = omp.install(() => assert.fail('an existing handoff should be loaded from the OMP journal'));
  assert.deepEqual(await resumed.context(), result);
});

test('a sibling branch or forked conversation cannot use another source', async () => {
  const omp = session();
  const handler = omp.install(async owner => owner === 'omp-owner' ? { tip: 'tip', folds: [fold] } : undefined);
  assert.ok(await handler.context());
  omp.branch('other');
  assert.equal(await handler.context(), undefined);
  omp.fork('omp-fork');
  omp.branch('compact');
  assert.equal(await handler.context(), undefined);
  assert.equal(omp.manager.getEntries().filter(entry => entry.type === 'custom').length, 1);
});

test('a stage checkpoint survives compaction and resume, then reconciles stale paths and unknown jobs', async () => {
  const cwd = await mkdtemp(join(tmpdir(), 'foldport-checkpoint-'));
  try {
    await writeFile(join(cwd, 'gone.sh'), 'old script');
    await writeFile(join(cwd, 'replacement.sh'), 'replacement');
    const omp = session();
    omp.branch('tip');
    const options = { checkpointTool: 'foldport_task_checkpoint', cwd,
      jobs: { running: [], recent: [{ id: 'qa-load', status: 'completed' }] } };
    const endpoint = () => assert.fail('the local checkpoint does not require a gateway handoff');
    const stage = omp.install(endpoint, options);
    const paused = {
      goal: 'Complete the integration in the isolated sandbox', stage: 'load test', next: 'Wait for the load test receipt',
      paused: ['Integration dependencies passed. Resume after the load test exits.'],
      verified: { step: 'Dependencies ready', evidence: [fold.ref] }, constraints: 'Use the isolated sandbox only',
      paths: ['gone.sh', 'replacement.sh'], jobs: ['qa-load', 'qa-unconfirmed'],
    };
    await stage.run('save', paused);
    omp.addEntry({ type: 'compaction', id: 'new-compact', timestamp });

    const resumed = omp.install(endpoint, { ...options, cwd: '/' });
    const result = await resumed.context();
    const handoff = result.messages[1].content[0].text;
    assert.deepEqual(result.messages[0], summary);
    assert.deepEqual(result.messages[2], messages[1]);
    assert.match(handoff, /Dependencies ready/);
    assert.match(handoff, /isolated sandbox only/);
    assert.ok(handoff.includes(fold.ref));
    await rm(join(cwd, 'gone.sh'));
    const inspected = await resumed.run('inspect');
    assert.deepEqual(inspected.paths, [
      { path: join(cwd, 'gone.sh'), status: 'missing' }, { path: join(cwd, 'replacement.sh'), status: 'present' },
    ]);
    assert.deepEqual(inspected.jobs, [{ id: 'qa-load', status: 'completed' }, { id: 'qa-unconfirmed', status: 'unknown' }]);

    const prefix = JSON.stringify(result);
    await resumed.run('save', { ...paused, stage: 'integration', next: 'Verify the replacement script before use',
      verified: { step: 'Load test exited successfully', evidence: ['proc://qa-load'] }, paths: [join(cwd, 'replacement.sh')] });
    assert.equal(JSON.stringify(await resumed.context()), prefix);
    assert.equal(JSON.stringify(await omp.install(endpoint, options).context()), prefix);
    const live = await resumed.run('inspect');
    assert.equal(live.snapshot.stage, 'integration');
    assert.equal(live.snapshot.next, 'Verify the replacement script before use');
    assert.deepEqual(live.snapshot.verified.evidence, ['proc://qa-load']);

    omp.addEntry({ type: 'compaction', id: 'next-compact', timestamp });
    const next = await resumed.context();
    assert.match(next.messages[1].content[0].text, /Verify the replacement script before use/);
    assert.doesNotMatch(next.messages[1].content[0].text, /Wait for the load test receipt/);
    await resumed.run('clear');
    assert.equal(JSON.stringify(await resumed.context()), JSON.stringify(next));
    assert.equal((await resumed.run('inspect')).status, 'no_checkpoint');
    assert.equal(JSON.stringify(await omp.install(endpoint, options).context()), JSON.stringify(next));
    omp.addEntry({ type: 'compaction', id: 'after-clear', timestamp });
    assert.equal(await resumed.context(), undefined);
    await resumed.run('save', paused);
    assert.equal(await resumed.context(), undefined);
    assert.equal((await resumed.run('inspect')).snapshot.stage, 'load test');

    omp.branch('other');
    assert.equal(await resumed.context(), undefined);
    omp.branch('new-compact');
    omp.addEntry({ type: 'reset_boundary', id: 'reset' });
    assert.equal((await resumed.run('inspect')).status, 'no_checkpoint');
    omp.branch('new-compact');
    omp.fork('omp-fork');
    assert.equal((await resumed.run('inspect')).status, 'no_checkpoint');
    assert.equal(await resumed.context(), undefined);
  } finally {
    await rm(cwd, { recursive: true, force: true });
  }
});
