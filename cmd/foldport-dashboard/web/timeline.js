import { inspectSteps } from './inspector.js';

const parts = [
  ['instructions', '指令'], ['tools', '工具定义'], ['dialogue', '对话'],
  ['toolResults', '工具结果'], ['summaries', '历史摘要'], ['pointers', '归档指针'], ['other', '其他'],
];
const events = new Map([
  ['compress', '压缩'], ['retrieve', '检索'], ['compact', '上下文整理'],
  ['model', '切换模型'], ['reset', '重置'],
]);
const eventNotes = new Map([
  ['compress', '新观测到的压缩（历史回放中的记录已排除）'],
  ['retrieve', '发往模型的历史中新增了召回工具调用'],
]);
const kinds = new Map([['main', '主对话'], ['advisor', 'Advisor']]);
const numbers = new Intl.NumberFormat('zh-CN');
const signed = new Intl.NumberFormat('zh-CN', { signDisplay: 'exceptZero' });
const axisNumber = new Intl.NumberFormat('zh-CN', { notation: 'compact', maximumFractionDigits: 1 });
const percent = new Intl.NumberFormat('zh-CN', { style: 'percent', maximumFractionDigits: 1 });
const dateTime = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'medium', timeStyle: 'medium' });
const timelines = new WeakMap();

const count = value => Number.isFinite(value) ? numbers.format(value) : '—';
const change = value => Number.isFinite(value) ? signed.format(value) : '—';
const eventNames = (step, explain = false) => (step.events ?? []).map(code =>
  (explain ? eventNotes.get(code) : undefined) ?? events.get(code) ?? code);

function node(tag, text = '', className = '') {
  const element = document.createElement(tag);
  element.textContent = text;
  if (className) element.className = className;
  return element;
}

function createTimeline(root, baseURL) {
  const panel = node('div', '', 'token-timeline');
  panel.innerHTML = `
    <header class="timeline-head">
      <h4>上下文时间线</h4>
      <div class="timeline-mode" role="group" aria-label="构成图模式" hidden>
        <button type="button" class="compact" aria-pressed="true">总量 Total</button>
        <button type="button" class="compact" aria-pressed="false">变化 Delta</button>
      </div>
    </header>
    <p class="timeline-status" role="status"></p>
    <details class="timeline-recovered" hidden>
      <summary></summary>
      <p class="timeline-reconciled-total"></p>
      <p>以下请求写入失败，已按响应 ID 核对 Magpie 实测用量，按未缓存输入降序排列。原始曲线和累计值保持不变，缺失的构成和正文无法恢复。</p>
      <ol></ol>
    </details>
    <div class="timeline-body" hidden>
      <figure class="timeline-figure">
        <figcaption class="timeline-legend"></figcaption>
        <div class="timeline-chart">
          <div class="timeline-axis" aria-hidden="true">
            <span>事件</span>
            <div class="timeline-scale"><span></span><span></span><span></span></div>
            <span class="timeline-cache-scale">实测缓存</span>
            <span>请求</span>
          </div>
          <div class="timeline-scroll"><div class="timeline-track" role="group" aria-label="逐请求用量图"></div></div>
        </div>
        <p class="timeline-help">构成和节省为代理估算。缓存行使用独立的 Token 刻度，灰柱为服务商实测输入，蓝柱为其中的缓存量。◆ 表示事件，— 表示数据或上一步缺失，0 表示已记录为零。<span class="timeline-delta-help" hidden> ● 表示构成的净变化。</span></p>
      </figure>
      <div class="timeline-controls">
        <div class="timeline-step-controls">
          <button type="button" class="compact" aria-label="上一步">←</button>
          <label class="timeline-range-label">定位请求 <input type="range" step="1"></label>
          <button type="button" class="compact" aria-label="下一步">→</button>
        </div>
        <label>跳转事件 <select></select></label>
      </div>
      <div class="timeline-details">
        <h5 aria-live="polite"></h5>
        <p class="timeline-step-meta"></p>
        <dl class="timeline-metrics"></dl>
        <section class="timeline-diagnosis" aria-label="缓存诊断">
          <strong>缓存诊断</strong>
          <p class="timeline-evidence" aria-live="polite"></p>
          <p class="timeline-cost"></p>
          <div class="timeline-hotspots"></div>
        </section>
        <table class="timeline-parts">
          <caption>发往模型的构成（估算 Token）</caption>
          <thead><tr><th scope="col">类别</th><th scope="col">本次</th><th scope="col">比上一步</th></tr></thead>
          <tbody></tbody>
        </table>
      </div>
      <div class="timeline-inspector"></div>
    </div>`;
  const query = selector => panel.querySelector(selector);
  const mode = query('.timeline-mode');
  const [total, delta] = mode.children;
  const [previous, rangeLabel, next] = query('.timeline-step-controls').children;
  const range = rangeLabel.querySelector('input');
  const picker = query('select');
  const state = {
    baseURL, mode, status: query('.timeline-status'), body: query('.timeline-body'),
    recovered: query('.timeline-recovered'),
    axis: query('.timeline-scale'), cacheAxis: query('.timeline-cache-scale'),
    deltaHelp: query('.timeline-delta-help'), track: query('.timeline-track'), scroller: query('.timeline-scroll'),
    legend: query('.timeline-legend'), heading: query('h5'), meta: query('.timeline-step-meta'),
    metrics: query('.timeline-metrics'), partRows: query('tbody'), inspector: query('.timeline-inspector'),
    evidence: query('.timeline-evidence'), cost: query('.timeline-cost'), hotspots: query('.timeline-hotspots'),
    total, delta, previous, range, next, picker, index: -1, first: 1, steps: [],
  };
  for (const [key, label] of parts) {
    const name = node('span', label, 'timeline-swatch');
    name.dataset.part = key;
    state.legend.append(name);
  }
  total.addEventListener('click', () => setMode(state, false));
  delta.addEventListener('click', () => setMode(state, true));
  previous.addEventListener('click', () => selectStep(state, state.index - 1));
  next.addEventListener('click', () => selectStep(state, state.index + 1));
  range.addEventListener('input', () => selectStep(state, range.valueAsNumber - state.first));
  picker.addEventListener('change', () => {
    selectStep(state, state.steps.findIndex(step => step.id === picker.value));
  });
  state.track.addEventListener('click', event => {
    const column = event.target.closest('button');
    if (!column) return;
    selectStep(state, Number(column.dataset.index));
    range.focus({ preventScroll: true });
  });
  root.replaceChildren(panel);
  return state;
}

function setMode(state, showDelta) {
  if (Boolean(state.showDelta) === showDelta) return;
  state.showDelta = showDelta;
  state.deltaHelp.hidden = !showDelta;
  state.total.setAttribute('aria-pressed', String(!showDelta));
  state.delta.setAttribute('aria-pressed', String(showDelta));
  drawChart(state);
  revealColumn(state);
}

function composition(step, prior, showDelta) {
  if (!step.parts || (showDelta && !prior?.parts)) return null;
  return parts.map(([key]) => (step.parts[key] ?? 0) - (showDelta ? prior.parts[key] ?? 0 : 0));
}

function drawChart(state) {
  const { steps, showDelta, first, axis, track } = state;
  const values = steps.map((step, index) => composition(step, steps[index - 1], showDelta));
  let scale = 0;
  let cacheScale = 0;
  for (const [index, step] of steps.entries()) {
    let growing = 0;
    let shrinking = 0;
    for (const value of values[index] ?? []) {
      growing += Math.max(0, value);
      shrinking -= Math.min(0, value);
    }
    scale = Math.max(scale, growing, shrinking);
    cacheScale = Math.max(cacheScale, step.providerInputTokens ?? 0, step.providerCachedTokens ?? 0);
  }
  axis.children[0].textContent = scale ? axisNumber.format(scale) : '';
  axis.children[1].textContent = showDelta ? '0' : '';
  axis.children[2].textContent = showDelta ? (scale ? `−${axisNumber.format(scale)}` : '') : '0';
  state.cacheAxis.textContent = cacheScale ? `实测缓存 ${axisNumber.format(cacheScale)}` : '实测缓存';
  track.style.setProperty('--timeline-zero', showDelta ? '50%' : '100%');
  track.style.setProperty('--timeline-label-width', `${String(first + steps.length - 1).length + 1}ch`);
  track.replaceChildren(...steps.map((step, index) => {
    const names = eventNames(step, true);
    const column = node('button', '', 'timeline-column');
    column.type = 'button';
    column.tabIndex = -1;
    column.dataset.index = index;
    column.setAttribute('aria-pressed', String(index === state.index));
    const label = `#${first + index}`;
    const bars = values[index];
    const net = bars?.reduce((sum, value) => sum + value, 0);
    const chartValue = showDelta ? `构成净变化 ${change(net)}` : `估算构成 ${count(net)}`;
    column.title = [label, chartValue, `实测输入 ${count(step.providerInputTokens)}`,
      `实测缓存 ${count(step.providerCachedTokens)}`, ...names].join(' · ');
    column.setAttribute('aria-label', column.title);
    const marker = node('span', names.length ? '◆' : '', 'timeline-marker');
    const plot = node('span', '', 'timeline-plot');
    if (bars) {
      const zero = showDelta ? 50 : 100;
      const unit = zero / (scale || 1);
      let up = zero;
      let down = zero;
      bars.forEach((value, partIndex) => {
        if (!value) return;
        const height = Math.abs(value) * unit;
        const segment = node('span', '', 'timeline-segment');
        segment.dataset.part = parts[partIndex][0];
        if (value > 0) up -= height;
        segment.style.setProperty('--top', `${value > 0 ? up : down}%`);
        segment.style.setProperty('--height', `${height}%`);
        if (value < 0) down += height;
        plot.append(segment);
      });
      if (showDelta) {
        const dot = node('span', '', 'timeline-net');
        dot.style.setProperty('--top', `${zero - net * unit}%`);
        plot.append(dot);
      }
    } else {
      plot.append(node('span', '—', 'timeline-missing'));
    }
    const cache = node('span', '', 'timeline-cache');
    for (const [value, className] of [[step.providerInputTokens, 'timeline-input'], [step.providerCachedTokens, 'timeline-hit']]) {
      if (!Number.isFinite(value)) continue;
      const bar = node('span', '', className);
      bar.style.setProperty('--height', `${100 * value / (cacheScale || 1)}%`);
      cache.append(bar);
    }
    if (step.providerCachedTokens == null || step.providerCachedTokens === 0) {
      cache.append(node('span', step.providerCachedTokens == null ? '—' : '0', 'timeline-cache-label'));
    }
    const ordinal = node('span', label, 'timeline-ordinal');
    for (const decoration of [marker, plot, cache, ordinal]) decoration.setAttribute('aria-hidden', 'true');
    column.append(marker, plot, cache, ordinal);
    return column;
  }));
}

function revealColumn({ track, scroller, index }) {
  const column = track.children[index];
  const start = column.offsetLeft;
  const end = start + column.offsetWidth;
  if (start < scroller.scrollLeft) scroller.scrollLeft = start;
  if (end > scroller.scrollLeft + scroller.clientWidth) scroller.scrollLeft = end - scroller.clientWidth;
}

function uncached(step) {
  const { providerInputTokens: input, providerCachedTokens: cached } = step;
  return Number.isFinite(input) && Number.isFinite(cached) && input >= cached ? input - cached : null;
}

function diagnoseStep(state, step) {
  const d = state.diagnostics[step.id];
  const delta = d?.egress;
  const lines = [];
  const appended = item => ['same', 'append'].includes(item?.change) && !item.controls?.length;
  if (!delta) lines.push('缺少相邻前缀记录，无法判断历史变化。');
  else if (delta.change === 'limit') lines.push('前缀采样达到上限，首差未知。');
  else {
    if (d.branchChanged) lines.push('分支或整理边界已变化。');
    if (delta.controls?.length) lines.push(`控制字段变化 · ${delta.controls.join('、')}。`);
    if (appended(delta)) lines.push(delta.change === 'append' ? '出站历史仅追加。' : '出站历史未变化。');
    else if (delta.first_item) {
      const where = appended(d.ingress) ? '网关处理后首次出现变化' : '入站已有变化或记录不足';
      lines.push(`${where}。出站第 ${count(delta.first_item)} 项 · ${delta.from ?? '空'} → ${delta.to ?? '空'}。`);
    }
    if (!delta.controls?.length && Number.isFinite(delta.estimated_tokens_before_item)) {
      const stable = delta.estimated_tokens_before_item;
      lines.push(`相同前缀估算 ${count(stable)} token。`);
      if (Number.isFinite(step.providerCachedTokens)) lines.push(`估算前缀 − 实测缓存 ${change(stable - step.providerCachedTokens)}，含分词差异，不能视作损失。`);
    }
  }
  if (d?.matched) {
    const labels = [['账户', d.accountChanged], ['模型', d.modelChanged], ['强度', d.effortChanged]]
      .filter(([, value]) => typeof value === 'boolean').map(([name, value]) => name + (value ? '变化' : '相同'));
    lines.push(['Magpie 响应 ID 匹配', d.ws == null ? '' : d.ws ? 'WebSocket' : 'HTTP',
      d.upBytes == null ? '' : `上行 ${count(d.upBytes)} B`, ...labels].filter(Boolean).join(' · '));
  } else lines.push('缺少唯一匹配的 Magpie 记录。');
  state.evidence.textContent = lines.join(' ');
  const r = step.reasoning;
  state.cost.textContent = `未缓存输入 ${count(uncached(step))} token · 首次节省估算 ${count(step.savingsAttribution?.firstSavedTokens)} token` +
    (r ? `。推理项 ${count(r.count)} 条，共 ${count(r.bytes)} B，其中密文 ${count(r.encryptedBytes)} B。` : '。推理项未计量。');
}

function drawDetails(state) {
  const { index, steps } = state;
  const step = steps[index];
  const prior = steps[index - 1];
  const names = eventNames(step);
  diagnoseStep(state, step);
  const at = new Date(step.at);
  const heading = `请求 #${state.first + index}`;
  if (state.heading.textContent !== heading) state.heading.textContent = heading;
  state.meta.textContent = [Number.isNaN(at.getTime()) ? '' : dateTime.format(at), step.model,
    kinds.get(step.requestKind) ?? step.requestKind, ...names].filter(Boolean).join(' · ');
  const cacheRate = Number.isFinite(step.providerCachedTokens) && step.providerInputTokens > 0
    ? percent.format(step.providerCachedTokens / step.providerInputTokens) : '—';
  const metrics = [
    ['估算处理前', count(step.inputTokens)], ['估算发往模型', count(step.sentTokens)],
    ['估算净省', change(step.savedTokens)], ['实测输入', count(step.providerInputTokens)],
    ['实测缓存', count(step.providerCachedTokens)], ['实测缓存占比', cacheRate],
  ];
  if (step.calibrationSamples) {
    metrics.push([`校准输入（前 ${step.calibrationSamples} 次实测）`, count(step.calibratedTokens)]);
    if (Number.isFinite(step.providerInputTokens)) {
      metrics.push(['校准值 − 实测', change(step.calibratedTokens - step.providerInputTokens)]);
    }
  }
  state.metrics.replaceChildren(...metrics.map(([label, value]) => {
    const metric = node('div');
    metric.append(node('dt', label), node('dd', value));
    return metric;
  }));
  const deltas = composition(step, prior, true);
  state.partRows.replaceChildren(...parts.map(([key, label], partIndex) => {
    const row = node('tr');
    const name = node('th', label, 'timeline-swatch');
    name.scope = 'row';
    name.dataset.part = key;
    row.append(name, node('td', step.parts ? count(step.parts[key] ?? 0) : '—'),
      node('td', change(deltas?.[partIndex])));
    return row;
  }));

  if (step.id !== state.inspectedID) {
    state.inspection?.abort();
    state.inspectedID = step.id;
    state.inspection = new AbortController();
  }
  inspectSteps(state.inspector, state.baseURL, steps, index, state.inspection.signal);
}

function selectStep(state, index, redraw = false) {
  if (index < 0 || index >= state.steps.length || (!redraw && index === state.index)) return;
  state.track.children[state.index]?.setAttribute('aria-pressed', 'false');
  state.track.children[index].setAttribute('aria-pressed', 'true');
  state.index = index;
  const step = state.steps[index];
  const number = state.first + index;
  state.range.value = number;
  state.range.setAttribute('aria-valuetext', `请求 #${number}`);
  state.previous.setAttribute('aria-disabled', String(index === 0));
  state.next.setAttribute('aria-disabled', String(index === state.steps.length - 1));
  state.picker.value = step.events?.length ? step.id : '';
  revealColumn(state);
  drawDetails(state);
}

function renderTimeline(state, { requests, steps, diagnostics = {}, recovered = [] }) {
  state.recovered.hidden = !recovered.length;
  const extra = recovered.reduce((sum, row) => sum + row.input - row.cached, 0);
  state.recovered.querySelector('summary').textContent = `日志补录 ${recovered.length} 次 · 未缓存输入 ${count(extra)} token`;
  if (recovered.length) {
    const measured = steps.filter(step => uncached(step) != null);
    const total = measured.reduce((sum, step) => sum + step.providerInputTokens, 0) + recovered.reduce((sum, row) => sum + row.input, 0);
    const missed = measured.reduce((sum, step) => sum + uncached(step), extra);
    const rate = total ? percent.format(1 - missed / total) : '—';
    state.recovered.querySelector('.timeline-reconciled-total').textContent =
      `留存窗口内可核实的 ${measured.length + recovered.length} 次请求（含补录） · 输入 ${count(total)} · 未缓存 ${count(missed)} · 命中率 ${rate}`;
  }
  recovered.sort((a, b) => (b.input - b.cached) - (a.input - a.cached));
  state.recovered.querySelector('ol').replaceChildren(...recovered.map(row => {
    const diff = row.first && row.change !== 'append' ? ` · 第 ${row.first} 项 ${row.from || '空'} → ${row.to || '空'}` : '';
    return node('li', `${dateTime.format(new Date(row.at))} · ${row.id.slice(0, 8)} · 输入 ${count(row.input)} · 缓存 ${count(row.cached)}${diff}`);
  }));
  state.diagnostics = diagnostics;
  const selection = state.steps[state.index]?.id;
  state.steps = steps;
  state.first = requests - steps.length + 1;
  state.mode.hidden = state.body.hidden = steps.length === 0;
  state.status.textContent = steps.length === 0 ? '暂无逐请求用量记录。' : '';
  if (!steps.length) {
    state.index = -1;
    state.inspection?.abort();
    state.inspectedID = undefined;
    state.inspector.replaceChildren();
    return;
  }
  const selected = selection == null ? steps.length - 1 : steps.findIndex(step => step.id === selection);
  const ranked = steps.map((step, index) => ({ index, value: uncached(step) }))
    .filter(item => item.value > 0).sort((a, b) => b.value - a.value).slice(0, 3);
  state.hotspots.replaceChildren();
  if (ranked.length) state.hotspots.append('留存范围内未缓存输入最高的请求 ');
  for (const { index, value } of ranked) {
    const button = node('button', `#${state.first + index} · ${count(value)}`, 'compact');
    button.type = 'button';
    button.addEventListener('click', () => selectStep(state, index));
    state.hotspots.append(button);
  }
  const eventOptions = [];
  steps.forEach((step, index) => {
    if (step.events?.length) eventOptions.push([`#${state.first + index} · ${eventNames(step).join('、')}`, step.id]);
  });
  const eventKey = JSON.stringify(eventOptions);
  if (eventKey !== state.eventKey) {
    state.eventKey = eventKey;
    const placeholder = new Option(eventOptions.length ? '选择事件' : '暂无事件', '');
    placeholder.disabled = eventOptions.length > 0;
    state.picker.replaceChildren(placeholder, ...eventOptions.map(([label, id]) => new Option(label, id)));
  }
  state.range.min = state.first;
  state.range.max = requests;
  drawChart(state);
  selectStep(state, Math.max(0, selected), true);
}

export async function loadTimeline(root, baseURL, requests) {
  let state = timelines.get(root);
  if (state?.baseURL !== baseURL || baseURL == null) {
    state?.request?.abort();
    state?.inspection?.abort();
    timelines.delete(root);
    if (baseURL == null) {
      if (state) root.replaceChildren();
      return;
    }
    state = createTimeline(root, baseURL);
    timelines.set(root, state);
  }
  if (state.request && state.requested === requests) return;
  state.request?.abort();
  state.request = null;
  if (state.loaded === requests) {
    state.status.textContent = state.steps.length ? '' : '暂无逐请求用量记录。';
    return;
  }
  const request = new AbortController();
  state.request = request;
  state.requested = requests;
  if (!state.steps.length) state.status.textContent = '正在加载时间线…';
  try {
    const response = await fetch(baseURL, { signal: request.signal, cache: 'no-store' });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const result = await response.json();
    if (request.signal.aborted) return;
    renderTimeline(state, result);
    if (result.requests >= requests) state.loaded = requests;
  } catch {
    if (!request.signal.aborted) state.status.textContent = '时间线加载失败，将在下次刷新时重试。';
  } finally {
    if (state.request === request) state.request = null;
  }
}
