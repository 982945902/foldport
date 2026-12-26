import { randomUUID } from 'node:crypto';
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

const entryType = 'foldport-durable-queue-v1';
const usage = '/durable-queue steer <text> | follow-up <text> | list | resume <id> | cancel <id>';
const modes = new Map([['steer', 'steer'], ['follow-up', 'followUp']]);
const queueId = /^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$/;

function owner(ctx) {
  if (!ctx?.hasUI || ctx.agent?.kind !== 'main') return;
  const manager = ctx.sessionManager;
  const file = manager.getSessionFile?.();
  const session = manager.getSessionId();
  if (file && session) return { manager, file, session };
}

function statePath(scope, id, suffix = '') {
  return join(`${scope.file}.foldport-queue`, `${id}${suffix}`);
}

function readState(path) {
  try {
    return readFileSync(path, 'utf8');
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
  }
}

function items(scope) {
  const { manager, file, session } = scope;
  const branch = manager.getBranch();
  if (!branch.some(entry => entry.type === 'custom' && entry.customType === entryType)) return [];
  // The first true child continues its parent's branch. Off-branch journal rows
  // capture an activeLeafId without advancing the conversation.
  const firstChild = new Map();
  for (const entry of manager.getEntries()) {
    if (entry.activeLeafId === undefined && !firstChild.has(entry.parentId)) {
      firstChild.set(entry.parentId, entry.id);
    }
  }
  const queue = [];
  for (let index = branch.length - 1; index >= 0; index--) {
    const entry = branch[index];
    if (entry.type === 'reset_boundary') break;
    const data = entry.data;
    if (entry.type === 'custom' && entry.customType === entryType && data?.file === file && data.session === session &&
        queueId.test(data.id) && modes.has(data.mode) && typeof data.text === 'string') {
      const terminal = readState(statePath(scope, data.id));
      const state = terminal === undefined ? 'pending' : terminal === 'cancelled' ? 'cancelled' :
        readState(statePath(scope, data.id, '.submitted')) === 'submitted' ? 'submitted' : 'uncertain';
      queue.push({ ...data, state });
    }
    if (firstChild.get(entry.parentId) !== entry.id) break;
  }
  return queue.reverse();
}

function claim(scope, id, action) {
  mkdirSync(`${scope.file}.foldport-queue`, { recursive: true, mode: 0o700 });
  try {
    // Exclusive creation arbitrates resume versus cancel, including across OMP
    // processes. An empty or partial record is an uncertain attempt.
    writeFileSync(statePath(scope, id), action, { flag: 'wx', mode: 0o600, flush: true });
    return true;
  } catch (error) {
    if (error.code !== 'EEXIST') throw error;
    return false;
  }
}

export function registerDurableQueue(pi) {
  function showRecovery(_event, ctx) {
    const scope = owner(ctx);
    if (!scope) return;
    const recoverable = items(scope).filter(item => item.state === 'pending' || item.state === 'uncertain');
    if (!recoverable.length) return;
    const pending = recoverable.filter(item => item.state === 'pending').length;
    const uncertain = recoverable.length - pending;
    ctx.ui.notify(`Durable queue has ${pending} pending and ${uncertain} uncertain. Use /durable-queue list.`, 'info');
  }

  for (const name of ['session_start', 'session_switch', 'session_tree']) pi.on(name, showRecovery);
  pi.registerCommand('durable-queue', {
    description: 'Stage user prompts for explicit resume or cancellation, including after restart',
    async handler(args, ctx) {
      const scope = owner(ctx);
      if (!scope) return;
      const [, action = 'list', value = ''] = /^(\S+)(?:\s+([\s\S]*))?$/.exec(args.trim()) ?? [];
      try {
        if (modes.has(action) && value) {
          const id = randomUUID();
          pi.appendEntry(entryType, { id, file: scope.file, session: scope.session, mode: action, text: value });
          await scope.manager.ensureOnDisk();
          const current = owner(ctx);
          if (current?.file !== scope.file || current.session !== scope.session ||
              !current.manager.getBranch().some(entry => entry.customType === entryType && entry.data?.id === id)) {
            ctx.ui.notify('The active session or branch changed while staging. Check /durable-queue list on the original branch.', 'warning');
            return;
          }
          ctx.ui.notify(`Queued ${id}. Use /durable-queue resume ${id} to submit.`, 'info');
        } else if (action === 'list' && !value) {
          const lines = items(scope).filter(item => item.state === 'pending' || item.state === 'uncertain')
            .map(({ id, state, mode, text }) => `${id} ${state} (${mode}) ${text.replace(/[\p{Cc}\u2028\u2029]/gu, ' ').slice(0, 100)}`);
          ctx.ui.notify(lines.join('\n') || 'No pending or uncertain prompts on this branch.', 'info');
        } else if ((action === 'resume' || action === 'cancel') && queueId.test(value)) {
          const item = items(scope).find(item => item.id === value);
          if (item?.state !== 'pending' || !claim(scope, value, action === 'cancel' ? 'cancelled' : 'attempted')) {
            ctx.ui.notify('This prompt is unavailable for that action on the active branch.', 'warning');
            return;
          }
          if (action === 'cancel') {
            ctx.ui.notify(`Cancelled ${value}.`, 'info');
            return;
          }
          await pi.sendUserMessage(item.text, { deliverAs: modes.get(item.mode), attribution: 'user' });
          writeFileSync(statePath(scope, value, '.submitted'), 'submitted', { flag: 'wx', mode: 0o600, flush: true });
        } else {
          ctx.ui.notify(usage, 'info');
        }
      } catch (error) {
        ctx.ui.notify(`Durable queue: ${error.message}`, 'error');
      }
    },
  });
}
