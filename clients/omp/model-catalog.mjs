import { randomUUID } from 'node:crypto';
import { readFile, rename, unlink, writeFile } from 'node:fs/promises';

const efforts = ['minimal', 'low', 'medium', 'high', 'xhigh', 'max'];
const positive = value => Number.isSafeInteger(value) && value > 0;

function perMillion(value) {
  const rate = Number(value) * 1_000_000;
  return Number.isFinite(rate) && rate > 0 ? rate : 0;
}

function toModel(row) {
  const { id, pricing, reasoning_levels: levels } = row;
  const contextWindow = [row.context_window, row.context_length, row.max_input_tokens, row.max_context_window].find(positive) ?? 262144;
  const supported = row.reasoning && Array.isArray(levels) ? efforts.filter(level => levels.includes(level)) : [];
  return {
    id, name: typeof row.display_name === 'string' && row.display_name.trim() ? row.display_name : id,
    input: row.modalities?.input?.includes('image') ? ['text', 'image'] : ['text'],
    contextWindow, maxTokens: positive(row.max_output_tokens) ? row.max_output_tokens : Math.min(contextWindow, 32768),
    reasoning: row.reasoning === true, preferWebsockets: false,
    ...(supported.length ? { thinking: { mode: 'effort', efforts: supported } } : {}),
    cost: {
      input: perMillion(pricing?.prompt), output: perMillion(pricing?.completion),
      cacheRead: perMillion(pricing?.input_cache_read), cacheWrite: perMillion(pricing?.input_cache_write),
    },
  };
}

function validList(rows) {
  if (!Array.isArray(rows) || !rows.length) return false;
  const seen = new Set();
  for (const row of rows) {
    if (typeof row?.id !== 'string' || !row.id.trim() || seen.has(row.id)) return false;
    seen.add(row.id);
  }
  return true;
}

async function readCache(file) {
  try {
    const cached = JSON.parse(await readFile(file, 'utf8'));
    if (validList(cached) && cached.every(m => positive(m.contextWindow) && positive(m.maxTokens) && Array.isArray(m.input))) {
      return cached;
    }
  } catch (error) {
    if (error.code !== 'ENOENT') console.warn('Foldport could not read the model cache');
  }
}

// Several OMP processes share a cache. Readers must see a complete generation.
async function saveCache(file, text) {
  const tmp = `${file}.${randomUUID()}.tmp`;
  try {
    await writeFile(tmp, text, { flag: 'wx', mode: 0o600 });
    await rename(tmp, file);
  } catch (error) {
    await unlink(tmp).catch(() => {});
    console.warn(`Foldport could not update the model cache: ${error.code}`);
  }
}

export async function discoverModels(pi, { fetchModels, cacheFile, interval, fallback, publish }) {
  const cached = cacheFile && await readCache(cacheFile);
  const shutdown = new AbortController();
  let previous = JSON.stringify(cached);
  let running = false;
  let ready = false;
  async function refresh() {
    if (running || shutdown.signal.aborted) return;
    running = true;
    try {
      const result = await fetchModels(AbortSignal.any([shutdown.signal, AbortSignal.timeout(1500)]));
      if (shutdown.signal.aborted) return;
      // A partial response must never evict models from a working catalog.
      if (result?.has_more || !validList(result?.data)) throw new Error('Invalid or incomplete model list');
      const models = result.data.map(toModel);
      const text = JSON.stringify(models);
      if (!ready || text !== previous) publish(models);
      ready = true;
      if (cacheFile && text !== previous) await saveCache(cacheFile, text);
      previous = text;
    } catch (error) {
      if (!ready) console.warn(`Foldport model discovery unavailable (${error.name}), using local models`);
    } finally {
      running = false;
    }
  }

  await refresh();
  if (!ready) publish(cached ?? fallback);
  pi.on('session_start', (_event, ctx) => {
    if (ctx.agent?.kind === 'main') ctx.setInterval(refresh, interval);
  });
  pi.on('session_shutdown', () => shutdown.abort());
}
