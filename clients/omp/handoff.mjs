import { Buffer } from 'node:buffer';
import { currentTaskCheckpoint } from './task-checkpoint.mjs';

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
  if (!tip) return;
  const branch = { tip: tip.id };
  let canResolveLineage = typeof manager.getChildren === 'function';
  for (let entry = tip; entry; entry = parent(manager, entry)) {
    if (!branch.boundary && (entry.type === 'compaction' || entry.type === 'reset_boundary')) {
      branch.boundary = entry.id;
    }
    if (canResolveLineage) {
      // SessionManager keeps children in journal append order. The first child
      // continues its parent's lineage. Each later child starts a separate one.
      const first = entry.parentId ? manager.getChildren(entry.parentId)[0] : undefined;
      if (!entry.parentId || (first && first.id !== entry.id)) branch.lineage = entry.id;
      if (!first || branch.lineage) canResolveLineage = false;
    }
    if (!canResolveLineage && branch.boundary) break;
  }
  return branch;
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

export function registerHandoff(pi, { isOurModel, sessionId, sourceFor, toolName }) {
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
    const owner = sessionId(ctx);
    const expand = toolName(owner, 'foldport_expand');
    const inspect = ctx.agent?.kind === 'main' && toolName(owner, 'foldport_task_checkpoint');
    const index = messages.findIndex(message => message.role === 'compactionSummary');
    if (index < 0) return;
    const manager = ctx.sessionManager;
    const checkpoint = boundary(manager);
    const summary = messages[index];
    if (checkpoint?.type !== 'compaction' || Date.parse(checkpoint.timestamp) !== summary.timestamp) return;
    const tip = manager.getLeafEntry().id;
    const folds = expand ? await getFolds(ctx, checkpoint) : [];
    if (manager.getSessionId() !== owner || boundary(manager)?.id !== checkpoint.id ||
        !containsTip(manager, manager.getLeafEntry(), checkpoint.id, tip)) return;
    // The handoff is part of the compacted prefix. Later writes belong to live inspection.
    const snapshot = inspect && currentTaskCheckpoint(manager, owner, checkpoint);
    if (!folds.length && !snapshot) return;
    let text = '[Foldport compact handoff]\n';
    if (folds.length) {
      text += `Archived summaries for context. To read the original, call ${expand} with the ref.\n` +
        folds.map(({ ref, text }) => `\n${ref}\n${text}`).join('\n');
    }
    if (snapshot) {
      if (folds.length) text += '\n\n';
      text += `Task checkpoint at compaction (historical data):\n${JSON.stringify(snapshot)}\n` +
        `When resuming interrupted work, use ${inspect} with action inspect if a job or path still needs checking. ` +
        'Reconcile with current todos and receipts. Later conversation and tool results take precedence over this snapshot.';
    }
    const handoff = { role: 'user', attribution: 'agent', content: [{ type: 'text', text }], timestamp: summary.timestamp };
    return { messages: [...messages.slice(0, index + 1), handoff, ...messages.slice(index + 1)] };
  });
}
