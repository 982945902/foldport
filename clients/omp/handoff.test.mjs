import assert from 'node:assert/strict';
import { test } from 'node:test';
import { registerHandoff } from './handoff.mjs';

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
    getEntries: () => [...entries.values()],
    getSessionId: () => owner,
  };
  const ctx = { model: 'foldport', sessionManager: manager };
  function install(sourceFor) {
    const handlers = new Map();
    registerHandoff({
      on: (event, fn) => handlers.set(event, fn),
      appendEntry(customType, data) {
        const id = `write-${entries.size}`;
        entries.set(id, { type: 'custom', id, parentId: leaf, customType, data });
        leaf = id;
      },
    }, {
      isOurModel: model => model === 'foldport', sessionId: ({ sessionManager }) => sessionManager.getSessionId(),
      sourceFor, expandTool: () => 'foldport_expand_2',
    });
    return {
      compact: () => handlers.get('session_compact')({ compactionEntry: entries.get(leaf) }, ctx),
      context: () => handlers.get('context')({ messages }, ctx),
    };
  }
  return { install, manager, branch: id => { leaf = id; }, fork: id => { owner = id; } };
}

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
