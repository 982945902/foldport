import assert from 'node:assert/strict';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { SessionManager } from '@oh-my-pi/pi-coding-agent/session/session-manager';
import { registerDurableQueue } from './durable-queue.mjs';

async function session(t) {
  const dir = await mkdtemp(join(tmpdir(), 'foldport-queue-'));
  const managers = [];
  t.after(async () => {
    for (const manager of managers.reverse()) await manager.close();
    await rm(dir, { recursive: true, force: true });
  });
  const manager = SessionManager.create(dir, dir);
  managers.push(manager);
  return { manager, dir, async reopen() {
    const opened = await SessionManager.open(manager.getSessionFile(), dir);
    managers.push(opened);
    return opened;
  } };
}

function extension(manager, submit = async () => {}) {
  const events = new Map();
  const notices = [];
  const sends = [];
  const commands = new Map();
  const ctx = { hasUI: true, agent: { kind: 'main' }, sessionManager: manager,
    ui: { notify: text => notices.push(text) } };
  registerDurableQueue({
    on: (name, handler) => events.set(name, handler),
    registerCommand: (name, command) => commands.set(name, command),
    appendEntry: (kind, data) => manager.appendCustomEntry(kind, data),
    async sendUserMessage(text, options) {
      sends.push([text, options]);
      await submit();
    },
  });
  const run = args => commands.get('durable-queue').handler(args, ctx);
  return { run, sends, notices, start: () => events.get('session_start')({}, ctx), async stage(args) {
    await run(args);
    return /^Queued ([\w-]+)\./.exec(notices.at(-1))[1];
  } };
}

test('recovers pending user prompts on restart without implicit submission', async t => {
  const { manager, reopen } = await session(t);
  const queue = extension(manager);
  const cancelled = await queue.stage('steer never submit');
  const pending = await queue.stage('follow-up one\ntwo');
  await queue.run(`cancel ${cancelled}`);
  assert.deepEqual(queue.sends, []);
  const recovered = extension(await reopen());
  recovered.start();
  assert.match(recovered.notices.at(-1), /1 pending and 0 uncertain/);
  assert.deepEqual(recovered.sends, []);
  await recovered.run(`resume ${cancelled}`);
  await recovered.run(`resume ${pending}`);
  await recovered.run(`resume ${pending}`);
  assert.deepEqual(recovered.sends, [['one\ntwo', { deliverAs: 'followUp', attribution: 'user' }]]);
});

test('an ambiguous submission is visible and its claim blocks concurrent or restarted dispatch', async t => {
  const { manager, reopen } = await session(t);
  const first = extension(manager, async () => { throw new Error('transport interrupted'); });
  const id = await first.stage('steer correct the active task');
  const second = extension(await reopen());
  await Promise.all([first.run(`resume ${id}`), second.run(`resume ${id}`)]);
  assert.deepEqual(first.sends, [['correct the active task', { deliverAs: 'steer', attribution: 'user' }]]);
  assert.deepEqual(second.sends, []);
  const recovered = extension(await reopen());
  recovered.start();
  assert.match(recovered.notices.at(-1), /0 pending and 1 uncertain/);
  await recovered.run(`resume ${id}`);
  assert.deepEqual(recovered.sends, []);
});

test('sibling branches, resets and copied sessions cannot dispatch an inherited item', async t => {
  const { manager, dir } = await session(t);
  const queue = extension(manager);
  const id = await queue.stage('steer original branch only');
  const shared = manager.getLeafId();
  const original = manager.appendCustomEntry('test-original', {});
  manager.branch(shared);
  manager.appendCustomEntry('test-sibling', {});
  await queue.run(`resume ${id}`);
  assert.deepEqual(queue.sends, []);
  manager.branch(original);
  await queue.run('list');
  assert.match(queue.notices.at(-1), new RegExp(id));
  const copy = await manager.persistCopy({ sessionDir: dir, suppressBreadcrumb: true });
  try {
    const copied = extension(copy);
    await copied.run(`resume ${id}`);
    assert.deepEqual(copied.sends, []);
  } finally {
    await copy.close();
  }
  manager.appendResetBoundary();
  await queue.run(`cancel ${id}`);
  assert.match(queue.notices.at(-1), /unavailable/);
});
