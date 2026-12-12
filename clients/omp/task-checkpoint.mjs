import { stat } from 'node:fs/promises';
import { resolve } from 'node:path';
import { noteFields, runTaskMemory } from './task-memory.mjs';

const entryType = 'foldport:task-checkpoint';
const boundedText = maxLength => ({ type: 'string', minLength: 1, maxLength });
const list = (maxItems, maxLength) => ({ type: 'array', maxItems, items: boundedText(maxLength) });

export const taskCheckpointTool = {
  name: 'foldport_task_checkpoint',
  description: 'Save snapshot at a pause or stage change. Inspect checks paths and jobs. Clear ends the task but keeps branch notes. Remember adds or corrects notes by key and confirms changes and total. No verification read needed. Cite an exact fp_ ref in evidence to protect open issues or constraints, or mark fully analyzed logs and folds consumed for shorter replay. Milestones need evidence. Recall lists keys, reads selected keys, or searches notes with a query. Forget removes selected keys. Omit secrets, commands and logs.',
  'x-foldport-approval': 'write',
  inputSchema: {
    type: 'object', additionalProperties: false, required: ['action'], properties: {
      action: { enum: ['save', 'inspect', 'clear', 'remember', 'recall', 'forget'], type: 'string' },
      ...noteFields,
      snapshot: {
        type: 'object', additionalProperties: false, required: ['goal', 'stage', 'next'], properties: {
          goal: boundedText(256),
          stage: boundedText(128),
          next: boundedText(384),
          verified: {
            type: 'object', additionalProperties: false, required: ['step', 'evidence'], properties: {
              step: boundedText(256),
              evidence: list(3, 256),
            },
          },
          paused: { ...list(2, 384), description: 'Paused stages with their last completed step, reason, and resume conditions.' },
          constraints: boundedText(384),
          paths: { ...list(4, 512), description: 'Local artifact paths to check on recovery, absolute or relative to the current working directory.' },
          jobs: { ...list(4, 128), description: 'Exact async job IDs from OMP receipts to check on recovery.' },
        },
      },
    },
  },
};

export function currentTaskCheckpoint(manager, owner, start = manager.getLeafEntry()) {
  for (let entry = start; entry; entry = entry.parentId && manager.getEntry(entry.parentId)) {
    if (entry.type === 'reset_boundary') break;
    if (entry.type === 'custom' && entry.customType === entryType && entry.data?.owner === owner) {
      return entry.data.snapshot;
    }
  }
}

async function pathStatus(path) {
  try {
    await stat(path);
    return 'present';
  } catch (error) {
    return error.code === 'ENOENT' || error.code === 'ENOTDIR' ? 'missing' : 'unavailable';
  }
}

export async function runTaskCheckpoint(pi, args, signal, ctx, owner, score) {
  signal?.throwIfAborted();
  const { action, snapshot, notes, keys, query } = args;
  if ((snapshot !== undefined && action !== 'save') || (notes !== undefined && action !== 'remember') ||
      (query !== undefined && (action !== 'recall' || keys !== undefined)) ||
      (keys !== undefined && action !== 'recall' && action !== 'forget')) {
    throw new Error('Use snapshot with save, notes with remember, keys with recall or forget, or query alone with recall.');
  }
  if (action === 'remember' || action === 'recall' || action === 'forget') {
    return receipt(await runTaskMemory(pi, args, ctx.sessionManager, owner, score, signal));
  }
  const previous = currentTaskCheckpoint(ctx.sessionManager, owner);
  let result;
  switch (action) {
    case 'save': {
      if (!snapshot || !['goal', 'stage', 'next'].every(key => snapshot[key]?.trim()) ||
          (snapshot.verified && (!snapshot.verified.step.trim() || !snapshot.verified.evidence.some(ref => ref.trim())))) {
        throw new Error('Saving a checkpoint requires a goal, stage, and next action. A verified step requires evidence.');
      }
      const saved = snapshot.paths?.length ? { ...snapshot, paths: snapshot.paths.map(path => resolve(ctx.cwd, path)) } : snapshot;
      if (JSON.stringify(saved) !== JSON.stringify(previous)) pi.appendEntry(entryType, { owner, snapshot: saved });
      result = { status: 'saved', stage: saved.stage };
      break;
    }
    case 'clear':
      if (previous) pi.appendEntry(entryType, { owner });
      result = { status: 'cleared' };
      break;
    case 'inspect': {
      if (!previous) {
        result = { status: 'no_checkpoint' };
        break;
      }
      const jobs = previous.jobs?.length ? ctx.getAsyncJobSnapshot?.() : undefined;
      const knownJobs = [...(jobs?.running ?? []), ...(jobs?.recent ?? [])];
      result = {
        status: 'historical_checkpoint', snapshot: previous,
        jobs: (previous.jobs ?? []).map(id => ({ id, status: knownJobs.find(job => job.id === id)?.status ?? 'unknown' })),
        paths: await Promise.all((previous.paths ?? []).map(async path => ({ path, status: await pathStatus(path) }))),
        next: 'Reconcile with the current todo list and original receipts before resuming. A present path does not verify its contents, and an unknown job has no confirmed outcome.',
      };
      signal?.throwIfAborted();
      if (ctx.sessionManager.getSessionId() !== owner || currentTaskCheckpoint(ctx.sessionManager, owner) !== previous) {
        throw new Error('The task checkpoint changed during inspection. Inspect the current branch again.');
      }
      break;
    }
    default:
      throw new Error('Choose save, inspect, clear, remember, recall, or forget.');
  }
  return receipt(result);
}

function receipt(result) {
  return { content: [{ type: 'text', text: JSON.stringify(result) }], details: {} };
}
