import { Buffer } from 'node:buffer';
import { asksForEvidence, evidenceTerms, promptText, searchNotes, unsafe } from './memory-recall.mjs';

const entryType = 'foldport:task-memory';
const keyPattern = '^[A-Za-z0-9][A-Za-z0-9_.-]{0,39}$';
const validKey = new RegExp(keyPattern);
const kinds = ['constraint', 'open', 'decision', 'rejected', 'milestone', 'consumed'];
const key = { type: 'string', pattern: keyPattern };
const batch = 6;
const capacity = 24;
const automaticCapacity = 6;
const automaticLifetime = 30 * 24 * 60 * 60 * 1000;
const sleepAge = 30 * 24 * 60 * 60 * 1000;
const sleepInterval = 60 * 60 * 1000;
const sleepKinds = new Set(['decision', 'rejected', 'milestone']);
const handoffBytes = 3072;
export const archiveRef = /^fp_[A-Za-z0-9_-]{22}$/;

export const noteFields = {
  notes: { type: 'array', minItems: 1, maxItems: batch, items: {
    type: 'object', additionalProperties: false, required: ['key', 'kind', 'text'],
    properties: {
      key, kind: { type: 'string', enum: kinds },
      text: { type: 'string', minLength: 1, maxLength: 384 },
      evidence: { type: 'string', minLength: 1, maxLength: 192 },
    },
  } },
  keys: { type: 'array', minItems: 1, maxItems: batch, items: key,
    description: 'Recall an archived key to recover its original note and provenance. Restore it with remember using the original key, kind, text and evidence.' },
  query: { type: 'string', minLength: 1, maxLength: 512 },
};

function keysForBatch(keys) {
  if (!Array.isArray(keys) || !keys.length || keys.length > batch || new Set(keys).size !== keys.length ||
      keys.some(k => typeof k !== 'string' || !validKey.test(k))) {
    throw new Error('Use 1–6 distinct note keys of up to 40 letters, digits, dots, underscores or hyphens.');
  }
  return keys;
}

function normalize(note) {
  const { key, kind } = note;
  const text = note.text?.trim();
  const evidence = note.evidence?.trim();
  if (!kinds.includes(kind) || !text || [...text].length > 384 || (evidence && [...evidence].length > 192)) {
    throw new Error('Supply a note kind, a concise text and an optional short evidence reference.');
  }
  if (kind === 'milestone' && !evidence) throw new Error('A milestone needs evidence of completed work.');
  if (kind === 'consumed' && !archiveRef.test(evidence)) throw new Error('A consumed note needs an exact fp_ archive ref as evidence.');
  return { key, kind, text, ...(evidence ? { evidence } : {}) };
}

function expires(note) {
  return note.via ? Date.parse(note.at) + automaticLifetime : Infinity;
}

function validUntil(notes) {
  return notes.reduce((end, note) => Math.min(end, expires(note)), Infinity);
}

// Only journal changes. Walk the actual parent chain so that a branch switch
// also rolls back edits and deletions made on the abandoned branch.
function latestEntry(manager, owner, start, stop) {
  for (let entry = start; entry && entry.id !== stop; entry = entry.parentId && manager.getEntry(entry.parentId)) {
    if (entry.type === 'reset_boundary') break;
    if (entry.type === 'custom' && entry.customType === entryType && entry.data?.owner === owner) return entry;
  }
}

function readNotes(manager, owner, start, base, learning, journal) {
  const now = Date.now();
  const latest = new Map();
  for (let entry = latestEntry(manager, owner, start, base?.id); entry;
       entry = latestEntry(manager, owner, entry.parentId && manager.getEntry(entry.parentId), base?.id)) {
    const changes = entry.data.changes;
    if (learning) {
      if (entry.data.turn === learning.turn) learning.duplicate = true;
      if (entry.data.observedAt + automaticLifetime > now) {
        for (const item of entry.data.observations) {
          if (!latest.has(item.key) && learning.keys.has(item.key) && !learning.previous.has(item.key)) {
            learning.previous.set(item.key, item);
          }
        }
      }
    }
    for (let i = changes.length - 1; i >= 0; i--) {
      const note = changes[i];
      if (!latest.has(note.key)) {
        latest.set(note.key, note);
        journal?.set(note.key, { note, entry: entry.id });
      }
    }
  }
  const notes = base ? base.notes.filter(n => !latest.has(n.key) && expires(n) > now) : [];
  for (const note of [...latest.values()].reverse()) {
    if (note.kind && expires(note) > now) notes.push(note);
    if (learning && note.forgotten) learning.blocked.add(note.key);
  }
  return notes;
}

// Share the active journal snapshot across tool rounds. The header carries
// only bounded tags and exact refs, never the local text or selection.
export function branchMemoryReader() {
  let previous;
  return (manager, owner) => {
    const leaf = manager.getLeafEntry();
    if (!leaf) return;
    let state;
    for (let entry = leaf; entry; entry = entry.parentId && manager.getEntry(entry.parentId)) {
      if (entry.type === 'reset_boundary') break;
      if (previous?.owner === owner && previous.id === entry.id && (previous.state?.until ?? Infinity) > Date.now()) {
        state = previous.state;
        break;
      }
      if (entry.type !== 'custom' || entry.customType !== entryType || entry.data?.owner !== owner || !entry.data.changes.length) continue;
      const notes = readNotes(manager, owner, entry);
      if (notes.length) state = { notes, until: validUntil(notes) };
      if (notes.length && /^[A-Za-z0-9_-]{1,64}$/.test(entry.id)) {
        const tags = new Set();
        for (const { kind, evidence } of notes) {
          if (!kinds.includes(kind)) continue;
          tags.add(archiveRef.test(evidence) ? `${kind}:${evidence}` : kind);
        }
        if (tags.size) state.header = `v1 ${entry.id} ${[...tags].join(' ')}`;
      }
      break;
    }
    previous = { owner, id: leaf.id, state };
    return state;
  };
}

function sameSubject(automatic, explicit) {
  return automatic.key === explicit.key || automatic.key === `auto.${explicit.key.toLowerCase()}` ||
    automatic.text === explicit.text || (archiveRef.test(automatic.evidence) && automatic.evidence === explicit.evidence);
}

function fitChanges(current, changes) {
  const replaced = new Set(changes.map(n => n.key));
  const notes = [...current.filter(n => !replaced.has(n.key)), ...changes.filter(n => n.kind)];
  let automatic = notes.filter(n => n.via).length;
  // Explicit writes can reclaim all 24 slots and all constraint bytes. An
  // automatic candidate that cannot fit never causes the user's write to fail.
  while (notes.length > capacity || automatic > automaticCapacity || !noteHandoff(notes)) {
    const oldest = notes.findIndex(n => n.via);
    if (oldest < 0) {
      if (notes.length > capacity) throw new Error('At most 24 notes may be active. Recall the index and forget obsolete keys first.');
      throw new Error('Notes exceed the handoff budget. Shorten constraints or forget obsolete keys.');
    }
    const [removed] = notes.splice(oldest, 1);
    automatic--;
    const added = changes.indexOf(removed);
    if (added >= 0) changes.splice(added, 1);
    if (added < 0 || current.some(n => n.key === removed.key)) changes.push({ key: removed.key });
  }
  return { changes, total: notes.length };
}

function updateNotes(current, incoming) {
  if (!Array.isArray(incoming)) throw new Error('Supply notes to remember.');
  keysForBatch(incoming.map(note => note?.key));
  const changes = incoming.map(normalize).filter(n => {
    const old = current.find(entry => entry.key === n.key);
    return !old || old.via || old.kind !== n.kind || old.text !== n.text || old.evidence !== n.evidence;
  });
  if (!changes.length) return { changes, total: current.length };
  const at = new Date().toISOString();
  for (const note of changes) note.at = at;
  for (const n of current) {
    if (n.via && !changes.some(c => c.key === n.key) && changes.some(c => c.kind && sameSubject(n, c))) {
      changes.push({ key: n.key, forgotten: true });
    }
  }
  return fitChanges(current, changes);
}

function forgetNotes(current, keys) {
  const changes = keysForBatch(keys).filter(key => current.some(n => n.key === key)).map(key => ({ key, forgotten: true }));
  return { changes, total: current.length - changes.length };
}

function recallNotes(notes, keys, journal) {
  if (keys === undefined) {
    const archivedKeys = [...journal.values()].filter(({ note }) => note.archived).slice(0, capacity).map(({ note }) => note.key);
    return { status: 'index', notes: notes.map(({ key, kind, via }) => ({ key, kind, ...(via ? { via } : {}) })),
      ...(archivedKeys.length ? { archivedKeys } : {}) };
  }
  const found = [], missing = [], archived = [];
  for (const key of keysForBatch(keys)) {
    const note = notes.find(n => n.key === key);
    const provenance = journal.get(key)?.note.archived;
    if (note) found.push(note);
    else if (provenance) archived.push(provenance);
    else missing.push(key);
  }
  return { status: 'historical_notes', notes: found, missing, ...(archived.length ? { archived } : {}) };
}

// The replacement already exists on this branch. Only byte-identical facts
// with identical evidence qualify. An append atomically archives the duplicate
// and records both original journal entries for exact recall and restoration.
function sleepBranch(pi, manager, owner, now) {
  const leaf = manager.getLeafEntry();
  if (!leaf) return;
  const journal = new Map();
  const current = readNotes(manager, owner, leaf, undefined, undefined, journal);
  const replacements = new Map(), changes = [];
  for (let i = current.length - 1; i >= 0; i--) {
    const note = current[i];
    if (note.via || !sleepKinds.has(note.kind) || !(Date.parse(note.at) <= now - sleepAge) || unsafe.test(note.text)) continue;
    const normalized = normalize(note);
    if (normalized.text !== note.text || normalized.evidence !== note.evidence || !validKey.test(note.key)) continue;
    const identity = JSON.stringify([note.kind, note.text, note.evidence]);
    const replacement = replacements.get(identity);
    const { entry } = journal.get(note.key);
    if (replacement) changes.push({ key: note.key, forgotten: true, archived: { note, entry, replacement } });
    else replacements.set(identity, { key: note.key, entry });
  }
  if (changes.length && manager.getSessionId() === owner && manager.getLeafEntry()?.id === leaf.id) {
    pi.appendEntry(entryType, { owner, changes });
  }
}

export function registerMemorySleep(pi, { enabled = process.env.FOLDPORT_MEMORY_SLEEP === '1', now = Date.now } = {}) {
  if (!enabled) return;
  pi.on('session_start', (_event, ctx) => {
    if (ctx.agent?.kind !== 'main') return;
    ctx.setInterval(() => {
      if (!ctx.isIdle() || ctx.hasPendingMessages()) return;
      const manager = ctx.sessionManager;
      sleepBranch(pi, manager, manager.getSessionId(), now());
    }, sleepInterval);
  });
}

export async function runTaskMemory(pi, { action, notes, keys, query }, manager, owner, score, signal) {
  const leaf = manager.getLeafEntry();
  const journal = query === undefined && (action === 'recall' || action === 'forget') ? new Map() : undefined;
  const current = readNotes(manager, owner, leaf, undefined, undefined, journal);
  if (query !== undefined) {
    if (typeof query !== 'string' || !query.trim() || [...query].length > 512) throw new Error('Use a nonempty recall query of up to 512 characters.');
    const matches = await searchNotes(current, query.trim(), owner, score, { signal, explicit: true });
    signal?.throwIfAborted();
    if (manager.getSessionId() !== owner || manager.getLeafEntry()?.id !== leaf?.id || validUntil(matches) <= Date.now()) {
      throw new Error('Branch notes changed during recall. Search the current branch again.');
    }
    return { status: 'historical_notes', notes: matches };
  }
  if (action === 'recall') return recallNotes(current, keys, journal);
  const { changes, total } = action === 'remember' ? updateNotes(current, notes) : forgetNotes(current, keys);
  if (action === 'forget') {
    for (const key of keys) {
      if (journal.get(key)?.note.archived) changes.push({ key, forgotten: true });
    }
  }
  if (changes.length) pi.appendEntry(entryType, { owner, changes });
  return { status: action === 'remember' ? 'remembered' : 'forgotten', changed: changes.map(n => n.key), total };
}

// A prospective conclusion stores only its digest and source IDs. It cannot
// affect prompts, offers or the visible index until a second turn confirms it.
export function learnNotes(pi, manager, owner, turn, proposals) {
  if (!proposals.length || manager.getSessionId() !== owner) return;
  const byKey = new Map();
  for (const proposal of proposals) {
    const first = byKey.get(proposal.key);
    if (!first && byKey.size < batch) byKey.set(proposal.key, proposal);
    else if (first?.sourceTurn && proposal.sourceTurn) {
      if (first.fingerprint !== proposal.fingerprint) first.conflicted = true;
      else if (first.sourceTurn !== proposal.sourceTurn && first.evidence !== proposal.evidence) {
        first.corroboratedBy = proposal.evidence;
      }
    }
  }
  const learning = { turn, keys: byKey, previous: new Map(), blocked: new Set() };
  const current = readNotes(manager, owner, manager.getLeafEntry(), undefined, learning);
  if (learning.duplicate) return;
  const changes = [], observations = [];
  const now = Date.now();
  for (const proposal of byKey.values()) {
    if (proposal.conflicted) continue;
    const { key, kind, text, evidence, fingerprint, entry = turn } = proposal;
    if (learning.blocked.has(key) || current.some(n => !n.via && sameSubject(proposal, n))) continue;
    const old = current.find(n => n.key === key);
    if (old?.via === 'user' && proposal.via !== 'user') continue;
    const prior = proposal.via ? undefined : learning.previous.get(key);
    const via = proposal.via ?? (proposal.sourceTurn ? 'semantic' : 'repeat');
    const same = old?.kind === kind && (old.text === text || prior?.fingerprint === fingerprint && !proposal.via);
    if (same && old.via === via && (!evidence || evidence === old.evidence || proposal.sourceTurn) &&
        expires(old) - now > automaticLifetime / 2) continue;
    if (!proposal.via) {
      if (old && old.via !== via) continue;
      if (proposal.sourceTurn && prior?.evidence === evidence) continue;
      // Persist the normalized identity outside the note. Reformatting a
      // confirmed statement must not revoke it or churn the compact prefix.
      observations.push({ key, fingerprint, entry, evidence, sourceTurn: proposal.sourceTurn });
      if (!proposal.corroboratedBy && (prior?.fingerprint !== fingerprint || prior.entry === entry ||
          evidence && evidence === prior.evidence || proposal.sourceTurn && proposal.sourceTurn === prior.sourceTurn)) {
        if (old && !same) changes.push({ key });
        continue;
      }
    }
    const corroboratedBy = proposal.corroboratedBy ?? prior?.entry;
    changes.push({ key, kind, text, via, at: new Date(now).toISOString(),
      evidence: evidence ?? prior?.evidence ?? `omp:${entry}`, ...(corroboratedBy ? { corroboratedBy } : {}) });
  }
  if (changes.length) fitChanges(current, changes);
  if (changes.length || observations.length) {
    pi.appendEntry(entryType, { owner, turn, changes, ...(observations.length ? { observedAt: now, observations } : {}) });
  }
}

// Keep the newest entries that fit without chopping a fact or its evidence.
// Every omitted note remains discoverable by its exact key. A consumed
// marker changes display priority only and never removes an archived source.
function noteHandoff(notes, preferred) {
  const active = notes.filter(n => n.kind !== 'consumed');
  if (!active.length) return { text: '', otherKeys: [] };
  const kept = [], otherKeys = [];
  // Reserve the exact encoded size of the index before replacing keys with
  // full records. A comma disappears when both arrays become nonempty.
  let space = handoffBytes - Buffer.byteLength(JSON.stringify({ notes: [], otherKeys: active.map(n => n.key) }));
  for (const priority of preferred ? [3, 2, 1, 0, -1] : [3, 1, 0, -1]) {
    for (let i = active.length - 1; i >= 0; i--) {
      const note = active[i];
      const required = note.kind === 'constraint';
      if ((required ? 3 : preferred?.has(note.key) ? 2 : note.kind === 'open' ? 1 : note.via ? -1 : 0) !== priority) continue;
      const cost = Buffer.byteLength(JSON.stringify(note)) - (note.key.length + 2) +
        Number(kept.length > 0) - Number(kept.length + 1 < active.length);
      if (cost <= space) {
        space -= cost;
        kept.push(note);
      } else if (required) {
        return;
      } else {
        otherKeys.push(note.key);
      }
    }
  }
  return { text: JSON.stringify({ notes: kept, otherKeys }), otherKeys, kept };
}

// Only retained notes can authorize a quote. Spend spare bytes after all
// notes and citations are placed, never evict a constraint to fit an excerpt.
async function withEvidence(view, focus, owner, query, readEvidence) {
  if (Buffer.byteLength(view.text) + 96 > handoffBytes) return view.text;
  const refs = new Map();
  for (const field of ['evidence', 'corroboratedBy']) {
    for (const note of focus) {
      const ref = note[field];
      if (refs.size === 4 || !archiveRef.test(ref) || refs.has(ref) || unsafe.test(note.text)) continue;
      const terms = evidenceTerms(note.text);
      if (terms.length) refs.set(ref, { ref, terms });
    }
  }
  if (!refs.size) return view.text;
  const results = await readEvidence(owner, [...refs.values()], evidenceTerms(query));
  if (!Array.isArray(results)) return view.text;
  const excerpts = [];
  let text = view.text;
  for (const row of results) {
    if (!row || !refs.delete(row.ref) || !['assistant', 'tool', 'user'].includes(row.source) ||
        typeof row.text !== 'string' || !row.text.trim() || Buffer.byteLength(row.text) > 512 || unsafe.test(row.text) ||
        !Number.isSafeInteger(row.line) || row.line < 1 || excerpts.some(e => e.text === row.text)) continue;
    const { ref, source, item, part, line } = row;
    if ([item, part].some(n => n !== undefined && (!Number.isSafeInteger(n) || n < 1))) continue;
    excerpts.push({ ref, source, item, part, line, text: row.text });
    const next = JSON.stringify({ notes: view.kept, otherKeys: view.otherKeys, excerpts });
    if (Buffer.byteLength(next) <= handoffBytes) text = next;
    else excerpts.pop();
    if (excerpts.length === 2) break;
  }
  return text;
}

// Hold the same selection (including an empty result or local fallback)
// through retries and tool calls. Any journal edit yields a new state.
export function recallForTurn(state, user, owner, { score, task, readEvidence, previousUser }) {
  const prompt = promptText(user);
  let query = prompt;
  if (/^(?:继续(?:吧|推进)?|接着来|下一步|continue|resume|go on)[。！.!]?$/i.test(query)) {
    query = task()?.goal ?? '';
  }
  const prior = state.turn;
  if (prior?.timestamp === user.timestamp && prior?.query === query) return prior.pending;
  const turn = { timestamp: user.timestamp, query };
  turn.pending = (async () => {
    const pinned = state.notes.filter(n => n.kind === 'constraint' || n.kind === 'open');
    const candidates = state.notes.filter(n => n.kind !== 'constraint' && n.kind !== 'open' && n.kind !== 'consumed');
    const evidence = readEvidence && asksForEvidence(prompt);
    const previous = evidence ? () => {
      const last = previousUser();
      if (!last) return;
      const text = promptText(last);
      if (prior?.timestamp === last.timestamp && prior?.query === text) return prior.focus;
      // After a restart, resolve only the preceding real question against
      // the current branch. Never resubmit an earlier prompt to Jev.
      return searchNotes(state.notes, text, owner);
    } : undefined;
    const pool = evidence ? state.notes : candidates;
    const selected = query && pool.length ? await searchNotes(pool, query, owner, score, { previous }) : [];
    if (!pinned.length && !selected.length) return '';
    const preferred = new Set(selected.map(n => n.key));
    const view = noteHandoff(pinned.filter(n => !preferred.has(n.key)).concat(selected.toReversed()), preferred);
    turn.focus = view.kept.filter(n => preferred.has(n.key));
    if (evidence && turn.focus.length && state.turn === turn) return withEvidence(view, turn.focus, owner, query, readEvidence);
    return view.text;
  })();
  state.turn = turn;
  return turn.pending;
}

// Leave the compact prefix byte-identical unless the user names an omitted
// key. Tool results, agent notices and earlier user messages cannot promote it.
function selectNotes(notes) {
  const { text, otherKeys } = noteHandoff(notes);
  if (!otherKeys.length) return () => text;
  const keys = new Set(notes.map(n => n.key));
  return messages => {
    const user = messages.findLast(m => m.role === 'user' && m.attribution !== 'agent' &&
      m.customType !== 'jev-harness' && (!m.synthetic || m.userInitiated));
    if (!user) return text;
    let preferred;
    function scan(value) {
      for (const [token] of value.matchAll(/[\w.-]+/g)) {
        const key = token.endsWith('.') && !keys.has(token) ? token.slice(0, -1) : token;
        if (keys.has(key)) (preferred ??= new Set()).add(key);
      }
    }
    if (typeof user.content === 'string') scan(user.content);
    else for (const part of user.content) if (part.type === 'text') scan(part.text);
    if (!preferred || !otherKeys.some(key => preferred.has(key))) return text;
    return noteHandoff(notes, preferred).text;
  };
}

// New notes are in the live tail until the next compact. A correction or
// withdrawal must stop the old value from being injected on the very next turn.
export function compactMemory(manager, owner, checkpoint, cached) {
  if (cached?.owner !== owner || cached.id !== checkpoint.id || cached.until <= Date.now()) {
    cached = { owner, id: checkpoint.id, notes: readNotes(manager, owner, checkpoint) };
  }
  const edit = latestEntry(manager, owner, manager.getLeafEntry(), checkpoint.id);
  if (cached.select && cached.edit === edit?.id) return cached;
  const live = edit ? readNotes(manager, owner, edit, cached) : cached.notes;
  const pinned = edit ? live.filter(n => cached.notes.some(original => original.key === n.key)) : live;
  cached.edit = edit?.id;
  cached.until = validUntil(live);
  cached.select = selectNotes(pinned);
  cached.consumed = new Set(live.filter(n => n.kind === 'consumed').map(n => n.evidence));
  for (const n of live) {
    if (n.kind === 'open' || n.kind === 'constraint') cached.consumed.delete(n.evidence);
  }
  return cached;
}
