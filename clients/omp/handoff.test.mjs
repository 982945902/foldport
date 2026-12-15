import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { registerHandoff, requestBranch } from './handoff.mjs';
import { runTaskCheckpoint } from './task-checkpoint.mjs';
import { branchMemoryReader } from './task-memory.mjs';
import { registerAutoMemory } from './auto-memory.mjs';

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
  function install(sourceFor, { checkpointTool, expandTool, cwd, jobs, scoreMemory, readEvidence } = {}) {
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
      memoryFor: (scoreMemory || readEvidence) && branchMemoryReader(), scoreMemory, readEvidence,
      sourceFor, toolName: (_owner, name) => name === 'foldport_task_checkpoint' ? checkpointTool
        : name === 'foldport_expand' ? (expandTool ?? (!checkpointTool && 'foldport_expand_2')) : undefined,
    });
    const bindLearning = registerAutoMemory(pi, { isOurModel: model => model === 'foldport', remoteName: (_owner, name) => name });
    return {
      bindLearning,
      emit: (event, data, kind = 'main') => handlers.get(event)(data, { ...ctx, agent: { kind } }),
      compact: () => handlers.get('session_compact')({ compactionEntry: entries.get(leaf) }, ctx),
      context: (input = messages) => handlers.get('context')({ messages: input }, ctx),
      run: async (action, snapshot, args) => JSON.parse((await runTaskCheckpoint(pi, { action, snapshot, ...args }, undefined,
        { ...ctx, cwd, getAsyncJobSnapshot: () => jobs }, owner, scoreMemory)).content[0].text),
    };
  }
  function addEntry(entry) {
    entries.set(entry.id, { parentId: leaf, ...entry });
    leaf = entry.id;
  }
  return { install, manager, addEntry, branch: id => { leaf = id; }, fork: id => { owner = id; } };
}

function learningSession() {
  const omp = session();
  omp.branch('tip');
  const install = () => omp.install(undefined, { checkpointTool: 'foldport_task_checkpoint' });
  let handler = install();
  let sequence = 0;
  function turn(prompt, text, { reason = 'prompt', kind, stopReason = 'stop', userFields, tool, pause, detached, mismatch, receive } = {}) {
    const id = ++sequence;
    const user = { role: 'user', timestamp: id, content: prompt, ...userFields };
    const message = { role: 'assistant', timestamp: id, stopReason, content: [{ type: 'text', text }] };
    const { emit } = handler;
    emit('before_agent_start', { reason, prompt }, kind);
    omp.addEntry({ type: 'message', id: `user${id}`, message: user });
    emit('message_end', { message: user }, kind);
    if (receive) receive(handler.bindLearning, `user${id}`);
    if (tool) {
      emit('tool_result', { ...tool, toolCallId: `call${id}` }, kind);
      omp.addEntry({ type: 'message', id: `receipt${id}`, message: {
        role: 'toolResult', toolName: tool.toolName, toolCallId: `call${id}`, isError: tool.isError,
      } });
    }
    omp.addEntry({ type: 'message', id: `final${id}`, message });
    if (!detached) emit('turn_end', { message }, kind);
    const end = { messages: [user, mismatch ? { ...message, responseId: 'other' } : message] };
    emit('agent_end', { ...end, ...pause }, kind);
    return () => emit('agent_end', end, kind);
  }
  return { omp, turn, resume: () => { handler = install(); }, context: () => handler.context(),
    run: (action, args) => handler.run(action, undefined, args),
    notes: async keys => (await handler.run('recall', undefined, { keys })).notes };
}

test('semantic proposals use exact historical statements from distinct turns and survive compaction', async () => {
  const { omp, turn, notes, context, run, resume } = learningSession();
  const one = '延迟降下来后，queue_limit 在灰度环境定在了 512。';
  const two = '压测跑完以后，实际保留的是 512 这个 queue_limit 值。';
  const prefix = '记录𠮷。';
  const input = [{ role: 'user' }, { role: 'assistant', content: one }, { role: 'user' },
    { role: 'assistant', content: [{ type: 'output_text', text: prefix + two }] }];
  const second = 'fp_BBBBBBBBBBBBBBBBBBBBBB';
  function row(text, ref, item, start) {
    const span = s => [text.indexOf(s), text.indexOf(s) + s.length];
    return { kind: 'decision', ref, item, part: start ? 0 : -1, quote: [start, start + text.length],
      subject: span('queue_limit'), value: span('512'), digest: createHash('sha256').update(text).digest('hex').slice(0, 20) };
  }
  const a = row(one, fold.ref, 1, 0), b = row(two, second, 3, prefix.length);
  const receive = (rows, wire = input, stale = false) => (bind, tip) => {
    const accept = bind('omp-owner', { tip: stale ? 'sibling' : tip, lineage: 'tip' });
    accept(JSON.stringify(rows), wire);
  };
  for (const invalid of [receive([a, b], input, true), receive([a, b], input.map(m => ({ ...m, role: 'user' }))),
    receive([{ ...a, digest: 'wrong' }, { ...b, kind: 'constraint' }]), receive([{ ...a, quote: [0, 9999] }])]) {
    turn('Continue', 'OK', { receive: invalid });
  }
  turn('Aborted', 'Stopped', { stopReason: 'aborted', receive: receive([a, b]) });
  assert.deepEqual(await notes(), []);
  turn('Continue', 'OK', { receive: receive([a]) });
  assert.deepEqual(await notes(), []);
  resume();
  turn('Replay', 'OK', { receive: receive([{ ...b, ref: fold.ref }]) });
  assert.deepEqual(await notes(), []);
  turn('New evidence', 'OK', { receive: receive([b]) });
  const [note] = await notes(['auto.queue_limit']);
  assert.equal(note.via, 'semantic');
  assert.equal(note.text, two);
  assert.equal(note.evidence, second);
  assert.equal(note.corroboratedBy, fold.ref);
  omp.addEntry({ type: 'compaction', id: 'semantic-compact', timestamp });
  assert.ok((await context()).messages[1].content[0].text.includes(two));
  await run('forget', { keys: ['auto.queue_limit'] });
  turn('Another batch', 'OK', { receive: receive([a, b]) });
  assert.deepEqual(await notes(), []);
  omp.branch('tip');
  turn('Same source turn', 'OK', { receive: receive([a, b], [input[0], input[1], { role: 'developer' }, input[3]]) });
  assert.deepEqual(await notes(), []);
  omp.branch('tip');
  const conflicting = { ...b, kind: 'rejected', value: [0, 0], ref: 'fp_CCCCCCCCCCCCCCCCCCCCCC' };
  turn('Disagreement in one batch', 'OK', { receive: receive([a, b, conflicting]) });
  assert.deepEqual(await notes(), []);
  omp.branch('tip');
  turn('Two different sources together', 'OK', { receive: receive([a, b]) });
  assert.equal((await notes())[0].via, 'semantic');
  await run('remember', { notes: [{ key: 'queue_limit', kind: 'constraint', text: 'Keep 640' }] });
  turn('Old batch', 'OK', { receive: receive([a, b]) });
  assert.deepEqual(await notes(), [{ key: 'queue_limit', kind: 'constraint' }]);
});

test('two independent conclusions survive resume, conflict withdraws and a manual forget blocks relearning', async () => {
  const { omp, turn, resume, notes, run, context } = learningSession();
  const signal = branchMemoryReader();
  const header = () => signal(omp.manager, omp.manager.getSessionId())?.header;
  const replay = turn('Check the queue', 'Conclusion: queue_limit = 42.\nConclusion: queue_limit = 42.');
  replay();
  assert.deepEqual(await notes(), []);
  assert.equal(header(), undefined);
  assert.ok(!JSON.stringify(omp.manager.getLeafEntry().data).includes('queue_limit = 42'));
  resume();
  turn('Confirm the limit', '结论：queue_limit=42');
  const [fact] = await notes(['auto.queue_limit']);
  assert.equal(fact.via, 'repeat');
  assert.equal(fact.evidence, 'omp:final2');
  assert.equal(fact.corroboratedBy, 'final1');
  assert.match(header(), / decision$/);
  omp.addEntry({ type: 'compaction', id: 'first-compact', timestamp });
  assert.match((await context()).messages[1].content[0].text, /queue_limit=42/);
  const confirmed = header();
  turn('Check once more', 'Conclusion: queue_limit = 42.');
  assert.equal(header(), confirmed);
  assert.deepEqual(await notes(['auto.queue_limit']), [fact]);
  turn('Recheck', 'Conclusion: queue_limit=51');
  assert.deepEqual(await notes(), []);
  assert.equal(await context(), undefined);
  turn('Confirm again', 'Conclusion: queue_limit=51');
  assert.match((await notes(['auto.queue_limit']))[0].text, /51/);
  await run('forget', { keys: ['auto.queue_limit'] });
  turn('Check again', 'Conclusion: queue_limit=51');
  turn('Check again', 'Conclusion: queue_limit=51');
  assert.deepEqual(await notes(), []);
  omp.branch('first-compact');
  assert.match((await notes(['auto.queue_limit']))[0].text, /42/);
  omp.addEntry({ type: 'reset_boundary', id: 'clear' });
  turn('Check after clear', 'Conclusion: queue_limit=42');
  assert.deepEqual(await notes(), []);
});

test('a later user choice wins in one prompt and a second source preserves the original archive citation', async () => {
  const { turn, notes } = learningSession();
  turn('方案 Delta 已被否决，原因是乱序。\n现在采用 Delta，因为修复了排序。', '已更新');
  assert.equal((await notes(['auto.delta']))[0].kind, 'decision');
  const tool = { toolName: 'foldport_submit_summary', input: { summaries: [{ offer_id: 'o1', summary: 'Conclusion: format=lossless' }] },
    content: [{ type: 'text', text: JSON.stringify({ results: [{ offer_id: 'o1', ref: fold.ref }] }) }] };
  turn('Fold the test', 'Recorded', { tool });
  turn('Check the archival format', '结论：format = lossless.');
  const [format] = await notes(['auto.format']);
  assert.equal(format.evidence, fold.ref);
  assert.equal(format.via, 'repeat');
});

test('explicit decisions beat repeats, corrections supersede rejections and explicit notes never expire', async () => {
  const { omp, turn, notes, context, run } = learningSession();
  const finish = turn('我们放弃 Delta，因为队列乱序。', '已记录', { pause: { willContinue: true, awaitingAsyncWork: true } });
  assert.deepEqual(await notes(), []);
  finish();
  assert.deepEqual(await notes(), [{ key: 'auto.delta', kind: 'rejected', via: 'user' }]);
  turn('Why?', 'We selected Delta.');
  turn('Check again', 'We selected Delta.');
  assert.equal((await notes())[0].kind, 'rejected');
  turn('We selected Delta because order is preserved.', 'Updated');
  assert.equal((await notes())[0].kind, 'decision');
  await run('remember', { notes: [{ key: 'delta', kind: 'constraint', text: 'Keep Delta isolated.' }] });
  turn('We rejected Delta because it stalled.', 'Updated');
  assert.deepEqual(await notes(), [{ key: 'delta', kind: 'constraint' }]);
  turn('We rejected Gamma because it stalled.', 'Updated');
  omp.addEntry({ type: 'compaction', id: 'expiry', timestamp });
  const signal = branchMemoryReader();
  const header = () => signal(omp.manager, omp.manager.getSessionId())?.header;
  assert.match(header(), /rejected/);
  assert.match((await context()).messages[1].content[0].text, /Gamma/);
  const now = Date.now;
  try {
    Date.now = () => now() + 31 * 86400000;
    assert.doesNotMatch(header(), /rejected/);
    assert.deepEqual(await notes(), [{ key: 'delta', kind: 'constraint' }]);
    const text = (await context()).messages[1].content[0].text;
    assert.doesNotMatch(text, /Gamma/);
    assert.match(text, /Keep Delta isolated/);
  } finally {
    Date.now = now;
  }
});

test('a colloquial rejection needs a specific target and text-only completion needs an exact checked row', async () => {
  const { turn, notes } = learningSession();
  turn('先不用 Bun 了', 'OK');
  turn('不用 Bun 可以么', 'OK');
  turn('不用再帮我跑一次', 'OK');
  const receipt = { toolName: 'todo', input: { op: 'done', task: 'audit', message: 'The audit completed.', evidence: ['test:private'] },
    content: [{ type: 'text', text: '[x] audit worker (demo#unit)\n[/] audit (demo#check)' }] };
  turn('Run audit', 'OK', { tool: receipt });
  assert.deepEqual(await notes(), []);
  turn('那就不用 Bun 了，因为阻塞仍在。', 'OK');
  turn('Finish audit', 'OK', { tool: { ...receipt, input: { ...receipt.input, task: 'demo#unit' } } });
  assert.deepEqual((await notes()).map(n => n.kind), ['rejected', 'milestone']);
  assert.equal((await notes(['auto.bun']))[0].via, 'user');
});

test('only completed and evidenced work becomes a milestone, one fold cannot corroborate itself', async () => {
  const { turn, notes } = learningSession();
  const checkpoint = { toolName: 'foldport_task_checkpoint', input: { action: 'save', snapshot: {
    stage: 'QA', verified: { step: 'Index rebuilt', evidence: [fold.ref] },
  } }, content: [{ type: 'text', text: JSON.stringify({ status: 'saved', stage: 'QA' }) }] };
  const todo = { toolName: 'todo', input: { op: 'done', task: 'audit', message: 'Worker shutdown confirmed.', evidence: ['test:private command'] },
    details: { op: 'done', completedTasks: [{ content: 'audit' }] } };
  const submit = ref => ({ toolName: 'foldport_submit_summary', input: { summaries: [{ offer_id: 'o123', summary: 'Decision: format=lossless' }] },
    content: [{ type: 'text', text: JSON.stringify({ results: [{ offer_id: 'o123', ref }] }) }] });
  turn('Resume QA', 'Failed', { tool: { ...checkpoint, isError: true } });
  turn('Resume QA', 'Unchanged', { tool: { ...todo, details: { op: 'done' } } });
  assert.deepEqual(await notes(), []);
  turn('Resume QA', 'Done', { tool: checkpoint });
  turn('Finish audit', 'Done', { tool: todo });
  const index = await notes();
  assert.deepEqual(index.map(n => [n.kind, n.via]), [['milestone', 'checkpoint'], ['milestone', 'todo']]);
  const saved = await notes(index.map(n => n.key));
  assert.equal(saved[0].evidence, fold.ref);
  assert.equal(saved[1].evidence, 'omp:receipt4');
  assert.ok(!JSON.stringify(saved).includes('private command'));
  turn('Fold', 'Done', { tool: submit(fold.ref) });
  turn('Retry', 'Done', { tool: submit(fold.ref) });
  assert.deepEqual(await notes(['auto.format']), []);
  const second = 'fp_BBBBBBBBBBBBBBBBBBBBBB';
  turn('New source', 'Done', { tool: submit(second) });
  assert.equal((await notes(['auto.format']))[0].evidence, second);
});

test('no learning from interrupted, stale, injected or sensitive input and explicit capacity is reserved', async () => {
  const { turn, notes, run, omp } = learningSession();
  for (const options of [{ reason: 'revive' }, { kind: 'sub' }, { stopReason: 'aborted' }, { stopReason: 'length' },
    { userFields: { synthetic: true } }, { userFields: { attribution: 'agent' } }, { detached: true }, { mismatch: true }]) {
    turn('We rejected Alpha because it stalls.', 'Conclusion: route=stale', options);
  }
  turn('We rejected Alpha?\n```\nWe rejected Beta.\n```\n> We rejected Gamma.\nDecision: password=private\nDecision: use postgres://example\nDecision: token is private', 'No conclusion');
  assert.deepEqual(await notes(), []);
  for (let i = 0; i < 8; i++) turn(`We rejected trial${i} because it stalls.`, 'Acknowledged');
  assert.deepEqual((await notes()).map(n => n.key), [2, 3, 4, 5, 6, 7].map(i => `auto.trial${i}`));
  for (let i = 0; i < 24; i += 6) {
    await run('remember', { notes: Array.from({ length: 6 }, (_, j) => ({ key: `manual${i+j}`, kind: 'decision', text: `Manual decision ${i+j}` })) });
  }
  turn('We rejected Epsilon.', 'Acknowledged');
  assert.deepEqual((await notes()).map(n => n.key), Array.from({ length: 24 }, (_, i) => `manual${i}`));
  omp.fork('new-owner');
  assert.deepEqual(await notes(), []);
});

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

test('branch notes survive task completion, and updates undo stale handoffs on only the current branch', async () => {
  const omp = session();
  omp.branch('tip');
  const resume = () => omp.install(undefined, { checkpointTool: 'foldport_task_checkpoint_2' });
  const first = resume();
  const decision = { key: 'runtime', kind: 'decision', text: 'Use the first runtime.' };
  const milestone = { key: 'qa', kind: 'milestone', text: 'Verified the trace.', evidence: fold.ref };
  const args = { notes: [decision, milestone] };
  await first.run('save', { goal: 'Review', stage: 'Test', next: 'Check result' });
  assert.deepEqual(await first.run('remember', undefined, args), { status: 'remembered', changed: ['runtime', 'qa'], total: 2 });
  const tip = omp.manager.getLeafEntry();
  assert.deepEqual(await first.run('remember', undefined, args), { status: 'remembered', changed: [], total: 2 });
  assert.equal(omp.manager.getLeafEntry(), tip);
  await first.run('clear');
  omp.addEntry({ type: 'compaction', id: 'saved', timestamp });
  const client = resume();
  const text = async () => (await client.context()).messages[1].content[0].text;
  const initial = await text();
  assert.match(initial, /first runtime/);
  assert.match(initial, /foldport_task_checkpoint_2/);
  assert.ok(initial.includes(milestone.evidence));
  assert.equal((await client.run('inspect')).status, 'no_checkpoint');
  const changed = { ...decision, text: 'Use the second runtime.' };
  const edit = await client.run('remember', undefined, { notes: [changed, { key: 'new', kind: 'rejected', text: 'Defer the migration.' }] });
  assert.equal(edit.total, 3);
  assert.deepEqual(await client.run('forget', undefined, { keys: ['qa', 'missing'] }),
    { status: 'forgotten', changed: ['qa'], total: 2 });
  assert.match(await text(), /second runtime/);
  assert.doesNotMatch(await text(), /first runtime|Verified the trace|Defer the migration/);
  const updated = omp.manager.getLeafEntry().id;
  const live = await resume().run('recall', undefined, { keys: ['runtime', 'qa'] });
  assert.equal(live.notes[0].text, changed.text);
  assert.ok(Number.isFinite(Date.parse(live.notes[0].at)));
  assert.deepEqual(live.missing, ['qa']);
  omp.branch('saved');
  assert.equal(await text(), initial);
  await client.run('forget', undefined, { keys: ['runtime', 'qa'] });
  assert.equal(await client.context(), undefined);
  omp.branch(updated);
  omp.addEntry({ type: 'compaction', id: 'next', timestamp });
  assert.match(await text(), /Defer the migration/);
  assert.doesNotMatch(await text(), /Verified the trace/);
  omp.addEntry({ type: 'reset_boundary', id: 'cleared' });
  omp.addEntry({ type: 'compaction', id: 'empty', timestamp });
  assert.deepEqual((await client.run('recall')).notes, []);
  assert.equal(await client.context(), undefined);
  omp.branch('next');
  omp.fork('different-owner');
  assert.deepEqual((await client.run('recall')).notes, []);
  assert.equal(await client.context(), undefined);
});

test('consumed markers suppress exactly one fold without changing the archived handoff', async () => {
  const omp = session();
  const other = { ref: 'fp_BBBBBBBBBBBBBBBBBBBBBB', text: 'Pending evidence.' };
  const options = { checkpointTool: 'foldport_task_checkpoint', expandTool: 'foldport_expand' };
  const client = omp.install(async () => ({ tip: 'tip', folds: [fold, other] }), options);
  const before = await client.context();
  const consumed = { key: 'done', kind: 'consumed', text: 'Already used.', evidence: fold.ref };
  await client.run('remember', undefined, { notes: [consumed] });
  const restored = omp.install(() => assert.fail('must load from the saved handoff'), options);
  const filtered = (await restored.context()).messages[1].content[0].text;
  assert.ok(!filtered.includes(fold.ref));
  assert.ok(filtered.includes(other.ref));
  assert.doesNotMatch(filtered, /Already used/);
  const memory = branchMemoryReader();
  const hints = () => memory(omp.manager, omp.manager.getSessionId())?.header;
  const original = hints();
  assert.ok(original.endsWith(` consumed:${fold.ref}`));
  const pending = { key: 'investigation', kind: 'open', text: 'Retain diagnostic', evidence: fold.ref };
  await restored.run('remember', undefined, { notes: [pending] });
  const branch = omp.manager.getLeafEntry().id;
  assert.ok(hints().endsWith(` consumed:${fold.ref} open:${fold.ref}`));
  assert.ok((await restored.context()).messages[1].content[0].text.includes(fold.ref));
  await restored.run('remember', undefined, { notes: [{ ...pending, kind: 'decision', evidence: 'private/path' }] });
  const corrected = hints();
  assert.ok(corrected.endsWith(` consumed:${fold.ref} decision`));
  assert.doesNotMatch(corrected, /Retain|private|investigation/);
  omp.addEntry({ id: 'tool', type: 'message' });
  assert.equal(hints(), corrected);
  omp.addEntry({ id: 'clear', type: 'reset_boundary' });
  assert.equal(hints(), undefined);
  omp.branch(branch);
  assert.match(hints(), / open:fp_/);
  omp.fork('another-owner');
  assert.equal(hints(), undefined);
  omp.fork('omp-owner');
  await restored.run('forget', undefined, { keys: ['investigation'] });
  await restored.run('forget', undefined, { keys: ['done'] });
  assert.equal(hints(), undefined);
  assert.deepEqual(await restored.context(), before);
  assert.deepEqual(await client.context(), before);
});

test('bounded handoff preserves whole multilingual constraints and makes omitted keys retrievable', async () => {
  const omp = session();
  const handler = omp.install(undefined, { checkpointTool: 'foldport_task_checkpoint' });
  const remember = notes => handler.run('remember', undefined, { notes });
  const constraint = { key: 'scope', kind: 'constraint', text: '仅限隔离环境' };
  const notes = Array.from({ length: 23 }, (_, i) => ({ key: `n.${i}`, kind: 'decision', text: `${i}: ${'结论'.repeat(175)}` }));
  const all = [constraint, ...notes];
  for (let i = 0; i < all.length; i += 6) await remember(all.slice(i, i + 6));
  await assert.rejects(remember([{ ...constraint, key: 'extra' }]), /24 notes/);
  omp.addEntry({ type: 'compaction', id: 'full', timestamp });
  const raw = (await handler.context()).messages[1].content[0].text.split('\n').at(-1);
  assert.ok(Buffer.byteLength(raw) <= 3072);
  const view = JSON.parse(raw);
  assert.equal(view.notes[0].text, constraint.text);
  assert.equal(view.notes[1].text, notes.at(-1).text);
  assert.ok(view.otherKeys.includes('n.0'));
  assert.deepEqual(new Set([...view.notes.map(n => n.key), ...view.otherKeys]), new Set(all.map(n => n.key)));
  const receipt = await handler.run('recall', undefined, { keys: ['n.0', 'scope', 'absent'] });
  assert.deepEqual(receipt.notes.map(n => n.text), [notes[0].text, constraint.text]);
  assert.deepEqual(receipt.missing, ['absent']);
  assert.deepEqual((await handler.run('recall')).notes, all.map(({ key, kind }) => ({ key, kind })));

  const project = async (...tail) => (await handler.context([summary, ...tail])).messages[1].content[0].text.split('\n').at(-1);
  const ask = { role: 'user', content: [{ type: 'text', text: '核对 n.0.' }, { type: 'text', text: '和 n.3' }] };
  const background = [{ role: 'toolResult', content: 'n.2' }, { role: 'user', attribution: 'agent', content: 'n.6' },
    { role: 'user', synthetic: true, content: 'n.7' }, { role: 'user', customType: 'jev-harness', content: 'n.8' }];
  const selected = await project(ask, ...background);
  assert.ok(Buffer.byteLength(selected) <= 3072);
  assert.deepEqual(JSON.parse(selected).notes.map(n => n.key), ['scope', 'n.3', 'n.0']);
  assert.equal(await project(ask), selected);
  assert.equal(await project({ role: 'user', content: 'Show n.0' }), await project({ role: 'user', content: 'n.0。' }));
  assert.equal(await project(ask, { role: 'user', content: 'n.01 n.0-extra prefix.n.0 N.0' }, ...background), raw);
  assert.equal(await project(...background), raw);
  assert.equal(await project({ role: 'user', content: 'n.21' }), raw);
});

test('invalid note batches cannot change active constraints or complete a milestone without evidence', async () => {
  const omp = session();
  const client = omp.install(undefined, { checkpointTool: 'foldport_task_checkpoint' });
  const remember = notes => client.run('remember', undefined, { notes });
  const first = { key: 'env', kind: 'constraint', text: 'Offline only' };
  await remember([first]);
  const change = { ...first, text: 'Change scope' };
  await assert.rejects(remember([change, { key: 'qa', kind: 'milestone', text: 'Passed' }]), /evidence/);
  await assert.rejects(remember([change, { key: 'ref', kind: 'consumed', text: 'Read', evidence: 'fp_short' }]), /exact fp_/);
  await assert.rejects(remember([change, change]), /distinct/);
  await assert.rejects(remember(Array.from({ length: 7 }, (_, i) => ({ ...first, key: `k${i}` }))), /distinct/);
  await assert.rejects(remember([change, ...['a', 'b', 'c'].map(key => ({ ...first, key, text: '界'.repeat(384) }))]), /budget/);
  await assert.rejects(client.run('forget'), /keys/);
  await assert.rejects(client.run('clear', undefined, { keys: [first.key] }), /Use snapshot/);
  const result = await client.run('recall', undefined, { keys: ['env', 'a', 'qa'] });
  assert.deepEqual(result.missing, ['a', 'qa']);
  assert.equal(result.notes[0].text, first.text);
});

test('recall selects evidence before and after compact, once per question, with no journal writes', async () => {
  const omp = session();
  omp.branch('tip');
  const scored = [];
  const client = omp.install(undefined, { checkpointTool: 'branch_checkpoint', scoreMemory: async (owner, query, passages) => {
    scored.push({ owner, query, passages });
    return passages.map(text => query.includes('先后') && text.includes('Atlas') ? 0.95 : 0.02);
  } });
  const remember = notes => client.run('remember', undefined, { notes });
  const atlas = { key: 'engine', kind: 'rejected', text: 'Atlas reordered writes.', evidence: fold.ref };
  const noise = { key: 'other', kind: 'decision', text: 'Another runtime.' };
  await remember([atlas, noise, { key: 'hidden', kind: 'consumed', text: 'Finished', evidence: 'fp_BBBBBBBBBBBBBBBBBBBBBB' }]);
  const user = { role: 'user', timestamp: 42, content: [{ type: 'text', text: '哪种实现破坏了先后次序？' }] };
  const leaf = omp.manager.getLeafEntry();
  const [first, duplicate] = await Promise.all([client.context([user]), client.context([user])]);
  assert.deepEqual(first, duplicate);
  const [entry, original] = first.messages;
  assert.equal(original, user);
  assert.equal(entry.attribution, 'agent');
  const data = JSON.parse(entry.content[0].text.split('\n').at(-1));
  assert.deepEqual(data.notes.map(n => [n.text, n.evidence]), [[atlas.text, atlas.evidence]]);
  assert.deepEqual(scored, [{ owner: 'omp-owner', query: user.content[0].text, passages: ['decision: Another runtime.', 'rejected: Atlas reordered writes.'] }]);
  assert.equal(omp.manager.getLeafEntry(), leaf);
  const tool = { role: 'toolResult', content: 'other' };
  omp.addEntry({ type: 'message', id: 'tool', message: tool });
  assert.deepEqual((await client.context([...first.messages, tool])).messages, [...first.messages, tool]);
  assert.equal(scored.length, 1);
  const next = { role: 'user', timestamp: 43, content: 'Check writes on a different system.' };
  const continued = await client.context([user, tool, next]);
  assert.deepEqual(continued.messages, [...first.messages, tool, next]);
  assert.equal(await client.context([{ role: 'user', content: 'engine', attribution: 'agent' }, tool]), undefined);
  assert.equal(await client.emit('context', { messages: [user] }, 'task'), undefined);
  assert.equal(scored.length, 2);
  assert.equal(await client.context([{ role: 'user', content: '当时为什么放弃 Docker？' }]), undefined);
  assert.match(JSON.stringify(await client.context([{ role: 'user', content: '上次 Atlas 发生了什么？' }])), /Atlas/);
  assert.equal(scored.length, 2);
  omp.addEntry({ type: 'compaction', id: 'again', timestamp });
  await remember([{ key: 'scope', kind: 'constraint', text: 'Sandbox only.' }]);
  const restored = await client.context([summary, user]);
  assert.equal(restored.messages[0], summary);
  assert.equal(restored.messages.at(-1), user);
  assert.deepEqual(JSON.parse(restored.messages[1].content[0].text.split('\n').at(-1)).notes.map(n => n.key), ['scope', 'engine']);
  const ask = query => client.run('recall', undefined, { query });
  assert.equal((await ask('之前谁破坏了先后顺序')).notes[0].text, atlas.text);
  assert.deepEqual((await ask('另一个问题')).notes, []);
  const count = scored.length;
  assert.equal((await ask(fold.ref)).notes[0].key, atlas.key);
  await assert.rejects(client.run('recall', undefined, { query: 'why', keys: ['scope'] }), /query/);
  await assert.rejects(ask(' '), /query/);
  await assert.rejects(client.run('forget', undefined, { query: 'why' }), /query/);
  assert.equal(scored.length, count);
});

test('notes stay at their original questions until an edit, withdrawal or fork', async () => {
  const omp = session();
  omp.branch('tip');
  const client = omp.install(undefined, { checkpointTool: 'checkpoint', readEvidence: async () => [] });
  const question = (timestamp, content) => ({ role: 'user', timestamp, content });
  const one = question(1, 'atlas');
  const two = question(2, 'echo');
  const three = question(3, 'echo');
  const remember = text => client.run('remember', undefined, { notes: [
    { key: 'atlas', kind: 'decision', text }, { key: 'echo', kind: 'decision', text: 'Echo is local.' },
  ] });
  await remember('Atlas uses FIFO.');
  const first = await client.context([one]);
  const second = await client.context([one, two]);
  assert.deepEqual(second.messages.slice(0, 2), first.messages);
  assert.match(second.messages[2].content[0].text, /Echo is local/);
  assert.deepEqual((await client.context([...second.messages, three])).messages, [...second.messages, three]);
  const edited = await client.context([question(1, 'unrelated'), two, three]);
  assert.doesNotMatch(JSON.stringify(edited), /Atlas uses FIFO/);
  await remember('Atlas preserves order.');
  const corrected = await client.context([...second.messages, question(4, 'atlas')]);
  assert.doesNotMatch(JSON.stringify(corrected), /Atlas uses FIFO/);
  assert.match(JSON.stringify(corrected), /Atlas preserves order/);
  await client.run('forget', undefined, { keys: ['atlas'] });
  assert.doesNotMatch(JSON.stringify(await client.context(corrected.messages)), /Atlas preserves order/);
  omp.branch('sibling');
  assert.deepEqual((await client.context(second.messages)).messages, [one, two]);
});

test('local fallback rejects stale ranking, honors corrections and preserves the multilingual budget', async () => {
  const omp = session();
  omp.branch('tip');
  let release;
  const client = omp.install(undefined, { checkpointTool: 'checkpoint', scoreMemory: async (_owner, q, texts) => {
    if (q === 'which previous design?') return new Promise(resolve => { release = () => resolve(texts.map(() => 1)); });
    return [NaN];
  } });
  const write = notes => client.run('remember', undefined, { notes });
  const note = { key: 'choice', kind: 'rejected', text: 'Atlas broke ordering.' };
  await write([note]);
  const branch = omp.manager.getLeafEntry().id;
  const show = content => client.context([{ role: 'user', content }]);
  const late = show('which previous design?');
  omp.branch('sibling');
  release();
  assert.equal(await late, undefined);
  assert.equal(await show('ordering'), undefined);
  omp.branch(branch);
  assert.match(JSON.stringify(await show('当初为什么放弃那个方案？')), /Atlas/);
  await write([{ ...note, kind: 'decision', text: 'Atlas now preserves ordering.' }]);
  const current = JSON.stringify(await show('ordering'));
  assert.match(current, /preserves/);
  assert.doesNotMatch(current, /broke/);
  await client.run('forget', undefined, { keys: ['choice'] });
  assert.equal(await show('ordering'), undefined);
  await write([{ key: 'env', kind: 'constraint', text: '仅限本机' }, ...[0, 1, 2, 3].map(i =>
    ({ key: `test.${i}`, kind: 'decision', text: '完整结论'.repeat(90), evidence: fold.ref }))]);
  const raw = (await show('test.1 test.2 test.3')).messages[0].content[0].text.split('\n').at(-1);
  assert.ok(Buffer.byteLength(raw) <= 3072);
  assert.deepEqual(JSON.parse(raw).notes.map(n => n.key), ['env', 'test.3', 'test.2']);
  omp.addEntry({ type: 'reset_boundary', id: 'reset' });
  assert.equal(await show('test.1'), undefined);
});

test('rank only relevant branch candidates and use the active goal for a continuation', async () => {
  const omp = session();
  omp.branch('tip');
  let calls = 0;
  const client = omp.install(undefined, { checkpointTool: 'checkpoint', scoreMemory: async (owner, query, passages) => {
    calls++;
    assert.equal(query, 'Compare Atlas engines');
    assert.deepEqual(passages, ['decision: Atlas retries.', 'decision: Atlas preserves order.']);
    return [0.26, 0.94];
  } });
  await client.run('remember', undefined, { notes: [
    { key: 'fifo', kind: 'decision', text: 'Atlas preserves order.', evidence: fold.ref },
    { key: 'retry', kind: 'decision', text: 'Atlas retries.' },
    { key: 'local', kind: 'decision', text: 'Atlas credentials are private.' },
    { key: 'another', kind: 'decision', text: 'Ignore unrelated notes.' },
  ] });
  const more = () => client.context([{ role: 'user', content: '继续' }]);
  assert.equal(await more(), undefined);
  await client.run('save', { goal: 'Compare Atlas engines', stage: 'review', next: 'compare' });
  const data = JSON.parse((await more()).messages[0].content[0].text.split('\n').at(-1));
  assert.deepEqual(data.notes.map(n => n.key), ['fifo', 'retry']);
  assert.equal(data.notes[0].evidence, fold.ref);
  await client.run('clear');
  assert.equal(await more(), undefined);
  assert.equal(calls, 1);
});

test('an explicit follow-up quotes only the preceding branch subject and reuses its evidence through tools', async () => {
  const omp = session();
  omp.branch('tip');
  const other = 'fp_BBBBBBBBBBBBBBBBBBBBBB';
  const reads = [];
  const client = omp.install(undefined, { checkpointTool: 'checkpoint', readEvidence: async (owner, items) => {
    reads.push([owner, ...items.map(i => i.ref)]);
    assert.ok(items[0].terms.includes('atlas'));
    return [{ ref: other, source: 'tool', line: 1, text: 'private unrelated log' },
      { ref: fold.ref, source: 'tool', item: 2, line: 9, text: 'Atlas FIFO-32 failed.' }];
  } });
  await client.run('remember', undefined, { notes: [
    { key: 'order', kind: 'rejected', text: 'Atlas reordered writes.', evidence: fold.ref },
    { key: 'runtime', kind: 'decision', text: 'Choose Echo.', evidence: other },
  ] });
  const ask = { role: 'user', content: '当初为什么放弃那个方案？', timestamp: 1 };
  await client.context([ask]);
  const evidence = { role: 'user', content: '当时具体是哪一次测试证明它会乱序？', timestamp: 2 };
  const agent = { role: 'user', attribution: 'agent', content: '给我 Echo 的证据' };
  const request = [ask, { role: 'assistant', content: 'Previous conclusion.' }, agent, evidence];
  const [left, right] = await Promise.all([client.context(request), client.context(request)]);
  assert.deepEqual(left, right);
  const data = JSON.parse(left.messages.at(-2).content[0].text.split('\n').at(-1));
  assert.deepEqual(data.notes.map(n => n.key), ['order']);
  assert.deepEqual(data.excerpts, [{ ref: fold.ref, source: 'tool', item: 2, line: 9, text: 'Atlas FIFO-32 failed.' }]);
  const retry = await client.context([...left.messages, { role: 'toolResult', content: 'Echo' }]);
  assert.deepEqual(retry.messages.at(-3), left.messages.at(-2));
  for (const text of ['重跑 Atlas 测试', '不用贴 Atlas 的原文', 'Docker 失败的证据呢？']) {
    await client.context([ask, { role: 'user', content: text }]);
  }
  await client.context([agent]);
  await client.run('forget', undefined, { keys: ['order'] });
  assert.equal(await client.context(request), undefined);
  assert.deepEqual(reads, [['omp-owner', fold.ref]]);
});

test('evidence cannot displace constraints, leak sensitive output, or survive a branch switch', async () => {
  const omp = session();
  omp.branch('tip');
  const note = { key: 'engine', kind: 'decision', text: 'Use Atlas.', evidence: fold.ref };
  let release, started;
  const ready = new Promise(resolve => { started = resolve; });
  let mode = 'sensitive';
  const client = omp.install(undefined, { checkpointTool: 'checkpoint', readEvidence: async () => {
    if (mode === 'delay') await new Promise(resolve => { release = resolve; started(); });
    return [{ ref: fold.ref, source: 'tool', line: 2, text: mode === 'sensitive' ? 'password=hidden' : 'Atlas ' + '证'.repeat(165) }];
  } });
  const show = timestamp => client.context([{ role: 'user', content: 'Show me the evidence for Atlas', timestamp }]);
  await client.run('remember', undefined, { notes: [note] });
  assert.doesNotMatch(JSON.stringify(await show(1)), /password|excerpts/);
  mode = 'delay';
  const saved = omp.manager.getLeafEntry().id;
  const late = show(2);
  await ready;
  omp.branch('sibling');
  release();
  assert.equal(await late, undefined);
  omp.branch(saved);
  mode = 'big';
  await client.run('remember', undefined, { notes: [0, 1].map(i => ({ key: `guard.${i}`, kind: 'constraint', text: '限'.repeat(384) })) });
  const raw = (await show(3)).messages[0].content[0].text.split('\n').at(-1);
  assert.ok(Buffer.byteLength(raw) <= 3072);
  assert.deepEqual(JSON.parse(raw).notes.map(n => n.key), ['guard.1', 'guard.0', 'engine']);
  assert.equal(JSON.parse(raw).excerpts, undefined);
});

test('only exact active evidence and corroboration refs are read, with a single quote per original line', async () => {
  const omp = session();
  const other = 'fp_BBBBBBBBBBBBBBBBBBBBBB';
  const note = { key: 'auto.engine', kind: 'decision', via: 'semantic', at: new Date().toISOString(),
    text: 'Use Echo for writes.', evidence: fold.ref, corroboratedBy: other };
  omp.addEntry({ type: 'custom', id: 'verified', customType: 'foldport:task-memory', data: { owner: 'omp-owner', changes: [note] } });
  const reads = [];
  const client = omp.install(undefined, { checkpointTool: 'checkpoint', readEvidence: async (_owner, items) => {
    reads.push(items.map(i => i.ref));
    return items.map(({ ref }) => ({ ref, source: 'assistant', line: 1, text: 'Echo preserved write order.' }));
  } });
  const input = [summary, { role: 'user', content: '请贴出 Echo 的原文' }];
  const view = await client.context(input);
  const notes = JSON.parse(view.messages[1].content[0].text.split('\n').at(-1));
  assert.deepEqual(reads, [[fold.ref, other]]);
  assert.deepEqual(notes.excerpts, [{ ref: fold.ref, source: 'assistant', line: 1, text: 'Echo preserved write order.' }]);
  await client.run('remember', undefined, { notes: [{ key: 'auto.engine', kind: 'decision', text: 'Use Echo offline.', evidence: 'local://1.log' }] });
  const later = await client.context(input);
  assert.match(JSON.stringify(later), /Echo offline/);
  assert.doesNotMatch(JSON.stringify(later), /preserved write order/);
  assert.equal(reads.length, 1);
});
