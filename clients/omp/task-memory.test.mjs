import assert from 'node:assert/strict';
import { test } from 'node:test';
import { branchMemoryReader, registerMemorySleep, runTaskMemory } from './task-memory.mjs';

const entryType = 'foldport:task-memory';
const owner = 'owner';
const old = '2026-01-01T00:00:00.000Z';
const now = Date.parse('2026-02-01T00:00:00.000Z');
const evidence = 'fp_AAAAAAAAAAAAAAAAAAAAAA';
const record = (key, extra = {}) => ({ key, kind: 'decision', text: 'Use the local journal.', evidence, at: old, ...extra });

function journal(changes, enabled = true) {
  const entries = new Map();
  const handlers = new Map();
  let leaf, id = owner, tick;
  const manager = {
    getSessionId: () => id,
    getLeafEntry: () => entries.get(leaf),
    getEntry: key => entries.get(key),
  };
  const pi = {
    on: (event, handler) => handlers.set(event, handler),
    appendEntry(customType, data) {
      const key = String(entries.size + 1);
      entries.set(key, { id: key, parentId: leaf, type: 'custom', customType, data });
      leaf = key;
    },
  };
  const ctx = {
    agent: { kind: 'main' }, sessionManager: manager,
    isIdle: () => true, hasPendingMessages: () => false,
    setInterval(callback, interval) {
      assert.equal(interval, 3600000);
      tick = callback;
    },
  };
  pi.appendEntry(entryType, { owner, changes });
  registerMemorySleep(pi, { enabled, now: () => now });
  return {
    manager, ctx,
    start: () => handlers.get('session_start')?.({}, ctx),
    tick: () => tick?.(),
    move: (key, session = owner) => { leaf = key; id = session; },
    run: (action, args) => runTaskMemory(pi, { action, ...args }, manager, id),
  };
}

test('Memory Sleep is scoped and preserves validated evidence and exact archive provenance', async () => {
  const original = record('duplicate');
  const j = journal([
    original, record('retained'), record('different-evidence', { evidence: 'receipt 2' }),
    record('recent', { at: '2026-01-25T00:00:00.000Z' }),
    record('limit', { kind: 'constraint' }), record('limit-alias', { kind: 'constraint' }),
    record('unresolved', { kind: 'open' }), record('unresolved-alias', { kind: 'open' }),
    record('without-date', { at: undefined }),
  ]);
  j.start();
  j.tick();
  const active = ['retained', 'different-evidence', 'recent', 'limit', 'limit-alias', 'unresolved', 'unresolved-alias', 'without-date'];
  assert.deepEqual((await j.run('recall')).notes.map(n => n.key), active);
  assert.deepEqual((await j.run('recall')).archivedKeys, ['duplicate']);
  assert.match(branchMemoryReader()(j.manager, owner).header, new RegExp(`constraint:${evidence}`));
  const archived = await j.run('recall', { keys: ['duplicate'] });
  assert.deepEqual(archived.archived, [{ note: original, entry: '1', replacement: { key: 'retained', entry: '1' } }]);
  j.tick();
  assert.equal(j.manager.getLeafEntry().id, '2');

  j.move('1', 'other-owner');
  j.tick();
  assert.equal(j.manager.getLeafEntry().id, '1');
  assert.deepEqual((await j.run('recall')).notes, []);
  j.move('1');
  assert.deepEqual((await j.run('recall', { keys: ['duplicate'] })).notes, [original]);
  j.move('2');
  const { key, kind, text, evidence: originalEvidence } = archived.archived[0].note;
  await j.run('remember', { notes: [{ key, kind, text, evidence: originalEvidence }] });
  const restored = await j.run('recall', { keys: ['duplicate'] });
  assert.equal(restored.notes[0].evidence, evidence);
  assert.equal(restored.archived, undefined);

  j.move('2');
  assert.deepEqual((await j.run('forget', { keys: ['duplicate'] })).changed, ['duplicate']);
  assert.deepEqual((await j.run('recall', { keys: ['duplicate'] })).missing, ['duplicate']);
});

test('Memory Sleep timer requires opt-in and an idle main session', () => {
  const notes = [record('first'), record('second')];
  const disabled = journal(notes, false);
  disabled.start();
  disabled.tick();
  assert.equal(disabled.manager.getLeafEntry().id, '1');

  const j = journal(notes);
  j.ctx.agent.kind = 'worker';
  j.start();
  j.tick();
  assert.equal(j.manager.getLeafEntry().id, '1');
  j.ctx.agent.kind = 'main';
  j.start();
  j.ctx.isIdle = () => false;
  j.tick();
  assert.equal(j.manager.getLeafEntry().id, '1');
  j.ctx.isIdle = () => true;
  j.ctx.hasPendingMessages = () => true;
  j.tick();
  assert.equal(j.manager.getLeafEntry().id, '1');
  j.ctx.hasPendingMessages = () => false;
  j.tick();
  assert.equal(j.manager.getLeafEntry().id, '2');
});
