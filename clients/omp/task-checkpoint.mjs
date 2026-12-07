import { stat } from 'node:fs/promises';
import { resolve } from 'node:path';

const entryType = 'foldport:task-checkpoint';
const boundedText = maxLength => ({ type: 'string', minLength: 1, maxLength });
const list = (maxItems, maxLength) => ({ type: 'array', maxItems, items: boundedText(maxLength) });

export const taskCheckpointTool = {
  name: 'foldport_task_checkpoint',
  description: 'Save a task checkpoint when a multi-stage task pauses, switches stages, or completes a verified milestone. Include the active goal and next unfinished action, any paused work and resume conditions, and evidence from actual completed checks. Use inspect to recover the latest checkpoint and check its local paths and session jobs. Use clear when the task is finished or abandoned. Keep original user constraints and omit credentials, commands, and log bodies.',
  'x-foldport-approval': 'write',
  inputSchema: {
    type: 'object', additionalProperties: false, required: ['action'], properties: {
      action: { enum: ['save', 'inspect', 'clear'], type: 'string' },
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

export async function runTaskCheckpoint(pi, { action, snapshot }, signal, ctx, owner) {
  signal?.throwIfAborted();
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
      throw new Error('Choose save, inspect, or clear.');
  }
  return { content: [{ type: 'text', text: JSON.stringify(result) }], details: {} };
}
