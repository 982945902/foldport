import { loadTimeline } from './timeline.js';

const $ = id => document.getElementById(id);
const numbers = new Intl.NumberFormat('zh-CN');
const percentages = new Intl.NumberFormat('zh-CN', { style: 'percent', maximumFractionDigits: 1 });
const savings = new Intl.NumberFormat('zh-CN', { signDisplay: 'exceptZero' });
const time = new Intl.DateTimeFormat('zh-CN', { timeStyle: 'medium' });
const contextDate = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'medium', timeStyle: 'medium' });
const contextParts = [
  ['instructions', '指令'], ['tools', '工具定义'], ['dialogue', '对话'], ['toolResults', '工具结果'],
  ['summaries', '历史摘要'], ['pointers', '归档指针'], ['other', '其他'],
];
const contextRequestKinds = new Map([['main', '主对话'], ['advisor', 'Advisor']]);
const sidePurposeLabels = new Map([
  ['composer-prediction', '输入框预测'], ['recap', '空闲小结'], ['task-completion-probe', '子代理进度探针'],
  ['unknown', '用途未知'], ['other', '其他'],
]);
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
const ticketLabels = new Map([['open', '待处理'], ['in_progress', '处理中'], ['resolved', '已解决']]);
const ticketDate = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'medium', timeStyle: 'short' });
const ticketState = {
  kind: 'all', status: 'open', session: '', cursors: [null], page: null, request: null, version: null,
  selected: null, saving: false,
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

function contextTokens(value, signed = false) {
  return Number.isFinite(value) ? (signed ? savings : numbers).format(value) : '未记录';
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

async function requestTickets(path, options) {
  const response = await fetch(path, options);
  if (!response.ok) throw new Error((await response.text()).trim() || `HTTP ${response.status}`);
  return response.json();
}

function renderTicketSessionTitles() {
  const cells = $('ticket-rows').querySelectorAll('[data-ticket-session]');
  if (!cells.length) return;
  const titles = new Map([...cells].map(cell => [cell.dataset.ticketSession, '']));
  for (const session of state.data?.sessions ?? []) {
    if (!session.title) continue;
    if (titles.has(session.id)) titles.set(session.id, session.title);
    if (titles.has(session.key)) titles.set(session.key, session.title);
  }
  for (const cell of cells) {
    const title = cell.firstElementChild;
    const name = titles.get(cell.dataset.ticketSession);
    if (title.textContent !== name) title.textContent = name;
    title.hidden = !name;
  }
}

function ticketTime(value) {
  const date = new Date(value);
  return Number.isNaN(date.valueOf()) ? value : ticketDate.format(date);
}

function ticketRow(ticket, expanded) {
  const row = document.createElement('tr');
  const id = String(ticket.id);
  const name = document.createElement('th');
  name.scope = 'row';
  const details = document.createElement('details');
  details.open = expanded.has(id);
  const summary = element('summary', ticket.summary);
  summary.dataset.ticket = id;
  details.append(summary, element('p', `#${id}${ticket.source ? ` · ${ticket.source}` : ''}`, 'meta'));
  if (ticket.details) details.append(element('p', ticket.details, 'ticket-copy'));
  if (ticket.note) details.append(element('p', `处理备注：${ticket.note}`, 'ticket-copy'));
  if (ticket.created_at) details.append(element('p', `创建于 ${ticketTime(ticket.created_at)}`, 'meta'));
  if (ticket.updated_at) details.append(element('p', `更新于 ${ticketTime(ticket.updated_at)}`, 'meta'));
  name.append(details);

  const session = element('td', '—', 'ticket-session-cell');
  if (ticket.session) {
    session.dataset.ticketSession = ticket.session;
    const title = element('div', '', 'ticket-session-title');
    title.hidden = true;
    session.replaceChildren(title, element('div', ticket.session, 'mono'));
  }
  const operation = element('td', '', 'ticket-op-cell');
  if (ticket.kind === 'request') {
    operation.append(element('span', '需求'));
  } else {
    operation.append(element('span', '故障', 'meta'), element('code', ticket.operation || '—', 'op-code'));
  }
  const route = [ticket.group, ticket.profile].filter(Boolean).join(' / ');
  if (route) operation.append(element('div', route, 'meta'));
  const status = element('td', '', 'ticket-status-cell');
  const statusBadge = element('span', ticketLabels.get(ticket.status) ?? ticket.status, 'status');
  statusBadge.dataset.state = `ticket-${ticket.status}`;
  status.append(statusBadge);
  const action = element('td', '', 'ticket-action-cell');
  const button = element('button', '处理', 'compact');
  button.type = 'button';
  button.dataset.ticket = id;
  button.setAttribute('aria-label', `处理工单 #${id}`);
  button.addEventListener('click', () => openTicketEditor(ticket));
  action.append(button);
  row.append(name, session, operation, status, element('td', numbers.format(ticket.count), 'numeric ticket-count-cell'), action);
  return row;
}

function renderTicketPage() {
  const rows = ticketState.page?.tickets ?? [];
  const version = JSON.stringify(rows);
  const body = $('ticket-rows');
  if (ticketState.version !== version) {
    const expanded = new Set([...body.querySelectorAll('details[open] > summary')].map(summary => summary.dataset.ticket));
    const active = body.contains(document.activeElement) ? document.activeElement : null;
    ticketState.version = version;
    body.replaceChildren(...rows.map(ticket => ticketRow(ticket, expanded)));
    renderTicketSessionTitles();
    if (active) {
      const equivalent = [...body.querySelectorAll('button, summary')].find(node =>
        node.tagName === active.tagName && node.dataset.ticket === active.dataset.ticket);
      (equivalent || $('ticket-list-status')).focus({ preventScroll: true });
    }
  }
  const page = ticketState.cursors.length;
  text('ticket-page', `第 ${page} 页`);
  $('ticket-prev').disabled = page === 1;
  $('ticket-next').disabled = ticketState.page?.next_before == null;

  const errors = ticketState.page?.tool_errors;
  let metric = '';
  if (errors) {
    const { failures, recovered } = errors;
    const rate = failures ? percentages.format(recovered / failures) : '不适用';
    metric = ` · 近 24 小时工具调用失败 ${numbers.format(failures)} 次 · 同一会话同一工具 10 分钟内恢复率 ${rate}`;
  }
  if ($('ticket-tool-errors').textContent !== metric) text('ticket-tool-errors', metric);
}

function ticketListStatus(message) {
  if ($('ticket-list-message').textContent !== message) text('ticket-list-message', message);
}

async function loadTickets(cursors = ticketState.cursors) {
  ticketState.request?.abort();
  const request = new AbortController();
  ticketState.request = request;
  const params = new URLSearchParams({ kind: ticketState.kind });
  if (ticketState.status) params.set('status', ticketState.status);
  if (ticketState.session) params.set('session', ticketState.session);
  const before = cursors.at(-1);
  if (before != null) params.set('before', before);
  try {
    const page = await requestTickets(`/api/tickets?${params}`, { signal: request.signal });
    if (request.signal.aborted) return false;
    ticketState.page = page;
    ticketState.cursors = cursors;
    renderTicketPage();
    const count = page.tickets?.length ?? 0;
    const more = page.next_before != null ? '+' : '';
    const statusLabel = ticketState.status ? (ticketLabels.get(ticketState.status) ?? '') : '全部';
    const pill = $('ticket-count-pill');
    if (pill) {
      pill.dataset.empty = String(count === 0);
      pill.textContent = count ? `${statusLabel} ${numbers.format(count)}${more} 张` : '暂无工单';
    }
    ticketListStatus(count ? `本页 ${numbers.format(count)} 张工单` : '没有符合当前筛选条件的工单。');
    return true;
  } catch (error) {
    if (!request.signal.aborted) {
      ticketListStatus(`无法读取工单（${error.message}）${ticketState.page ? '，正在显示上次结果' : ''}。`);
    }
    return false;
  } finally {
    if (ticketState.request === request) ticketState.request = null;
  }
}

function showTicketRequest(open) {
  $('ticket-create').hidden = !open;
  $('ticket-new').setAttribute('aria-expanded', String(open));
  $(open ? 'ticket-request-summary' : 'ticket-new').focus();
}

async function createTicketRequest(event) {
  event.preventDefault();
  const form = event.currentTarget;
  const fields = $('ticket-create-fields');
  if (fields.disabled) return;
  const input = {};
  for (const field of [form.elements.summary, form.elements.details]) {
    input[field.name] = field.value.trim();
    field.setCustomValidity(input[field.name] ? '' : '请输入非空内容。');
  }
  if (!form.reportValidity()) return;

  fields.disabled = true;
  text('ticket-create-status', '正在提交需求…');
  try {
    const ticket = await requestTickets('/api/tickets', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(input),
    });
    form.reset();
    showTicketRequest(false);
    $('ticket-kind').value = 'request';
    $('ticket-status').value = ticket.status;
    $('ticket-session').value = '';
    $('ticket-filters').requestSubmit();
    text('ticket-create-status', `需求 #${ticket.id} 已提交。`);
  } catch (error) {
    text('ticket-create-status', `提交失败（${error.message}）。`);
    fields.disabled = false;
    if (document.activeElement === document.body) form.elements.summary.focus();
  } finally {
    fields.disabled = false;
  }
}

function openTicketEditor(ticket) {
  if (ticketState.saving) return;
  ticketState.selected = ticket;
  text('ticket-update-status', '');
  text('ticket-editor-title', `处理工单 #${ticket.id}`);
  const status = $('ticket-edit-status');
  status.value = ticket.status;
  status.options[0].textContent = ticket.status === 'open' ? '待处理' : '重新打开';
  $('ticket-note').value = ticket.note ?? '';
  $('ticket-editor').hidden = false;
  status.focus();
}

function closeTicketEditor() {
  const { id } = ticketState.selected;
  ticketState.selected = null;
  const editor = $('ticket-editor');
  const restoreFocus = editor.contains(document.activeElement) || document.activeElement === document.body;
  editor.hidden = true;
  if (restoreFocus) {
    const trigger = [...$('ticket-rows').querySelectorAll('button')].find(button => button.dataset.ticket === String(id));
    (trigger || $('ticket-list-status')).focus();
  }
}

async function saveTicket(event) {
  event.preventDefault();
  const ticket = ticketState.selected;
  if (ticketState.saving || !ticket) return;
  const update = { status: $('ticket-edit-status').value };
  const note = $('ticket-note').value;
  if (note !== (ticket.note ?? '')) update.note = note;
  ticketState.saving = true;
  $('ticket-editor-fields').disabled = true;
  text('ticket-update-status', '正在保存工单…');
  try {
    const updated = await requestTickets(`/api/tickets/${ticket.id}`, {
      method: 'PATCH', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(update),
    });
    ticketState.request?.abort();
    const page = ticketState.page;
    if (page) {
      const matches = !ticketState.status || ticketState.status === updated.status;
      page.tickets = (page.tickets ?? []).flatMap(row => row.id !== updated.id ? [row] : (matches ? [updated] : []));
      renderTicketPage();
    }
    closeTicketEditor();
    text('ticket-update-status', `工单 #${updated.id} 已更新。`);
    void loadTickets();
  } catch (error) {
    text('ticket-update-status', `工单保存失败（${error.message}）。`);
    if (document.activeElement === document.body) {
      $('ticket-editor-fields').disabled = false;
      $('ticket-edit-status').focus();
    }
  } finally {
    ticketState.saving = false;
    $('ticket-editor-fields').disabled = false;
  }
}

function refreshTickets() {
  if (!ticketState.request && !ticketState.saving) void loadTickets();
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
    const titleText = sessionName(session);
    const button = element('button', '', 'session-button');
    const selected = session.key === state.selected;
    tr.classList.toggle('selected', selected);
    button.type = 'button';
    button.dataset.key = session.key;
    button.title = titleText;
    button.setAttribute('aria-pressed', selected);
    button.append(element('span', titleText, 'session-title-text'));
    if (session.title || session.project) {
      const secondary = [session.project?.split('/').filter(Boolean).at(-1), session.id?.slice(0, 12)].filter(Boolean);
      if (secondary.length) button.append(element('span', secondary.join(' · '), 'meta'));
    }
    button.addEventListener('click', () => {
      selectSession(session.key);
      if (matchMedia('(max-width: 68rem)').matches) $('detail-title').scrollIntoView({ block: 'start' });
    });
    const name = document.createElement('th');
    name.scope = 'row';
    name.append(button);
    const type = status(session);
    const indicator = element('span', labels[type], 'status');
    indicator.dataset.state = type;
    const statusCell = document.createElement('td');
    statusCell.append(indicator);
    const route = document.createElement('td');
    route.append(element('span', session.group, 'route-group-pill'));
    const [profile, source] = sessionProfile(session);
    if (profile) route.append(element('div', `${profile} · ${source}`, 'route-profile'));
    const savedClass = session.savedTokens > 0 ? 'numeric savings-positive' : 'numeric savings-zero';
    tr.append(name, statusCell, route, element('td', numbers.format(session.native), 'numeric'),
      element('td', contextTokens(session.savedTokens, true), savedClass));
    return tr;
  }));
  if (focused) [...body.querySelectorAll('button')].find(button => button.dataset.key === focused)?.focus({ preventScroll: true });
}

function selectSession(key) {
  if (state.selected !== key) {
    state.selected = key;
    state.detail = null;
    loadTimeline($('context-timeline'), null);
    renderContext(null, '正在读取上下文用量…');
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

function contextTime(value) {
  if (!value || value === '0001-01-01T00:00:00Z') return null;
  const date = new Date(value);
  if (Number.isNaN(date.valueOf())) return null;
  const stamp = element('time', contextDate.format(date));
  stamp.dateTime = value;
  return stamp;
}

function renderContextSideRequests(requests) {
  $('context-side').hidden = !requests.length;
  $('context-side-body').replaceChildren(...requests.map(usage => {
    const row = document.createElement('tr');
    const purpose = element('th', sidePurposeLabels.get(usage.purpose) || usage.purpose);
    purpose.scope = 'row';
    const latest = element('td');
    latest.append(contextTime(usage.latestAt) || '未记录');
    row.append(
      purpose,
      element('td', contextTokens(usage.requests), 'numeric'),
      element('td', contextTokens(usage.measuredRequests), 'numeric'),
      element('td', contextTokens(usage.measuredRequests ? usage.inputTokens : null), 'numeric'),
      element('td', contextTokens(usage.measuredRequests ? usage.cachedTokens : null), 'numeric'),
      latest,
    );
    return row;
  }));
}

function renderContext(context, message = '暂无已完成的 Responses 请求用量记录。') {
  const at = contextTime(context?.at);
  const sideRequests = context?.sideRequests || [];
  renderContextSideRequests(sideRequests);
  text('context-empty', message);
  $('context-empty').hidden = Boolean(at) || sideRequests.length > 0;
  $('context-stats').hidden = !at;
  if (!at) return;
  text('context-total-saved', contextTokens(context.totalSavedTokens, true));
  text('context-requests', contextTokens(context.requests));
  $('context-first-at').replaceChildren(contextTime(context.firstAt) || '未记录');
  $('context-at').replaceChildren(at);
  text('context-request-kind', contextRequestKinds.get(context.requestKind) || '类型未知');
  text('context-model', context.model || '未记录');
  text('context-input', contextTokens(context.inputTokens));
  text('context-sent', contextTokens(context.sentTokens));
  text('context-window', contextTokens(context.window > 0 ? context.window : null));
  text('context-saved', contextTokens(context.savedTokens, true));
  text('context-fold', contextTokens(context.foldTokens, true));
  text('context-pointer', contextTokens(context.pointerTokens, true));

  const gauge = $('window-gauge');
  if (gauge) {
    const validWindow = Number.isFinite(context.window) && context.window > 0 && Number.isFinite(context.sentTokens);
    gauge.hidden = !validWindow;
    if (validWindow) {
      const ratio = Math.max(0, context.sentTokens / context.window);
      const pct = Math.min(100, ratio * 100);
      text('window-gauge-value', `${numbers.format(context.sentTokens)} / ${numbers.format(context.window)} (${percentages.format(ratio)})`);
      const fill = $('window-fill');
      fill.style.width = `${pct.toFixed(1)}%`;
      fill.dataset.level = ratio >= 0.85 ? 'high' : ratio >= 0.65 ? 'warn' : 'ok';
    }
  }

  const parts = contextParts.map(([key, label]) => [key, label, context.parts?.[key] ?? 0]);
  const total = parts.reduce((sum, [, , tokens]) => sum + tokens, 0);
  const bar = $('context-bar');
  const legend = $('context-parts');
  const empty = $('context-parts-empty');
  bar.hidden = !total;
  legend.hidden = !context.parts;
  empty.hidden = Boolean(total);
  empty.textContent = context.parts ? '各类别合计为 0 Token。' : '未记录上下文构成。';
  bar.replaceChildren(...parts.filter(([, , tokens]) => tokens > 0).map(([key, , tokens]) => {
    const segment = document.createElement('span');
    segment.dataset.part = key;
    segment.style.flexGrow = tokens;
    return segment;
  }));
  legend.replaceChildren(...(context.parts ? parts.map(([key, label, tokens]) => {
    const row = document.createElement('div');
    const term = element('dt', label);
    const swatch = element('span', '', 'context-swatch');
    swatch.dataset.part = key;
    swatch.setAttribute('aria-hidden', 'true');
    term.prepend(swatch);
    const share = total ? tokens / total : 0;
    const percentage = share > 0 && share < 0.001 ? '<0.1%' : percentages.format(share);
    row.append(term, element('dd', `${numbers.format(tokens)} Token${total ? ` · ${percentage}` : ''}`));
    return row;
  }) : []));
}

function renderSessionHeading(session) {
  $('detail-message').hidden = true;
  $('detail-group').hidden = false;
  $('detail').hidden = false;
  text('detail-group', session.group);
  text('detail-name', sessionName(session));
  text('detail-id', session.id || `绑定键 ${session.key}`);
  text('detail-route', [labels[status(session)], session.pid && `PID ${session.pid}`,
    session.model && `最近路由 ${session.model}`, session.project].filter(Boolean).join(' · '));
  renderProfileForms();
}

function renderDetail(detail) {
  $('archive-detail').hidden = false;
  $('archive-status').hidden = true;
  text('entry-count', numbers.format(detail.archiveEntries));
  text('jev-count', `${numbers.format(detail.jevFull)} / ${numbers.format(detail.jevPointer)}`);
  text('bili-count', numbers.format(detail.importedViews));
  text('checkpoint-count', numbers.format(detail.checkpoints));
  text('native', `Foldport (${detail.native.length})`);
  text('imported', `Bili 迁入 (${detail.imported.length})`);
  renderFolds();
}

function renderFolds() {
  if (!state.detail) return;
  for (const source of ['native', 'imported']) $(source).setAttribute('aria-pressed', source === state.source);
  const folds = state.detail[state.source];
  const note = state.source === 'native' ? '摘要文本与已归档原始请求项的 UTF-8 大小。' : '摘要状态取自 Bili 迁移时的快照。';
  text('fold-note', folds.length ? `共 ${folds.length} 个块。${note}` : '这个会话暂无此来源的压缩块。');
  $('fold-list').replaceChildren(...folds.slice(0, state.limit).map(fold => {
    const li = element('li', '', 'fold-card');
    const head = element('div', '', 'fold-card-head');
    head.append(element('h3', fold.topic || fold.preview || '未命名压缩块'));
    if (fold.originalBytes > 0) {
      const ratio = fold.summaryBytes / fold.originalBytes;
      const ratioText = ratio > 0 && ratio < 0.001 ? '<0.1%' : percentages.format(ratio);
      head.append(element('span', `摘要占 ${ratioText}`, 'fold-ratio-pill'));
    }
    const ref = element('span', fold.ref, 'mono');
    li.append(head, ref);
    const labels = [`摘要 ${bytes(fold.summaryBytes)}`];
    if (fold.originalBytes === null) labels.push('原文未归档');
    else labels.push(`${fold.original === 'bili-reconstructed' ? '重建原文' : '原文'} ${bytes(fold.originalBytes)}`);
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
  if (!session) {
    loadTimeline($('context-timeline'), null);
    $('detail').hidden = true;
    $('detail-group').hidden = true;
    $('detail-message').hidden = false;
    text('detail-message', '选择一个会话查看上下文与归档数据。');
    return;
  }
  renderSessionHeading(session);
  if (!state.detail) {
    $('archive-detail').hidden = true;
    $('archive-status').hidden = false;
    text('archive-status', '正在读取归档…');
  }
  const request = new AbortController();
  state.detailRequest = request;
  const url = `/api/sessions/${encodeURIComponent(session.key)}`;
  void loadContext(url, request.signal);
  try {
    const response = await fetch(url, { signal: request.signal });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const detail = await response.json();
    if (request.signal.aborted) return;
    if (!state.detail && !detail.native.length && detail.imported.length) state.source = 'imported';
    state.detail = detail;
    renderDetail(detail);
  } catch (error) {
    if (request.signal.aborted) return;
    $('archive-status').hidden = false;
    text('archive-status', `${state.detail ? '归档刷新失败，正在显示上次结果' : '无法读取归档'}（${error.message}）。`);
  }
}

async function loadContext(url, signal) {
  try {
    const response = await fetch(`${url}/context`, { signal });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const context = await response.json();
    if (signal.aborted) return;
    renderContext(context);
    void loadTimeline($('context-timeline'), context?.requests ? `${url}/steps` : null, context?.requests);
  } catch (error) {
    if (signal.aborted) return;
    loadTimeline($('context-timeline'), null);
    renderContext(null, `无法读取上下文用量（${error.message}）。`);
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
    renderTicketSessionTitles();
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
  $('sessions').closest('.table-scroll').scrollTop = 0;
});
for (const source of ['native', 'imported']) $(source).addEventListener('click', () => {
  state.source = source;
  state.limit = foldPage;
  renderFolds();
});
$('more').addEventListener('click', () => { state.limit += foldPage; renderFolds(); });
for (const scope of ['global', 'session']) $(`${scope}-settings`).addEventListener('submit', event => { void saveSettings(event, scope); });
$('ticket-filters').addEventListener('submit', event => {
  event.preventDefault();
  ticketState.kind = $('ticket-kind').value;
  ticketState.status = $('ticket-status').value;
  ticketState.session = $('ticket-session').value.trim();
  ticketState.page = null;
  ticketState.cursors = [null];
  renderTicketPage();
  ticketListStatus('正在读取工单…');
  $('ticket-table').scrollTop = 0;
  void loadTickets();
});
for (const id of ['ticket-prev', 'ticket-next']) $(id).addEventListener('click', async event => {
  const button = event.currentTarget;
  const cursors = id === 'ticket-prev' ? ticketState.cursors.slice(0, -1)
    : [...ticketState.cursors, ticketState.page.next_before];
  if (await loadTickets(cursors)) {
    $('ticket-table').scrollTop = 0;
    if (button.disabled && (document.activeElement === button || document.activeElement === document.body)) {
      $('ticket-table').focus();
    }
  }
});
$('ticket-new').addEventListener('click', () => {
  if ($('ticket-create-fields').disabled) return;
  text('ticket-create-status', '');
  showTicketRequest($('ticket-create').hidden);
});
$('ticket-create-cancel').addEventListener('click', () => showTicketRequest(false));
$('ticket-create').addEventListener('submit', createTicketRequest);
$('ticket-create').addEventListener('input', event => event.target.setCustomValidity(''));
$('ticket-editor').addEventListener('submit', saveTicket);
$('ticket-cancel').addEventListener('click', () => {
  closeTicketEditor();
  text('ticket-update-status', '');
});
$('ticket-refresh').addEventListener('click', refreshTickets);
$('refresh').addEventListener('click', () => {
  void refresh();
  refreshTickets();
  if (evalState.activeTab === 'eval') void loadEval(false);
});
document.addEventListener('visibilitychange', () => {
  if (document.hidden) return;
  void refresh();
  refreshTickets();
});
function scheduleRefresh() {
  const delay = state.data?.bindingsReady ? 15000 : 2500;
  setTimeout(async () => {
    if (!document.hidden) await refresh();
    scheduleRefresh();
  }, delay);
}

// --- Eval Tab (WAI-ARIA selection-by-activation tabs + L1 Telemetry Dashboard) ---
const evalUsd = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD', minimumFractionDigits: 2, maximumFractionDigits: 2 });
const evalPairedUsd = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD', minimumFractionDigits: 2, maximumFractionDigits: 8 });
const evalTimeFmt = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit' });
const evalCauseMeta = new Map([
  ['offer_notice_budget_flush', { label: '24KiB Offer清零', tone: 'error', planned: false }],
  ['unknown_prefix_mutation', { label: '未归因前缀变动', tone: 'error', planned: false }],
  ['proxy_restart', { label: '代理重启', tone: 'warn', planned: false }],
  ['provider_failover', { label: '上游切换', tone: 'warn', planned: false }],
  ['idle_ttl', { label: '空闲TTL过期', tone: 'info', planned: true }],
  ['submitted_fold_apply', { label: '批量折叠生效', tone: 'info', planned: true }],
  ['compaction', { label: '上下文压缩', tone: 'info', planned: true }],
]);
const evalState = {
  activeTab: new URL(location.href).searchParams.get('tab') === 'eval' ? 'eval' : 'sessions',
  window: '24h',
  causeFilter: 'all',
  data: null,
  loading: false,
};

const viewTabs = [$('tab-sessions'), $('tab-eval')];
const viewPanels = { sessions: $('panel-sessions'), eval: $('panel-eval') };

function selectViewTab(name, focusTab = false) {
  evalState.activeTab = name;
  for (const tab of viewTabs) {
    const isSel = tab.id === `tab-${name}`;
    tab.setAttribute('aria-selected', String(isSel));
    tab.tabIndex = isSel ? 0 : -1;
    if (isSel && focusTab) tab.focus();
  }
  for (const [key, panel] of Object.entries(viewPanels)) {
    panel.hidden = key !== name;
  }
  text('page-title', name === 'eval' ? 'Eval 评估体系' : '会话与上下文');
  text('page-subtitle', name === 'eval'
    ? 'L1 线上真实 ROI、缓存跌穿自动归因、保真回查与 L2/L3 回归门禁。'
    : '实时观测会话绑定、OMP 进程状态、上下文用量与历史折叠压缩。');
  const url = new URL(location.href);
  if (name === 'eval') url.searchParams.set('tab', 'eval');
  else url.searchParams.delete('tab');
  history.replaceState(null, '', url);
  if (name === 'eval' && !evalState.data) void loadEval(false);
}

for (const tab of viewTabs) {
  tab.addEventListener('click', () => selectViewTab(tab.id === 'tab-eval' ? 'eval' : 'sessions'));
  tab.addEventListener('keydown', event => {
    const idx = viewTabs.indexOf(tab);
    if (event.key === 'ArrowRight' || event.key === 'ArrowLeft') {
      event.preventDefault();
      const next = viewTabs[(idx + (event.key === 'ArrowRight' ? 1 : -1) + viewTabs.length) % viewTabs.length];
      next.focus();
    } else if (event.key === 'Home') {
      event.preventDefault();
      viewTabs[0].focus();
    } else if (event.key === 'End') {
      event.preventDefault();
      viewTabs[viewTabs.length - 1].focus();
    } else if (event.key === 'Enter' || event.key === ' ') {
      event.preventDefault();
      selectViewTab(tab.id === 'tab-eval' ? 'eval' : 'sessions');
    }
  });
}

function shortSession(id) {
  if (!id) return '—';
  const found = state.data?.sessions?.find(s => s.id === id);
  if (found?.title) return `${found.title} (${id.slice(0, 8)})`;
  return id.length > 14 ? `${id.slice(0, 8)}…${id.slice(-4)}` : id;
}

function formatCompactTokens(n) {
  if (!Number.isFinite(n)) return '—';
  const abs = Math.abs(n);
  if (abs >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (abs >= 1_000) return `${(n / 1_000).toFixed(1)}k`;
  return numbers.format(n);
}

function cell(tag, value, label, className = '') {
  const td = element(tag, value, className);
  if (label) td.dataset.label = label;
  return td;
}

async function loadEval(forceSave = false) {
  if (evalState.loading) return;
  evalState.loading = true;
  $('eval-refresh').disabled = true;
  text('eval-status', forceSave ? '正在重算并写入 eval.sqlite…' : `正在加载 ${evalState.window} 窗口评估数据…`);
  try {
    const endpoint = forceSave
      ? `/api/eval/refresh?window=${encodeURIComponent(evalState.window)}`
      : `/api/eval?window=${encodeURIComponent(evalState.window)}`;
    const response = await fetch(endpoint, forceSave ? { method: 'POST' } : undefined);
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    evalState.data = await response.json();
    renderEval();
    text('eval-status', `${forceSave ? '快照已归档' : '已更新'} · ${time.format(new Date(evalState.data.report.generatedAt))}`);
  } catch (error) {
    text('eval-status', `加载失败（${error.message}）`);
  } finally {
    evalState.loading = false;
    $('eval-refresh').disabled = false;
  }
}

function renderEval() {
  const payload = evalState.data;
  if (!payload?.report) return;
  const r = payload.report;
  const hist = payload.history || [];

  // Sources
  const srcItems = [
    ['Foldport Metrics', r.sources.foldportMetrics],
    ['Archive', r.sources.foldportArchive],
    ['Log', r.sources.foldportLog],
    ['Magpie', r.sources.magpieUsage],
    ['OMP', r.sources.ompSessions],
  ];
  $('eval-sources').replaceChildren(...srcItems.map(([label, active]) => {
    const pill = element('span', label, 'eval-source-pill');
    pill.dataset.active = String(Boolean(active));
    return pill;
  }));

  // Health & Alerts
  const grade = $('eval-grade');
  const insufficient = r.health.status === 'insufficient_data';
  grade.textContent = insufficient ? 'N/A' : (r.health.grade || '—');
  grade.dataset.grade = insufficient ? 'NA' : (r.health.grade || 'A');
  text('eval-score', insufficient ? '数据不足' : `${r.health.score} / 100`);
  text('eval-window-range', `L1 窗口 ${r.window} · ${evalTimeFmt.format(new Date(r.since))} → ${evalTimeFmt.format(new Date(r.until))}`);
  text('eval-snapshot-count', `历史快照 ${hist.length}`);

  const alertsList = $('eval-alerts');
  if (r.health.alerts?.length) {
    alertsList.replaceChildren(...r.health.alerts.map(a => {
      const li = element('li', '', 'eval-alert');
      li.dataset.severity = a.severity;
      li.append(
        element('span', a.severity, 'eval-alert-badge'),
        element('strong', a.title),
        element('span', a.detail),
      );
      return li;
    }));
  } else {
    const okLi = element('li', '当前窗口内未触发高/中危策略或缓存告警。', 'eval-alert');
    alertsList.replaceChildren(okLi);
  }

  // 4 KPI Cards
  const hasUpstream = Boolean(r.roi.upstreamTrafficAvailable);
  const hasWindowROI = Boolean(r.roi.windowRoiAvailable);
  text('eval-hit-rate', hasUpstream && r.cache.totalRequests > 0 ? percentages.format(r.cache.hitRate) : '数据不足');
  text('eval-ws-rate', hasUpstream && r.cache.totalRequests > 0 ? `WS增量 ${percentages.format(r.cache.wsIncrementalRate)}` : '');
  text('eval-hit-sub', hasUpstream
    ? `${numbers.format(r.cache.totalRequests)} 请求 · FULL ${numbers.format(r.cache.fullResends)} · 0缓存 ${numbers.format(r.cache.zeroCache)}`
    : '缺少同窗口 Magpie 请求数据');

  text('eval-net-roi', hasWindowROI ? evalUsd.format(r.roi.netROIUSD) : '数据不足');
  text('eval-gross-saved', hasUpstream ? `上游缓存折扣 ${evalUsd.format(r.roi.upstreamCacheDiscountUSD)}` : '');
  text('eval-roi-sub', hasWindowROI
    ? `主会话花费 ${evalUsd.format(r.roi.main.estimatedUSD)} · 辅助模型 ${evalUsd.format(r.roi.aux.estimatedUSD)}`
    : (hasUpstream
      ? `主会话 ${evalUsd.format(r.roi.main.estimatedUSD)} · 上游折扣不计入 Foldport 净收益`
      : '缺少同窗口可归因增量（不混入累计节省）'));

  text('eval-bust-waste', hasUpstream ? formatCompactTokens(r.roi.cacheBustWasteTokens) : '数据不足');
  text('eval-bust-count', hasUpstream ? `${numbers.format(r.cache.bustCount)} 次` : '');
  text('eval-bust-sub', hasUpstream ? `估算额外支出 ${evalUsd.format(r.roi.cacheBustWasteUSD)}` : '需接入同窗口缓存读指标');

  text('eval-side-spend', hasUpstream ? evalUsd.format(r.roi.side.estimatedUSD) : '数据不足');
  const sideRatio = r.roi.trackedSide ? (r.roi.trackedSideToMainUncachedRatio ?? 0) : r.roi.sideToMainUncachedRatio;
  text('eval-side-ratio', hasUpstream && r.roi.main.uncachedTokens > 0 && Number.isFinite(sideRatio)
    ? `评分用未缓存量 ${sideRatio.toFixed(2)}× 主会话` : '');
  text('eval-side-sub', hasUpstream
    ? `${numbers.format(r.roi.side.requests)} 次 · 命中 ${percentages.format(r.roi.side.cacheHitRate)} · 未缓存 ${formatCompactTokens(r.roi.side.uncachedTokens)}`
    : '缺少同窗口侧通道流量');
  renderEvalRequestUsage(r.roi, hasUpstream);

  // Time Bucket Trend Chart
  const buckets = r.buckets || [];
  text('eval-trend-meta', buckets.length ? `${buckets.length} 个分桶` : '暂无分桶数据');
  $('eval-trend').replaceChildren(...buckets.map(b => {
    const col = element('div', '', 'eval-bar-col');
    col.setAttribute('role', 'listitem');
    col.title = `${b.label} · 请求 ${b.mainRequests} · 命中 ${percentages.format(b.mainHitRate)} · 跌穿 ${b.bustCount}`;
    const bustTag = element('span', b.bustCount > 0 ? `!${b.bustCount}` : '', 'eval-bar-bust');
    const track = element('div', '', 'eval-bar-track');
    const fill = element('div', '', 'eval-bar-fill');
    const pct = b.mainRequests > 0 ? Math.max(4, Math.round(b.mainHitRate * 100)) : 0;
    fill.style.height = `${pct}%`;
    if (b.mainRequests > 0 && b.mainHitRate < 0.85) fill.dataset.bad = 'true';
    else if (b.mainRequests > 0 && b.mainHitRate < 0.94) fill.dataset.warn = 'true';
    track.append(fill);
    col.append(bustTag, track, element('span', b.label, 'eval-bar-label'));
    return col;
  }));

  // Cause Distribution
  const causes = Object.values(r.cache.bustByCause || {}).sort((a, b) => b.wastedTokens - a.wastedTokens);
  const maxCauseWaste = Math.max(1, ...causes.map(c => c.wastedTokens));
  if (causes.length) {
    $('eval-causes').replaceChildren(...causes.map(c => {
      const meta = evalCauseMeta.get(c.cause) || { label: c.cause, tone: 'warn', planned: false };
      const li = element('li', '', 'eval-cause-row');
      const head = element('div', '', 'eval-cause-head');
      head.append(
        element('span', `${meta.label} (${c.count}次)`),
        element('span', `${formatCompactTokens(c.wastedTokens)} tok · ${evalUsd.format(c.wastedUSD)}`, 'mono'),
      );
      const track = element('div', '', 'eval-cause-track');
      const fill = element('div', '', 'eval-cause-fill');
      fill.style.width = `${Math.max(4, Math.round((c.wastedTokens / maxCauseWaste) * 100))}%`;
      fill.dataset.planned = String(meta.planned);
      track.append(fill);
      li.append(head, track);
      return li;
    }));
  } else {
    $('eval-causes').replaceChildren(element('li', '无跌穿归因记录。', 'meta'));
  }

  // Fidelity & Policy Panel
  text('eval-cumulative-saved', `活跃会话累计净省(非窗口增量) ${formatCompactTokens(r.roi.foldportSavedTokens)}`);
  text('eval-retrieve', `${numbers.format(r.fidelity.retrieveCalls)} / ${numbers.format(r.fidelity.earlyRetrieveCount)} (${percentages.format(r.fidelity.earlyRetrieveRate)})`);
  text('eval-search', `${numbers.format(r.fidelity.searchCalls)} / ${numbers.format(r.fidelity.refSearchCalls)}`);
  text('eval-jev', `${numbers.format(r.fidelity.evalTrimmedCount)} / ${numbers.format(r.fidelity.jevTrimmedCount)}`);
  text('eval-trim-fallback', r.fidelity.toolTrimAttempts ? `${numbers.format(r.fidelity.toolTrimFallbackCount)}/${numbers.format(r.fidelity.toolTrimAttempts)} (${percentages.format(r.fidelity.toolTrimFallbackRate)})` : '0');
  text('eval-summary-fail', r.policy.historySummaryCalls ? `${numbers.format(r.policy.historySummaryFailures)}/${numbers.format(r.policy.historySummaryCalls)} (${percentages.format(r.policy.historySummaryFailureRate)})` : '0');
  text('eval-folds-state', `${numbers.format(r.policy.activeSummaries)} / ${numbers.format(r.policy.pendingFolds)}`);
  text('eval-offers-issued', `${numbers.format(r.policy.offersIssuedCount)} / ${numbers.format(r.policy.submittedBatchesApplied)}`);
  text('eval-checkpoints', `${numbers.format(r.fidelity.taskCheckpointCalls)} / ${numbers.format(r.fidelity.checkpointLoopCount)}`);

  const budgetRatio = r.policy.offerBudgetBytes > 0 ? Math.min(1, r.policy.maxOfferNoticeBytes / r.policy.offerBudgetBytes) : 0;
  text('eval-offer-budget-val', `${bytes(r.policy.maxOfferNoticeBytes)} / ${bytes(r.policy.offerBudgetBytes)} (${percentages.format(budgetRatio)})`);
  $('eval-offer-budget-fill').style.width = `${Math.round(budgetRatio * 100)}%`;

  // Cause filter options
  const filterSelect = $('eval-cause-filter');
  const prevFilter = evalState.causeFilter;
  filterSelect.replaceChildren(
    new Option(`全部根因 (${r.cache.busts.length})`, 'all'),
    ...causes.map(c => {
      const meta = evalCauseMeta.get(c.cause) || { label: c.cause };
      return new Option(`${meta.label} (${c.count})`, c.cause);
    }),
  );
  filterSelect.value = causes.some(c => c.cause === prevFilter) ? prevFilter : 'all';
  evalState.causeFilter = filterSelect.value;

  renderEvalBustsTable();
  renderEvalSessionsTable(r.sessions || []);
  renderEvalRunsTable(r.runs || []);
}

function renderEvalRequestUsage(roi, hasUpstream) {
  const side = hasUpstream ? Object.entries(roi.sideByPurpose || {}) : [];
  const advisor = hasUpstream && roi.advisor?.requests > 0 ? roi.advisor : null;
  $('eval-request-usage').hidden = !side.length && !advisor;
  $('eval-side-purposes').hidden = !side.length;
  $('eval-advisor').hidden = !advisor;

  $('eval-side-purposes-body').replaceChildren(...side.map(([key, usage]) => {
    const row = document.createElement('tr');
    const purpose = element('th', sidePurposeLabels.get(key) || key);
    purpose.scope = 'row';
    row.append(
      purpose,
      element('td', numbers.format(usage.requests), 'numeric'),
      element('td', formatCompactTokens(usage.uncachedTokens), 'numeric'),
      element('td', formatCompactTokens(usage.cachedTokens), 'numeric'),
      element('td', percentages.format(usage.cacheHitRate), 'numeric'),
      element('td', evalUsd.format(usage.estimatedUSD), 'numeric mono'),
    );
    return row;
  }));

  if (advisor) {
    text('eval-advisor-usage', [
      `${numbers.format(advisor.requests)} 次`,
      `未缓存 ${formatCompactTokens(advisor.uncachedTokens)} Token`,
      `缓存 ${formatCompactTokens(advisor.cachedTokens)} Token`,
      `命中 ${percentages.format(advisor.cacheHitRate)}`,
      `估算费用 ${evalUsd.format(advisor.estimatedUSD)}`,
    ].join(' · '));
  }
}

function renderEvalBustsTable() {
  const busts = (evalState.data?.report?.cache?.busts || []).filter(
    b => evalState.causeFilter === 'all' || b.cause === evalState.causeFilter,
  );
  $('eval-busts-empty').hidden = busts.length > 0;
  $('eval-busts-body').replaceChildren(...busts.slice(0, 60).map(b => {
    const tr = document.createElement('tr');
    const meta = evalCauseMeta.get(b.cause) || { label: b.cause, tone: 'warn' };
    const causeCell = cell('td', '', '根因分类');
    const pill = element('span', meta.label, 'eval-cause-pill');
    pill.dataset.tone = meta.tone;
    causeCell.append(pill);
    tr.append(
      cell('th', evalTimeFmt.format(new Date(b.at)), '时间', 'mono'),
      cell('td', shortSession(b.session), '会话'),
      causeCell,
      cell('td', savings.format(b.deltaTokens), 'Δ Tokens', 'numeric mono'),
      cell('td', formatCompactTokens(b.wastedTokens), '浪费 Uncached', 'numeric mono'),
      cell('td', evalUsd.format(b.wastedUSD), '估算损失', 'numeric mono'),
      cell('td', b.evidence, '归因证据'),
    );
    return tr;
  }));
}

function renderEvalSessionsTable(sessions) {
  text('eval-sessions-count', `${sessions.length} 个会话`);
  $('eval-sessions-empty').hidden = sessions.length > 0;
  $('eval-sessions-body').replaceChildren(...sessions.slice(0, 30).map(s => {
    const tr = document.createElement('tr');
    tr.append(
      cell('th', shortSession(s.session), '会话'),
      cell('td', s.model || '—', '模型', 'mono'),
      cell('td', numbers.format(s.requests), '请求', 'numeric'),
      cell('td', s.requests ? percentages.format(s.cacheHitRate) : '—', '命中率', 'numeric'),
      cell('td', numbers.format(s.fullResends), 'FULL', 'numeric'),
      cell('td', s.bustCount ? `${s.bustCount} (${formatCompactTokens(s.bustWastedTokens)})` : '0', '跌穿(浪费)', 'numeric'),
      cell('td', `${s.retrieveCalls} (${s.earlyRetrieveCount})`, '回查(早回)', 'numeric'),
      cell('td', evalUsd.format(s.estimatedUSD), '估算费用', 'numeric mono'),
    );
    return tr;
  }));
}

function evalRunStatusMeta(run) {
  const paired = run.kind === 'l3_paired';
  switch (run.status) {
    case 'pass': return { label: 'PASS', tone: 'success' };
    case 'insufficient_data': return { label: '数据不足', tone: 'warn' };
    case 'missing-report': return { label: '缺少报告', tone: 'warn' };
    case 'invalid-experiment': return { label: '实验无效', tone: 'warn' };
    case 'fail':
    case 'measured-failure': return { label: paired ? '实测失败' : 'FAIL', tone: 'error' };
    default:
      if (paired) return { label: run.status || '状态未记录', tone: 'warn' };
      return { label: run.passed ? 'PASS' : 'FAIL', tone: run.passed ? 'success' : 'error' };
  }
}

function evalRunScore(run, status) {
  return run.kind !== 'l3_paired' && status.tone !== 'warn' && Number.isFinite(run.score)
    ? run.score.toFixed(1)
    : '—';
}

function renderEvalPairedDetail(report) {
  const list = element('ul', '', 'eval-detail-list');
  const status = evalRunStatusMeta({ kind: 'l3_paired', status: report?.status });
  const overview = element('li', '', 'eval-detail-item');
  overview.append(element('span', `报告状态 ${status.label} · L2 回放 ${report?.replayStatus || '未记录'}`));
  if (report?.trajectoryMode === 'synthetic_fixed_trajectory') overview.append(element('p', '固定模拟轨迹，原生 OMP 摘要由夹具提供。', 'meta'));
  if (report?.summary) overview.append(element('p', report.summary, 'meta'));
  list.append(overview);
  if (!Array.isArray(report?.pairs) || !report.pairs.length) {
    list.append(element('li', '没有可用的配对明细。', 'eval-detail-item'));
    return list;
  }
  const measured = (value, format) => Number.isFinite(value) ? format(value) : '未记录';
  const ms = n => `${numbers.format(n)} ms`;
  for (const pair of report.pairs) {
    const item = element('li', '', 'eval-detail-item');
    const pairStatus = evalRunStatusMeta({ kind: 'l3_paired', status: pair.status });
    item.append(element('span', `${pair.scenario || '未记录场景'} · ${pair.id || '未记录 ID'} · ${pairStatus.label}`));
    if (Number.isFinite(pair.candidateVsOmpUsd) || Number.isFinite(pair.candidateVsCurrentUsd)) {
      item.append(element('p', `候选费用差 · 对 OMP ${measured(pair.candidateVsOmpUsd, evalPairedUsd.format)} · 对当前版 ${measured(pair.candidateVsCurrentUsd, evalPairedUsd.format)}`, 'meta'));
    }
    const arms = element('ul', '', 'eval-detail-list');
    for (const arm of Array.isArray(pair.arms) ? pair.arms : []) {
      const row = element('li', '', 'eval-detail-item');
      row.append(element('span', `${arm.arm || '未记录组别'} · ${arm.outcome || '未记录结果'}`));
      if (arm.reason) row.append(element('p', arm.reason, 'meta'));
      row.append(element('p', [
        `耗时 ${measured(arm.elapsedMs, ms)}`,
        `查找轮次 ${measured(arm.lookupRounds, numbers.format)}`,
        `请求 ${measured(arm.requests, numbers.format)}`,
        `失败 ${measured(arm.failedRequests, numbers.format)}`,
        `Token（未缓存 / 缓存读 / 缓存写 / 输出） ${['uncached_input', 'cache_read', 'cache_write', 'output'].map(key => measured(arm.tokens?.[key], numbers.format)).join(' / ')}`,
        `费用 ${measured(arm.costUsd, evalPairedUsd.format)}`,
        `首 Token 延迟 P95 ${measured(arm.ttftP95Ms, ms)}`,
      ].join(' · '), 'mono'));
      arms.append(row);
    }
    if (arms.childElementCount) item.append(arms);
    else item.append(element('p', '组别明细未记录。', 'meta'));
    list.append(item);
  }
  for (const latency of report.latency ?? []) {
    if (!latency.samples) continue;
    const phase = latency.phase === 'first' ? '首轮' : '后续轮';
    list.append(element('li', `${latency.scenario} · ${latency.arm} · ${phase}首包 · ${latency.samples} 个样本 · P50 ${measured(latency.medianMs, ms)} · P95 ${measured(latency.p95Ms, ms)}`, 'eval-detail-item'));
  }
  return list;
}

function renderEvalRunsTable(runs) {
  $('eval-runs-empty').hidden = runs.length > 0;
  $('eval-runs-body').replaceChildren(...runs.map(run => {
    const tr = document.createElement('tr');
    const statusCell = cell('td', '', '结果');
    const stMeta = evalRunStatusMeta(run);
    const pill = element('span', stMeta.label, 'eval-cause-pill');
    pill.dataset.tone = stMeta.tone;
    statusCell.append(pill);
    const actionCell = cell('td', '', '明细');
    if (run.detailsJson || run.kind === 'l3_paired') {
      const btn = element('button', '查看', 'compact');
      btn.type = 'button';
      btn.addEventListener('click', () => showEvalRunDetail(run));
      actionCell.append(btn);
    } else {
      actionCell.textContent = '—';
    }
    tr.append(
      cell('th', evalTimeFmt.format(new Date(run.createdAt)), '时间', 'mono'),
      cell('td', run.kind, '层级', 'mono'),
      cell('td', run.suite, '套件'),
      cell('td', run.commitSha ? run.commitSha.slice(0, 8) : '—', 'Commit', 'mono'),
      statusCell,
      cell('td', evalRunScore(run, stMeta), '得分', 'numeric mono'),
      cell('td', run.summary || '—', '摘要'),
      actionCell,
    );
    return tr;
  }));
}

function showEvalRunDetail(run) {
  const box = $('eval-run-detail');
  const body = $('eval-run-detail-body');
  const stMeta = evalRunStatusMeta(run);
  const score = evalRunScore(run, stMeta);
  const titleScore = score === '—' ? stMeta.label : `${stMeta.label} · ${score}`;
  text('eval-run-detail-title', `#${run.id} ${run.kind} · ${run.suite} (${titleScore})`);
  let parsed = null;
  try {
    parsed = JSON.parse(run.detailsJson || '');
  } catch {
    parsed = null;
  }
  if (run.kind === 'l3_paired') {
    body.replaceChildren(renderEvalPairedDetail(parsed));
    box.hidden = false;
    return;
  }
  const ul = element('ul', '', 'eval-detail-list');
  if (parsed?.scenarios?.length) {
    for (const s of parsed.scenarios) {
      const li = element('li', '', 'eval-detail-item');
      const left = element('span', `${s.passed ? '✓' : '✗'} ${s.name} — ${s.description}`);
      const right = element('span', `前缀稳定 ${percentages.format(s.prefixStability)} · 压缩 ${percentages.format(s.compressionSavings)} · 异常拆前缀 ${s.unplannedPrefixBreaks} · 重启一致 ${s.restartByteIdentical ? '是' : '否'} (${s.invariantsPassed}/${s.invariantsTotal})`, 'mono');
      li.append(left, right);
      if (s.notes?.length) li.append(element('p', s.notes.join('；'), 'meta'));
      if (s.failures?.length) li.append(element('p', `失败: ${s.failures.join('；')}`, 'meta'));
      ul.append(li);
    }
  } else if (parsed?.pairs?.length) {
    for (const p of parsed.pairs) {
      const li = element('li', '', 'eval-detail-item');
      li.append(
        element('span', `${p.passed ? '✓' : '✗'} Pair #${p.pair}`),
        element('span', `输入降幅 ${percentages.format(p.medianInputSavings)} · 折叠首轮未缓存 ${numbers.format(p.foldedFirstUncached)} · 稳定未缓存(控/折) ${numbers.format(p.medianControlStableUncached)}/${numbers.format(p.medianFoldedStableUncached)}`, 'mono'),
      );
      ul.append(li);
    }
  } else if (parsed && typeof parsed.avgTopicStructure === 'number') {
    if (parsed.status === 'insufficient_data' || parsed.sampled === 0) {
      const emptyLi = element('li', '数据不足：归档库中暂无历史摘要样本，无法计算四维质量分。', 'eval-detail-item');
      ul.append(emptyLi);
    } else {
      const dimLi = element('li', '', 'eval-detail-item');
      dimLi.append(
        element('span', `四维均分：Topic/结构 ${parsed.avgTopicStructure.toFixed(1)}/25 · 证据/锚点 ${parsed.avgEvidenceGrounding.toFixed(1)}/30 · 卫生无泄漏 ${parsed.avgHygieneNoLeak.toFixed(1)}/25 · 决策信号 ${parsed.avgDecisionSignal.toFixed(1)}/20`),
        element('span', `样本 ${parsed.sampled} · 锚点召回中位 ${parsed.medianAnchorRecallPct.toFixed(1)}% · 压缩中位 ${parsed.medianCompressionPct.toFixed(1)}%`, 'mono'),
      );
      ul.append(dimLi);
      for (const w of (parsed.worstSamples || [])) {
        const li = element('li', '', 'eval-detail-item');
        li.append(
          element('span', `${w.ref} (${w.group}) · ${w.topic || '(无标题)'}`),
          element('span', `分 ${w.score.toFixed(1)} · ${w.summaryChars}字 · ${(w.issues || ['ok']).join(', ')}`, 'mono'),
        );
        ul.append(li);
      }
    }
  } else {
    const pre = element('pre', run.detailsJson || '无明细', 'mono');
    body.replaceChildren(pre);
    box.hidden = false;
    return;
  }
  body.replaceChildren(ul);
  box.hidden = false;
}

async function triggerEvalBenchmark(endpoint, label) {
  const bL2 = $('eval-run-l2');
  const bQ = $('eval-run-quality');
  bL2.disabled = true;
  bQ.disabled = true;
  text('eval-run-status', `正在执行 ${label}…`);
  try {
    const response = await fetch(endpoint, { method: 'POST' });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const payload = await response.json();
    const stMeta = evalRunStatusMeta(payload.run);
    text('eval-run-status', `${label}完成：${stMeta.label} · ${payload.run.summary}`);
    await loadEval(false);
    if (payload.run) showEvalRunDetail(payload.run);
  } catch (error) {
    text('eval-run-status', `${label}执行失败（${error.message}）`);
  } finally {
    bL2.disabled = false;
    bQ.disabled = false;
  }
}

for (const btn of document.querySelectorAll('.eval-window')) {
  btn.addEventListener('click', () => {
    evalState.window = btn.dataset.window;
    for (const b of document.querySelectorAll('.eval-window')) {
      b.setAttribute('aria-pressed', String(b === btn));
    }
    void loadEval(false);
  });
}
$('eval-refresh').addEventListener('click', () => void loadEval(true));
$('eval-run-l2').addEventListener('click', () => void triggerEvalBenchmark('/api/eval/run-l2', 'L2 离线确定性回放'));
$('eval-run-quality').addEventListener('click', () => void triggerEvalBenchmark('/api/eval/run-quality', 'L3 摘要质量抽检'));
$('eval-run-detail-close').addEventListener('click', () => { $('eval-run-detail').hidden = true; });
$('eval-cause-filter').addEventListener('change', event => {
  evalState.causeFilter = event.target.value;
  renderEvalBustsTable();
});
if (evalState.activeTab === 'eval') selectViewTab('eval');

scheduleRefresh();
void refresh();
refreshTickets();
setInterval(() => { if (!document.hidden) refreshTickets(); }, 15000);
