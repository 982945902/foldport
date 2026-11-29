// For Bili imports set FOLDPORT_PROFILE=migrated, FOLDPORT_MODEL=auto/gpt-6.2-astra and BILI_JEV_CCR=1
// in OMP and select foldport/auto/gpt-6.2-astra. Responses and MCP use /v1/responses and /mcp by default.
// These bare SDK imports are resolved by OMP's extension loader, including in the standalone binary.
import { AsyncLocalStorage } from 'node:async_hooks';
import { streamSimple } from '@oh-my-pi/pi-ai';
import { buildModel } from '@oh-my-pi/pi-catalog/build';

const provider = 'foldport';
const api = 'foldport-openai-responses'; // A custom stream must not replace the built-in Responses API.
const pageTools = ['foldport_search', 'foldport_retrieve', 'foldport_expand'];
const contextNames = ['compress', 'search_context'];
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

// A per-request fallback can use the selected model's tool snapshot without a new agent-start event.
// Filter declarations only. Prior calls/results stay intact on provider or profile changes.
function hideArchiveTools(payload, owned, mounted, aliases) {
  const container = payload?.toolConfig ?? payload;
  if (!Array.isArray(container?.tools)) return;
  const hidden = tool => {
    const name = tool?.name ?? tool?.function?.name ?? tool?.toolSpec?.name;
    if (aliases?.has(name)) return true;
    if (!owned.has(name) || mounted?.has(name)) return false;
    const description = tool?.description ?? tool?.function?.description ?? tool?.toolSpec?.description ?? '';
    return !contextNames.includes(name) || description.includes('Foldport');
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

export default function foldport(pi) {
  registerFoldport(pi);
}

export function registerFoldport(pi, {
  profile = process.env.FOLDPORT_PROFILE || 'judged',
  modelId = process.env.FOLDPORT_MODEL || 'auto/gpt-6.2-sol',
  baseUrl: address = process.env.FOLDPORT_BASE_URL || 'http://127.0.0.1:18643/v1',
} = {}) {
  const baseUrl = loopbackBase(address);
  const responsesUrl = `${baseUrl}/responses`;
  const mcpUrl = new URL('../mcp', `${baseUrl}/`);
  const apiKey = process.env.FOLDPORT_API_KEY || localKey;
  const isOurModel = model => model?.provider === provider && model.api === api && model.baseUrl === baseUrl && model.id === modelId;
  const request = new AsyncLocalStorage();
  const owned = new Set(pageTools);
  const nativeNames = new Map(pageTools.map(name => [name, name]));
  let aliases = new Set();
  let mounted = new Set();

  function headersFor(id, initial) {
    const headers = new Headers(initial);
    if (id) headers.set('X-Foldport-Session', id);
    else {
      for (const key of [...headers.keys()]) {
        if (/^x-(bili|foldport)-/i.test(key)) headers.delete(key);
      }
      headers.set('X-Foldport-Stateless', '1');
    }
    headers.set('X-Foldport-Profile', profile);
    return headers;
  }

  // The request hook sees the local conversation even with --provider-session-id or a shared cache key.
  // Bind only to our own in-flight serializer, never to a process-wide "current session".
  pi.on('before_provider_request', ({ payload }, ctx) => {
    if (!isOurModel(ctx.model)) return hideArchiveTools(payload, owned);
    const binding = request.getStore();
    if (!binding) return hideArchiveTools(payload, owned);
    binding.id = sessionId(ctx);
    binding.native = mounted.has('foldport_retrieve');
    return hideArchiveTools(payload, owned, mounted, aliases);
  });

  pi.registerProvider(provider, {
    api, baseUrl, apiKey,
    models: [{
      id: modelId, name: `Foldport (${modelId})`, input: ['text', 'image'], reasoning: true,
      contextWindow: 262144, maxTokens: 32768, preferWebsockets: false,
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    }],
    streamSimple(model, context, options = {}) {
      if (!isOurModel(model)) throw new Error('Foldport provider endpoint mismatch');
      const wireModel = buildModel({ ...model, api: 'openai-responses', compat: model.compatConfig });
      const binding = {};
      return streamSimple(wireModel, context, {
        ...options,
        preferWebsockets: false, statefulResponses: false,
        // The outer custom API already holds the caller's dispatch permit.
        maxInFlightRequests: {}, beforeDispatch: undefined,
        async onPayload(payload, _wireModel, signal) {
          const body = await request.run(binding, () => options.onPayload?.(payload, model, signal)) ?? payload;
          // A child can inherit this provider without loading the extension. Only the
          // session hook can authorize archive access; the provider routing ID cannot.
          // A co-loaded Bili extension can stamp its full-resend envelope in options.onPayload.
          // The native fetch bypasses its transport, so remove the fields that transport consumes.
          delete body.biliMsgIds;
          delete body.biliLedgerSeqs;
          if (body.biliOmpSyntheticPck === true && body.prompt_cache_key === body.biliJevHostSession) delete body.prompt_cache_key;
          delete body.biliOmpSyntheticPck;
          if (binding.native) {
            body.biliJevHostSession = binding.id;
            if (process.env.BILI_JEV_CCR === '1') delete body.biliJevCcr;
            else body.biliJevCcr = false;
          } else {
            delete body.biliJevHostSession;
            delete body.biliJevCcr;
          }
          return hideArchiveTools(body, owned, binding.id ? mounted : undefined, binding.id ? aliases : undefined) ?? body;
        },
        fetch(input, init) {
          const url = input instanceof Request ? input.url : String(input);
          if (url !== responsesUrl || init?.method !== 'POST') {
            throw new Error('Refusing to send Foldport session headers outside the configured Responses endpoint');
          }
          const headers = headersFor(binding.id, init.headers);
          if (binding.native) {
            headers.set('X-Bili-Plugin', 'omp');
            headers.set('X-Bili-Plugin-Conversation', binding.id);
            headers.set('X-Bili-Host-Recovery-Owner', 'omp');
          }
          if (headers.get('authorization') === `Bearer ${localKey}`) headers.delete('authorization');
          return localFetch(input, { ...init, headers, proxy: false, redirect: 'error' });
        },
      });
    },
  });

  async function mcp(id, method, params, signal, ctx) {
    const headers = headersFor(sessionId(ctx), { 'Content-Type': 'application/json', Accept: 'application/json' });
    headers.set('X-Foldport-Jev-Ccr', process.env.BILI_JEV_CCR === '1' ? '1' : '0');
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

  const z = pi.zod;
  const page = z.object({
    ref: z.string().min(1),
    offset: z.number().int().min(0).optional().describe('UTF-8 byte offset; default 0'),
    max_bytes: z.number().int().min(4).max(65536).optional().describe('Page size in bytes; default 8192'),
  });
  const definitions = [
    {
      name: 'foldport_search', label: 'Search Foldport context',
      description: 'Find originals in this conversation’s archive, including imported Bili messages. Search 1–32 terms and pass a returned ref to foldport_retrieve.',
      parameters: z.object({ query: z.string().min(1), limit: z.number().int().min(1).max(100).optional() }),
    },
    {
      name: 'foldport_retrieve', label: 'Retrieve Foldport context',
      description: 'Read archived text by its Foldport or imported Bili reference in this conversation. Pass next_offset as offset to read the next page.',
      parameters: page,
    },
    {
      name: 'foldport_expand', label: 'Expand Foldport history',
      description: 'Read the ordered Responses items of a native Foldport history fold. Concatenate pages at next_offset for the complete JSON array.',
      parameters: page,
    },
    {
      name: 'compress', label: 'Compress Foldport conversation history',
      description: 'Use Foldport to save your own summary of consumed history. Submit the offered start and end references and the summary in one content string. The recorded original remains available through foldport_expand.',
      parameters: z.object({ content: z.string().min(1) }),
    },
    {
      name: 'search_context', label: 'Search compressed Foldport context',
      description: 'Search Foldport summaries, folded originals and this conversation’s eligible Jev tool outputs. Hits include the retrieval tool and exact reference.',
      parameters: z.object({ query: z.string().min(1), limit: z.number().int().min(1).optional() }),
    },
  ];
  function register(tool, name) {
    owned.add(name);
    nativeNames.set(tool.name, name);
    pi.registerTool({
      ...tool, name, loadMode: 'essential', defaultInactive: true, approval: tool.name === 'compress' ? 'write' : 'read', strict: false,
      async execute(callId, args, signal, _onUpdate, ctx) {
        if (!isOurModel(ctx.model) || !mounted.has(name)) throw new Error(`${name} is inactive for this model or profile`);
        const result = await mcp(callId, 'tools/call', { name: tool.name, arguments: args }, signal, ctx);
        const content = result?.content;
        if (!Array.isArray(content) || !content.length || content.some(part => part.type !== 'text' || typeof part.text !== 'string')) {
          throw new Error('Foldport MCP did not return text');
        }
        if (result.isError) throw new Error(content[0].text);
        return { content, details: {} };
      },
    });
  }
  for (const tool of definitions) if (!contextNames.includes(tool.name)) register(tool, tool.name);

  // The selected profile's MCP server advertises only its mounted operations, including after a reload.
  let mountedSession;
  const selectedSession = ctx => isOurModel(ctx.model) ? sessionId(ctx) : undefined;
  const selectTools = async (_event, ctx) => {
    const owner = selectedSession(ctx);
    const available = new Set();
    const conflicts = new Set();
    try {
      if (owner) {
        const result = await mcp('profile-tools', 'tools/list', {}, AbortSignal.timeout(3000), ctx);
        const catalog = new Set(pi.getAllTools().map(tool => tool.name));
        for (const { name } of result.tools) {
          let native = nativeNames.get(name);
          if (!native && contextNames.includes(name)) {
            native = catalog.has(name) ? `foldport_${name}` : name;
            register(definitions.find(tool => tool.name === name), native);
          }
          if (native) available.add(native);
          if (native && native !== name) conflicts.add(name);
        }
      }
    } finally {
      mounted = available;
      aliases = conflicts;
      const active = pi.getActiveTools();
      const keep = active.filter(name => !owned.has(name) || available.has(name));
      for (const name of available) if (!active.includes(name)) keep.push(name);
      if (keep.length !== active.length || keep.some((name, i) => name !== active[i])) await pi.setActiveTools(keep);
      mountedSession = owner;
    }
  };
  pi.on('session_start', selectTools);
  // OMP can switch models mid-turn or reset defaultInactive tools during a live extension reload.
  pi.on('turn_start', (event, ctx) => {
    const owner = selectedSession(ctx);
    if (owner !== mountedSession) return selectTools(event, ctx);
    if (!owner || !mounted.size) return;
    const active = pi.getActiveTools();
    for (const name of mounted) if (!active.includes(name)) return selectTools(event, ctx);
  });
  pi.on('before_agent_start', selectTools);
}
