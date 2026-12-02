import { Buffer } from 'node:buffer';

const entryType = 'foldport:compaction-handoff';
const maxFolds = 4;
const archiveRef = /^fp_[A-Za-z0-9_-]{22}$/;

function parent(manager, entry) {
  return entry?.parentId ? manager.getEntry(entry.parentId) : undefined;
}

function boundary(manager, entry = manager.getLeafEntry()) {
  for (; entry; entry = parent(manager, entry)) {
    if (entry.type === 'compaction' || entry.type === 'reset_boundary') return entry;
  }
}

export function requestBranch(manager) {
  const tip = manager.getLeafEntry();
  return tip && { tip: tip.id, boundary: boundary(manager, tip)?.id };
}

function containsTip(manager, entry, stop, tip) {
  for (; entry; entry = parent(manager, entry)) {
    if (entry.id === tip) return true;
    if (entry.id === stop) break;
  }
  return false;
}

function selectFolds(...sources) {
  const selected = new Map();
  for (const folds of sources) {
    if (!Array.isArray(folds)) continue;
    for (let i = folds.length - 1; i >= 0 && selected.size < maxFolds; i--) {
      const { ref, text } = folds[i] ?? {};
      if (typeof ref === 'string' && archiveRef.test(ref) && !selected.has(ref) &&
          typeof text === 'string' && text && Buffer.byteLength(text) <= 384) {
        selected.set(ref, { ref, text });
      }
    }
  }
  return [...selected.values()].reverse();
}

function storedFolds(manager, owner, checkpoint) {
  if (!checkpoint) return;
  const saved = manager.getEntries().findLast(entry => entry.type === 'custom' && entry.customType === entryType &&
    entry.data?.owner === owner && entry.data.checkpoint === checkpoint);
  if (saved) return selectFolds(saved.data.folds);
}

export function registerHandoff(pi, { isOurModel, sessionId, sourceFor, expandTool }) {
  let active;
  function getFolds(ctx, checkpoint) {
    const manager = ctx.sessionManager;
    const owner = sessionId(ctx);
    if (active?.owner !== owner || active.checkpoint !== checkpoint.id) {
      active = { owner, checkpoint: checkpoint.id };
    }
    const entry = active;
    return entry.folds ??= loadFolds(manager, entry, checkpoint);
  }

  async function loadFolds(manager, entry, checkpoint) {
    const { owner } = entry;
    const saved = storedFolds(manager, owner, checkpoint.id);
    if (saved) return saved;
    const start = parent(manager, checkpoint);
    const previous = start && boundary(manager, start);
    const inherited = previous?.type === 'compaction' ? storedFolds(manager, owner, previous.id) : undefined;
    let source;
    try {
      source = await sourceFor(owner, previous?.id);
    } catch {
      // The checkpoint can still use its preceding handoff while the gateway is unavailable.
      entry.folds = undefined;
      return inherited ?? [];
    }
    const fresh = source?.tip && containsTip(manager, start, previous?.id, source.tip) ? source.folds : undefined;
    const folds = selectFolds(fresh, inherited);
    // OMP can emit a compact event without waiting for its handlers to finish.
    // A delayed lookup must never append to a new session or a different branch.
    if (manager.getSessionId() !== owner || boundary(manager)?.id !== checkpoint.id) {
      entry.folds = undefined;
      return [];
    }
    if (folds.length) pi.appendEntry(entryType, { owner, checkpoint: checkpoint.id, folds });
    return folds;
  }

  pi.on('session_compact', async ({ compactionEntry }, ctx) => {
    if (isOurModel(ctx.model)) await getFolds(ctx, compactionEntry);
  });
  pi.on('context', async ({ messages }, ctx) => {
    if (!isOurModel(ctx.model)) return;
    const tool = expandTool(sessionId(ctx));
    if (!tool) return;
    const index = messages.findIndex(message => message.role === 'compactionSummary');
    if (index < 0) return;
    const manager = ctx.sessionManager;
    const checkpoint = boundary(manager);
    const summary = messages[index];
    if (checkpoint?.type !== 'compaction' || Date.parse(checkpoint.timestamp) !== summary.timestamp) return;
    const owner = sessionId(ctx);
    const folds = await getFolds(ctx, checkpoint);
    if (!folds.length || manager.getSessionId() !== owner || boundary(manager)?.id !== checkpoint.id) return;
    const text = `[Foldport compact handoff]\nArchived summaries for context. To read the original, call ${tool} with the ref.\n` +
      folds.map(({ ref, text }) => `\n${ref}\n${text}`).join('\n');
    const handoff = { role: 'user', attribution: 'agent', content: [{ type: 'text', text }], timestamp: summary.timestamp };
    return { messages: [...messages.slice(0, index + 1), handoff, ...messages.slice(index + 1)] };
  });
}
