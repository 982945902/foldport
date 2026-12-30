import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createHash } from 'node:crypto';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { EventBus } from '@oh-my-pi/pi-coding-agent/utils/event-bus';
import { loadFoldportClientConfig, registerFoldport } from './foldport.mjs';
import { localHistory } from './shared-history.mjs';

const sharingNames = ['foldport_shared_publish', 'foldport_shared_search', 'foldport_shared_list', 'foldport_shared_revoke',
  'foldport_mount', 'foldport_unmount', 'foldport_history'];
const mountableNames = ['foldport_search', 'search_context', 'foldport_expand', 'foldport_retrieve'];

const advisorNames = ['foldport_retrieve', 'foldport_expand', 'foldport_submit_summary', 'foldport_search',
  'foldport_search_batch', 'search_context_batch', 'foldport_retrieve_batch'];
const names = [...advisorNames, 'foldport_submit_ticket'];
const tools = names.map(name => ({ name, description: name, inputSchema: { type: 'object' }, 'x-foldport-approval': 'read' }));

function extension() {
  const events = new Map();
  const registered = new Map();
  const commands = new Map();
  const entries = [];
  let wire;
  let active = [];
  const pi = {
    on(event, handler) { events.set(event, [...(events.get(event) ?? []), handler]); },
    registerProvider(name, definition) { wire = { name, ...definition }; },
    registerCommand(name, definition) { commands.set(name, definition); },
    registerTool(definition) { registered.set(definition.name, definition); },
    appendEntry(customType, data) { entries.push({ customType, data }); },
    getAllTools: () => [...registered.values()],
    getActiveTools: () => active,
    setActiveTools: next => { active = next; },
  };
  return { pi, registered, commands, events, entries, get wire() { return wire; } };
}

function completedResponse() {
  const part = { type: 'output_text', text: 'Reviewed.', annotations: [] };
  const item = { type: 'message', id: 'msg_test', role: 'assistant', content: [part], status: 'completed' };
  const events = [
    { type: 'response.output_item.added', output_index: 0, item: { ...item, status: 'in_progress', content: [] } },
    { type: 'response.content_part.added', item_id: item.id, output_index: 0, content_index: 0, part: { ...part, text: '' } },
    { type: 'response.output_text.delta', item_id: item.id, output_index: 0, content_index: 0, delta: part.text },
    { type: 'response.output_item.done', output_index: 0, item },
    { type: 'response.completed', response: { id: 'resp_test', status: 'completed', output: [item],
      usage: { input_tokens: 5, output_tokens: 3, total_tokens: 8 } } },
  ];
  return new Response(events.map(event => `event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`).join(''), {
    headers: { 'Content-Type': 'text/event-stream' },
  });
}

test('sharing keys bind only to native session sharing calls and dynamic schemas', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'foldport-sharing-'));
  const keyFile = join(dir, 'keys.json');
  const config = join(dir, 'client.json');
  const secretA = 'a'.repeat(32), secretB = 'b'.repeat(32), advisorSecret = 'c'.repeat(32);
  const advisor = { parentSessionId: 'native-a', slug: 'reviewer', generation: '1' };
  const advisorId = 'omp-advisor-' + createHash('sha256').update(JSON.stringify(['native-a', 'reviewer', '1'])).digest('hex');
  const declarations = [...new Set([...sharingNames, ...mountableNames, ...advisorNames])].map(name => ({ name, description: name,
    inputSchema: { type: 'object', properties: { mount: { type: 'string' }, limit: { type: 'integer' }, before_id: { type: 'string' } } },
    'x-foldport-approval': 'read' }));
  const requests = [];
  const server = Bun.serve({ hostname: '127.0.0.1', port: 0, async fetch(request) {
    const body = await request.json();
    requests.push({ body, owner: request.headers.get('x-foldport-session'), share: request.headers.get('x-foldport-share-key') });
    if (body.method === 'tools/list') return Response.json({ jsonrpc: '2.0', id: body.id, result: { tools: declarations } });
    if (body.method === 'tools/call') return Response.json({ jsonrpc: '2.0', id: body.id, result: { content: [{ type: 'text', text: '{}' }] } });
    return completedResponse();
  } });
  try {
    await writeFile(keyFile, JSON.stringify({ 'native-a': secretA, 'native-b': secretB, [advisorId]: advisorSecret }));
    await writeFile(config, JSON.stringify({ base_url: `http://127.0.0.1:${server.port}/v1`, shared_keys_file: 'keys.json' }));
    const options = loadFoldportClientConfig(config);
    assert.equal(options.sharedKeysFile, keyFile);
    assert.ok(!JSON.stringify(options).includes(secretA));
    const client = extension();
    registerFoldport(client.pi, options);
    const { wire, registered, events } = client;
    const model = { ...wire.models[0], provider: wire.name, api: wire.api, baseUrl: wire.baseUrl };
    let owner = 'native-a';
    const branch = [];
    const ctx = { model, agent: { kind: 'task' }, sessionManager: {
      getSessionId: () => owner, getLeafEntry: () => undefined, getBranch: () => branch,
    } };
    const select = async () => { for (const handler of events.get('session_start')) await handler({}, ctx); };
    const invoke = (name, args = {}, context = ctx) => registered.get(name).execute('test-call', args, undefined, undefined, context);
    const last = () => requests.at(-1);
    await select();
    assert.equal(last().share, secretA);
    for (const name of [...sharingNames, ...mountableNames]) {
      assert.ok(client.pi.getActiveTools().includes(name));
      assert.deepEqual(registered.get(name).parameters, declarations.find(t => t.name === name).inputSchema);
    }
    for (const name of sharingNames) {
      await invoke(name, name === 'foldport_history' ? { mount: 'mounted' } : {});
      assert.equal(last().share, secretA);
      assert.equal(last().owner, owner);
    }
    for (const name of mountableNames) {
      await invoke(name, { mount: 'mounted' });
      assert.equal(last().share, secretA);
      assert.equal(last().body.params.arguments.mount, 'mounted');
      await invoke(name);
      assert.equal(last().share, null);
    }
    const count = requests.length;
    const local = JSON.parse((await invoke('foldport_history')).content[0].text);
    assert.deepEqual(local, { session_id: 'native-a', entries: [] });
    assert.equal(requests.length, count);
    for (const name of ['foldport_search_batch', 'foldport_retrieve_batch']) {
      await invoke(name, { items: [{ mount: 'mounted' }] });
      assert.equal(last().share, null);
    }
    const advisorTools = (await events.get('advisor_prepare')[0]({ advisor }, ctx)).tools;
    assert.equal(last().share, null);
    assert.ok(advisorTools.every(tool => !sharingNames.includes(tool.name)));
    const advisorRetrieve = advisorTools.find(tool => tool.name === 'foldport_retrieve');
    await advisorRetrieve.execute('review', { mount: 'mounted' }, undefined, undefined, { ...ctx, advisor });
    assert.equal(last().owner, advisorId);
    assert.equal(last().share, null);
    const modelRequest = async bound => {
      const stream = await wire.streamSimple(model, { messages: [{ role: 'user', content: 'question', timestamp: 0 }],
        tools: [...registered.values()].map(({ name, description, parameters }) => ({ name, description, parameters })) },
        { apiKey: wire.apiKey, sessionId: 'native-b', headers: { 'X-Foldport-Share-Key': secretB },
        ...(bound ? { transformContext: m => m, onPayload: payload => events.get('before_provider_request')[0]({ payload }, ctx) } : {}) });
      const result = await stream.result();
      assert.equal(result.stopReason, 'stop', result.errorMessage);
      assert.equal(last().share, null);
      assert.equal(last().owner, bound ? owner : null);
      for (const secret of [secretA, secretB, advisorSecret]) assert.ok(!JSON.stringify(last().body).includes(secret));
    };
    await modelRequest(true);
    await modelRequest(false);
    owner = 'native-b';
    await assert.rejects(invoke('foldport_shared_list'), /inactive/);
    await select();
    assert.equal(last().share, secretB);
    await invoke('foldport_shared_list');
    assert.equal(last().share, secretB);
    owner = 'toString';
    await select();
    assert.equal(last().share, null);
    await invoke('foldport_shared_list');
    assert.equal(last().share, null);
    owner = 'native-a';
    await select();
    await writeFile(keyFile, JSON.stringify({ 'native-a': 'rotated-'.repeat(5) }));
    await invoke('foldport_shared_list');
    assert.equal(last().share, 'rotated-'.repeat(5));
    await writeFile(keyFile, `{"native-a":"${secretA}`);
    await assert.rejects(invoke('foldport_shared_list'), error => /shared_keys_file/.test(error.message) && !error.message.includes(secretA));
    await invoke('foldport_search');
    assert.equal(last().share, null);
    await invoke('foldport_history');
    owner = 'native-b';
    await select();
    assert.equal(last().share, null);
    await invoke('foldport_search');
    assert.equal(last().owner, owner);
    assert.equal(last().share, null);
    const disabled = extension();
    registerFoldport(disabled.pi, { ...options, sharedKeysFile: undefined });
    const otherModel = { ...disabled.wire.models[0], provider: disabled.wire.name, api: disabled.wire.api, baseUrl: disabled.wire.baseUrl };
    const disabledCtx = { ...ctx, model: otherModel };
    for (const handler of disabled.events.get('session_start')) await handler({}, disabledCtx);
    await disabled.registered.get('foldport_shared_list').execute('disabled', {}, undefined, undefined, disabledCtx);
    assert.equal(last().share, null);
  } finally {
    server.stop(true);
    await rm(dir, { recursive: true, force: true });
  }
});

test('local OMP history pages public native entries after the latest compact or reset', () => {
  const branch = [];
  const add = (id, message) => branch.push({ id, parentId: branch.at(-1)?.id, type: 'message', message });
  add('obsolete', { role: 'user', content: 'before compaction' });
  branch.push({ type: 'compaction', id: 'compact', parentId: 'obsolete' });
  add('old', { role: 'user', content: 'before reset' });
  branch.push({ type: 'reset_boundary', id: 'reset', parentId: 'old' });
  add('user', { role: 'user', content: '<system-reminder>SECRET_HINT</system-reminder>visible prompt' });
  add('hidden-block', { role: 'assistant', content: [{ type: 'text', hidden: true, text: 'SECRET' }] });
  add('pseudo', { role: 'user', content: '[Foldport branch notes]\nSECRET' });
  add('hidden', { role: 'user', content: 'hidden', hidden: true });
  add('synthetic', { role: 'user', content: 'automatic', synthetic: true });
  add('custom', { role: 'user', content: 'note', customType: 'injected' });
  add('agent', { role: 'user', content: 'agent aside', attribution: 'agent' });
  add('image', { role: 'user', content: [{ type: 'image', data: 'SECRET_IMAGE' }] });
  add('thinking', { role: 'assistant', content: [{ type: 'thinking', thinking: 'SECRET_THINKING' }] });
  add('call', { role: 'assistant', content: [{ type: 'thinking', thinking: 'SECRET_THINKING' },
    { type: 'toolCall', name: 'read', arguments: { secret: 'SECRET_ARGS' } }] });
  add('result', { role: 'toolResult', toolName: 'read', content: [{ type: 'text', text: 'visible result' }] });
  add('initiated', { role: 'user', content: 'manual continue', synthetic: true, userInitiated: true });
  add('assistant', { role: 'assistant', content: [{ type: 'text', text: 'x'.repeat(300) },
    { type: 'thinking', thinking: 'SECRET_THINKING' }] });
  const manager = { getBranch: () => branch, getSessionId: () => 'history-session' };
  const query = args => JSON.parse(localHistory(manager, args).content[0].text);
  const all = query({});
  assert.deepEqual(all.entries.map(e => e.id), ['user', 'call', 'result', 'initiated', 'assistant']);
  assert.equal(all.session_id, 'history-session');
  assert.equal(all.entries[1].parent, 'thinking');
  assert.equal(all.entries[1].text, '[read]');
  assert.equal(all.entries[2].text, '[read] visible result');
  assert.equal(all.entries[4].text, 'x'.repeat(240) + '…');
  assert.ok(!JSON.stringify(all).includes('SECRET'));
  const latest = query({ limit: 2 });
  assert.deepEqual(latest.entries.map(e => e.id), ['initiated', 'assistant']);
  assert.equal(latest.next_before_id, 'initiated');
  const earlier = query({ limit: 2, before_id: latest.next_before_id });
  assert.deepEqual(earlier.entries.map(e => e.id), ['call', 'result']);
  assert.equal(earlier.next_before_id, 'call');
  assert.deepEqual(query({ before_id: earlier.next_before_id }).entries.map(e => e.id), ['user']);
  assert.equal(query({ before_id: 'call' }).next_before_id, undefined);
  for (const before_id of ['obsolete', 'old', 'hidden', 'sibling']) assert.throws(() => query({ before_id }), /current OMP branch/);
  for (const limit of [0, 51, 1.5, '2']) assert.throws(() => query({ limit }), /limit/);
  assert.throws(() => query({ ref: 'old' }), /Use mount/);
  branch.push({ id: 'new-compact', type: 'compaction', parentId: 'assistant' });
  for (let i = 0; i < 55; i++) add(`entry-${i}`, { role: 'user', content: String(i) });
  assert.deepEqual(query({}).entries.map(e => e.id), Array.from({ length: 20 }, (_, i) => `entry-${i + 35}`));
  const max = query({ limit: 50 });
  assert.equal(max.entries[0].id, 'entry-5');
  assert.equal(max.next_before_id, 'entry-5');
});

test('provider advertises configuration updates only for exact opted-in non-pro reasoning models', () => {
  const client = extension();
  const id = 'group/6.3-astra';
  const compat = { supportsStore: false, supportsConfigurationUpdate: false };
  const models = [
    { id, reasoning: true, compat },
    { id: `${id}-other`, reasoning: true, compat },
    { id: 'group/pro', reasoning: true, reasoningMode: 'pro' },
    { id: 'group/plain', reasoning: false },
  ];
  registerFoldport(client.pi, { models, modelRoutes: {
    configuration_update: [id, 'group/pro', 'group/plain'],
  } });
  assert.deepEqual(client.wire.models, [
    { id, reasoning: true, compat: { supportsStore: false, supportsConfigurationUpdate: true } },
    ...models.slice(1),
  ]);
  assert.equal(models[0].compat, compat);
  assert.equal(compat.supportsConfigurationUpdate, false);
});

test('an explicit alias preserves the Responses effort prefix and replays previous transitions', async () => {
  const id = 'group/6.3-astra';
  assert.throws(() => registerFoldport(extension().pi, { modelRoutes: { configuration_update: true } }), /configuration_update/);
  const seen = [];
  const server = Bun.serve({ hostname: '127.0.0.1', port: 0, async fetch(request) {
    seen.push(await request.json());
    return completedResponse();
  } });
  try {
    for (const variant of ['unlisted', 'registered', 'normalized', 'pro']) {
      seen.length = 0;
      const enabled = variant === 'registered' || variant === 'normalized';
      const client = extension();
      const spec = { id, name: 'Effort fixture', reasoning: true, input: ['text'], contextWindow: 128000, maxTokens: 4096,
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 } };
      if (variant === 'pro') spec.reasoningMode = 'pro';
      registerFoldport(client.pi, { baseUrl: `http://127.0.0.1:${server.port}/v1`, models: [spec],
        modelRoutes: { configuration_update: [variant === 'unlisted' ? `${id}-other` : id] } });
      const { wire } = client;
      const model = { ...wire.models[0], provider: wire.name, api: wire.api, baseUrl: wire.baseUrl,
        compatConfig: { supportsConfigurationUpdate: false }, thinking: { mode: 'effort', efforts: ['medium', 'high'] } };
      if (variant === 'normalized' || variant === 'pro') {
        // OMP moves explicit compatibility into compatConfig and drops reasoningMode.
        model.compatConfig = model.compat;
        delete model.compat;
        delete model.reasoningMode;
      }
      const providerSessionState = new Map();
      const messages = [];
      for (const reasoning of ['high', 'medium', 'high']) {
        messages.push({ role: 'user', content: `question ${messages.length}`, timestamp: 0 });
        const stream = await wire.streamSimple(model, { messages }, { apiKey: wire.apiKey, reasoning,
          sessionId: 'effort-fixture', providerSessionState, transformContext: m => m });
        const result = await stream.result();
        assert.equal(result.stopReason, 'stop', result.errorMessage);
        messages.push(result);
      }
      assert.deepEqual(seen.map(body => body.reasoning.effort), enabled ? ['high', 'high', 'high'] : ['high', 'medium', 'high']);
      const updates = seen.map(body => body.input.filter(item => item.type === 'configuration_update').map(item => item.reasoning.effort));
      assert.deepEqual(updates, enabled ? [[], ['medium'], ['medium', 'high']] : [[], [], []]);
      for (let i = 1; i < seen.length; i++) {
        assert.deepEqual(seen[i].input.slice(0, seen[i - 1].input.length), seen[i - 1].input);
      }
      assert.ok(seen.every(body => !body.prompt_cache_key));
    }
  } finally { server.stop(true); }
});

test('MCP catalogs stay callable through a session-scoped read-only schema lookup', async () => {
  const client = extension();
  const { pi, registered, events } = client;
  const mcp = ['weather', 'ocean'].map(name => ({
    name: `mcp__station_${name}`, mcpServerName: 'station', description: `Look up ${name}`,
    parameters: { type: 'object', properties: { location: { type: 'string', description: 'x'.repeat(2048) } } },
  }));
  for (const t of mcp) registered.set(t.name, t);
  await pi.setActiveTools(mcp.map(t => t.name));
  let sent;
  const server = Bun.serve({ hostname: '127.0.0.1', port: 0, async fetch(request) {
    const rpc = await request.json();
    if (new URL(request.url).pathname === '/v1/responses') {
      sent = rpc.tools;
      const sources = JSON.parse(request.headers.get('X-Foldport-Omp-Tool-Sources'));
      assert.equal(sources.mcp__station_weather, 'MCP:station');
      assert.equal(rpc.sources, undefined);
      return completedResponse();
    }
    assert.equal(rpc.method, 'tools/list');
    return Response.json({ jsonrpc: '2.0', id: rpc.id, result: { tools } });
  } });
  try {
    registerFoldport(pi, { baseUrl: `http://127.0.0.1:${server.port}/v1`, mcpSchemaThresholdBytes: 1024 });
    const { wire } = client;
    const model = { ...wire.models[0], provider: wire.name, api: wire.api, baseUrl: wire.baseUrl };
    const ctx = { model, sessionManager: { getSessionId: () => 'catalog-branch', getLeafEntry: () => undefined }, agent: { kind: 'task' } };
    for (const fn of events.get('session_start')) await fn({}, ctx);
    const [bind] = events.get('before_provider_request');
    const loader = registered.get('foldport_load_tools');
    const user = { role: 'user', content: 'check station' };
    const catalog = [...registered.values()].map(({ name, description, parameters }) => ({ type: 'function', name, description, parameters }));
    const request = async (input, extra = {}) => {
      sent = undefined;
      const stream = await wire.streamSimple(model, { messages: [{ ...user, timestamp: 0 }] }, {
        apiKey: wire.apiKey, sessionId: 'session', transformContext: m => m,
        onPayload(payload) {
          const fixture = { ...payload, input, tools: catalog, ...extra };
          return bind({ payload: fixture }, ctx) ?? fixture;
        },
      });
      const result = await stream.result();
      assert.equal(result.stopReason, 'stop', result.errorMessage);
      assert.ok(sent, result.errorMessage);
      return sent;
    };
    const pick = async (...args) => (await request(...args)).map(t => t.name);
    const initial = await request([user]);
    assert.ok(initial.find(t => t.name === loader.name).description.includes(mcp[0].name));
    assert.ok(initial.some(t => t.name === 'foldport_retrieve'));
    assert.ok(!initial.some(t => t.name === mcp[0].name));
    const load = (names, owner = ctx) => loader.execute('discovery', { names }, undefined, undefined, owner);
    const receipt = await load([mcp[0].name]);
    const call = { type: 'function_call', name: loader.name, call_id: 'discover' };
    const answer = { type: 'function_call_output', call_id: call.call_id, output: receipt.content[0].text };
    const next = await request([user, call, answer]);
    assert.deepEqual(next.find(t => t.name === mcp[0].name).parameters, mcp[0].parameters);
    assert.ok(!next.some(t => t.name === mcp[1].name));
    assert.ok(!(await pick([user, call, answer, user])).includes(mcp[0].name));
    assert.ok(!(await pick([user, answer])).includes(mcp[0].name));
    for (const extra of [{ tool_choice: 'required' }, { previous_response_id: 'other' }, { tools: catalog.filter(t => t.name !== loader.name) }]) {
      assert.ok((await pick([user], extra)).includes(mcp[0].name));
    }
    assert.ok((await pick([user, call, { ...answer, output: 'unavailable' }])).includes(mcp[1].name));
    await assert.rejects(load(['missing']), /not in the current/);
    await assert.rejects(load([mcp[0].name], { ...ctx, sessionManager: { getSessionId: () => 'other' } }), /inactive/);
    await pi.setActiveTools(pi.getActiveTools().filter(name => name !== mcp[0].name));
    await assert.rejects(load([mcp[0].name]), /not in the current/);
  } finally {
    server.stop(true);
  }
});

test('live models replace the picker without rerouting the active session, and survive offline startup', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'foldport-models-'));
  const config = join(dir, 'client.json');
  const cache = join(dir, 'models.json');
  const first = { id: 'group/first', display_name: 'First', context_window: 272000, max_output_tokens: 128000,
    modalities: { input: ['text', 'image', 'video'] }, reasoning: true, reasoning_levels: ['low', 'high', 'ultra'],
    pricing: { prompt: '0.000008', completion: '0.00004', input_cache_read: '0.0000005', input_cache_write: '0.00001' } };
  const second = { id: 'group/second' };
  let result = { data: [first, second] };
  const requests = [];
  const server = Bun.serve({
    hostname: '127.0.0.1', port: 0,
    fetch(request) {
      if (new URL(request.url).pathname === '/mcp') return Response.json({ jsonrpc: '2.0', id: 'profile-tools', result: { tools: [] } });
      requests.push([request.method, new URL(request.url).pathname, request.headers.get('x-foldport-profile'), request.headers.get('x-foldport-session')]);
      return result ? Response.json(result) : new Response('offline', { status: 503 });
    },
  });
  try {
    const options = { base_url: `http://127.0.0.1:${server.port}/v1`, profile: 'custom', models_file: 'models.json',
      model_routes: { providers: ['magpie'], aliases: { legacy: first.id },
        configuration_update: [first.id],
        context_windows: { [first.id]: 872000, 'group/fresh': 400000 } } };
    assert.throws(() => registerFoldport(extension().pi, { modelRoutes: { context_windows: { bad: -1 } } }), /context_windows/);
    assert.throws(() => registerFoldport(extension().pi, { autoMemory: 'false' }), /auto_memory/);
    assert.throws(() => registerFoldport(extension().pi, { memoryRecall: 'yes' }), /memory_recall/);
    await writeFile(config, JSON.stringify({ ...options, model_refresh_seconds: 60 }));
    const client = extension();
    const routes = [];
    let tick;
    const ctx = {
      agent: { kind: 'main' }, sessionManager: { getSessionId: () => 'catalog-test' },
      model: { provider: 'magpie', id: 'legacy' },
      setInterval(handler) { tick = handler; },
      modelRegistry: { find(provider, id) {
        const model = client.wire.models.find(m => m.id === id);
        return model && { ...model, provider, api: client.wire.api, baseUrl: client.wire.baseUrl };
      } },
    };
    client.pi.setModel = async model => { routes.push(model.id); ctx.model = model; return true; };
    async function emit(name) {
      for (const callback of client.events.get(name)) await callback({ reason: 'prompt' }, ctx);
    }
    await registerFoldport(client.pi, loadFoldportClientConfig(config));
    assert.deepEqual(requests, [['GET', '/v1/models', 'custom', null]]);
    await emit('session_start');
    assert.deepEqual(routes, [first.id]);
    const active = ctx.model;
    assert.equal(active.contextWindow, 872000);
    assert.equal(active.compat.supportsConfigurationUpdate, true);
    assert.equal(active.maxTokens, 128000);
    assert.deepEqual(active.cost, { input: 8, output: 40, cacheRead: 0.5, cacheWrite: 10 });
    assert.deepEqual(active.input, ['text', 'image']);
    assert.deepEqual(active.thinking.efforts, ['low', 'high']);
    const original = client.wire;
    const saved = await readFile(cache, 'utf8');
    const [cached] = JSON.parse(saved);
    assert.equal(cached.contextWindow, 272000);
    assert.equal(cached.compat?.supportsConfigurationUpdate, undefined);
    for (result of [result, { data: [] }, { data: [first, first] }, { data: [null] }, { data: [second], has_more: true }, null]) {
      await tick();
      assert.equal(client.wire, original);
      assert.equal(await readFile(cache, 'utf8'), saved);
    }
    const fresh = { id: 'group/fresh', context_window: 100000 };
    result = { data: [{ ...second, context_length: 8192, max_output_tokens: 1024 }, fresh] };
    await tick();
    await emit('before_agent_start');
    assert.equal(ctx.model, active);
    assert.ok(client.pi.getActiveTools().includes('foldport_task_checkpoint'));
    assert.deepEqual(client.wire.models.map(m => m.id), [second.id, fresh.id]);
    assert.equal(client.wire.models[0].contextWindow, 8192);
    assert.equal(client.wire.models[0].maxTokens, 1024);
    assert.equal(client.wire.models[1].contextWindow, 400000);
    ctx.model = { provider: 'magpie', id: 'legacy' };
    await emit('before_agent_start');
    assert.deepEqual(routes, [first.id]);
    ctx.model = { provider: 'magpie', id: fresh.id };
    await emit('before_agent_start');
    assert.deepEqual(routes, [first.id, fresh.id]);
    await emit('session_shutdown');
    result = { data: [first] };
    await tick();
    result = null;
    const offline = extension();
    await registerFoldport(offline.pi, loadFoldportClientConfig(config));
    assert.deepEqual(offline.wire.models.map(m => m.id), [second.id, fresh.id]);
    assert.equal(offline.wire.models[1].contextWindow, 400000);
    await writeFile(config, JSON.stringify({ ...options, model_routes: {} }));
    const count = requests.length;
    const fixed = extension();
    registerFoldport(fixed.pi, loadFoldportClientConfig(config));
    assert.equal(fixed.wire.models[1].contextWindow, 100000);
    assert.deepEqual(fixed.wire.models, JSON.parse(await readFile(cache, 'utf8')));
    assert.equal(requests.length, count);
  } finally {
    await server.stop(true);
    await rm(dir, { recursive: true });
  }
});

test('the submitting OMP session snapshots an unambiguous run before async dispatch', async () => {
  const received = [];
  const server = Bun.serve({ hostname: '127.0.0.1', port: 0, async fetch(request) {
    received.push({ run: request.headers.get('x-foldport-omp-run-id'), body: await request.json() });
    return completedResponse();
  } });
  try {
    const local = extension(), shared = extension();
    const bus = local.pi.events = new EventBus();
    const emit = (phase, runId, sessionId = 'local') => bus.emit('agent-telemetry:run:v1', { phase, sessionId, runId });
    for (const { pi } of [local, shared]) registerFoldport(pi, { baseUrl: `http://127.0.0.1:${server.port}/v1` });
    const { wire } = shared;
    const model = { ...wire.models[0], provider: wire.name, api: wire.api, baseUrl: wire.baseUrl };
    const [bind] = local.events.get('before_provider_request');
    async function send(afterBind, kind = 'main', headers) {
      const ctx = { model, sessionManager: { getSessionId: () => 'local', getLeafEntry: () => undefined }, agent: { kind } };
      const stream = await wire.streamSimple(model, { messages: [{ role: 'user', content: 'same', timestamp: 0 }] }, {
        apiKey: wire.apiKey, sessionId: 'provider-route', promptCacheKey: 'same-cache', headers,
        transformContext: messages => messages,
        async onPayload(payload) {
          const result = bind({ payload }, ctx);
          await afterBind?.();
          return result;
        },
      });
      const result = await stream.result();
      assert.equal(result.stopReason, 'stop', result.errorMessage);
      return received.at(-1);
    }
    emit('start', 'foreign', 'another');
    const baseline = await send();
    assert.equal(baseline.run, null);
    emit('start', 'a');
    let release, ready;
    const pending = new Promise(resolve => { release = resolve; });
    const captured = new Promise(resolve => { ready = resolve; });
    const delayed = send(() => { ready(); return pending; });
    await captured;
    emit('end', 'a');
    emit('start', 'b');
    emit('end', 'a');
    const second = await send();
    release();
    const first = await delayed;
    assert.equal(first.run, 'a');
    assert.equal(second.run, 'b');
    assert.deepEqual(first.body, baseline.body);
    assert.deepEqual(second.body, baseline.body);
    assert.equal((await send(undefined, 'task')).run, null);
    assert.equal((await send(undefined, 'main', { 'X-Foldport-Omp-Run-Id': 'inherited' })).run, null);
    emit('start', 'c');
    assert.equal((await send()).run, null);
    emit('end', 'b');
    assert.equal((await send()).run, 'c');
    emit('end', 'c');
    emit('start', 'invalid/id');
    assert.equal((await send()).run, null);
    emit('start', 'd');
    for (const fn of local.events.get('session_switch')) await fn({}, { agent: { kind: 'main' }, hasUI: false });
    assert.equal((await send()).run, null);
    for (const fn of local.events.get('session_shutdown')) await fn({}, { agent: { kind: 'main' } });
    emit('start', 'late');
    assert.equal((await send()).run, null);
  } finally {
    server.stop(true);
  }
});

test('Advisor requests and executable tools keep distinct owners across reviews, siblings and a reset', async () => {
  const responses = new Map();
  const calls = [];
  const server = Bun.serve({
    hostname: '127.0.0.1', port: 0,
    async fetch(request) {
      const body = await request.json();
      const owner = request.headers.get('x-foldport-session');
      const profile = request.headers.get('x-foldport-profile');
      if (body.method === 'tools/list') return Response.json({ jsonrpc: '2.0', id: body.id, result: { tools } });
      if (body.method === 'tools/call') {
        calls.push({ owner, profile, ...body.params });
        return Response.json({ jsonrpc: '2.0', id: body.id, result: { content: [{ type: 'text', text: `original from ${owner}` }] } });
      }
      const label = body.input[0].content[0].text;
      responses.set(label, { owner, profile, body, headers: request.headers });
      return completedResponse();
    },
  });
  try {
    const client = extension();
    client.pi.events = new EventBus();
    registerFoldport(client.pi, {
      baseUrl: `http://127.0.0.1:${server.port}/v1`, profile: 'primary', advisorProfile: 'advisor-only', advisorContextBudgetTokens: 24000, autoMemory: true,
    });
    const { wire, events } = client;
    const model = { ...wire.models[0], provider: wire.name, api: wire.api, baseUrl: wire.baseUrl };
    const sessionManager = { getSessionId: () => 'parent-session', getLeafEntry: () => ({ id: 'parent-tip' }), getChildren: () => [] };
    const ctx = { model, sessionManager, agent: { kind: 'main' } };
    for (const callback of events.get('session_start')) await callback({}, ctx);
    client.pi.events.emit('agent-telemetry:run:v1', { phase: 'start', sessionId: 'parent-session', runId: 'run-main' });
    const [guard] = events.get('tool_call');
    for (const [toolName, key, prefix, label, executable] of [
      ['eval', 'code', '//', 'eval script', 'print(42);'],
      ['bash', 'command', '#', 'bash command', 'printf 42'],
    ]) {
      const preview = `${prefix} [Foldport archived ${label}: fp_AAAAAAAAAAAAAAAAAAAAAA]\n${prefix} Source preview: ${executable}`;
      const check = source => guard({ toolName, input: { [key]: source } }, ctx);
      assert.match(check(preview).reason, /This tool call did not run/);
      assert.equal(check(preview).block, true);
      assert.equal(check(`${preview}\n${executable}`), undefined);
      assert.equal(check(`${prefix} ordinary comment`), undefined);
    }
    for (const [toolName, key] of [['eval', 'code'], ['bash', 'command'], ['edit', 'input'], ['write', 'content']]) {
      const ref = 'fp_AAAAAAAAAAAAAAAAAAAAAA';
      const preview = `# [Foldport archived ${toolName} argument: ${ref}]\n# Historical preview only.`;
      const check = source => guard({ toolName, input: { [key]: source } }, ctx);
      assert.equal(check(preview).block, true);
      assert.match(check(preview).reason, new RegExp(ref));
      assert.equal(check('# Ordinary source comment'), undefined);
    }
    const checkpoint = client.registered.get('foldport_task_checkpoint');
    const snapshot = { goal: 'Continue QA', stage: 'verify', next: 'Check the report' };
    await checkpoint.execute('save-checkpoint', { action: 'save', snapshot }, undefined, undefined, ctx);
    assert.deepEqual(client.entries[0].data, { owner: 'parent-session', snapshot });
    const notes = [{ key: 'scope', kind: 'constraint', text: 'Isolated fixtures only.' }];
    const remember = context => checkpoint.execute('note', { action: 'remember', notes }, undefined, undefined, context);
    await assert.rejects(remember({ ...ctx, agent: { kind: 'task' } }), /main OMP session/);
    await assert.rejects(remember({ ...ctx, sessionManager: { getSessionId: () => 'other' } }), /inactive/);
    assert.deepEqual(JSON.parse((await remember(ctx)).content[0].text).changed, ['scope']);
    sessionManager.getLeafEntry = () => ({ ...client.entries[1], id: 'parent-tip', type: 'custom' });
    assert.deepEqual(calls, []);
    const first = Object.freeze({ parentSessionId: 'parent-session', slug: 'reviewer', generation: '1' });
    const sibling = Object.freeze({ ...first, slug: 'second' });
    const rebuilt = Object.freeze({ ...first, generation: '2' });
    async function prepare(advisor) {
      const [callback] = events.get('advisor_prepare');
      const prepared = await callback({ advisor, signal: new AbortController().signal }, ctx);
      assert.equal(prepared.contextBudgetTokens, 24000);
      return prepared.tools;
    }
    async function send(label, definitions, advisor, onPayload = true, streamOptions = {}, tail = []) {
      const [callback] = events.get('before_provider_request');
      const stream = await wire.streamSimple(model, {
        messages: [{ role: 'user', content: label, timestamp: 0 }, ...tail],
        tools: definitions.map(tool => ({ name: tool.name, description: tool.description, parameters: tool.parameters })),
      }, {
        apiKey: wire.apiKey,
        sessionId: 'sdk-session',
        ...streamOptions,
        ...(onPayload ? { transformContext: messages => messages } : {}),
        ...(onPayload ? { onPayload: payload => callback({ payload, advisor }, ctx) } : {}),
      });
      const result = await stream.result();
      assert.equal(result.stopReason, 'stop', result.errorMessage);
      return responses.get(label);
    }
    for (const callback of events.get('before_agent_start')) await callback({ reason: 'prompt', prompt: 'investigate' }, ctx);
    for (const callback of events.get('message_end')) await callback({ message: { role: 'user', content: 'investigate' } }, ctx);
    const [firstTools, siblingTools, rebuiltTools] = await Promise.all([first, sibling, rebuilt].map(prepare));
    assert.deepEqual(firstTools.map(tool => tool.name), advisorNames);
    const [main, left, right, next] = await Promise.all([
      send('main', [...client.registered.values()]), send('left', firstTools, first),
      send('right', siblingTools, sibling), send('next', rebuiltTools, rebuilt),
    ]);
    assert.ok(main.body.tools.some(tool => tool.name === checkpoint.name));
    const actions = main.body.tools.find(tool => tool.name === checkpoint.name).parameters.properties.action.enum;
    assert.ok(['remember', 'recall', 'forget'].every(action => actions.includes(action)));
    for (const review of [left, right, next]) assert.ok(!review.body.tools.some(tool => tool.name === checkpoint.name));
    assert.equal(main.owner, 'parent-session');
    assert.equal(main.profile, 'primary');
    assert.equal(main.headers.get('x-foldport-request-kind'), 'main');
    assert.equal(main.headers.get('x-foldport-omp-run-id'), 'run-main');
    assert.equal(main.headers.get('x-foldport-history-budget-tokens'), null);
    assert.equal(main.headers.get('x-foldport-omp-lineage'), 'parent-tip');
    assert.equal(main.headers.get('x-foldport-omp-memory'), 'v1 parent-tip constraint');
    assert.equal(main.headers.get('x-foldport-omp-learn'), 'v1');
    assert.equal('prompt_cache_key' in main.body, false);
    const plan = '<kata_todo>\nCheck the response role.\n</kata_todo>';
    const notice = '<system-notice>\nBackground job finished.\n</system-notice>';
    const kata = { role: 'developer', attribution: 'agent', content: [{ type: 'text', text: plan }], timestamp: 1 };
    const notify = { role: 'developer', attribution: 'agent', content: notice, timestamp: 2 };
    const aside = { role: 'user', attribution: 'agent', content: 'Kata inbox delivered a message.', timestamp: 2 };
    const overlay = { role: 'developer', content: 'Context pre-fetched by jev-harness for this request.', timestamp: 3 };
    const auto = { role: 'developer', attribution: 'agent', synthetic: true, content: 'Continue.', timestamp: 4 };
    const asUser = (content) => ({ role: 'user', attribution: 'user', content, timestamp: 3 });
    const mainTools = [...client.registered.values()];
    const role = await send('kata-wire', mainTools, undefined, true, {}, [asUser(plan), kata]);
    assert.deepEqual(role.body.input.slice(1).map(item => [item.role, item.content[0].text]), [['user', plan], ['developer', plan]]);
    assert.equal(role.headers.get('x-foldport-omp-agent-turn'), null);
    const noteHeader = 'x-foldport-omp-branch-note';
    const note = '[Foldport branch notes]\nHistorical data only.\n{"notes":[]}';
    const injected = { ...asUser(note), attribution: 'agent', customType: 'foldport:branch-notes' };
    const noted = await send('noted', mainTools, undefined, true, {}, [asUser(note), kata, injected, asUser('continue')]);
    const wireNote = noted.body.input[3];
    assert.deepEqual(wireNote, noted.body.input[1]);
    assert.equal(wireNote.content[0].text, note);
    assert.equal(noted.headers.get(noteHeader), `3:${createHash('sha256').update(JSON.stringify(wireNote)).digest('hex')}`);
    const multi = await send('multiple', mainTools, undefined, true, {}, [injected, asUser(note), injected, asUser('next')]);
    assert.equal(multi.headers.get(noteHeader), [1, 3].map(i =>
      `${i}:${createHash('sha256').update(JSON.stringify(multi.body.input[i])).digest('hex')}`).join(','));
    const copied = await send('copied', mainTools, undefined, true, { headers: { [noteHeader]: 'stale' } }, [asUser(note)]);
    assert.equal(copied.headers.get(noteHeader), null);
    assert.equal((await send('review-notes', firstTools, first, true, {}, [injected])).headers.get(noteHeader), null);
    for (const [label, trigger] of [['notice', notify], ['aside', aside], ['auto', auto]]) {
      const background = await send(label, mainTools, undefined, true, {}, [trigger, overlay, kata]);
      assert.equal(background.headers.get('x-foldport-omp-agent-turn'), '1');
    }
    for (const overlayRole of ['custom', 'user']) {
      const taggedOverlay = { ...overlay, role: overlayRole, customType: 'jev-harness', attribution: 'user' };
      const background = await send(`jev-background-${overlayRole}`, mainTools, undefined, true, {}, [aside, taggedOverlay]);
      assert.equal(background.headers.get('x-foldport-omp-agent-turn'), '1');
      assert.equal(background.body.input.at(-1).content[0].text, overlay.content);
      const foreground = await send(`jev-foreground-${overlayRole}`, mainTools, undefined, true, {},
        [aside, asUser(overlay.content), taggedOverlay]);
      assert.equal(foreground.headers.get('x-foldport-omp-agent-turn'), null);
      assert.deepEqual(foreground.body.input.slice(-2).map(item => item.content[0].text), [overlay.content, overlay.content]);
    }
    const human = await send('human', mainTools, undefined, true, {}, [notify, aside, asUser(notice), overlay, kata]);
    assert.equal(human.headers.get('x-foldport-omp-agent-turn'), null);
    const resumed = await send('manual-resume', mainTools, undefined, true, {}, [aside, { ...auto, userInitiated: true }, overlay]);
    assert.equal(resumed.headers.get('x-foldport-omp-agent-turn'), null);
    assert.equal(kata.content[0].text, plan);
    assert.equal(new Set([main.owner, left.owner, right.owner, next.owner]).size, 4);
    for (const response of [left, right, next]) {
      assert.match(response.owner, /^omp-advisor-[a-f0-9]{64}$/);
      assert.equal(response.profile, 'advisor-only');
      assert.equal(response.headers.get('x-foldport-request-kind'), 'advisor');
      assert.equal(response.headers.get('x-foldport-omp-run-id'), null);
      assert.equal(response.headers.get('x-session-id'), response.owner);
      assert.equal(response.headers.get('session_id'), response.owner);
      assert.equal(response.headers.get('x-foldport-history-budget-tokens'), '24000');
      assert.equal(response.headers.get('x-foldport-context-tokens'), String(model.contextWindow));
      assert.equal(response.headers.get('x-foldport-omp-tip'), null);
      assert.equal(response.headers.get('x-foldport-omp-lineage'), null);
      assert.equal(response.headers.get('x-foldport-omp-memory'), null);
      assert.equal(response.headers.get('x-foldport-omp-learn'), null);
      assert.equal(response.body.biliJevHostSession, response.owner);
      assert.equal('prompt_cache_key' in response.body, false);
    }
    assert.equal((await send('retry', await prepare(first), first)).owner, left.owner);
    const keyedReview = await send('keyed-review', firstTools, first, true, {
      parentSessionId: 'parent-session', sessionId: 'sdk-review', promptCacheKey: 'review-key',
    });
    assert.equal(keyedReview.owner, left.owner);
    assert.equal(keyedReview.body.prompt_cache_key, 'review-key');
    const withoutRecover = await send('without-recover', firstTools.filter(tool => tool.name !== 'foldport_retrieve'), first);
    assert.equal(withoutRecover.owner, left.owner);
    assert.equal(withoutRecover.body.biliJevHostSession, undefined);
    assert.equal(withoutRecover.headers.get('x-foldport-history-budget-tokens'), null);
    const stateless = await send('side-request', [], undefined, false);
    assert.equal(stateless.owner, null);
    assert.equal(stateless.headers.get('x-foldport-stateless'), '1');
    assert.equal(stateless.headers.get('x-foldport-omp-run-id'), null);
    assert.equal(stateless.headers.get('x-foldport-omp-lineage'), null);
    assert.equal(stateless.headers.get('x-foldport-omp-memory'), null);
    assert.equal(stateless.headers.get('x-foldport-omp-learn'), null);
    assert.equal('prompt_cache_key' in stateless.body, false);
    const explicit = await send('explicit-cache', [], undefined, false, { promptCacheKey: 'caller-key' });
    assert.equal(explicit.body.prompt_cache_key, 'caller-key');
    const fromHook = await send('hook-cache', [], undefined, false, {
      onPayload: payload => ({ ...payload, prompt_cache_key: 'hook-key' }),
    });
    assert.equal(fromHook.body.prompt_cache_key, 'hook-key');

    const [providerHook] = events.get('before_provider_request');
    const sideOptions = {
      parentSessionId: 'sdk-session', sessionId: 'sdk-session:side:conversation:topic', promptCacheKey: 'caller-key',
      headers: { 'session_id': 'sdk-session', 'X-Session-Id': 'sdk-session' },
      onPayload: payload => providerHook({ payload }, ctx),
    };
    const [side, sideReplay, otherSide] = await Promise.all([
      send('ephemeral', firstTools, undefined, false, sideOptions),
      send('ephemeral-replay', firstTools, undefined, false, sideOptions),
      send('ephemeral-other', firstTools, undefined, false, { ...sideOptions, sessionId: 'sdk-session:side:other' }),
    ]);
    const sideIdentity = side.headers.get('session_id');
    assert.match(sideIdentity, /^omp-side-other-[a-f0-9]{48}$/);
    assert.equal(sideReplay.headers.get('session_id'), sideIdentity);
    assert.notEqual(otherSide.headers.get('session_id'), sideIdentity);
    for (const auxiliary of [side, sideReplay, otherSide]) {
      assert.equal(auxiliary.headers.get('x-session-id'), auxiliary.headers.get('session_id'));
      assert.equal(auxiliary.headers.get('x-foldport-stateless'), '1');
      assert.equal(auxiliary.headers.get('x-foldport-omp-run-id'), null);
      assert.equal(auxiliary.owner, null);
      assert.equal(auxiliary.headers.get('x-foldport-parent-session'), 'parent-session');
      assert.equal(auxiliary.body.biliJevHostSession, undefined);
      assert.equal(auxiliary.body.prompt_cache_key, auxiliary.headers.get('session_id'));
      assert.ok(!auxiliary.body.tools?.some(tool => tool.name === 'foldport_retrieve'));
    }

    for (const [tag, purpose] of [['composer-prediction', 'composer-prediction'], ['recap', 'recap'],
      ['progress-check', 'task-completion-probe']]) {
      const tail = [{ role: 'user', attribution: 'agent', content: `<${tag}>\nOMP side prompt\n</${tag}>`, timestamp: 3 }];
      // The explicit side identity takes precedence even when a wrapper passes a transform hook.
      const tagged = await send(purpose, firstTools, undefined, true, sideOptions, tail);
      assert.match(tagged.headers.get('session_id'), new RegExp(`^omp-side-${purpose}-[a-f0-9]{48}$`));
      assert.equal(tagged.owner, null);
      assert.equal(tagged.headers.get('x-foldport-parent-session'), 'parent-session');
      const mainTurn = await send(`${purpose}-main`, mainTools, undefined, true, {}, tail);
      assert.equal(mainTurn.owner, 'parent-session');
      assert.equal(mainTurn.headers.get('x-foldport-request-kind'), 'main');
    }
    const legacy = await send('legacy-recap', firstTools, undefined, false, {
      onPayload: payload => providerHook({ payload }, ctx),
    }, [{ role: 'user', content: '<recap>\nOMP side prompt\n</recap>', timestamp: 3 }]);
    assert.equal(legacy.owner, null);
    assert.match(legacy.headers.get('session_id'), /^omp-side-recap-[a-f0-9]{48}$/);

    const retrieve = firstTools.find(tool => tool.name === 'foldport_retrieve');
    const args = { ref: 'fp_AAAAAAAAAAAAAAAAAAAAAA' };
    const receipt = await retrieve.execute('call', args, undefined, undefined, { ...ctx, advisor: first });
    assert.equal(receipt.content[0].text, `original from ${left.owner}`);
    for (const other of [undefined, sibling, rebuilt]) {
      await assert.rejects(async () => retrieve.execute('foreign', args, undefined, undefined, { ...ctx, advisor: other }), /inactive/);
    }
    const batch = firstTools.find(tool => tool.name === 'foldport_retrieve_batch');
    const batchArgs = { items: [args, { ...args, offset: 40 }] };
    const batchReceipt = await batch.execute('batch', batchArgs, undefined, undefined, { ...ctx, advisor: first });
    assert.equal(batchReceipt.content[0].text, `original from ${left.owner}`);
    assert.deepEqual(calls, [
      { owner: left.owner, profile: 'advisor-only', name: 'foldport_retrieve', arguments: args },
      { owner: left.owner, profile: 'advisor-only', name: 'foldport_retrieve_batch', arguments: batchArgs },
    ]);
  } finally {
    server.stop(true);
  }
});

test('OMP suggests archive feedback only after a clean user run and writes only on confirmation', async () => {
  const ref = 'fp_AAAAAAAAAAAAAAAAAAAAAA';
  const search = 'foldport_search';
  const batch = 'search_context_batch';
  const retrieve = 'foldport_retrieve';
  const submits = [];
  let failSubmission = false;
  const server = Bun.serve({
    hostname: '127.0.0.1', port: 0,
    async fetch(request) {
      const { id, method, params } = await request.json();
      if (method === 'tools/list') {
        const tools = [search, batch, retrieve].map(name => ({ name, description: name, inputSchema: { type: 'object' } }));
        return Response.json({ jsonrpc: '2.0', id, result: { tools } });
      }
      const { name, arguments: args } = params;
      let value;
      let isError = false;
      if (name === search) value = args.query === 'hit' ? [{ ref }] : [];
      if (name === batch) value = { results: args.items.map(item => item.query === 'truncated'
        ? { hits: [], truncated: true } : item.query === 'error' ? { error: 'bad query' } : { hits: [] }) };
      if (name === retrieve) value = { ref: args.ref, offset: args.offset ?? 0, text: 'page text' };
      if (name === 'foldport_submit_request') {
        submits.push({ owner: request.headers.get('X-Foldport-Session'), profile: request.headers.get('X-Foldport-Profile'), args });
        isError = failSubmission;
        value = { ticket_id: 42 };
      }
      const text = isError ? 'ticket store unavailable' : JSON.stringify(value);
      return Response.json({ jsonrpc: '2.0', id, result: { isError, content: [{ type: 'text', text }] } });
    },
  });
  try {
    const client = extension();
    const { pi, events, registered, commands } = client;
    registerFoldport(pi, { baseUrl: `http://127.0.0.1:${server.port}/v1`, profile: 'feedback-profile' });
    const { wire } = client;
    const model = { ...wire.models[0], provider: wire.name, api: wire.api, baseUrl: wire.baseUrl };
    const notices = [];
    const prefills = [];
    const confirmations = [];
    const hints = [];
    let edited;
    let confirm = false;
    let owner = 'feedback-parent';
    const ctx = {
      hasUI: true, model, agent: { kind: 'main' }, sessionManager: { getSessionId: () => owner },
      ui: {
        setStatus: (_key, value) => hints.push(value),
        editor: async (_title, prefill) => { prefills.push(prefill); return edited; },
        confirm: async (_title, summary) => { confirmations.push(summary); return confirm; },
        notify: (message, type) => notices.push({ message, type }),
      },
    };
    async function emit(event, data, context = ctx) {
      for (const handler of events.get(event) ?? []) await handler(data, context);
    }
    const start = (data = { reason: 'prompt' }) => emit('before_agent_start', data);
    const end = (data, stopReason = 'stop') => emit('agent_end', { messages: [{ role: 'assistant', stopReason }], ...data });
    const call = (name, args, context = ctx) => registered.get(name).execute('archive-call', args, undefined, undefined, context);
    const miss = () => call(search, { query: 'private miss', ref });
    const misses = () => call(batch, { items: [{ query: 'miss 1' }, { query: 'miss 2' }] });
    const command = args => commands.get('foldport-feedback').handler(args, ctx);

    await start({ reason: 'revive' });
    await misses();
    await end();
    await start();
    await miss();
    await call(search, { query: 'hit' });
    await call(batch, { items: [{ query: 'truncated' }, { query: 'error' }, { query: 'miss' }] });
    await call(retrieve, { ref });
    await call(retrieve, { ref, offset: 500 });
    await end();
    assert.deepEqual(hints, []);

    await start();
    await misses();
    await end({}, 'aborted');
    assert.deepEqual(hints, []);
    await start();
    await miss();
    await end({ willContinue: true, awaitingAsyncWork: true });
    await emit('turn_start', {});
    await miss();
    await end({ willContinue: true });
    assert.deepEqual(hints, []);
    await end();
    await end();
    assert.equal(hints.length, 1);
    assert.match(hints[0], /多次检索.*\/foldport-feedback/);
    assert.deepEqual(submits, []);

    await command('');
    assert.match(prefills.at(-1), new RegExp(ref));
    assert.doesNotMatch(prefills.at(-1), /private miss/);
    assert.deepEqual(confirmations, []);
    edited = '改善历史证据检索\n\n期望能找到旧决策。';
    await command('');
    assert.deepEqual(submits, []);
    confirm = true;
    edited = '只有标题';
    await command('');
    assert.equal(notices.at(-1).type, 'warning');
    assert.deepEqual(submits, []);
    edited = '改善历史证据检索\n\n期望能找到旧决策。';
    failSubmission = true;
    await command('');
    assert.match(notices.at(-1).message, /提交失败.*ticket store unavailable/);
    assert.match(hints.at(-1), /多次检索/);
    failSubmission = false;
    await command('');
    assert.deepEqual(submits.at(-1), { owner, profile: 'feedback-profile',
      args: { summary: '改善历史证据检索', details: '期望能找到旧决策。' } });
    assert.match(notices.at(-1).message, /#42 已提交/);
    assert.equal(hints.at(-1), undefined);

    await start();
    await misses();
    await end();
    assert.equal(hints.length, 2);
    await start();
    await call(retrieve, { ref });
    await call(retrieve, { ref });
    await end();
    assert.match(hints.at(-1), /重复读取同一归档页/);
    owner = 'feedback-other';
    await emit('session_switch', {});
    assert.equal(hints.at(-1), undefined);
    edited = undefined;
    await command('');
    assert.equal(prefills.at(-1), '');
    edited = '手动需求\n需要一个手动入口。';
    await command('手动需求');
    assert.equal(prefills.at(-1), '手动需求');
    assert.equal(submits.at(-1).owner, 'feedback-other');
    await start();
    await misses();
    await end();
    assert.match(hints.at(-1), /多次检索/);
  } finally {
    await server.stop(true);
  }
});
