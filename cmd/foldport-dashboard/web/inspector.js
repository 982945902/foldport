import { prefixBytes, replayDiff } from './replay.js';

const inspectors = new WeakMap();
const pageSize = 20;
const numbers = new Intl.NumberFormat('zh-CN');
const changes = new Intl.NumberFormat('zh-CN', { signDisplay: 'exceptZero' });
const times = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'short', timeStyle: 'medium' });
const parts = {
  instructions: '指令', tools: '工具定义', dialogue: '对话', toolResults: '工具结果',
  summaries: '摘要', pointers: '引用指针', other: '其他',
};
const kinds = {
  schema: '工具 Schema', skill: '技能', message: '消息', call: '调用',
  result: '结果', instructions: '指令', other: '其他',
};
const changeLabels = { added: '新增', removed: '移除', updated: '更新', moved: '重排' };

function element(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function label(text, control) {
  const field = element('label', 'fp-inspector-field', text);
  field.append(control);
  return field;
}

function option(text, value) {
  const node = element('option', '', text);
  node.value = value;
  return node;
}

function status() {
  const node = element('p', 'fp-inspector-note');
  node.setAttribute('role', 'status');
  return node;
}

function table(title, columns, rows) {
  const wrapper = element('div', 'fp-inspector-table');
  wrapper.tabIndex = 0;
  wrapper.setAttribute('role', 'region');
  wrapper.setAttribute('aria-label', title);
  const data = element('table');
  const caption = data.createCaption();
  caption.className = 'fp-inspector-caption';
  caption.textContent = title;
  const head = data.createTHead().insertRow();
  for (const column of columns) {
    const cell = element('th', '', column);
    cell.scope = 'col';
    head.append(cell);
  }
  const body = data.createTBody();
  for (const [name, ...values] of rows) {
    const row = body.insertRow();
    const cell = element('th', '', name);
    cell.scope = 'row';
    row.append(cell);
    for (const value of values) row.append(element('td', '', value));
  }
  wrapper.append(data);
  return wrapper;
}

function pager(description, render) {
  const previous = element('button', '', '上一页');
  const next = element('button', '', '下一页');
  const indicator = status();
  const node = element('nav', 'fp-inspector-pager');
  node.setAttribute('aria-label', description);
  node.append(previous, indicator, next);
  for (const [button, by] of [[previous, -1], [next, 1]]) {
    button.type = 'button';
    button.addEventListener('click', () => {
      if (button.getAttribute('aria-disabled') === 'false') render(by);
    });
  }
  return { node, update(page, count) {
    const last = (page + 1) * pageSize;
    previous.setAttribute('aria-disabled', String(page === 0));
    next.setAttribute('aria-disabled', String(last >= count));
    node.hidden = count <= pageSize;
    if (!node.hidden) indicator.textContent = `${numbers.format(page * pageSize + 1)}–${numbers.format(Math.min(last, count))} / ${numbers.format(count)} 项`;
  } };
}

function preview(text, title = '文本预览') {
  const node = element('details', 'fp-inspector-preview');
  node.append(element('summary', '', title), element('pre', '', text));
  return node;
}

function itemTitle(item) {
  return item.label || kinds[item.kind] || item.kind;
}

function itemDescription(item) {
  return [parts[item.part] || item.part, kinds[item.kind] || item.kind, item.source].filter(Boolean).join(' · ');
}

function filterItems(view) {
  const { query, partFilter, kindFilter, itemStatus } = view;
  const words = query.value.toLocaleLowerCase().trim().split(/\s+/).filter(Boolean);
  const matches = [];
  for (const [index, item] of view.current.data.items.entries()) {
    if (partFilter.value && item.part !== partFilter.value) continue;
    if (kindFilter.value && item.kind !== kindFilter.value) continue;
    if (words.length) {
      const text = [item.label, itemDescription(item), item.part, item.kind, item.preview]
        .join('\n').toLocaleLowerCase();
      if (!words.every(word => text.includes(word))) continue;
    }
    matches.push(index);
  }
  view.matches = matches;
  view.itemPage = 0;
  const message = matches.length ? `匹配 ${numbers.format(matches.length)} 项` : '没有匹配的条目。';
  if (itemStatus.textContent !== message) itemStatus.textContent = message;
  renderItems(view);
}

function renderItems(view) {
  const { itemList, itemPager, matches } = view;
  const rows = document.createDocumentFragment();
  const first = view.itemPage * pageSize;
  for (const index of matches.slice(first, first + pageSize)) {
    const item = view.current.data.items[index];
    const row = element('li');
    row.value = index + 1;
    row.append(element('strong', '', itemTitle(item)),
      element('p', 'fp-inspector-note', `${itemDescription(item)} · ${numbers.format(item.tokens)} token（估算） · ${numbers.format(item.bytes)} B`));
    if (item.preview) row.append(preview(item.preview));
    rows.append(row);
  }
  itemList.replaceChildren(rows);
  itemList.hidden = !matches.length;
  itemPager.update(view.itemPage, matches.length);
}

function renderCosts(target, { items, truncated }) {
  const groups = new Map();
  for (const item of items) {
    if (item.kind !== 'schema' && item.kind !== 'skill') continue;
    const name = itemTitle(item);
    const source = item.source || '来源未记录';
    const key = JSON.stringify([item.kind, name, source]);
    const group = groups.get(key);
    if (group) {
      group.tokens += item.tokens;
      group.count++;
    } else {
      groups.set(key, { kind: item.kind, name, source, tokens: item.tokens, count: 1 });
    }
  }
  const rows = [...groups.values()]
    .sort((a, b) => a.kind.localeCompare(b.kind) || b.tokens - a.tokens || a.name.localeCompare(b.name))
    .map(group => [group.name, kinds[group.kind], group.source, numbers.format(group.count), numbers.format(group.tokens)]);
  target.replaceChildren(element('p', 'fp-inspector-note',
    '工具 Schema 归入工具定义。技能条目按名称和来源汇总，属于指令或工具结果中的片段，估算已被上层类别覆盖。各行按出现次数计入，可用于分析输入开销，实际计费取决于提供方的 token 统计和缓存。'));
  if (truncated) target.append(element('p', 'fp-inspector-note', '当前明细经过截断，归因仅覆盖已返回条目。'));
  target.append(rows.length ? table('工具与技能开销估算', ['名称', '类型', '来源', '次数', '估算 token'], rows) :
    element('p', 'fp-inspector-note', '已返回条目中没有工具 Schema 或技能记录。'));
}

function itemKey(item) {
  return [item.part, item.kind, item.label, item.source || ''];
}

function matchItems(before, after) {
  const beforeUsed = new Set();
  const pairs = new Map();
  function pairBy(keyFor, canMatch) {
    const buckets = new Map();
    for (const [index, item] of before.entries()) {
      if (beforeUsed.has(index) || !canMatch(item)) continue;
      const key = keyFor(item);
      if (!buckets.has(key)) buckets.set(key, { indices: [], next: 0 });
      buckets.get(key).indices.push(index);
    }
    for (const [index, item] of after.entries()) {
      if (pairs.has(index) || !canMatch(item)) continue;
      const bucket = buckets.get(keyFor(item));
      if (bucket && bucket.next < bucket.indices.length) {
        const oldIndex = bucket.indices[bucket.next++];
        beforeUsed.add(oldIndex);
        pairs.set(index, oldIndex);
      }
    }
  }
  pairBy(item => JSON.stringify([...itemKey(item), item.hash]), item => !!item.hash);
  pairBy(item => JSON.stringify(itemKey(item)), () => true);
  return { pairs, beforeUsed };
}

function orderedMatches(pairs, after) {
  // A longest increasing subsequence of old positions preserves relative order
  // across inserts and deletes. Skill annotations have no request position of their own.
  const tails = [];
  const links = new Map();
  for (const [index, item] of after.entries()) {
    if (item.kind === 'skill' || !pairs.has(index)) continue;
    const oldIndex = pairs.get(index);
    let low = 0;
    let high = tails.length;
    while (low < high) {
      const mid = (low + high) >>> 1;
      if (pairs.get(tails[mid]) < oldIndex) low = mid + 1;
      else high = mid;
    }
    links.set(index, tails[low - 1]);
    tails[low] = index;
  }
  const ordered = new Set();
  for (let index = tails[tails.length - 1]; index !== undefined; index = links.get(index)) ordered.add(index);
  return ordered;
}

function diffItems(before, after) {
  const { pairs, beforeUsed } = matchItems(before, after);
  const ordered = orderedMatches(pairs, after);
  const rows = [];
  for (const [index, item] of after.entries()) {
    const oldIndex = pairs.get(index);
    if (oldIndex === undefined) {
      rows.push({ index, item, types: ['added'] });
      continue;
    }
    const oldItem = before[oldIndex];
    const types = [];
    if (!item.hash || item.hash !== oldItem.hash || item.tokens !== oldItem.tokens || item.bytes !== oldItem.bytes) types.push('updated');
    if (item.kind !== 'skill' && !ordered.has(index)) types.push('moved');
    if (types.length) rows.push({ oldIndex, oldItem, index, item, types });
  }
  for (const [oldIndex, oldItem] of before.entries()) {
    if (!beforeUsed.has(oldIndex)) rows.push({ oldIndex, oldItem, types: ['removed'] });
  }
  return rows;
}

function renderDiffPage(view) {
  const first = view.diffPage * pageSize;
  const rows = document.createDocumentFragment();
  for (const { item, oldItem, index, oldIndex, types } of view.diffRows.slice(first, first + pageSize)) {
    const entry = item || oldItem;
    const row = element('li');
    const heading = element('div', 'fp-inspector-change');
    for (const type of types) heading.append(element('span', `fp-inspector-tag fp-inspector-${type}`, changeLabels[type]));
    heading.append(element('strong', '', itemTitle(entry)));
    const position = i => i === undefined ? '—' : `#${numbers.format(i + 1)}`;
    const tokens = (item?.tokens ?? 0) - (oldItem?.tokens ?? 0);
    const bytes = (item?.bytes ?? 0) - (oldItem?.bytes ?? 0);
    row.append(heading, element('p', 'fp-inspector-note',
      `${itemDescription(entry)} · ${position(oldIndex)} → ${position(index)} · ${changes.format(tokens)} token · ${changes.format(bytes)} B${entry.kind === 'skill' ? '（归因片段）' : ''}`));
    if (oldItem?.preview && oldItem.preview === item?.preview) row.append(preview(item.preview));
    else {
      if (oldItem?.preview) row.append(preview(oldItem.preview, '基准文本预览'));
      if (item?.preview) row.append(preview(item.preview, '当前文本预览'));
    }
    rows.append(row);
  }
  view.diffList.replaceChildren(rows);
  view.diffList.hidden = !view.diffRows.length;
  view.diffPager.update(view.diffPage, view.diffRows.length);
}

function renderDiff(view) {
  renderReplay(view);
  const { current, baseline, diffStatus, diffTotals, diffDetails } = view;
  const a = baseline?.step;
  const b = current?.step;
  if (view.totalsFrom !== a || view.totalsTo !== b) {
    view.totalsFrom = a;
    view.totalsTo = b;
    diffTotals.replaceChildren();
    if (a && b && a.id !== b.id) {
      const delta = (name, from, to) => [name, numbers.format(from), numbers.format(to), changes.format(to - from)];
      const metrics = [delta('发送输入', a.sentTokens, b.sentTokens), delta('原始输入', a.inputTokens, b.inputTokens),
        delta('节省量', a.savedTokens, b.savedTokens)];
      for (const [key, name] of Object.entries(parts)) metrics.push(delta(name, a.parts[key] ?? 0, b.parts[key] ?? 0));
      diffTotals.append(table('请求 token 变化（估算）', ['指标（估算 token）', '基准', '当前', '变化'], metrics));
    }
  }
  diffDetails.hidden = true;
  view.diffList.replaceChildren();
  view.diffRows = [];
  view.diffPage = 0;
  if (!current) {
    diffStatus.textContent = '';
    return;
  }
  if (!baseline) {
    diffStatus.textContent = view.baselineChoice ? '所选基准已超出保留范围。' : '当前请求之前没有保留的请求。';
    return;
  }
  if (baseline.step.id === current.step.id) {
    diffStatus.textContent = '当前请求也是所选基准。请选择其他基准以查看差异。';
    return;
  }

  if (baseline.state !== 'ready' || current.state !== 'ready') {
    const states = [baseline.state, current.state];
    if (states.includes('missing')) diffStatus.textContent = '至少一侧未保留结构明细，仅显示请求汇总差异。';
    else if (states.includes('error')) diffStatus.textContent = '结构明细加载失败，已显示请求汇总差异。';
    else diffStatus.textContent = '正在加载结构差异…';
    return;
  }
  const partial = baseline.data.truncated || current.data.truncated;
  view.diffRows = diffItems(baseline.data.items, current.data.items);
  const counts = { added: 0, removed: 0, updated: 0, moved: 0 };
  for (const row of view.diffRows) for (const type of row.types) counts[type]++;
  const countsText = Object.entries(counts).map(([type, count]) => `${changeLabels[type]} ${numbers.format(count)}`).join(' · ');
  diffStatus.textContent = view.diffRows.length ? `${partial ? '可见条目 · ' : ''}${countsText}` : '已返回的条目中未发现变化。';
  view.diffWarning.hidden = !partial;
  diffDetails.hidden = false;
  renderDiffPage(view);
}

function renderReplay(view) {
  const current = view.current?.step.id;
  const baseline = view.baseline?.step.id;
  const key = JSON.stringify([current, baseline]);
  if (view.replay.open && current && view.replayKey === key) return;
  view.replayController?.abort();
  view.replayKey = null;
  view.replayBody.replaceChildren();
  if (!view.replay.open || !current) return;

  const controller = new AbortController();
  view.replayController = controller;
  view.replayKey = key;
  const message = status();
  message.textContent = '正在读取保留的请求原文…';
  view.replayBody.append(message);
  const read = async (id, title) => {
    const url = `${view.baseURL}/${encodeURIComponent(id)}/replay`;
    const response = await fetch(url, { signal: controller.signal });
    if (response.status === 404) return null;
    if (!response.ok) throw new Error('replay unavailable');
    const link = element('a', '', title);
    link.href = url;
    link.download = 'foldport-request.json';
    return { bytes: new Uint8Array(await response.arrayBuffer()), link };
  };
  Promise.all([
    read(current, '下载当前请求原文'),
    baseline && baseline !== current ? read(baseline, '下载基准请求原文') : null,
  ]).then(([after, before]) => {
    if (controller.signal.aborted) return;
    for (const side of [after, before]) if (side) view.replayBody.append(side.link);
    if (!after || !before) {
      message.textContent = !after ? '当前请求没有保留原文。原文需启用记录，单次上限为 8 MiB。' :
        baseline === current ? '已选择当前请求作为基准。' :
        baseline ? '基准请求没有保留原文。' : '选择比较基准以查看差异。';
      return;
    }
    const prefix = prefixBytes(before.bytes, after.bytes);
    if (prefix === before.bytes.length && prefix === after.bytes.length) {
      message.textContent = `原文字节完全相同（${numbers.format(prefix)} 字节）。`;
      return;
    }
    const byte = bytes => prefix < bytes.length ? `0x${bytes[prefix].toString(16).padStart(2, '0')}` : '末尾';
    message.textContent = `共享前缀 ${numbers.format(prefix)} 字节。首处差异（从 0 开始）${numbers.format(prefix)}：基准 ${byte(before.bytes)}，当前 ${byte(after.bytes)}。`;
    const { rows, coarse, limited } = replayDiff(before.bytes, after.bytes);
    if (limited) {
      const decoder = new TextDecoder();
      const nearby = bytes => decoder.decode(bytes.subarray(Math.max(0, prefix - 80), prefix + 80));
      view.replayBody.append(
        element('p', 'fp-inspector-note', '行级显示达到上限。可下载无截断原文。以下为首处字节差异附近的文本。'),
        element('pre', 'fp-inspector-replay-lines', `− ${nearby(before.bytes)}\n+ ${nearby(after.bytes)}`),
      );
    }
    if (!rows.length) {
      if (!limited) view.replayBody.append(element('p', 'fp-inspector-note', 'JSON 格式化后没有行级差异。'));
      return;
    }
    view.replayBody.append(element('p', 'fp-inspector-note', coarse ?
      '差异区段过大，以下逐行列出该区段的基准与当前内容。' : '仅显示变化行。行号对应格式化后的 JSON。'));
    const output = element('pre', 'fp-inspector-replay-lines');
    output.tabIndex = 0;
    output.setAttribute('aria-label', '请求行级差异');
    const more = element('button', '', '显示更多变化行');
    more.type = 'button';
    let shown = 0;
    const append = () => {
      const next = Math.min(shown + 50, rows.length);
      output.append(document.createTextNode(rows.slice(shown, next).join('\n') + '\n'));
      shown = next;
      more.hidden = shown === rows.length;
    };
    more.addEventListener('click', append);
    append();
    view.replayBody.append(output, more);
  }).catch(() => {
    if (!controller.signal.aborted) message.textContent = '请求原文加载失败。';
  });
}

async function readDetail(baseURL, step, signal) {
  try {
    const response = await fetch(`${baseURL}/${encodeURIComponent(step.id)}`, { signal });
    if (response.status === 404 || response.status === 410) return { state: 'missing' };
    if (!response.ok) return { state: 'error' };
    return { state: 'ready', data: await response.json() };
  } catch {
    if (signal.aborted) return null;
    return { state: 'error' };
  }
}

function renderBrowser(view) {
  const { current, browserStatus, browserControls, costs, itemList, costBody, itemStatus, itemPager } = view;
  const ready = current?.state === 'ready';
  browserControls.hidden = !ready;
  costs.hidden = !ready;
  if (!ready) {
    itemList.replaceChildren();
    costBody.replaceChildren();
    itemStatus.textContent = '';
    itemPager.node.hidden = true;
    browserStatus.textContent = ({ missing: '此请求未保留结构明细。', error: '请求明细加载失败。',
      loading: '正在加载请求明细…' })[current?.state] || '';
    return;
  }
  const { items, truncated } = current.data;
  browserStatus.textContent = `已返回 ${numbers.format(items.length)} 项，按原始顺序显示。文本预览可用时随条目提供。${truncated ? ' 结构明细经过截断，浏览与搜索仅覆盖已返回条目。' : ''}`;
  filterItems(view);
  renderCosts(costBody, current.data);
}

function baselineLabel(step) {
  const date = new Date(step.at);
  const time = Number.isNaN(date.getTime()) ? step.at : times.format(date);
  return [time, step.model, step.requestKind, step.detail ? '' : '仅汇总'].filter(Boolean).join(' · ');
}

function updateBaseline(view) {
  const step = view.baselineChoice ? view.steps.find(candidate => candidate.id === view.baselineChoice) :
    view.steps[view.index - 1];
  if (view.baseline?.step.id === step?.id && view.baseline?.step.detail === step?.detail) return;
  view.baseline?.controller.abort();
  view.baseline = null;
  if (!step) return;
  const controller = new AbortController();
  const baseline = { step, controller, state: step.detail ? 'loading' : 'missing' };
  view.baseline = baseline;
  if (!step.detail || step.id === view.current.step.id) return;
  readDetail(view.baseURL, step, controller.signal).then(result => {
    if (!result || view.baseline !== baseline || controller.signal.aborted || view.signal.aborted) return;
    Object.assign(baseline, result);
    renderDiff(view);
  });
}

function updateBaselineOptions(view) {
  const selected = view.current.step.id;
  const previous = view.steps[view.index - 1];
  const entries = [['', previous ? `上一请求 · ${baselineLabel(previous)}` : '上一请求（无）']];
  for (const [index, step] of view.steps.entries()) {
    entries.push([step.id, `保留序列 ${numbers.format(index + 1)} · ${baselineLabel(step)}${step.id === selected ? ' · 当前' : ''}`]);
  }
  if (view.baselineChoice && !view.steps.some(step => step.id === view.baselineChoice)) {
    entries.push([view.baselineChoice, '所选基准（已超出保留范围）']);
  }
  const signature = JSON.stringify(entries);
  if (view.optionSignature !== signature) {
    view.optionSignature = signature;
    view.baselineSelect.replaceChildren(...entries.map(([id, text]) => option(text, id)));
    view.baselineSelect.value = view.baselineChoice;
  }
}

function createInspector(root, baseURL) {
  const view = { baseURL, itemPage: 0, diffPage: 0, baselineChoice: '', diffRows: [] };
  const shell = element('div', 'fp-inspector');
  const browser = element('section', 'fp-inspector-section');
  const query = element('input');
  query.type = 'search';
  query.placeholder = '名称、来源或可用的预览';
  const partFilter = element('select');
  partFilter.append(option('全部类别', ''));
  for (const [key, name] of Object.entries(parts)) partFilter.append(option(name, key));
  const kindFilter = element('select');
  kindFilter.append(option('全部类型', ''));
  for (const [key, name] of Object.entries(kinds)) kindFilter.append(option(name, key));
  const filters = element('div', 'fp-inspector-controls');
  filters.append(label('搜索条目', query), label('类别', partFilter), label('类型', kindFilter));
  const browserStatus = status();
  const browserControls = element('div', 'fp-inspector-stack');
  const itemStatus = status();
  const itemList = element('ol', 'fp-inspector-items');
  const itemPager = pager('请求条目分页', by => { view.itemPage += by; renderItems(view); });
  const costs = element('details', 'fp-inspector-costs');
  const costBody = element('div', 'fp-inspector-stack');
  costs.append(element('summary', '', '工具 Schema 与技能开销估算'), costBody);
  browserControls.append(filters, itemStatus, itemList, itemPager.node);
  browser.append(element('h3', '', '上下文浏览器'), browserStatus, browserControls, costs);

  const diff = element('section', 'fp-inspector-section');
  const baselineSelect = element('select');
  const diffTotals = element('div');
  const diffStatus = status();
  const diffDetails = element('div', 'fp-inspector-stack');
  const diffWarning = element('p', 'fp-inspector-warning', '至少一侧明细经过截断。以下结果仅比较可见条目，新增、移除和顺序变化可能由截断造成。');
  const diffList = element('ul', 'fp-inspector-items fp-inspector-diff');
  const diffPager = pager('差异条目分页', by => { view.diffPage += by; renderDiffPage(view); });
  diffDetails.append(diffWarning, element('p', 'fp-inspector-note',
    '先按类别、类型、名称、来源和内容指纹逐个匹配，再按相同标识的出现顺序推断更新。重排保留最长的相对顺序，标记其余匹配项。重复项的对应关系和重排结果可能不唯一。位置编号对应各自的明细列表，技能片段只用于归因。'), diffList, diffPager.node);
  diff.append(element('h3', '', '请求差异'), label('比较基准', baselineSelect), diffStatus, diffTotals, diffDetails);
  const replay = element('details', 'fp-inspector-section');
  const replayBody = element('div', 'fp-inspector-stack');
  replay.append(element('summary', '', 'Foldport 最终请求原文与差异'), replayBody);
  shell.append(browser, diff, replay);
  root.replaceChildren(shell);
  Object.assign(view, { shell, query, partFilter, kindFilter, browserStatus, browserControls, itemStatus,
    itemList, itemPager, costs, costBody, baselineSelect, diffTotals, diffStatus, diffDetails, diffWarning, diffList, diffPager,
    replay, replayBody });
  replay.addEventListener('toggle', () => renderReplay(view));
  const filter = () => {
    if (view.current?.state === 'ready') filterItems(view);
  };
  query.addEventListener('input', filter);
  partFilter.addEventListener('change', filter);
  kindFilter.addEventListener('change', filter);
  baselineSelect.addEventListener('change', () => {
    view.baselineChoice = baselineSelect.value;
    if (!view.current) return;
    updateBaseline(view);
    renderDiff(view);
  });
  return view;
}

export function inspectSteps(root, baseURL, steps, index, signal) {
  if (signal.aborted) return;
  const step = steps[index];
  let view = inspectors.get(root);
  if (!view || view.baseURL !== baseURL || view.shell.parentNode !== root) {
    view = createInspector(root, baseURL);
    inspectors.set(root, view);
  }
  view.shell.hidden = !step;
  if (!step) {
    view.baseline?.controller.abort();
    view.baseline = null;
    view.current = null;
    renderBrowser(view);
    renderDiff(view);
    return;
  }
  const previousBaseline = view.baseline;
  view.steps = steps;
  view.index = index;
  if (view.current?.step.id === step.id && view.current?.step.detail === step.detail && view.signal === signal) {
    updateBaselineOptions(view);
    updateBaseline(view);
    if (view.baseline !== previousBaseline) renderDiff(view);
    return;
  }

  view.signal = signal;
  view.baseline?.controller.abort();
  view.baseline = null;
  const current = { step, state: step.detail ? 'loading' : 'missing' };
  view.current = current;
  view.itemPage = 0;
  updateBaselineOptions(view);
  updateBaseline(view);
  renderBrowser(view);
  renderDiff(view);
  const active = () => inspectors.get(root) === view && view.current === current && view.shell.parentNode === root;
  signal.addEventListener('abort', () => {
    if (!active()) return;
    view.baseline?.controller.abort();
    view.baseline = null;
    view.current = null;
    renderBrowser(view);
    renderDiff(view);
  }, { once: true });
  if (step.detail) readDetail(baseURL, step, signal).then(result => {
    if (!result || signal.aborted || !active()) return;
    Object.assign(current, result);
    renderBrowser(view);
    renderDiff(view);
  });
}
