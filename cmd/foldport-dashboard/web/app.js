const $ = id => document.getElementById(id);
const numbers = new Intl.NumberFormat('zh-CN');
const percentages = new Intl.NumberFormat('zh-CN', { style: 'percent', maximumFractionDigits: 1 });
const time = new Intl.DateTimeFormat('zh-CN', { timeStyle: 'medium' });
const pageSize = 18;
const profileLabels = new Map([
  ['migrated', 'migrated · 模型调用 compress'], ['summary', 'summary · 后台自动摘要'],
]);
const foldPage = 8;
const state = {
  data: null, page: 0, selected: new URL(location.href).searchParams.get('session'),
  source: 'native', detail: null, detailRequest: null, limit: foldPage,
  settings: null, settingsRevision: 0, savingSettings: false, settingsAvailable: false,
};

const text = (id, value) => { $(id).textContent = value; };
function element(tag, value = '', className = '') {
  const node = document.createElement(tag);
  node.textContent = value;
  if (className) node.className = className;
  return node;
}

function bytes(size) {
  if (size < 1024) return `${numbers.format(size)} B`;
  const exponent = Math.min(3, Math.floor(Math.log(size) / Math.log(1024)));
  const units = ['B', 'KiB', 'MiB', 'GiB'];
  return `${numbers.format(Math.round(size / 1024 ** exponent * 10) / 10)} ${units[exponent]}`;
}

const labels = { open: '运行中', closed: '未打开', bound: '已记录', unknown: '未观测' };
function status(session) {
  if (session.pid) return 'open';
  if (!session.omp) return 'bound';
  return state.data.ompObserved ? 'closed' : 'unknown';
}

function sessionName(session) {
  return session.title || (session.id || session.key).slice(0, 16);
}

function sessionProfile(session) {
  const override = state.settings?.sessions?.[session.key];
  if (override) return [override, '会话覆盖'];
  if (state.settings?.global) return [state.settings.global, '全局默认'];
  return [session.profile || state.settings?.default, session.profile ? '客户端绑定' : '代理默认'];
}

function profileStatus(scope, message, failed = false) {
  const status = $(`${scope}-profile-status`);
  status.dataset.error = failed;
  status.textContent = message;
}

function renderProfileForms() {
  const settings = state.settings;
  const session = state.data?.sessions.find(row => row.key === state.selected);
  for (const scope of ['global', 'session']) {
    const select = $(`${scope}-profile`);
    const global = scope === 'global';
    const key = global ? '' : session?.key;
    const saved = (global ? settings?.global : settings?.sessions?.[key]) || '';
    const pending = select.dataset.key === key && select.value !== select.dataset.saved ? select.value : saved;
    const names = settings?.options || [];
    const version = names.join(',');
    if (select.dataset.options !== version) {
      select.replaceChildren(new Option(global ? '由客户端决定' : '跟随全局', ''),
        ...names.map(name => new Option(profileLabels.get(name) ?? name, name)));
      select.dataset.options = version;
    }
    select.dataset.key = key ?? '';
    select.dataset.saved = saved;
    select.value = names.includes(pending) ? pending : (pending ? saved : '');
    const disabled = !state.settingsAvailable || key === undefined || state.savingSettings;
    select.disabled = disabled;
    $(`${scope}-settings`).querySelector('button').disabled = disabled;
  }
  text('global-profile-info', settings?.global
    ? `当前为 ${settings.global}，应用到跟随全局的会话。`
    : '跟随客户端选择，已有会话继续使用原绑定。');
  const [profile, source] = session ? sessionProfile(session) : [];
  text('session-profile-info', profile ? `实际使用 ${profile} · ${source}` : '');
}

async function requestSettings(update) {
  const response = await fetch('/api/profiles', update && {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(update),
  });
  if (!response.ok) throw new Error(`HTTP ${response.status}`);
  return response.json();
}

async function refreshSettings() {
  if (state.savingSettings) return;
  const revision = ++state.settingsRevision;
  try {
    const settings = await requestSettings();
    if (revision !== state.settingsRevision) return;
    state.settings = settings;
    if (!state.settingsAvailable) profileStatus('global', '');
    state.settingsAvailable = true;
  } catch {
    if (revision !== state.settingsRevision) return;
    state.settingsAvailable = false;
    profileStatus('global', '暂时无法读取代理配置。', true);
  }
  renderProfileForms();
  renderTable();
}

async function saveSettings(event, scope) {
  event.preventDefault();
  if (state.savingSettings || !state.settingsAvailable) return;
  const form = event.currentTarget;
  const key = scope === 'session' ? state.selected : '';
  if (scope === 'session' && !key) return;
  const profile = new FormData(form).get('profile');
  if (typeof profile !== 'string') return;
  state.settingsRevision++;
  state.savingSettings = true;
  profileStatus(scope, '正在保存…');
  renderProfileForms();
  const stillSelected = () => scope === 'global' || key === state.selected;
  try {
    state.settings = await requestSettings({ session: key, profile });
    if (stillSelected()) {
      $(`${scope}-profile`).dataset.saved = profile;
      profileStatus(scope, '已保存，从后续请求生效。');
    }
  } catch (error) {
    if (stillSelected()) profileStatus(scope, `保存失败（${error.message}），可刷新确认当前配置。`, true);
  } finally {
    state.savingSettings = false;
    renderProfileForms();
    renderTable();
  }
}

function renderOverview() {
  const data = state.data;
  const sessions = data.sessions;
  const health = $('health');
  health.dataset.state = data.proxy;
  health.textContent = data.proxy === 'online'
    ? `代理在线${data.generation ? ` · 代 ${data.generation}` : ''}`
    : ({ disabled: '未启用代理探测', loading: '正在连接' })[data.proxy] || '代理不可达';
  const ready = data.proxy !== 'loading';
  text('updated', ready ? `更新于 ${time.format(new Date(data.at))}` : '正在读取本机状态…');
  $('notice').hidden = !data.issues.length;
  text('notice', data.issues.join('。'));
  text('bound', data.bindingsReady ? numbers.format(sessions.filter(s => s.profile).length) : '—');
  text('running', data.ompObserved ? numbers.format(sessions.filter(s => s.pid).length) : '—');
  text('archived', ready ? numbers.format(sessions.filter(s => s.archive).length) : '—');
  text('folds', ready ? numbers.format(sessions.reduce((total, s) => total + s.native, 0)) : '—');
  const group = $('group');
  const groups = [...new Set(sessions.map(s => s.group))].sort();
  if (groups.join() !== [...group.options].slice(1).map(option => option.value).join()) {
    const selected = group.value;
    group.replaceChildren(new Option('全部存储组', 'all'), ...groups.map(g => new Option(g, g)));
    group.value = groups.includes(selected) ? selected : 'all';
  }
}

let tableVersion;
function renderTable() {
  if (!state.data) return;
  const query = $('query').value.trim().toLocaleLowerCase();
  const filter = $('status').value;
  const group = $('group').value;
  const matches = state.data.sessions.filter(s =>
    (filter === 'all' || filter === status(s)) && (group === 'all' || group === s.group) &&
    (!query || [s.title, s.id, s.key, s.project, sessionProfile(s)[0], s.model].some(value => value?.toLocaleLowerCase().includes(query))));
  const pages = Math.max(1, Math.ceil(matches.length / pageSize));
  state.page = Math.min(state.page, pages - 1);
  $('empty').hidden = matches.length > 0;
  text('results', `${numbers.format(matches.length)} 个会话`);
  text('page', `${state.page + 1} / ${pages}`);
  $('prev').disabled = state.page === 0;
  $('next').disabled = state.page + 1 >= pages;
  const rows = matches.slice(state.page * pageSize, (state.page + 1) * pageSize);
  const version = JSON.stringify([rows.map(s => [s, ...sessionProfile(s)]), state.selected, state.data.ompObserved]);
  if (version === tableVersion) return;
  tableVersion = version;
  const body = $('sessions');
  const focused = body.contains(document.activeElement) ? document.activeElement.dataset.key : null;
  body.replaceChildren(...rows.map(session => {
    const tr = document.createElement('tr');
    const button = element('button', sessionName(session), 'session-button');
    const selected = session.key === state.selected;
    tr.classList.toggle('selected', selected);
    button.type = 'button';
    button.dataset.key = session.key;
    button.setAttribute('aria-pressed', selected);
    if (session.title || session.project) {
      const secondary = [session.project?.split('/').filter(Boolean).at(-1), session.id?.slice(0, 12)].filter(Boolean);
      if (secondary.length) button.append(element('span', secondary.join(' · '), 'meta'));
    }
    button.addEventListener('click', () => {
      selectSession(session.key);
      if (matchMedia('(max-width: 67rem)').matches) $('detail-title').scrollIntoView({ block: 'start' });
    });
    const name = document.createElement('th');
    name.scope = 'row';
    name.append(button);
    const type = status(session);
    const indicator = element('span', labels[type], 'status');
    indicator.dataset.state = type;
    const statusCell = document.createElement('td');
    statusCell.append(indicator);
    const route = element('td', session.group);
    const [profile, source] = sessionProfile(session);
    if (profile) route.append(element('div', `${profile} · ${source}`, 'meta'));
    tr.append(name, statusCell, route, element('td', numbers.format(session.native), 'numeric'));
    return tr;
  }));
  if (focused) [...body.querySelectorAll('button')].find(button => button.dataset.key === focused)?.focus({ preventScroll: true });
}

function selectSession(key) {
  if (state.selected !== key) {
    state.selected = key;
    state.detail = null;
    state.source = 'native';
    state.limit = foldPage;
    profileStatus('session', '');
  }
  const url = new URL(location.href);
  if (key) url.searchParams.set('session', key);
  else url.searchParams.delete('session');
  if (url.href !== location.href) history.replaceState(null, '', url);
  renderTable();
  renderProfileForms();
  void loadDetail();
}

function renderDetail(session, detail) {
  $('detail-message').hidden = true;
  $('detail-group').hidden = false;
  $('detail').hidden = false;
  text('detail-group', session.group);
  text('detail-name', sessionName(session));
  text('detail-id', session.id || `绑定键 ${session.key}`);
  text('detail-route', [labels[status(session)], session.pid && `PID ${session.pid}`,
    session.model && `最近路由 ${session.model}`, session.project].filter(Boolean).join(' · '));
  text('entry-count', numbers.format(detail.archiveEntries));
  text('jev-count', `${numbers.format(detail.jevFull)} / ${numbers.format(detail.jevPointer)}`);
  text('bili-count', numbers.format(detail.importedViews));
  text('checkpoint-count', numbers.format(detail.checkpoints));
  text('native', `Foldport (${detail.native.length})`);
  text('imported', `Bili 迁入 (${detail.imported.length})`);
  renderFolds();
  renderProfileForms();
}

function renderFolds() {
  if (!state.detail) return;
  for (const source of ['native', 'imported']) $(source).setAttribute('aria-pressed', source === state.source);
  const folds = state.detail[state.source];
  const note = state.source === 'native' ? '摘要文本与已归档原始请求项的 UTF-8 大小。' : '摘要状态取自 Bili 迁移时的快照。';
  text('fold-note', folds.length ? `共 ${folds.length} 个块。${note}` : '这个会话暂无此来源的压缩块。');
  $('fold-list').replaceChildren(...folds.slice(0, state.limit).map(fold => {
    const li = element('li', '', 'fold-card');
    const ref = element('span', fold.ref, 'mono');
    li.append(element('h3', fold.topic || '未命名压缩块'), ref);
    const labels = [`摘要 ${bytes(fold.summaryBytes)}`];
    if (fold.originalBytes === null) labels.push('原文未归档');
    else {
      labels.push(`${fold.original === 'bili-reconstructed' ? '重建原文' : '原文'} ${bytes(fold.originalBytes)}`);
      if (fold.originalBytes > 0) {
        const ratio = fold.summaryBytes / fold.originalBytes;
        labels.push(`摘要占 ${ratio > 0 && ratio < 0.001 ? '<0.1%' : percentages.format(ratio)}`);
      }
    }
    if (fold.state) labels.push(fold.state === 'active' ? '迁移时启用' : '迁移时停用');
    li.append(element('span', labels.join(' · '), 'meta'));
    if (fold.originalBytes > 0 && fold.summaryBytes <= fold.originalBytes) {
      const meter = document.createElement('meter');
      meter.max = fold.originalBytes;
      meter.value = fold.summaryBytes;
      meter.setAttribute('aria-label', '摘要占原文比例');
      li.append(meter);
    }
    return li;
  }));
  $('more').hidden = folds.length <= state.limit;
}

async function loadDetail() {
  state.detailRequest?.abort();
  const session = state.data?.sessions.find(row => row.key === state.selected);
  if (!session || !state.detail) {
    $('detail').hidden = true;
    $('detail-group').hidden = true;
    $('detail-message').hidden = false;
    text('detail-message', session ? '正在读取压缩数据…' : '选择一个会话查看压缩数据。');
  }
  if (!session) return;
  const request = new AbortController();
  state.detailRequest = request;
  try {
    const response = await fetch(`/api/sessions/${encodeURIComponent(session.key)}`, { signal: request.signal });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const detail = await response.json();
    if (request.signal.aborted) return;
    if (!state.detail && !detail.native.length && detail.imported.length) state.source = 'imported';
    state.detail = detail;
    renderDetail(session, detail);
  } catch (error) {
    if (request.signal.aborted) return;
    $('detail-message').hidden = false;
    text('detail-message', `${state.detail ? '详情刷新失败，正在显示上次结果' : '无法读取会话详情'}（${error.message}）。`);
  }
}

async function refresh() {
  if ($('refresh').disabled) return;
  $('refresh').disabled = true;
  void refreshSettings();
  try {
    const response = await fetch('/api/sessions');
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const previous = state.data;
    state.data = await response.json();
    renderOverview();
    if (state.data.proxy === 'loading') return;
    if (state.selected && !state.data.bindingsReady && !state.data.sessions.some(s => s.key === state.selected)) {
      renderTable();
      return;
    }
    if (!state.data.sessions.some(s => s.key === state.selected)) selectSession(state.data.sessions[0]?.key || null);
    else {
      renderTable();
      if (!state.detail || state.data.at !== previous?.at) void loadDetail();
    }
  } catch (error) {
    $('notice').hidden = false;
    text('notice', `${state.data ? '刷新失败，正在显示上次结果' : '无法读取看板数据'}（${error.message}）。`);
  } finally {
    $('refresh').disabled = false;
  }
}

for (const id of ['query', 'status', 'group']) $(id).addEventListener('input', () => { state.page = 0; renderTable(); });
for (const [id, step] of [['prev', -1], ['next', 1]]) $(id).addEventListener('click', () => {
  state.page += step;
  renderTable();
  document.querySelector('.table-scroll').scrollTop = 0;
});
for (const source of ['native', 'imported']) $(source).addEventListener('click', () => {
  state.source = source;
  state.limit = foldPage;
  renderFolds();
});
$('more').addEventListener('click', () => { state.limit += foldPage; renderFolds(); });
for (const scope of ['global', 'session']) $(`${scope}-settings`).addEventListener('submit', event => { void saveSettings(event, scope); });
$('refresh').addEventListener('click', refresh);
document.addEventListener('visibilitychange', () => { if (!document.hidden) void refresh(); });
function scheduleRefresh() {
  const delay = state.data?.bindingsReady ? 15000 : 2500;
  setTimeout(async () => {
    if (!document.hidden) await refresh();
    scheduleRefresh();
  }, delay);
}
scheduleRefresh();
void refresh();
