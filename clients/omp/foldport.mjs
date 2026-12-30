// For Bili imports set FOLDPORT_PROFILE=migrated, FOLDPORT_MODEL=auto/gpt-6.2-astra and BILI_JEV_CCR=1
// in OMP and select foldport/auto/gpt-6.2-astra. Responses and MCP use /v1/responses and /mcp by default.
// These bare SDK imports are resolved by OMP's extension loader, including in the standalone binary.
import { AsyncLocalStorage } from 'node:async_hooks';
import { createHash, randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { basename, dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { streamSimple } from '@oh-my-pi/pi-ai';
import { buildModel } from '@oh-my-pi/pi-catalog/build';
import { registerAutoMemory } from './auto-memory.mjs';
import { registerDurableQueue } from './durable-queue.mjs';
import { registerHandoff, requestBranch } from './handoff.mjs';
import { discoverModels } from './model-catalog.mjs';
import { runTaskCheckpoint, taskCheckpointTool } from './task-checkpoint.mjs';
import { branchMemoryReader, registerMemorySleep } from './task-memory.mjs';
import { loadTools, loadSchemas, projectToolCatalog } from './tool-discovery.mjs';
import { readShareKey, sharingCall, localHistory } from './shared-history.mjs';

const provider = 'foldport';
const api = 'foldport-openai-responses'; // A custom stream must not replace the built-in Responses API.
// OMP can dispatch through another session's registration for this custom API.
// Share only the async handoff across extension copies; the hook owns session state.
const requestKey = Symbol.for('foldport.omp.responses.request.v1');
const request = globalThis[requestKey] ??= new AsyncLocalStorage();
const runHeader = 'X-Foldport-Omp-Run-Id';
const noteHeader = 'X-Foldport-Omp-Branch-Note';
const shareHeader = 'X-Foldport-Share-Key';
const toolPrefix = '[Foldport] ';

function toolSources(catalog, tools) {
  const sources = Object.create(null);
  let bytes = 2;
  for (const [name, tool] of catalog) {
    if (!/^[a-zA-Z0-9_.-]{1,128}$/.test(name)) continue;
    const source = tools.has(name) ? 'Foldport' : tool.mcpServerName ? `MCP:${tool.mcpServerName}` : tool.sourceInfo?.source;
    if (typeof source !== 'string' || !/^[a-zA-Z0-9_.:-]{1,96}$/.test(source)) continue;
    bytes += name.length + source.length + 6;
    if (bytes > 8192) break;
    sources[name] = source;
  }
  return JSON.stringify(sources);
}
const advisorToolNames = new Set([
  'foldport_submit_summary', 'foldport_expand', 'foldport_retrieve', 'foldport_search',
  'foldport_search_batch', 'search_context_batch', 'foldport_retrieve_batch',
]);
const extensionPath = fileURLToPath(import.meta.url);
const feedbackCommand = 'foldport-feedback';
const feedbackInterval = 10 * 60 * 1000;
const feedbackSearches = new Set(['foldport_search', 'foldport_search_batch', 'search_context', 'search_context_batch']);
const feedbackReads = new Set(['foldport_retrieve', 'foldport_retrieve_batch', 'foldport_expand']);

function observeArchiveFeedback(run, tool, args, text) {
  const search = feedbackSearches.has(tool);
  if (!search && !feedbackReads.has(tool)) return;
  let result;
  try { result = JSON.parse(text); } catch { return; }
  const items = tool.endsWith('_batch') ? result?.results : [search ? { hits: result } : { page: result }];
  if (!Array.isArray(items)) return;
  for (const [index, item] of items.entries()) {
    if (item?.error || item?.truncated) continue;
    if (search) {
      if (item?.hits !== null && !Array.isArray(item?.hits)) continue;
      if (item.hits?.length) {
        run.misses = 0;
        run.missedRefs.clear();
      } else {
        run.misses++;
        const ref = (args.items?.[index] ?? args).ref;
        if (run.missedRefs.size < 3 && /^fp_[A-Za-z0-9_-]{22}$/.test(ref)) run.missedRefs.add(ref);
      }
    } else {
      const { ref, offset } = item?.page ?? {};
      if (!/^fp_[A-Za-z0-9_-]{22}$/.test(ref) || !Number.isSafeInteger(offset)) continue;
      const key = `${ref}:${offset}`;
      if (run.pages.has(key)) run.repeatedPage = key;
      else run.pages.add(key);
    }
  }
}

function archiveFeedbackDraft(run) {
  if (run.misses >= 2) {
    const refs = run.missedRefs.size ? `\n归档引用 ${[...run.missedRefs].join('、')}` : '';
    return { kind: 'search', title: '本轮多次检索归档无结果', details: `本轮连续 ${run.misses} 次归档查询无匹配结果。${refs}` };
  }
  if (run.repeatedPage) {
    const [ref, offset] = run.repeatedPage.split(':');
    return { kind: 'retrieve', title: '本轮重复读取同一归档页', details: `本轮重复读取了 ${ref}，字节偏移 ${offset}。` };
  }
}

// OMP's provider options carry an ephemeral session ID but omit its usage purpose.
function sidePromptPurpose(messages) {
  const last = messages.at(-1);
  if (last?.role !== 'user') return;
  const text = typeof last.content === 'string' ? last.content : last.content?.[0]?.text;
  if (typeof text !== 'string') return;
  for (const [tag, purpose] of [['composer-prediction', 'composer-prediction'], ['recap', 'recap'],
    ['progress-check', 'task-completion-probe']]) {
    if (text.startsWith(`<${tag}>\n`) && text.trimEnd().endsWith(`</${tag}>`)) return purpose;
  }
}

// OMP joins an upgraded extension before suspending the preceding one. During
// that session_start its catalog still includes the preceding release's tools.
function ownedTool(info) {
  if (!info || info.mcpServerName) return false;
  if (info.description?.startsWith(toolPrefix)) return true;
  const origin = info.sourceInfo;
  if (!/\bfoldport\b|\bfoldport_/i.test(info.description ?? '')) return false;
  if (origin?.source !== 'extension' || typeof origin.path !== 'string') return false;
  if (origin.path === extensionPath) return true;
  // Older releases predate the description marker. Match the same installed
  // entry across version directories, keeping unrelated extension names free.
  const releases = dirname(dirname(extensionPath));
  return basename(releases) === 'releases' && dirname(dirname(origin.path)) === releases &&
    basename(origin.path) === basename(extensionPath);
}
// OMP runs on Bun. Its built-in fetch stays independent of extensions that wrap globalThis.fetch.
const localFetch = globalThis.Bun?.fetch.bind(globalThis.Bun) ?? globalThis.fetch;
const localKey = 'foldport-local-no-auth'; // OMP requires a key when registering a provider.

function loopbackBase(address) {
  const url = new URL(address);
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password || url.search || url.hash ||
      !(url.hostname === 'localhost' || url.hostname === '[::1]' || /^127(?:\.\d{1,3}){3}$/.test(url.hostname))) {
    throw new Error('FOLDPORT_BASE_URL must be a loopback HTTP(S) base URL without credentials, query or fragment');
  }
  return url.href.replace(/\/+$/, '');
}

function sessionId(ctx) {
  const id = ctx.sessionManager.getSessionId();
  if (typeof id !== 'string' || !id || id.length > 512 || /[^\x21-\x7e]/.test(id)) {
    throw new Error('Foldport requires an actual OMP conversation ID');
  }
  return id;
}

function advisorSessionId({ parentSessionId, slug, generation }) {
  const key = JSON.stringify([parentSessionId, slug, generation]);
  return `omp-advisor-${createHash('sha256').update(key).digest('hex')}`;
}

// The OMP event bus belongs to this extension instance. A provider registration
// can be shared, so only the request hook may snapshot the local run.
function trackRuns(pi) {
  if (!pi.events?.on) return;
  const active = new Map();
  const valid = value => typeof value === 'string' && /^[a-zA-Z0-9_][a-zA-Z0-9._:-]{0,127}$/.test(value);
  const unsubscribe = pi.events.on('agent-telemetry:run:v1', event => {
    if (!valid(event?.sessionId)) return;
    const { phase, sessionId, runId } = event;
    const runs = active.get(sessionId);
    if (phase === 'start') {
      if (!valid(runId)) active.delete(sessionId);
      else if (runs) runs.add(runId);
      else active.set(sessionId, new Set([runId]));
    } else if (phase === 'end' && runs?.delete(runId) && !runs.size) active.delete(sessionId);
  });
  for (const name of ['session_switch', 'session_clear', 'session_tree']) pi.on(name, () => active.clear());
  pi.on('session_shutdown', () => {
    active.clear();
    unsubscribe?.();
  });
  return session => {
    const runs = active.get(session);
    if (runs?.size === 1) return runs.values().next().value;
  };
}

// A per-request fallback can use the selected model's tool snapshot without a new agent-start event.
// Filter declarations only. Prior calls/results stay intact on provider or profile changes.
function filterTools(payload, registered, selection) {
  const container = payload?.toolConfig ?? payload;
  if (!Array.isArray(container?.tools)) return;
  const hidden = tool => {
    const name = tool?.name ?? tool?.function?.name ?? tool?.toolSpec?.name;
    if (selection?.conflicts.has(name)) return true;
    const description = tool?.description ?? tool?.function?.description ?? tool?.toolSpec?.description;
    const ours = description?.startsWith(toolPrefix);
    if (selection?.tools.has(name)) return !ours;
    return ours || (description == null && registered.has(name));
  };
  let tools;
  for (let i = container.tools.length - 1; i >= 0; i--) {
    const tool = container.tools[i];
    const key = tool?.functionDeclarations ? 'functionDeclarations' : tool?.type === 'namespace' ? 'tools' : undefined;
    const group = key && tool[key];
    if (hidden(tool)) {
      (tools ??= container.tools.slice()).splice(i, 1);
    } else if (Array.isArray(group) && group.some(hidden)) {
      tools ??= container.tools.slice();
      const kept = group.filter(declaration => !hidden(declaration));
      if (kept.length) tools[i] = { ...tool, [key]: kept };
      else tools.splice(i, 1);
    }
  }
  if (tools) return payload.toolConfig ? { ...payload, toolConfig: { ...container, tools } } : { ...payload, tools };
}

function textOf(message) {
  if (typeof message.content === 'string') return message.content;
  if (message.content?.length === 1 && message.content[0].type === 'text') return message.content[0].text;
}

function prepareOMPContext(context) {
  let marker;
  let messages;
  const source = context.messages;
  for (let i = 0; i < source.length; i++) {
    const m = source[i];
    if (m.role === 'custom' && m.customType === 'jev-harness') {
      // The Responses SDK only encodes user and developer context messages.
      messages ??= source.slice();
      messages[i] = { ...m, role: 'developer' };
      continue;
    }
    // The SDK drops customType and sends developer messages as user items.
    // Carry provenance through encoding without trusting user-provided text.
    if (m.attribution !== 'agent') continue;
    const text = textOf(m);
    if (!(m.role === 'developer' && text?.startsWith('<kata_todo>\n')) &&
        !(m.role === 'user' && m.customType === 'foldport:branch-notes' && text?.startsWith('[Foldport branch notes]\n'))) continue;
    marker ??= `foldport-context-${randomUUID()}:`;
    messages ??= source.slice();
    messages[i] = { ...m, content: [{ type: 'text', text: marker + text }] };
  }
  const isBackground = m => m.attribution === 'agent' && (m.role === 'user' ||
    m.role === 'developer' && textOf(m)?.startsWith('<system-notice>\n')) || m.synthetic && !m.userInitiated;
  // Developer and tagged Jev overlays supply context for a turn already in progress.
  // OMP asides can also arrive as agent-attributed user messages.
  const last = source.findLast(m => m.customType !== 'jev-harness' &&
    (m.role !== 'developer' || m.userInitiated || isBackground(m)));
  const agentTurn = !!last && !last.userInitiated && isBackground(last);
  return { context: messages ? { ...context, messages } : context, marker, agentTurn };
}

function restoreOMPContext(payload, marker) {
  if (!marker || !Array.isArray(payload.input)) return;
  const notes = [];
  for (let i = 0; i < payload.input.length; i++) {
    const item = payload.input[i];
    const part = item.content?.[0];
    if ((item.role !== 'user' && item.role !== 'developer') || item.content?.length !== 1 || part?.type !== 'input_text' || !part.text?.startsWith(marker)) continue;
    const text = part.text.slice(marker.length);
    const role = text.startsWith('<kata_todo>\n') ? 'developer' : 'user';
    payload.input[i] = { ...item, role, content: [{ ...part, text }] };
    if (role === 'user') notes.push(payload.input[i]);
  }
  return notes.length ? notes : undefined;
}

export function loadFoldportClientConfig(filename) {
  const config = JSON.parse(readFileSync(filename, 'utf8'));
  if (!config || typeof config !== 'object' || Array.isArray(config)) throw new Error('Foldport client config must be an object');
  const { base_url: baseUrl, profile, advisor_profile: advisorProfile, advisor_context_budget_tokens: advisorContextBudgetTokens,
    models_file: modelsFile, model_routes: modelRoutes, model_refresh_seconds: modelRefreshSeconds,
    mcp_schema_threshold_bytes: mcpSchemaThresholdBytes, auto_memory: autoMemory, memory_recall: memoryRecall,
    shared_keys_file: sharedKeysFile } = config;
  if (advisorProfile !== undefined && (typeof advisorProfile !== 'string' || !advisorProfile)) {
    throw new Error('advisor_profile must be a nonempty profile name');
  }
  if (modelsFile !== undefined && (typeof modelsFile !== 'string' || !modelsFile)) {
    throw new Error('models_file must be a nonempty path');
  }
  const path = modelsFile === undefined ? undefined : resolve(dirname(filename), modelsFile);
  if (sharedKeysFile !== undefined && (typeof sharedKeysFile !== 'string' || !sharedKeysFile)) {
    throw new Error('shared_keys_file must be a nonempty path');
  }
  const options = { baseUrl, profile, advisorProfile, advisorContextBudgetTokens, modelRoutes, mcpSchemaThresholdBytes, autoMemory, memoryRecall,
    sharedKeysFile: sharedKeysFile === undefined ? undefined : resolve(dirname(filename), sharedKeysFile) };
  if (modelRefreshSeconds !== undefined) return { ...options, modelRefreshSeconds, modelCacheFile: path };
  return { ...options, models: path && JSON.parse(readFileSync(path, 'utf8')) };
}

export default function foldport(pi) {
  const filename = process.env.FOLDPORT_CLIENT_CONFIG;
  return registerFoldport(pi, filename ? loadFoldportClientConfig(filename) : undefined);
}

export function registerFoldport(pi, {
  profile = process.env.FOLDPORT_PROFILE || 'judged',
  advisorProfile = process.env.FOLDPORT_ADVISOR_PROFILE || 'migrated',
  advisorContextBudgetTokens = 128000,
  modelId = process.env.FOLDPORT_MODEL || 'auto/gpt-6.2-sol',
  baseUrl: address = process.env.FOLDPORT_BASE_URL || 'http://127.0.0.1:18643/v1',
  models = [{
    id: modelId, name: `Foldport (${modelId})`, input: ['text', 'image'], reasoning: true,
    contextWindow: 262144, maxTokens: 32768, preferWebsockets: false,
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
  }],
  modelRoutes = {},
  modelRefreshSeconds, modelCacheFile, mcpSchemaThresholdBytes = 0, autoMemory = false, memoryRecall = false, sharedKeysFile,
} = {}) {
  if (typeof autoMemory !== 'boolean') throw new Error('auto_memory must be a boolean');
  if (typeof memoryRecall !== 'boolean') throw new Error('memory_recall must be a boolean');
  if (sharedKeysFile !== undefined && (typeof sharedKeysFile !== 'string' || !sharedKeysFile)) {
    throw new Error('shared_keys_file must be a nonempty path');
  }
  if (!Number.isSafeInteger(advisorContextBudgetTokens) || advisorContextBudgetTokens <= 0 || advisorContextBudgetTokens > 2147483647) {
    throw new Error('advisor_context_budget_tokens must be a positive 32-bit integer');
  }
  if (!Number.isSafeInteger(mcpSchemaThresholdBytes) || mcpSchemaThresholdBytes < 0) {
    throw new Error('mcp_schema_threshold_bytes must be a nonnegative integer');
  }
  const baseUrl = loopbackBase(address);
  const responsesUrl = `${baseUrl}/responses`;
  const mcpUrl = new URL('../mcp', `${baseUrl}/`);
  const handoffUrl = new URL('../_foldport/omp/handoff-source', `${baseUrl}/`);
  const memoryUrl = new URL('../_foldport/omp/memory-rank', `${baseUrl}/`);
  const evidenceUrl = new URL('../_foldport/omp/memory-evidence', `${baseUrl}/`);
  const apiKey = process.env.FOLDPORT_API_KEY || localKey;
  if (!Array.isArray(models) || !models.length || models.some(model => typeof model?.id !== 'string' || !model.id)) {
    throw new Error('Foldport requires a model catalog with nonempty model IDs');
  }
  const dynamic = modelRefreshSeconds !== undefined;
  if (dynamic && (!Number.isSafeInteger(modelRefreshSeconds) || modelRefreshSeconds < 1 || modelRefreshSeconds > 2147483)) {
    throw new Error('model_refresh_seconds must be a positive integer within the timer range');
  }
  let modelIds = new Set(models.map(model => model.id));
  if (modelIds.size !== models.length) throw new Error('Duplicate Foldport model ID');
  if (!modelRoutes || typeof modelRoutes !== 'object' || Array.isArray(modelRoutes)) throw new Error('model_routes must be an object');
  const updateModels = modelRoutes.configuration_update ?? [];
  if (!Array.isArray(updateModels) || updateModels.some(id => typeof id !== 'string' || !id.trim())) {
    throw new Error('model_routes.configuration_update must list exact Foldport model IDs');
  }
  const usesConfigurationUpdate = model => updateModels.includes(model.id) && model.reasoning === true && model.reasoningMode !== 'pro';
  const { providers: routeProviders = [], aliases = {}, context_windows: windows } = modelRoutes;
  if (windows !== undefined && (!windows || typeof windows !== 'object' || Array.isArray(windows) ||
      Object.entries(windows).some(([id, size]) => !id || !Number.isSafeInteger(size) || size <= 0))) {
    throw new Error('model_routes.context_windows must map model IDs to positive token counts');
  }
  if (!Array.isArray(routeProviders) || routeProviders.some(name => typeof name !== 'string' || !name || name === provider)) {
    throw new Error('model_routes.providers must list source providers other than foldport');
  }
  if (!aliases || typeof aliases !== 'object' || Array.isArray(aliases) ||
      Object.entries(aliases).some(([from, to]) => !from || typeof to !== 'string' || !to || (!dynamic && !modelIds.has(to)))) {
    throw new Error('model_routes.aliases must map model IDs to entries in the Foldport catalog');
  }
  const routedProviders = new Set(routeProviders);
  const modelAliases = new Map(Object.entries(aliases));
  // A removed model can still own an in-flight request. Only new routes require current membership.
  const isOurModel = model => model?.provider === provider && model.api === api && model.baseUrl === baseUrl &&
    (dynamic || modelIds.has(model.id));
  const registered = new Map(); // Native name -> last definition registered with OMP.
  const discovered = new Set();
  const advisorSelections = new WeakMap();
  const currentRun = trackRuns(pi);
  let selection;
  let catalog;
  let revision = 0;
  let summaryTurn = 0;
  let summaryVisible = false;
  let feedbackRun;
  let feedbackDraft;
  let feedbackVisible = false;
  const feedbackShown = new Map();
  const dispatched = new WeakSet();

  function clearSummaryStatus(_event, ctx) {
    summaryTurn++;
    if (!summaryVisible) return;
    summaryVisible = false;
    if (ctx.hasUI) ctx.ui.setStatus('foldport-summary', undefined);
  }
  pi.on('turn_start', clearSummaryStatus);
  pi.on('session_switch', clearSummaryStatus);

  function clearFeedbackStatus(ctx) {
    if (feedbackVisible && ctx.hasUI) ctx.ui.setStatus(feedbackCommand, undefined);
    feedbackVisible = false;
  }

  pi.on('before_agent_start', (event, ctx) => {
    if (!ctx.hasUI || ctx.agent?.kind !== 'main' || event.reason === 'revive') return;
    clearFeedbackStatus(ctx);
    feedbackRun = { owner: sessionId(ctx), misses: 0, missedRefs: new Set(), pages: new Set() };
  });
  pi.on('agent_end', (event, ctx) => {
    if (!feedbackRun || !ctx.hasUI || ctx.agent?.kind !== 'main' || event.willContinue || event.awaitingAsyncWork ||
        feedbackRun.owner !== sessionId(ctx)) return;
    const run = feedbackRun;
    feedbackRun = undefined;
    if (event.messages.findLast(message => message.role === 'assistant')?.stopReason !== 'stop') return;
    const draft = archiveFeedbackDraft(run);
    if (!draft) return;
    const now = performance.now();
    feedbackDraft = { ...draft, expires: now + feedbackInterval };
    if (now < (feedbackShown.get(draft.kind) ?? 0)) return;
    feedbackShown.set(draft.kind, feedbackDraft.expires);
    feedbackVisible = true;
    ctx.ui.setStatus(feedbackCommand, `Foldport · ${draft.title} · /${feedbackCommand}`);
  });
  pi.on('session_switch', (_event, ctx) => {
    if (ctx.agent?.kind !== 'main') return;
    clearFeedbackStatus(ctx);
    feedbackRun = feedbackDraft = undefined;
    feedbackShown.clear();
  });

  pi.registerCommand(feedbackCommand, {
    description: '向 Foldport 提交需求或使用反馈',
    async handler(args, ctx) {
      if (!ctx.hasUI || ctx.agent?.kind !== 'main') return;
      const owner = sessionId(ctx);
      const draft = !args.trim() && feedbackDraft?.expires > performance.now() ? feedbackDraft : undefined;
      const prefill = draft ? `${draft.title}\n\n${draft.details}\n\n` : args.trim();
      const edited = await ctx.ui.editor('Foldport 需求 · 首行写标题，正文写现象和期望', prefill);
      if (edited === undefined) return;
      const [first, ...body] = edited.trim().split(/\r?\n/);
      const summary = first.trim();
      const details = body.join('\n').trim();
      if (!summary || !details || [...summary].length > 256 || [...details].length > 1024) {
        ctx.ui.notify('请填写标题和正文，标题最多 256 字符，正文最多 1024 字符。', 'warning');
        return;
      }
      if (!await ctx.ui.confirm('提交 Foldport 需求', summary) || sessionId(ctx) !== owner) return;
      try {
        const result = await executeTool('foldport_submit_request', randomUUID(), { summary, details }, AbortSignal.timeout(3000), owner);
        const { ticket_id: ticket } = JSON.parse(result.content[0].text);
        if (!Number.isSafeInteger(ticket) || ticket < 1) throw new Error('Foldport 未返回需求编号');
        if (feedbackDraft === draft) {
          feedbackDraft = undefined;
          clearFeedbackStatus(ctx);
        }
        ctx.ui.notify(`Foldport 需求 #${ticket} 已提交`, 'info');
      } catch (error) {
        ctx.ui.notify(`Foldport 需求提交失败 · ${error.message}`, 'error');
      }
    },
  });

  pi.on('tool_call', ({ toolName, input }, ctx) => {
    if (!isOurModel(ctx.model)) return;
    let source;
    switch (toolName) {
      case 'eval': source = input.code; break;
      case 'bash': source = input.command; break;
      case 'edit': source = input.input; break;
      case 'write': source = input.content; break;
      default: return;
    }
    if (typeof source !== 'string') return;
    const preview = source.trimStart();
    const ref = /^# \[Foldport archived (eval|bash|edit|write) argument: (fp_[A-Za-z0-9_-]{22})\]/.exec(preview)?.[2] ??
      /^(?:\/\/ \[Foldport archived eval script|# \[Foldport archived bash command): (fp_[A-Za-z0-9_-]{22})\]/.exec(preview)?.[1];
    if (!ref) return;
    const prefix = preview.startsWith('//') ? '//' : '#';
    if ((toolName === 'eval' || toolName === 'bash') &&
        !preview.split('\n').every(line => !line.trim() || line.trimStart().startsWith(prefix))) return;
    return { block: true, reason: `This tool call did not run because its input contains a Foldport archive preview. Retrieve ${ref} from the current conversation and submit the exact source.` };
  });

  function headersFor(id, initial, requestProfile = profile) {
    const headers = new Headers(initial);
    headers.delete(shareHeader);
    if (id) headers.set('X-Foldport-Session', id);
    else {
      for (const key of [...headers.keys()]) {
        if (/^x-(bili|foldport)-/i.test(key)) headers.delete(key);
      }
      headers.set('X-Foldport-Stateless', '1');
    }
    headers.set('X-Foldport-Profile', requestProfile);
    return headers;
  }

  const branchMemory = branchMemoryReader();
  registerMemorySleep(pi);
  registerDurableQueue(pi);
  async function memoryRequest(url, owner, body, timeout, signal) {
    const deadline = AbortSignal.timeout(timeout);
    try {
      const response = await localFetch(url, {
        method: 'POST', headers: headersFor(owner, { 'Content-Type': 'application/json' }),
        body: JSON.stringify(body), signal: signal ? AbortSignal.any([signal, deadline]) : deadline,
        proxy: false, redirect: 'error',
      });
      if (response.status === 200) return await response.json();
      await response.body?.cancel();
    } catch (error) {
      signal?.throwIfAborted();
      if (!deadline.aborted && !(error instanceof SyntaxError || error instanceof TypeError || error.code)) throw error;
    }
  }
  const scoreMemory = memoryRecall ? (owner, query, passages, signal) =>
    memoryRequest(memoryUrl, owner, { query, passages }, 1400, signal) : undefined;
  const bindLearning = autoMemory ? registerAutoMemory(pi, {
    isOurModel,
    remoteName: (owner, name) => selection?.owner === owner ? selection.tools.get(name)?.remote : undefined,
  }) : undefined;
  registerHandoff(pi, {
    isOurModel, sessionId, memoryFor: memoryRecall ? branchMemory : undefined, scoreMemory,
    readEvidence: (owner, items, hints) => memoryRequest(evidenceUrl, owner, { items, hints }, 400),
    async sourceFor(owner, boundary) {
      const url = new URL(handoffUrl);
      if (boundary) url.searchParams.set('boundary', boundary);
      const response = await localFetch(url, {
        headers: headersFor(owner, { Accept: 'application/json' }),
        signal: AbortSignal.timeout(1250), proxy: false, redirect: 'error',
      });
      if (response.status === 204) return;
      if (!response.ok) {
        await response.body?.cancel();
        if (response.status === 404) return;
        throw new Error(`Foldport handoff returned HTTP ${response.status}`);
      }
      return response.json();
    },
    toolName(owner, remote) {
      if (selection?.owner !== owner) return;
      for (const [name, tool] of selection.tools) if (tool.remote === remote) return name;
    },
  });

  pi.on('advisor_prepare', async ({ advisor, signal }, ctx) => {
    if (!isOurModel(ctx.model)) return;
    let selected = advisorSelections.get(advisor);
    if (!selected) {
      selected = { owner: advisorSessionId(advisor), profile: advisorProfile, tools: [], nextCheck: 0 };
      advisorSelections.set(advisor, selected);
    }
    if (performance.now() >= selected.nextCheck) await (selected.pending ??= refreshCatalog(selected, signal));
    if (selected.snapshot?.catalog !== selected.tools) {
      const definitions = selected.tools.filter(tool => advisorToolNames.has(tool.name)).map(tool =>
        toolDefinition(tool, tool.name, (callId, args, signal, ctx) => {
          if (ctx.advisor !== advisor || !isOurModel(ctx.model)) throw new Error(`${tool.name} is inactive for this advisor`);
          return executeTool(tool.name, callId, args, signal, selected.owner, selected.profile);
        }));
      selected.snapshot = { catalog: selected.tools, definitions,
        tools: new Map(definitions.map(tool => [tool.name, tool])), conflicts: new Set() };
    }
    return { tools: selected.snapshot.definitions, contextBudgetTokens: advisorContextBudgetTokens };
  });

  // The request hook sees the local conversation even with --provider-session-id or a shared cache key.
  // Only the hook running for this request can supply its session and profile.
  pi.on('before_provider_request', ({ payload, advisor }, ctx) => {
    if (!isOurModel(ctx.model)) return filterTools(payload, registered);
    const binding = request.getStore();
    if (binding?.model !== ctx.model) return filterTools(payload, registered);
    if (advisor) {
      const selected = advisorSelections.get(advisor);
      const selection = selected?.snapshot;
      binding.owner = { id: selected?.owner ?? advisorSessionId(advisor), profile: advisorProfile,
        registered, selection, advisor: true };
      return filterTools(payload, registered, selection);
    }
    if (binding.sideSession) {
      binding.sideParent = sessionId(ctx);
      return filterTools(payload, registered);
    }
    const id = sessionId(ctx);
    const selected = selection?.owner === id ? selection : undefined;
    const turn = summaryTurn;
    const ui = ctx.hasUI ? ctx.ui : undefined;
    const branch = binding.main ? requestBranch(ctx.sessionManager) : undefined;
    // A retry can re-enter onPayload after the next run has already started.
    if (binding.main && ctx.agent?.kind === 'main' && currentRun) {
      binding.run ??= { session: id, id: currentRun(id) };
    }
    binding.owner = {
      id, profile, registered, selection: selected,
      branch,
      boundaryType: branch?.boundary && ctx.sessionManager.getEntry?.(branch.boundary)?.type,
      memory: branch && ctx.agent?.kind === 'main' ? branchMemory(ctx.sessionManager, id)?.header : undefined,
      learn: branch?.lineage && ctx.agent?.kind === 'main' ? bindLearning?.(id, branch) : undefined,
      showSummary: ui && (() => {
        if (turn !== summaryTurn || summaryVisible) return;
        summaryVisible = true;
        ui.setStatus('foldport-summary', 'Foldport · 本轮已触发后台摘要');
      }),
    };
    return filterTools(payload, registered, selected);
  });

  const providerConfig = {
    api, baseUrl, apiKey,
    streamSimple(model, context, options = {}) {
      if (model.provider !== provider || model.api !== api || model.baseUrl !== baseUrl) {
        throw new Error('Foldport provider endpoint mismatch');
      }
      // OMP custom model overlays retain compatConfig but can drop reasoningMode.
      // Never infer opt-in from the normalized ID alone. The SDK owns effort replay.
      const compat = model.compat?.supportsConfigurationUpdate === true && usesConfigurationUpdate(model)
        ? { ...model.compatConfig, supportsConfigurationUpdate: true } : model.compatConfig;
      const wireModel = buildModel({ ...model, api: 'openai-responses', compat });
      const childIdentity = options.parentSessionId && options.sessionId && options.sessionId !== options.parentSessionId;
      const ephemeral = childIdentity && options.sessionId.startsWith(`${options.parentSessionId}:side:`);
      // Ordinary agent turns, including subagents, carry the transform hook.
      // Cache refreshes reuse the same context object.
      const main = !ephemeral && typeof options.transformContext === 'function' && !options.prewarm &&
        !(options.maxTokens === 1 && dispatched.has(context));
      if (main) dispatched.add(context);
      const purpose = !main && sidePromptPurpose(context.messages);
      // An isolated routing identity also prevents Magpie from following the main cache key.
      const sideSession = !main && (childIdentity || purpose)
        ? `omp-side-${purpose || 'other'}-${createHash('sha256').update(childIdentity ? options.sessionId : randomUUID()).digest('hex').slice(0, 48)}`
        : undefined;
      const binding = { model, main, sideSession, sideParent: options.parentSessionId ?? options.sessionId };
      const omp = main ? prepareOMPContext(context) : undefined;
      return streamSimple(wireModel, omp?.context ?? context, {
        ...options,
        // An empty key tells the Responses SDK to skip its sessionId fallback.
        promptCacheKey: options.promptCacheKey ?? '',
        preferWebsockets: false, statefulResponses: false,
        // The outer custom API already holds the caller's dispatch permit.
        maxInFlightRequests: {}, beforeDispatch: undefined,
        async onPayload(payload, _wireModel, signal) {
          binding.owner = undefined;
          const notes = restoreOMPContext(payload, omp?.marker);
          const prepared = await request.run(binding, () => options.onPayload?.(payload, model, signal)) ?? payload;
          const owner = binding.owner;
          let body = filterTools(prepared, owner?.registered ?? registered, owner?.selection) ?? prepared;
          if (owner?.selection?.mcp && !owner.advisor) {
            body = projectToolCatalog(body, owner.selection, binding.main ? mcpSchemaThresholdBytes : 0);
          }
          // A co-loaded Bili extension can stamp its full-resend envelope in options.onPayload.
          // The native fetch bypasses its transport, so remove the fields that transport consumes.
          delete body.biliMsgIds;
          delete body.biliLedgerSeqs;
          if (body.biliOmpSyntheticPck === true && body.prompt_cache_key === body.biliJevHostSession) delete body.prompt_cache_key;
          delete body.biliOmpSyntheticPck;
          if (!owner && sideSession && typeof body.prompt_cache_key === 'string' && body.prompt_cache_key) {
            body.prompt_cache_key = sideSession;
          }
          // Ownership also permits authored history when Jev must keep tools inline.
          // The gateway verifies the exact native retrieval declaration before emitting a pointer.
          binding.native = owner?.selection?.tools.get('foldport_retrieve')?.remote === 'foldport_retrieve';
          if (owner?.advisor) {
            binding.native = Array.isArray(body.tools) && body.tools.some(tool => tool.type === 'function' &&
              tool.name === 'foldport_retrieve' && tool.description?.startsWith(toolPrefix) &&
              owner.selection?.tools.has(tool.name));
          }
          if (binding.native) {
            body.biliJevHostSession = owner.id;
            if (owner.memory && notes && Array.isArray(body.input)) {
              const proofs = [];
              let index = -1;
              for (const note of notes) {
                index = body.input.indexOf(note, index + 1);
                if (index < 0) break;
                proofs.push(`${index}:${createHash('sha256').update(JSON.stringify(note)).digest('hex')}`);
              }
              if (proofs.length === notes.length) owner.note = proofs.join(',');
            }
            if (owner.learn) owner.items = body.input;
            if (process.env.BILI_JEV_CCR === '1') delete body.biliJevCcr;
            else body.biliJevCcr = false;
          } else {
            delete body.biliJevHostSession;
            delete body.biliJevCcr;
          }
          return body;
        },
        async fetch(input, init) {
          const url = input instanceof Request ? input.url : String(input);
          if (url !== responsesUrl || init?.method !== 'POST') {
            throw new Error('Refusing to send Foldport session headers outside the configured Responses endpoint');
          }
          const owner = binding.owner;
          const headers = headersFor(owner?.id, init.headers, owner?.profile);
          const inheritedRun = headers.has(runHeader);
          headers.delete(runHeader);
          headers.delete('X-Foldport-Request-Kind');
          headers.delete('X-Foldport-Parent-Session');
          if (!owner && sideSession) {
            headers.set('X-Session-Id', sideSession);
            headers.set('session_id', sideSession);
            if (binding.sideParent) headers.set('X-Foldport-Parent-Session', binding.sideParent);
          }
          if (owner?.advisor) {
            headers.set('X-Foldport-Request-Kind', 'advisor');
            headers.set('X-Session-Id', owner.id);
            headers.set('session_id', owner.id);
          } else if (owner && binding.main) {
            headers.set('X-Foldport-Request-Kind', 'main');
            if (!inheritedRun && binding.run?.session === owner.id && binding.run.id) headers.set(runHeader, binding.run.id);
          }
          const branch = owner?.branch;
          headers.delete('X-Foldport-Omp-Tip');
          headers.delete('X-Foldport-Omp-Boundary');
          headers.delete('X-Foldport-Omp-Boundary-Type');
          headers.delete('X-Foldport-Omp-Tool-Sources');
          if (binding.main && owner?.selection?.sources) headers.set('X-Foldport-Omp-Tool-Sources', owner.selection.sources);
          headers.delete('X-Foldport-Omp-Lineage');
          headers.delete('X-Foldport-History-Budget-Tokens');
          headers.delete('X-Foldport-Omp-Agent-Turn');
          headers.delete('X-Foldport-Omp-Memory');
          headers.delete(noteHeader);
          headers.delete('X-Foldport-Omp-Learn');
          headers.delete('X-Foldport-Omp-Candidates');
          if (branch) {
            headers.set('X-Foldport-Omp-Tip', branch.tip);
            if (branch.boundary) headers.set('X-Foldport-Omp-Boundary', branch.boundary);
            if (owner.boundaryType === 'compaction' || owner.boundaryType === 'reset_boundary') {
              headers.set('X-Foldport-Omp-Boundary-Type', owner.boundaryType);
            }
          }
          if (binding.native) {
            headers.set('X-Bili-Plugin', 'omp');
            headers.set('X-Bili-Plugin-Conversation', owner.id);
            headers.set('X-Bili-Host-Recovery-Owner', 'omp');
            if (branch?.lineage) headers.set('X-Foldport-Omp-Lineage', branch.lineage);
            if (branch && owner.memory) headers.set('X-Foldport-Omp-Memory', owner.memory);
            if (branch?.lineage && owner.note) headers.set(noteHeader, owner.note);
            if (owner.learn && Array.isArray(owner.items)) headers.set('X-Foldport-Omp-Learn', 'v1');
            if (branch && omp?.agentTurn) headers.set('X-Foldport-Omp-Agent-Turn', '1');
            if (Number.isSafeInteger(model.contextWindow) && model.contextWindow > 0) {
              headers.set('X-Foldport-Context-Tokens', String(model.contextWindow));
            }
            if (owner.advisor) headers.set('X-Foldport-History-Budget-Tokens', String(advisorContextBudgetTokens));
          }
          if (headers.get('authorization') === `Bearer ${localKey}`) headers.delete('authorization');
          const response = await localFetch(input, { ...init, headers, proxy: false, redirect: 'error' });
          if (owner?.learn && response.ok) {
            owner.learn(response.headers.get('X-Foldport-Omp-Candidates'), owner.items);
          }
          if (response.headers.get('X-Foldport-Summary') === 'started') {
            owner?.showSummary?.();
          }
          return response;
        },
      });
    },
  };

  async function mcp(id, method, params, signal, owner, requestProfile, shareKey) {
    const headers = headersFor(owner, { 'Content-Type': 'application/json', Accept: 'application/json' }, requestProfile);
    headers.set('X-Foldport-Jev-Ccr', process.env.BILI_JEV_CCR === '1' ? '1' : '0');
    if (owner && shareKey) headers.set(shareHeader, shareKey);
    const response = await localFetch(mcpUrl, {
      method: 'POST', headers, signal, proxy: false, redirect: 'error',
      body: JSON.stringify({ jsonrpc: '2.0', id, method, params }),
    });
    if (!response.ok) {
      await response.body?.cancel();
      if (method === 'tools/list' && (response.status === 404 || response.status === 405)) return { tools: [] };
      throw new Error(`Foldport MCP returned HTTP ${response.status}`);
    }
    const rpc = await response.json();
    if (rpc.jsonrpc !== '2.0' || rpc.id !== id) throw new Error('Unexpected Foldport MCP response');
    if (rpc.error) throw new Error(`Foldport MCP: ${rpc.error.message}`);
    return rpc.result;
  }

  async function executeTool(name, callId, args, signal, owner, requestProfile, shareKey) {
    const result = await mcp(callId, 'tools/call', { name, arguments: args }, signal, owner, requestProfile, shareKey);
    const content = result?.content;
    if (!Array.isArray(content) || !content.length || content.some(part => part.type !== 'text' || typeof part.text !== 'string')) {
      throw new Error('Foldport MCP did not return text');
    }
    if (result.isError) throw new Error(content[0].text);
    return { content, details: {} };
  }

  function toolDefinition(tool, name, execute) {
    const approval = tool['x-foldport-approval'];
    return {
      name, label: name, description: toolPrefix + tool.description,
      // The OMP MCP bridge also passes plain JSON Schema to the shared argument validator.
      parameters: tool.inputSchema, approval: ['read', 'write', 'exec'].includes(approval) ? approval : 'exec',
      loadMode: 'essential', defaultInactive: true, strict: false,
      execute: (callId, args, signal, _onUpdate, ctx) => execute(callId, args, signal, ctx),
    };
  }

  function register(tool, name, present) {
    const signature = JSON.stringify([tool.description, tool.inputSchema, tool['x-foldport-approval']]);
    const previous = registered.get(name);
    if (present && previous?.remote === tool.name && previous.signature === signature) return previous;
    const entry = { remote: tool.name, signature };
    pi.registerTool(toolDefinition(tool, name, async (callId, args, signal, ctx) => {
      const owner = sessionId(ctx);
      if (!isOurModel(ctx.model) || selection?.owner !== owner || selection.tools.get(name) !== entry) {
        throw new Error(`${name} is inactive for this conversation or profile`);
      }
      if (tool === loadTools) return loadSchemas(pi, selection, args);
      if (tool === taskCheckpointTool) {
        if (ctx.agent?.kind !== 'main') throw new Error('Task checkpoints require the main OMP session');
        return runTaskCheckpoint(pi, args, signal, ctx, owner, scoreMemory);
      }
      const run = ctx.agent?.kind === 'main' && feedbackRun?.owner === owner ? feedbackRun : undefined;
      if (entry.remote === 'foldport_history' && args.mount === undefined) {
        if (ctx.advisor) throw new Error('Local history requires the native OMP session');
        return localHistory(ctx.sessionManager, args, signal);
      }
      const shareKey = !ctx.advisor && sharedKeysFile && sharingCall(entry.remote, args)
        ? readShareKey(sharedKeysFile, owner) : undefined;
      const result = await executeTool(entry.remote, callId, args, signal, owner, undefined, shareKey);
      if (run && run === feedbackRun) observeArchiveFeedback(run, entry.remote, args, result.content[0].text);
      return result;
    }));
    registered.set(name, entry);
    return entry;
  }

  async function applyTools(owner, declarations) {
    const catalog = new Map(pi.getAllTools().map(tool => [tool.name, tool]));
    const foreign = name => catalog.has(name) && !ownedTool(catalog.get(name));
    let mcp;
    if (owner && mcpSchemaThresholdBytes && !foreign(loadTools.name) && !declarations.some(t => t.name === loadTools.name)) {
      for (const tool of catalog.values()) {
        if (tool.mcpServerName && /^mcp__[a-zA-Z0-9_-]{1,59}$/.test(tool.name)) {
          (mcp ??= new Set()).add(tool.name);
        }
      }
      if (mcp) declarations = [...declarations, loadTools];
    }
    const canonical = new Set(declarations.map(tool => tool.name));
    const tools = new Map();
    const conflicts = new Set();
    let changed = false;
    for (const tool of declarations) {
      discovered.add(tool.name);
      let name = tool.name;
      let alias = 0;
      while (foreign(name) || tools.has(name) || (name !== tool.name && canonical.has(name))) {
        alias++;
        const suffix = alias === 1 ? '' : `_${alias}`;
        // Provider function names have a 64-character limit, including the prefix.
        name = `foldport_${tool.name.slice(0, 55 - suffix.length)}${suffix}`;
      }
      const previous = registered.get(name);
      const entry = register(tool, name, catalog.get(name)?.description === toolPrefix + tool.description);
      if (entry !== previous) changed = true;
      tools.set(name, entry);
    }
    // Other extensions keep their own active settings on a provider switch. Suppress their
    // colliding declarations only on Foldport, including after a profile removes its tool.
    if (owner) {
      for (const remote of discovered) if (foreign(remote)) conflicts.add(remote);
    }
    selection = { owner, tools, conflicts, mcp, sources: toolSources(catalog, tools) };
    const active = pi.getActiveTools();
    const keep = active.filter(name => {
      if (tools.has(name)) return true;
      const tool = catalog.get(name);
      return tool ? !ownedTool(tool) : !registered.has(name);
    });
    for (const name of tools.keys()) if (!active.includes(name)) keep.push(name);
    // setActiveTools waits for late registrations, including replacements under the same name.
    if (changed || keep.length !== active.length || keep.some((name, i) => name !== active[i])) await pi.setActiveTools(keep);
  }

  async function refreshCatalog(entry, reviewSignal) {
    const deadline = AbortSignal.timeout(3000);
    const signal = reviewSignal ? AbortSignal.any([reviewSignal, deadline]) : deadline;
    try {
      let shareKey;
      if (entry === catalog && sharedKeysFile) {
        try {
          shareKey = readShareKey(sharedKeysFile, entry.owner);
        } catch (error) {
          console.warn(`Foldport sharing disabled for this refresh: ${error.message}`);
        }
      }
      const result = await mcp('profile-tools', 'tools/list', {}, signal, entry.owner, entry.profile, shareKey);
      entry.tools = result.tools.map(tool => tool.name === 'foldport_history' ? {
        ...tool, description: `${tool.description} In OMP, omit mount to list current native branch message entry IDs for publishing. Use limit and before_id to page older messages.`,
      } : tool);
      entry.nextCheck = performance.now() + 30000;
    } catch (error) {
      const timedOut = signal.aborted && (error === signal.reason || error?.name === 'AbortError' || error?.name === 'TimeoutError');
      const refused = error?.code === 'ECONNREFUSED' || error?.cause?.code === 'ECONNREFUSED';
      if (!timedOut && !refused) throw error;
      // A transient discovery failure leaves the last successful catalog usable.
      entry.nextCheck = performance.now() + 5000;
    } finally {
      entry.pending = undefined;
    }
  }

  async function selectTools(_event, ctx) {
    const current = ++revision;
    const owner = isOurModel(ctx.model) ? sessionId(ctx) : undefined;
    let declarations = [];
    if (owner) {
      if (catalog?.owner !== owner) catalog = { owner, tools: [], nextCheck: 0 };
      const entry = catalog;
      if (performance.now() >= entry.nextCheck) await (entry.pending ??= refreshCatalog(entry));
      declarations = entry.tools;
    }
    if (owner && ctx.agent?.kind === 'main') declarations = [...declarations, taskCheckpointTool];
    if (current === revision) await applyTools(owner, declarations);
  }
  if (routedProviders.size || modelAliases.size) {
    let lastModel;
    async function routeModel(_event, ctx) {
      const model = ctx.model;
      if (!model || (lastModel?.provider === model.provider && lastModel.id === model.id)) return;
      lastModel = model;
      const replacement = modelAliases.get(model.id) ?? model.id;
      const shouldRoute = routedProviders.has(model.provider) || (model.provider === provider && replacement !== model.id);
      if (!shouldRoute || !modelIds.has(replacement)) return;
      const target = ctx.modelRegistry.find(provider, replacement);
      if (!isOurModel(target) || !await pi.setModel(target)) throw new Error(`Could not route ${replacement} through Foldport`);
      lastModel = target;
    }
    pi.on('session_start', routeModel);
    if (dynamic) pi.on('before_agent_start', routeModel);
  }
  pi.on('session_start', selectTools);
  pi.on('before_agent_start', selectTools);
  pi.on('turn_start', selectTools);

  // Keep local route overrides out of the shared discovery cache.
  function registerModels(rows) {
    const models = windows || updateModels.length ? rows.map(row => {
      const overrideWindow = windows && Object.hasOwn(windows, row.id);
      const update = usesConfigurationUpdate(row);
      if (!overrideWindow && !update) return row;
      const spec = { ...row };
      if (overrideWindow) spec.contextWindow = windows[row.id];
      if (update) spec.compat = { ...row.compat, supportsConfigurationUpdate: true };
      return spec;
    }) : rows;
    return pi.registerProvider(provider, { ...providerConfig, models });
  }
  if (!dynamic) return registerModels(models);
  return discoverModels(pi, {
    cacheFile: modelCacheFile, interval: modelRefreshSeconds * 1000, fallback: models,
    async fetchModels(signal) {
      const headers = headersFor(undefined, { Accept: 'application/json' });
      if (apiKey !== localKey) headers.set('Authorization', `Bearer ${apiKey}`);
      const response = await localFetch(`${baseUrl}/models`, { headers, signal, proxy: false, redirect: 'error' });
      if (!response.ok) {
        await response.body?.cancel();
        throw new Error(`Foldport models returned HTTP ${response.status}`);
      }
      return response.json();
    },
    publish(next) {
      registerModels(next);
      modelIds = new Set(next.map(model => model.id));
    },
  });
}
