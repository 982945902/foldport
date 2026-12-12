import { createHash } from 'node:crypto';
import { unsafe } from './memory-recall.mjs';
import { archiveRef, learnNotes } from './task-memory.mjs';

// Keep literal, short statements. Never treat a tool's prose, quoted examples,
// reasoning, or a question as a decision. The sources stay in the OMP journal.
const uncertain = /[?？]|(?:是不是|为什么|能不能|要不要|是否)|(?:吗|么|呢)[。！!\s]*$|^(?:如果|假设|例如|比如|建议|准备|计划|考虑|可能|先|暂时|目前|if\b|example\b|suppose\b|maybe\b|consider\b)/i;
const digest = text => createHash('sha256').update(text).digest('hex').slice(0, 20);
const canonical = text => text.normalize('NFKC').trim().replace(/\s+/g, ' ').replace(/\s*([=:])\s*/g, '$1').replace(/[。.!！]+$/, '');

function safe(text) {
  return typeof text === 'string' && text.length <= 256 && text.trim().length >= 3 && !unsafe.test(text);
}

function keyFor(subject) {
  const id = canonical(subject).replace(/^[`'"“「]|[`'"”」]$/g, '').toLowerCase();
  return `auto.${/^[a-z0-9][a-z0-9_.-]{0,33}$/.test(id) ? id : digest(id)}`;
}

function decision(text, user) {
  if (!safe(text) || uncertain.test(text)) return;
  const label = /^(?:(?:最终)?(?:结论|决定|决策)|根因|已确认|root cause|conclusion|decision|final decision)\s*(?:[:：]|是)\s*/i;
  const statement = text.replace(label, '');
  if (uncertain.test(statement)) return;
  const reject = /^(?:(?:我们|我|那就|以后)?(?:明确|决定|已经|最终)?(?:否决|放弃|弃用|不再使用|不再采用|不再用|不采用|不考虑|不走|不选|排除)(?:方案)?\s*|(?:(?:we|i)\s+(?:have\s+)?(?:rejected|ruled out|abandoned|decided against)|rejected)[: ]+)(.+)$/i;
  const accept = /^(?:(?:我们|我)?(?:现在|决定|最终|确认)?(?:改用|采用|选用|选择|恢复使用)(?:方案)?\s*|(?:(?:we|i)\s+(?:have\s+)?(?:chose|selected|adopted|accepted|switched to)|selected)[: ]+)(.+)$/i;
  // A colloquial 不用 can also decline a one-off action. Require a named
  // alternative and a clear boundary, not an arbitrary verb phrase.
  const rejected = statement.match(reject) ??
    statement.match(/^(?:那就|我们|我|以后)?(?:不用|别用)\s*`?([a-z][\w.+-]{1,39})`?\s*(?=了|方案|[，,。!！]|因为|改用|换成|就用|$)/i) ??
    statement.match(/^(?:方案\s*)?([\w.-]+)\s*(?:已被否决|被明确否决| was rejected\b)/i);
  const choice = rejected ?? statement.match(accept);
  const assignment = statement.match(/^([\w.\-\u3400-\u9fff]{2,40}?)\s*(?:=(?!=)|改为|确定为|设为|设置为| is set to )\s*\S/i);
  if (!choice && !label.test(text) && (!assignment || user)) return;
  if (user && !choice && !/^(?:最终决定|决策|决定|decision|final decision)\s*[:：]/i.test(text)) return;
  const subject = choice ? choice[1].split(/[,，。；;！!]|因为|由于|\s+(?:because|due to|since|for)\s+/i, 1)[0] : assignment?.[1] ?? statement;
  if (!subject.trim() || /^(?:it|this|that|它|这个|那个|该方案)$/i.test(canonical(subject))) return;
  return { key: keyFor(subject), kind: rejected ? 'rejected' : 'decision', text, fingerprint: digest(canonical(statement)) };
}

function statements(content, user) {
  const values = typeof content === 'string' ? [{ type: 'text', text: content }] : content;
  const result = [];
  let fenced = false;
  for (const part of values ?? []) {
    if (part.type !== 'text' || typeof part.text !== 'string' || part.text.length > 16384) continue;
    for (const row of part.text.split('\n')) {
      if (/^\s*(?:```|~~~)/.test(row)) { fenced = !fenced; continue; }
      if (fenced || /^\s*(?:>|\||#)|^ {4}/.test(row)) continue;
      const text = row.trim().replace(/^[-*] /, '').replaceAll('**', '');
      const note = decision(text, user);
      if (note) result.push(note);
      if (result.length === 3) return result;
    }
  }
  return result;
}

function milestone(subject, text, evidence, via) {
  if (!safe(text) || !safe(subject) || !Array.isArray(evidence) || !evidence.some(e => typeof e === 'string' && e.trim())) return;
  return { key: keyFor(subject), kind: 'milestone', text: text.trim(), evidence: evidence.find(e => archiveRef.test(e)), via };
}

function completedTask({ input, details, content }) {
  // A native transition, when available, outranks a rendered snapshot.
  if (details?.op || details?.completedTasks) {
    if (details.op === 'done' && details.completedTasks?.length === 1) return details.completedTasks[0].content;
    return;
  }
  if (typeof input.task !== 'string' || content?.length !== 1 || content[0].type !== 'text') return;
  // Kata can return only its checklist. An adjacent completed task or a
  // partial title match does not confirm the requested operation.
  for (const line of content[0].text.split('\n')) {
    const match = /^\s*\[x\]\s+(.+?)(?:\s+\(([^()\s]+#[\w-]+)\))?\s*$/.exec(line);
    if (match && (input.task === match[1] || input.task === match[2])) return match[1];
  }
}

// Only successful, paired native events are considered. Store a link to the
// receipt, never arbitrary commands, log bodies, or free-form evidence fields.
function observations(event, remote) {
  const args = event.input;
  if (event.isError || !args) return [];
  if (event.toolName === 'todo' && args.op === 'done' && Array.isArray(args.evidence) &&
      args.evidence.some(e => typeof e === 'string' && /^(?:test|commit|pr|reviewed-paths):\S/.test(e))) {
    const task = completedTask(event);
    if (!task) return [];
    const summary = safe(args.message) ? args.message : `Completed ${task}`;
    const item = milestone(task, summary, args.evidence, 'todo');
    return item ? [item] : [];
  }
  if (remote !== 'foldport_task_checkpoint' && remote !== 'foldport_submit_summary') return [];
  if (event.content?.length !== 1 || event.content[0].type !== 'text') return [];
  let receipt;
  try { receipt = JSON.parse(event.content[0].text); } catch { return []; }
  if (remote === 'foldport_task_checkpoint') {
    const verified = args.snapshot?.verified;
    if (args.action !== 'save' || !verified || receipt?.status !== 'saved' || receipt.stage !== args.snapshot.stage) return [];
    const item = milestone(verified.step, verified.step, verified.evidence, 'checkpoint');
    return item ? [item] : [];
  }
  const rows = receipt?.results;
  if (!Array.isArray(rows) || rows.length !== args.summaries?.length) return [];
  const notes = [];
  for (const [i, result] of rows.entries()) {
    const submission = args.summaries[i];
    if (!result || result.error || result.offer_id !== submission.offer_id || !archiveRef.test(result.ref)) continue;
    for (const note of statements(submission.summary, false)) notes.push({ ...note, evidence: result.ref });
    if (notes.length >= 3) break;
  }
  return notes;
}

function sameAnswer(a, b) {
  return a?.role === 'assistant' && b?.role === 'assistant' && a.stopReason === 'stop' && b.stopReason === 'stop' &&
    a.timestamp === b.timestamp && a.provider === b.provider && a.model === b.model && a.responseId === b.responseId &&
    (a === b || a.content.length === b.content.length && a.content.every((part, i) =>
      part.type === b.content[i].type && part.text === b.content[i].text));
}

function span(text, range) {
  if (!Array.isArray(range) || range.length !== 2 || !range.every(Number.isSafeInteger) ||
      range[0] < 0 || range[1] < range[0] || range[1] > text.length) return;
  return text.slice(range[0], range[1]);
}

// Only the original request can supply note text. Keep distinct user turns
// separate even when multiple history spans are published in a single batch.
function semanticNotes(header, items, boundary) {
  if (!header || header.length > 2048 || !Array.isArray(items)) return [];
  let rows;
  try { rows = JSON.parse(header); } catch { return []; }
  if (!Array.isArray(rows) || rows.length > 6) return [];
  const notes = [];
  for (const row of rows) {
    if (!Number.isSafeInteger(row?.item) || !Number.isSafeInteger(row.part) || !archiveRef.test(row.ref) ||
        !['decision', 'rejected'].includes(row.kind)) continue;
    const item = items[row.item];
    if (item?.role !== 'assistant' || item.phase === 'commentary') continue;
    const part = Array.isArray(item.content) && item.content[row.part];
    const content = row.part === -1 ? item.content : ['output_text', 'text'].includes(part?.type) && part.text;
    if (typeof content !== 'string') continue;
    const text = span(content, row.quote);
    if (!safe(text) || uncertain.test(text) || digest(text) !== row.digest) continue;
    const subject = span(text, row.subject), value = span(text, row.value);
    if (!subject?.trim() || subject.length > 48 || value === undefined || value.length > 64 ||
        (row.kind === 'rejected') !== (value === '')) continue;
    let turn = 0;
    for (let i = 0; i < row.item; i++) if (items[i]?.role === 'user') turn++;
    if (!turn) continue;
    const key = keyFor(subject);
    notes.push({ key, kind: row.kind, text, evidence: row.ref, entry: row.ref, sourceTurn: `${boundary ?? ''}/${turn}`,
      fingerprint: digest(JSON.stringify([row.kind, key, canonical(value)])) });
  }
  return notes;
}

export function registerAutoMemory(pi, { isOurModel, remoteName }) {
  let run;
  pi.on('before_agent_start', (event, ctx) => {
    if (ctx.agent?.kind !== 'main') return;
    run = undefined;
    if (event.reason !== 'prompt' || !event.prompt?.trim()) return;
    run = { owner: ctx.sessionManager.getSessionId(), receipts: new Map() };
  });
  for (const event of ['session_switch', 'session_clear', 'session_branch', 'session_tree', 'session_shutdown']) {
    pi.on(event, (_event, ctx) => {
      if (ctx.agent?.kind === 'main') run = undefined;
    });
  }
  pi.on('message_end', ({ message }, ctx) => {
    if (!run || ctx.agent?.kind !== 'main' || run.owner !== ctx.sessionManager.getSessionId()) return;
    if (message.role !== 'user' || message.synthetic || message.attribution === 'agent' || message.customType) return;
    run.user = message;
    run.final = undefined;
    run.receipts.clear();
    run.pending = run.semantic = undefined;
  });
  pi.on('turn_end', ({ message }, ctx) => {
    if (!run || ctx.agent?.kind !== 'main' || run.owner !== ctx.sessionManager.getSessionId()) return;
    if (run.pending && message?.role === 'assistant' && ['stop', 'toolUse'].includes(message.stopReason)) {
      (run.semantic ??= new Map()).set(run.pending.tip, run.pending.notes);
      if (run.semantic.size > 6) run.semantic.delete(run.semantic.keys().next().value);
    }
    run.pending = undefined;
    run.final = message?.role === 'assistant' && message.stopReason === 'stop' &&
      !message.content.some(p => p.type === 'toolCall') && message.content.some(p => p.type === 'text' && p.text.trim()) ? message : undefined;
  });
  pi.on('tool_result', (event, ctx) => {
    if (!run || ctx.agent?.kind !== 'main' || run.owner !== ctx.sessionManager.getSessionId() || !isOurModel(ctx.model)) return;
    const notes = observations(event, remoteName(run.owner, event.toolName));
    if (notes.length) {
      run.receipts.set(event.toolCallId, { tool: event.toolName, notes });
      if (run.receipts.size > 8) run.receipts.delete(run.receipts.keys().next().value);
    }
  });
  pi.on('agent_end', (event, ctx) => {
    if (!run || ctx.agent?.kind !== 'main' || event.willContinue || event.awaitingAsyncWork || event.isTerminal === false) return;
    const { owner, user, final, receipts, semantic } = run;
    run = undefined;
    const manager = ctx.sessionManager;
    if (!user || !final || !isOurModel(ctx.model) || manager.getSessionId() !== owner ||
        !sameAnswer(final, event.messages.findLast(m => m.role === 'assistant'))) return;
    // Later explicit corrections in the same prompt take precedence.
    const proposals = statements(user.content, true).reverse().map(note => ({ ...note, via: 'user' }));
    const conclusions = statements(final.content, false);
    if (!proposals.length && !conclusions.length && !receipts.size && !semantic?.size) return;
    const verified = [];
    let answer;
    for (let entry = manager.getLeafEntry(); entry; entry = entry.parentId && manager.getEntry(entry.parentId)) {
      if (entry.type === 'reset_boundary') return;
      if (semantic?.has(entry.id)) verified.push(...semantic.get(entry.id));
      if (entry.type !== 'message') continue;
      const m = entry.message;
      if (!answer) {
        if (!sameAnswer(final, m)) return;
        answer = entry.id;
      } else if (m.role === 'toolResult' && !m.isError && receipts.has(m.toolCallId)) {
        const receipt = receipts.get(m.toolCallId);
        if (receipt.tool === m.toolName) {
          for (const note of receipt.notes) proposals.push({ ...note, entry: entry.id });
        }
      } else if (m.role === 'user' && m.attribution !== 'agent' && !m.synthetic && !m.customType) {
        if (m.timestamp !== user.timestamp || m.attribution !== user.attribution ||
            m !== user && JSON.stringify(m.content) !== JSON.stringify(user.content)) return;
        for (const note of conclusions) proposals.push({ ...note, entry: answer });
        proposals.push(...verified);
        learnNotes(pi, manager, owner, entry.id, proposals);
        return;
      }
    }
  });
  // Bind each fetch to its own active prompt. Failed streams, superseded
  // attempts and detached branches never become new observations.
  return (owner, branch) => {
    if (!run?.user || run.owner !== owner) return;
    const active = run, user = run.user;
    const accept = (header, input) => {
      if (run !== active || run.user !== user || run.accept !== accept) return;
      const notes = semanticNotes(header, input, branch.boundary);
      run.pending = notes.length ? { tip: branch.tip, notes } : undefined;
    };
    run.pending = undefined;
    run.accept = accept;
    return accept;
  };
}
