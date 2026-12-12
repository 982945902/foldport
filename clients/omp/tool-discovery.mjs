// Only the provider-facing catalog changes. OMP keeps the actual tool objects,
// permissions and argument validation. Loading a schema executes no MCP tool.
export const loadTools = {
  name: 'foldport_load_tools',
  description: 'Load full schemas for listed MCP tools by exact name. The tools become callable on the next step of this turn. This lookup executes no tool.',
  'x-foldport-approval': 'read',
  inputSchema: { type: 'object', properties: { names: { type: 'array', minItems: 1, maxItems: 8,
    items: { type: 'string', minLength: 1, maxLength: 64 } } }, required: ['names'], additionalProperties: false },
};

export function loadSchemas(pi, selection, { names }) {
  const active = new Set(pi.getActiveTools());
  const loaded = [...new Set(names)];
  if (loaded.some(name => !selection.catalog?.has(name) || !active.has(name))) {
    throw new Error('Tool is not in the current MCP catalog. Use only the listed names.');
  }
  return { content: [{ type: 'text', text: JSON.stringify({ loaded }) }], details: {} };
}

// Derive selections from the request's branch. No process-global selected set
// can leak from a sibling session, or survive a reset/compaction by accident.
function requested(input, loader) {
  const names = new Set();
  const calls = new Set();
  for (let i = input.findLastIndex(x => x?.role === 'user') + 1; i < input.length; i++) {
    const item = input[i];
    if (item?.type === 'function_call') {
      if (item.name === loader && item.call_id) calls.add(item.call_id);
      else names.add(item.name);
    } else if (item?.type === 'function_call_output' && calls.delete(item.call_id)) {
      const text = Array.isArray(item.output) ? item.output[0]?.text : item.output;
      try {
        const result = JSON.parse(text);
        if (!Array.isArray(result?.loaded) || !result.loaded.length || result.loaded.some(n => typeof n !== 'string')) return null;
        for (const name of result.loaded) names.add(name);
      } catch {
        // A failed, truncated or transformed receipt must not strand the caller.
        return null;
      }
    }
  }
  return names;
}

export function projectToolCatalog(payload, selection, threshold) {
  const tools = payload?.tools;
  if (!selection?.mcp || !Array.isArray(tools)) return payload;
  const loader = tools.find(t => t.name === loadTools.name && t.type === 'function' && !t.defer_loading);
  if (!loader) return payload;
  const ordinary = () => ({ ...payload, tools: tools.filter(t => t !== loader) });
  if (!threshold) return ordinary();
  if (payload.tool_choice != null && payload.tool_choice !== 'auto') {
    if (payload.tool_choice?.name === loader.name || payload.tool_choice?.tools?.some(t => t.name === loader.name)) return payload;
    return ordinary();
  }
  if (!Array.isArray(payload.input) || payload.conversation || payload.previous_response_id || payload.context_management ||
      tools.some(t => t.type === 'tool_search' || t.defer_loading || t.type === 'namespace')) return ordinary();
  const available = new Set();
  let bytes = 0;
  for (const tool of tools) {
    if (tool.type !== 'function' || !selection.mcp.has(tool.name)) continue;
    if (available.has(tool.name)) return ordinary();
    available.add(tool.name);
    if (bytes < threshold) bytes += Buffer.byteLength(JSON.stringify(tool));
  }
  if (!available.size || bytes < threshold) return ordinary();
  const requestedNames = requested(payload.input, loader.name);
  if (!requestedNames) return ordinary();
  const hidden = new Set([...available].filter(n => !requestedNames.has(n)));
  if (!hidden.size) return ordinary();
  const description = `${loader.description}\nAvailable names\n${[...hidden].join('\n')}`;
  selection.catalog = available;
  return { ...payload, tools: tools.filter(t => !hidden.has(t.name)).map(t => t === loader ? { ...t, description } : t) };
}
