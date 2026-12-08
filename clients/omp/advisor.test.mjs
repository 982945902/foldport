import assert from 'node:assert/strict';
import { test } from 'node:test';
import { registerFoldport } from './foldport.mjs';

const advisorNames = ['foldport_retrieve', 'foldport_expand', 'foldport_submit_summary', 'foldport_search',
  'foldport_search_batch', 'search_context_batch', 'foldport_retrieve_batch'];
const names = [...advisorNames, 'foldport_submit_ticket'];
const tools = names.map(name => ({ name, description: name, inputSchema: { type: 'object' }, 'x-foldport-approval': 'read' }));

function extension() {
  const events = new Map();
  const registered = new Map();
  const entries = [];
  let wire;
  let active = [];
  const pi = {
    on(event, handler) { events.set(event, [...(events.get(event) ?? []), handler]); },
    registerProvider(name, definition) { wire = { name, ...definition }; },
    registerTool(definition) { registered.set(definition.name, definition); },
    appendEntry(customType, data) { entries.push({ customType, data }); },
    getAllTools: () => [...registered.values()],
    getActiveTools: () => active,
    setActiveTools: next => { active = next; },
  };
  return { pi, registered, events, entries, get wire() { return wire; } };
}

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
    },
  });
  try {
    const client = extension();
    registerFoldport(client.pi, {
      baseUrl: `http://127.0.0.1:${server.port}/v1`, profile: 'primary', advisorProfile: 'advisor-only', advisorContextBudgetTokens: 24000,
    });
    const { wire, events } = client;
    const model = { ...wire.models[0], provider: wire.name, api: wire.api, baseUrl: wire.baseUrl };
    const sessionManager = { getSessionId: () => 'parent-session', getLeafEntry: () => ({ id: 'parent-tip' }), getChildren: () => [] };
    const ctx = { model, sessionManager, agent: { kind: 'main' } };
    for (const callback of events.get('session_start')) await callback({}, ctx);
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
    const checkpoint = client.registered.get('foldport_task_checkpoint');
    const snapshot = { goal: 'Continue QA', stage: 'verify', next: 'Check the report' };
    await checkpoint.execute('save-checkpoint', { action: 'save', snapshot }, undefined, undefined, ctx);
    assert.deepEqual(client.entries[0].data, { owner: 'parent-session', snapshot });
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
    const [firstTools, siblingTools, rebuiltTools] = await Promise.all([first, sibling, rebuilt].map(prepare));
    assert.deepEqual(firstTools.map(tool => tool.name), advisorNames);
    const [main, left, right, next] = await Promise.all([
      send('main', [...client.registered.values()]), send('left', firstTools, first),
      send('right', siblingTools, sibling), send('next', rebuiltTools, rebuilt),
    ]);
    assert.ok(main.body.tools.some(tool => tool.name === checkpoint.name));
    for (const review of [left, right, next]) assert.ok(!review.body.tools.some(tool => tool.name === checkpoint.name));
    assert.equal(main.owner, 'parent-session');
    assert.equal(main.profile, 'primary');
    assert.equal(main.headers.get('x-foldport-request-kind'), 'main');
    assert.equal(main.headers.get('x-foldport-history-budget-tokens'), null);
    assert.equal(main.headers.get('x-foldport-omp-lineage'), 'parent-tip');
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
      assert.equal(response.headers.get('x-session-id'), response.owner);
      assert.equal(response.headers.get('session_id'), response.owner);
      assert.equal(response.headers.get('x-foldport-history-budget-tokens'), '24000');
      assert.equal(response.headers.get('x-foldport-context-tokens'), String(model.contextWindow));
      assert.equal(response.headers.get('x-foldport-omp-tip'), null);
      assert.equal(response.headers.get('x-foldport-omp-lineage'), null);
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
    assert.equal(stateless.headers.get('x-foldport-omp-lineage'), null);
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
