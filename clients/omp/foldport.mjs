// Load explicitly: BILI_JEV_CCR=1 omp -e ./clients/omp/foldport.mjs --model foldport/auto/gpt-6.2-sol -p '...'
// FOLDPORT_PROFILE (default: judged) must mount Responses at /v1/responses and retrieve via MCP at /mcp.
// A bare proxy is not a valid profile: it neither consumes host stamps nor serves archived references.
// These bare SDK imports are resolved by OMP's extension loader, including in the standalone binary.
import { AsyncLocalStorage } from 'node:async_hooks';
import { streamSimple } from '@oh-my-pi/pi-ai';
import { buildModel } from '@oh-my-pi/pi-catalog/build';

const provider = 'foldport';
const api = 'foldport-openai-responses'; // A custom stream must not replace the built-in Responses API.
const toolName = 'foldport_retrieve';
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
// Remove only our declaration, never a historical tool call/result in the conversation.
function hideRetrieval(payload) {
  const container = payload?.toolConfig ?? payload;
  if (!Array.isArray(container?.tools)) return;
  const isOurs = tool => (tool?.name ?? tool?.function?.name ?? tool?.toolSpec?.name) === toolName;
  let tools;
  for (let i = container.tools.length - 1; i >= 0; i--) {
    const tool = container.tools[i];
    const key = tool?.functionDeclarations ? 'functionDeclarations' : tool?.type === 'namespace' ? 'tools' : undefined;
    const group = key && tool[key];
    if (isOurs(tool)) {
      (tools ??= container.tools.slice()).splice(i, 1);
    } else if (Array.isArray(group) && group.some(isOurs)) {
      tools ??= container.tools.slice();
      const kept = group.filter(declaration => !isOurs(declaration));
      if (kept.length) tools[i] = { ...tool, [key]: kept };
      else tools.splice(i, 1);
    }
  }
  if (tools) return payload.toolConfig ? { ...payload, toolConfig: { ...container, tools } } : { ...payload, tools };
}

export default function foldport(pi) {
  const baseUrl = loopbackBase(process.env.FOLDPORT_BASE_URL || 'http://127.0.0.1:18643/v1');
  const responsesUrl = `${baseUrl}/responses`;
  const mcpUrl = new URL('../mcp', `${baseUrl}/`);
  const profile = process.env.FOLDPORT_PROFILE || 'judged';
  const modelId = process.env.FOLDPORT_MODEL || 'auto/gpt-6.2-sol';
  const apiKey = process.env.FOLDPORT_API_KEY || localKey;
  const isOurModel = model => model?.provider === provider && model.api === api && model.baseUrl === baseUrl && model.id === modelId;
  const request = new AsyncLocalStorage();

  function headersFor(id, initial) {
    const headers = new Headers(initial);
    headers.set('X-Foldport-Session', id);
    headers.set('X-Foldport-Profile', profile);
    headers.set('X-Bili-Plugin', 'omp');
    headers.set('X-Bili-Plugin-Conversation', id);
    headers.set('X-Bili-Host-Recovery-Owner', 'omp');
    return headers;
  }

  // The request hook sees the local conversation even with --provider-session-id or a shared cache key.
  // Bind only to our own in-flight serializer, never to a process-wide "current session".
  pi.on('before_provider_request', ({ payload }, ctx) => {
    if (!isOurModel(ctx.model)) return hideRetrieval(payload);
    const binding = request.getStore();
    if (binding) binding.id = sessionId(ctx);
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
          if (!binding.id) throw new Error('Foldport request has no OMP session context');
          body.biliJevHostSession = binding.id;
          if (process.env.BILI_JEV_CCR === '1') delete body.biliJevCcr;
          else body.biliJevCcr = false;
          return body;
        },
        fetch(input, init) {
          const url = input instanceof Request ? input.url : String(input);
          if (!binding.id || url !== responsesUrl || init?.method !== 'POST') {
            throw new Error('Refusing to send Foldport session headers outside the configured Responses endpoint');
          }
          const headers = headersFor(binding.id, init.headers);
          if (headers.get('authorization') === `Bearer ${localKey}`) headers.delete('authorization');
          return fetch(input, { ...init, headers, redirect: 'error' });
        },
      });
    },
  });

  const z = pi.zod;
  pi.registerTool({
    name: toolName, label: 'Retrieve Foldport context',
    description: 'Read a page of archived context by its Foldport reference from this conversation. Pass next_offset as offset to read the next page.',
    loadMode: 'essential', defaultInactive: true, approval: 'read', strict: false,
    parameters: z.object({
      ref: z.string().min(1),
      offset: z.number().int().min(0).optional().describe('UTF-8 byte offset; default 0'),
      max_bytes: z.number().int().min(4).max(65536).optional().describe('Page size in bytes; default 8192'),
    }),
    async execute(callId, args, signal, _onUpdate, ctx) {
      if (!isOurModel(ctx.model)) throw new Error('Foldport retrieval requires the selected Foldport provider');
      const headers = headersFor(sessionId(ctx), { 'Content-Type': 'application/json', Accept: 'application/json' });
      const response = await fetch(mcpUrl, {
        method: 'POST', headers, signal, redirect: 'error',
        body: JSON.stringify({ jsonrpc: '2.0', id: callId, method: 'tools/call', params: { name: toolName, arguments: args } }),
      });
      if (!response.ok) throw new Error(`Foldport MCP returned HTTP ${response.status}`);
      const rpc = await response.json();
      if (rpc.jsonrpc !== '2.0' || rpc.id !== callId) throw new Error('Unexpected Foldport MCP response');
      if (rpc.error) throw new Error(`Foldport MCP: ${rpc.error.message}`);
      const content = rpc.result?.content;
      if (!Array.isArray(content) || !content.length || content.some(part => part.type !== 'text' || typeof part.text !== 'string')) {
        throw new Error('Foldport MCP did not return a text page');
      }
      if (rpc.result.isError) throw new Error(content[0].text);
      return { content, details: {} };
    },
  });

  // Never manufacture a wire-only tool: activate OMP's real executor for this model, and remove it on switch.
  const selectTools = async (_event, ctx) => {
    const tools = pi.getActiveTools();
    if (isOurModel(ctx.model)) {
      if (!tools.includes(toolName)) await pi.setActiveTools([...tools, toolName]);
    } else if (tools.includes(toolName)) {
      await pi.setActiveTools(tools.filter(name => name !== toolName));
    }
  };
  pi.on('session_start', selectTools);
  pi.on('before_agent_start', selectTools);
}
