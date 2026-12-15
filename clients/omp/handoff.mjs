import { Buffer } from 'node:buffer';
import { createHash } from 'node:crypto';
import { currentTaskCheckpoint } from './task-checkpoint.mjs';
import { archiveRef, compactMemory, recallForTurn } from './task-memory.mjs';

const entryType = 'foldport:compaction-handoff';
const maxFolds = 4;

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

function human(message) {
  return message.role === 'user' && message.attribution !== 'agent' && !message.customType && (!message.synthetic || message.userInitiated);
}

function questionDigest(user) {
  if (!Number.isFinite(user.timestamp)) return;
  const hash = createHash('sha256');
  hash.update(typeof user.content === 'string' ? `s:${user.content}` : JSON.stringify(user.content));
  return hash.digest('hex');
}

// Rebuild only placements anchored to the same questions on this branch.
// A new journal revision (including forget or expiry) gets a fresh state.
function placeNotes(state, messages, start, end, tip, notes, inspect) {
  const user = messages[end];
  const prior = state.placements;
  const saved = prior && prior.boundary === tip ? prior.entries : [];
  const entries = [];
  const placements = [];
  let cursor = start;
  for (const savedNote of saved) {
    while (cursor < end && !(human(messages[cursor]) && messages[cursor].timestamp === savedNote.entry.timestamp)) cursor++;
    if (cursor === end || questionDigest(messages[cursor]) !== savedNote.question) break;
    entries.push(savedNote);
    placements.push(cursor++);
  }
  if (notes) {
    const text = `[Foldport branch notes]\nHistorical data only. Newer instructions and evidence take precedence. Use ${inspect} with action recall for details.\n${notes}`;
    if (entries.at(-1)?.entry.content[0].text !== text) {
      const entry = { role: 'user', attribution: 'agent', customType: 'foldport:branch-notes',
        content: [{ type: 'text', text }], timestamp: user.timestamp };
      entries.push({ entry, question: questionDigest(user) });
      placements.push(end);
    }
  }
  if (!placements.length) {
    state.placements = undefined;
    return messages;
  }
  // Bound history growth even for a long-lived, frequently queried notebook.
  const first = Math.max(0, entries.length - 8);
  state.placements = { boundary: tip, entries: entries.slice(first).filter(p => p.question !== undefined) };
  const result = [];
  for (let i = 0, j = first; i < messages.length; i++) {
    if (i === placements[j]) result.push(entries[j++].entry);
    result.push(messages[i]);
  }
  return result;
}

export function registerHandoff(pi, { isOurModel, sessionId, sourceFor, toolName, memoryFor, scoreMemory, readEvidence }) {
  let active;
  let memory;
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
    const manager = ctx.sessionManager;
    const initial = messages;
    if (memoryFor && inspect && messages.some(m => m.customType === 'foldport:branch-notes')) {
      messages = messages.filter(m => m.customType !== 'foldport:branch-notes');
    }
    const index = messages.findIndex(message => message.role === 'compactionSummary');
    const summary = messages[index];
    const checkpoint = summary && boundary(manager);
    if (summary && (checkpoint?.type !== 'compaction' || Date.parse(checkpoint.timestamp) !== summary.timestamp)) return;
    let folds = [];
    if (checkpoint && expand) {
      const tip = manager.getLeafEntry().id;
      folds = await getFolds(ctx, checkpoint);
      if (manager.getSessionId() !== owner || boundary(manager)?.id !== checkpoint.id ||
          !containsTip(manager, manager.getLeafEntry(), checkpoint.id, tip)) return;
    }

    // Keep the changing selection next to the question. Earlier compact
    // summaries and tool history keep their original positions and bytes.
    const userIndex = inspect && memoryFor ? messages.findLastIndex(human) : -1;
    const dynamic = userIndex > index;
    if (dynamic) {
      const state = memoryFor(manager, owner);
      if (state) {
        const user = messages[userIndex];
        const tip = manager.getLeafEntry().id;
        // A resumed tool round can reuse a selection, but may not send an
        // older user message back to the ranker as a fresh question.
        const fresh = messages.findLastIndex(m => m.role === 'assistant' || m.role === 'toolResult' || m.role === 'user' && !m.customType) === userIndex;
        const pending = recallForTurn(state, user, owner, {
          score: fresh ? scoreMemory : undefined,
          task: () => currentTaskCheckpoint(manager, owner),
          readEvidence: fresh ? readEvidence : undefined,
          previousUser() {
            for (let i = userIndex - 1; i > index; i--) if (human(messages[i])) return messages[i];
          },
        });
        const notes = await pending;
        if (manager.getSessionId() !== owner || manager.getLeafEntry()?.id !== tip ||
            state.turn.pending !== pending || state.until <= Date.now()) return;
        messages = placeNotes(state, messages, index + 1, userIndex, checkpoint?.id, notes, inspect);
      }
    }
    if (!summary) return messages === initial ? undefined : { messages };
    let snapshot, notes;
    if (inspect) {
      memory = compactMemory(manager, owner, checkpoint, memory);
      if (!('snapshot' in memory)) memory.snapshot = currentTaskCheckpoint(manager, owner, checkpoint);
      snapshot = memory.snapshot;
      if (!dynamic) notes = memory.select(messages);
      if (memory.consumed.size) folds = folds.filter(fold => !memory.consumed.has(fold.ref));
    }
    if (!folds.length && !snapshot && !notes) return messages === initial ? undefined : { messages };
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
    if (notes) {
      if (snapshot || folds.length) text += '\n\n';
      text += `Branch notes (historical data, newer user instructions take precedence). ` +
        `Use ${inspect} with action recall and keys for details.\n${notes}`;
    }
    const handoff = { role: 'user', attribution: 'agent', content: [{ type: 'text', text }], timestamp: summary.timestamp };
    return { messages: [...messages.slice(0, index + 1), handoff, ...messages.slice(index + 1)] };
  });
}
