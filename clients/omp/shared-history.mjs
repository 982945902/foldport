import { readFileSync } from 'node:fs';

const sharingTools = new Set([
  'foldport_shared_publish', 'foldport_shared_search', 'foldport_shared_list', 'foldport_shared_revoke',
  'foldport_mount', 'foldport_unmount', 'foldport_history',
]);
const mountableTools = new Set(['foldport_search', 'search_context', 'foldport_retrieve', 'foldport_expand']);

export function sharingCall(name, args) {
  return sharingTools.has(name) || (mountableTools.has(name) && args.mount !== undefined);
}

// Resolve only the current native session's literal ID on each sharing call.
// Never retain credentials in a catalog or embed them in a model-facing error.
export function readShareKey(filename, owner) {
  let keys;
  try {
    keys = JSON.parse(readFileSync(filename, 'utf8'));
  } catch {
    throw new Error('Unable to read shared_keys_file as JSON');
  }
  if (!keys || typeof keys !== 'object' || Array.isArray(keys)) {
    throw new Error('shared_keys_file must map native session IDs to sharing tokens');
  }
  if (!Object.hasOwn(keys, owner)) return;
  const token = keys[owner];
  if (typeof token !== 'string' || token.length < 32 || /[^\x20-\x7e]/.test(token) || token.trim() !== token) {
    throw new Error('Invalid sharing token for this native session in shared_keys_file');
  }
  return token;
}

const excerptLimit = 240;

function visible(value) {
  return value && !value.customType && value.hidden !== true && value.display !== false;
}

function publicText(message, text) {
  if (message.role === 'toolResult') return text;
  if (/^\s*\[Foldport (?:branch notes\]|compact handoff\]|history fold: )/.test(text)) return '';
  return text.replace(/<(system-reminder|system-notice|kata_todo)\b[\s\S]*?(?:<\/\1>|$)/g, '');
}

function excerpt(message) {
  let text = message.role === 'toolResult' && typeof message.toolName === 'string' ? `[${message.toolName}]` : '';
  const append = value => {
    if (!value || text.length > excerptLimit) return;
    if (text.length) text += ' ';
    text += value.slice(0, excerptLimit + 1 - text.length);
  };
  if (typeof message.content === 'string') append(publicText(message, message.content));
  else if (Array.isArray(message.content)) {
    for (const part of message.content) {
      if (text.length > excerptLimit) break;
      if (!visible(part)) continue;
      if (part.type === 'text' && typeof part.text === 'string') append(publicText(message, part.text));
      if (message.role === 'assistant' && part.type === 'toolCall' && typeof part.name === 'string') append(`[${part.name}]`);
    }
  }
  return text.length > excerptLimit ? `${text.slice(0, excerptLimit)}…` : text;
}

function publicEntry(entry) {
  if (entry.type !== 'message') return false;
  const message = entry.message;
  if (!visible(entry) || !visible(message)) return false;
  if (message.role === 'toolResult') return true;
  if (message.role === 'user' && (message.attribution === 'agent' || (message.synthetic && !message.userInitiated))) return false;
  return (message.role === 'user' || message.role === 'assistant') && !!excerpt(message).trim();
}

export function localHistory(manager, { limit = 20, before_id: beforeId, ref, before, after }, signal) {
  signal?.throwIfAborted();
  if (ref !== undefined || before !== undefined || after !== undefined) {
    throw new Error('Local OMP history supports limit and before_id. Use mount for the other filters.');
  }
  if (!Number.isInteger(limit) || limit < 1 || limit > 50) throw new Error('History limit must be between 1 and 50');
  const branch = manager.getBranch();
  const boundary = branch.findLastIndex(entry => entry.type === 'compaction' || entry.type === 'reset_boundary');
  let end = branch.length;
  if (beforeId !== undefined) {
    end = branch.findIndex((entry, i) => i > boundary && entry.id === beforeId && publicEntry(entry));
    if (end < 0) throw new Error('before_id is not a public message entry on the current OMP branch');
  }
  const entries = [];
  let more = false;
  for (let i = end - 1; i > boundary; i--) {
    const entry = branch[i];
    if (!publicEntry(entry)) continue;
    if (entries.length === limit) { more = true; break; }
    entries.push({ id: entry.id, parent: entry.parentId ?? null, role: entry.message.role, text: excerpt(entry.message) });
  }
  entries.reverse();
  return { content: [{ type: 'text', text: JSON.stringify({ session_id: manager.getSessionId(), entries,
    ...(more ? { next_before_id: entries[0].id } : {}) }) }], details: {} };
}
