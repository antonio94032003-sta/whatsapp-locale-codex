'use strict';

const $ = (id) => document.getElementById(id);
const SVG = 'http://www.w3.org/2000/svg';

// Elements are built from text nodes only, so nothing in a message or a chat
// name can ever be interpreted as markup.
function build(node, props, children) {
  for (const [k, v] of Object.entries(props || {})) {
    if (v === false || v === null || v === undefined) continue;
    if (k.startsWith('on')) node.addEventListener(k.slice(2), v);
    else if (k === 'value' || k === 'checked') node[k] = v;
    else node.setAttribute(k, v === true ? '' : v);
  }
  for (const c of children.flat(Infinity)) {
    if (c !== null && c !== undefined && c !== false) node.append(c.nodeType ? c : String(c));
  }
  return node;
}
const h = (tag, props, ...children) => build(document.createElement(tag), props, children);
const s = (tag, props, ...children) => build(document.createElementNS(SVG, tag), props, children);

class ApiError extends Error {}

async function api(path, { method = 'GET', body } = {}) {
  if (state.reveal) path += (path.includes('?') ? '&' : '?') + 'reveal=1';
  const res = await fetch('api/' + path, {
    method,
    headers: method === 'GET' ? {} : { 'X-Dashboard': '1', 'Content-Type': 'application/json' },
    body: method === 'GET' ? undefined : JSON.stringify(body || {}),
  });
  if (res.status === 401 && path !== 'login') { showLogin(); throw new ApiError('Sign in again'); }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new ApiError(data.error || (res.status === 429 ? 'Too many attempts. Wait a minute and try again.' : 'Request failed (' + res.status + ')'));
  return data;
}

const state = { view: 'overview', arg: '', reveal: false, filter: { outcome: '', source: '' }, stream: null, seq: 0 };

let toastTimer;
function toast(text) {
  $('toast').textContent = text;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { $('toast').textContent = ''; }, 5000);
}

// Runs an action from a button, reports failures, then refreshes the view.
function act(fn, done) {
  return async (e) => {
    const button = e.currentTarget;
    button.disabled = true;
    try {
      await fn(e);
      if (done) toast(done);
      await render();
    } catch (err) {
      toast(err.message);
    } finally {
      button.disabled = false;
    }
  };
}

// ---- Formatting ----

const num = (n) => Number(n).toLocaleString();
const plural = (n, one, many) => num(n) + ' ' + (n === 1 ? one : many || one + 's');

function ago(ms) {
  if (!ms) return 'never';
  const sec = Math.max(0, Math.round((Date.now() - ms) / 1000));
  if (sec < 60) return 'just now';
  if (sec < 3600) return Math.floor(sec / 60) + ' min ago';
  if (sec < 86400) return Math.floor(sec / 3600) + ' h ago';
  return plural(Math.floor(sec / 86400), 'day') + ' ago';
}
const exact = (ms) => new Date(ms).toLocaleString();
const time = (ms) => h('time', { datetime: new Date(ms).toISOString(), title: exact(ms) }, ago(ms));

const ICONS = {
  good: 'M3 8.5l3.2 3.2L13 5', warning: 'M8 2.5v7M8 12.6v.9', critical: 'M4 4l8 8M12 4l-8 8', neutral: 'M3.5 8h9',
};
function badge(kind, text) {
  return h('span', { class: 'state ' + kind },
    s('svg', { viewBox: '0 0 16 16', 'aria-hidden': 'true' },
      s('path', { d: ICONS[kind], fill: 'none', stroke: 'currentColor', 'stroke-width': 2.4, 'stroke-linecap': 'round', 'stroke-linejoin': 'round' })),
    text);
}

const ACTIONS = {
  send: 'Send a message', send_message: 'Send a message', send_file: 'Send a file', send_audio_message: 'Send a voice message',
  list_messages: 'Read messages', get_message_context: 'Read messages around one', get_last_interaction: 'Read last message',
  list_chats: 'List chats', get_chat: 'Look up a chat', get_direct_chat_by_contact: 'Look up a chat by number',
  get_contact_chats: 'List a contact’s chats', search_contacts: 'Search contacts', download_media: 'Download a file',
  get_send_status: 'Check an approval', unknown: 'Unknown request',
  sign_in: 'Sign in', set_send_mode: 'Change sending', set_allowlist: 'Change allowlist use', allow_recipient: 'Allow a recipient',
  remove_recipient: 'Remove a recipient', hide_chat: 'Hide a chat', show_chat: 'Unhide a chat', view_messages: 'View messages',
  view_media: 'View a file', approve_message: 'Approve a message', reject_message: 'Reject a message', test_webhook: 'Test the webhook',
  retry_webhook: 'Resend a webhook', start_pairing: 'Start linking', unlink_device: 'Unlink WhatsApp',
};
const SOURCES = { mcp: 'Assistant', api: 'API client', dashboard: 'Dashboard' };
const OUTCOMES = { ok: ['good', 'Done'], denied: ['critical', 'Blocked'], pending: ['warning', 'Needs approval'], error: ['critical', 'Failed'] };
const MODES = { allow: 'on', approval: 'approval needed', blocked: 'paused' };
const DETAILS = { allow: 'On', approval: 'Approval needed', blocked: 'Paused', on: 'On', off: 'Off' };

function chatName(chat) {
  if (!chat) return h('span', { class: 'muted' }, '–');
  if (!chat.jid) return chat.label;
  const number = chat.jid.split('@')[0];
  return [chat.name || number, chat.name && chat.name !== number && h('span', { class: 'sub' }, number)];
}

function table(columns, rows, empty) {
  if (!rows.length) return h('p', { class: 'empty' }, empty);
  return h('div', { class: 'scroll' }, h('table', null,
    h('thead', null, h('tr', null, columns.map((c) => h('th', { scope: 'col', class: c.startsWith('#') && 'num' }, c.replace('#', ''))))),
    h('tbody', null, rows)));
}

const heading = (title, text, ...actions) => h('div', { class: 'head' },
  h('div', null, h('h1', null, title), text && h('p', { class: 'muted' }, text)),
  actions.length > 0 && h('div', { class: 'row' }, actions));

// ---- Overview ----

function headline(st) {
  if (!st.logged_in) return ['Not linked to WhatsApp', 'Scan a QR code with the phone to start receiving messages.'];
  if (!st.connected) return ['Disconnected from WhatsApp', (st.disconnected_at ? 'The connection dropped ' + ago(st.disconnected_at) + '. ' : '') + 'The bridge keeps trying to reconnect.'];
  return ['Connected to WhatsApp', 'Online since ' + exact(st.connected_since) + '. ' +
    (st.last_message_at ? 'Last message ' + ago(st.last_message_at) + '.' : 'No messages since the bridge started.')];
}

function linkPanel(st) {
  if (st.logged_in) return null;
  const image = st.qr_available && h('img', { class: 'qr', src: 'api/pairing-qr?t=' + Date.now(), alt: 'QR code for linking WhatsApp' });
  return h('section', { class: 'panel' }, h('h2', null, 'Link a phone'),
    h('p', null, 'On the phone, open WhatsApp, then Settings, Linked devices, Link a device.'),
    image || (st.pairing_active
      ? h('p', { class: 'muted' }, 'Waiting for WhatsApp to provide a code…')
      : h('div', null, h('button', { class: 'primary', onclick: act(() => api('pair', { method: 'POST' })) }, 'Show QR code'))));
}

function niceMax(v) {
  if (v <= 4) return 4;
  const p = 10 ** Math.floor(Math.log10(v));
  return [1, 2, 4, 5, 8, 10].map((m) => m * p).find((m) => m >= v && m % 4 === 0) || 10 * p;
}

function dailyChart(days) {
  // Drawn at its real width so that text and bars keep their size.
  const W = Math.max(280, $('view').clientWidth - (innerWidth > 720 ? 90 : 66)), H = 210, left = 48, bottom = 26, top = 10;
  const max = niceMax(Math.max(...days.map((d) => d.received + d.sent)));
  const y = (v) => top + (H - top - bottom) * (1 - v / max);
  const band = (W - left) / days.length, bar = Math.min(24, Math.round(band * 0.6)), every = Math.ceil(52 / band);
  const label = (d) => new Date(d.day + 'T12:00').toLocaleDateString(undefined, { day: 'numeric', month: 'short' });
  const tip = h('div', { class: 'tip', hidden: true });
  const wrap = h('div', { class: 'chart' });
  const column = (x, from, to, cls, round) => {
    const y0 = y(from), y1 = y(to), r = round ? Math.min(4, y0 - y1) : 0;
    return s('path', { class: cls, d: `M${x} ${y0}V${y1 + r}q0 ${-r} ${r} ${-r}H${x + bar - r}q${r} 0 ${r} ${r}V${y0}z` });
  };
  const svg = s('svg', { viewBox: `0 0 ${W} ${H}`, role: 'group', 'aria-label': 'Messages per day' },
    [0, 0.25, 0.5, 0.75, 1].map((f) => [
      s('line', { class: f ? 'grid' : 'base', x1: left, x2: W, y1: y(max * f), y2: y(max * f) }),
      s('text', { x: left - 8, y: y(max * f) + 4, 'text-anchor': 'end' }, num(max * f)),
    ]),
    days.map((d, i) => {
      const x0 = left + i * band, x = x0 + (band - bar) / 2;
      const gap = d.received && d.sent ? (2 * max) / (H - top - bottom) : 0;
      const show = () => {
        tip.replaceChildren(h('b', null, label(d)), num(d.received) + ' received', h('br'), num(d.sent) + ' sent');
        tip.hidden = false;
        const scale = wrap.clientWidth / W, at = (x0 + band / 2) * scale;
        tip.style.left = Math.min(Math.max(0, at + 16), wrap.clientWidth - tip.offsetWidth) + 'px';
        if (at + 16 + tip.offsetWidth > wrap.clientWidth) tip.style.left = Math.max(0, at - 16 - tip.offsetWidth) + 'px';
      };
      const hide = () => { tip.hidden = true; };
      return s('g', { class: 'day', tabindex: 0, role: 'img', 'aria-label': `${label(d)}: ${d.received} received, ${d.sent} sent`, onpointerenter: show, onpointerleave: hide, onfocus: show, onblur: hide },
        s('rect', { class: 'hit', x: x0, y: top, width: band, height: H - top - bottom }),
        d.received > 0 && column(x, 0, d.received, 'received', !d.sent),
        d.sent > 0 && column(x, d.received + gap, Math.max(d.received + d.sent, d.received + gap), 'sent', true),
        i % every === 0 && s('text', { x: x0 + band / 2, y: H - 6, 'text-anchor': 'middle' }, label(d)));
    }));
  wrap.append(svg, tip);
  return wrap;
}

function volumePanel(o) {
  const tableView = table(['Day', '#Received', '#Sent'], o.daily.slice().reverse().map((d) =>
    h('tr', null, h('td', null, d.day), h('td', { class: 'num' }, num(d.received)), h('td', { class: 'num' }, num(d.sent)))), '');
  const chart = dailyChart(o.daily);
  tableView.hidden = true;
  const toggle = h('button', { onclick: () => {
    chart.hidden = !chart.hidden;
    tableView.hidden = !tableView.hidden;
    toggle.textContent = chart.hidden ? 'Show chart' : 'Show table';
  } }, 'Show table');
  return h('section', { class: 'panel' },
    h('div', { class: 'row spread' }, h('div', null, h('h2', null, 'Messages per day'),
      h('p', { class: 'muted' }, `Last 14 days, by ${o.status.server_time_zone} day. ${num(o.counts.messages)} messages in ${plural(o.counts.chats, 'chat')} overall.`)), toggle),
    h('div', { class: 'legend' }, h('span', { class: 'received' }, 'Received'), h('span', { class: 'sent' }, 'Sent')),
    chart, tableView);
}

function sendingText(p) {
  if (p.env_read_only) return 'Off, set by READ_ONLY on the server';
  if (p.mode === 'blocked') return 'Paused';
  const limit = p.allowlist_enabled ? ', allowlist only' : p.env_allowlist ? ', limited by SEND_ALLOWLIST' : '';
  return (p.mode === 'approval' ? 'Each message needs approval' : 'On, without approval') + limit;
}

async function overview() {
  const [o, recent] = await Promise.all([api('overview'), api('activity')]);
  setBadge(o.counts.approvals);
  const c = o.counts, [title, text] = headline(o.status);
  const pause = !o.policy.env_read_only && (o.policy.mode === 'blocked'
    ? h('button', { onclick: () => { location.hash = 'settings'; } }, 'Sending is paused')
    : h('button', { onclick: act(() => api('policy', { method: 'PUT', body: { mode: 'blocked' } }), 'Sending is paused') }, 'Pause sending'));
  const figure = (label, value) => h('div', null, h('dt', null, label), h('dd', null, num(value)));
  let webhook = 'Not set up';
  if (o.status.webhook_set) {
    webhook = c.webhook_failed ? badge('critical', `${num(c.webhook_failed)} failed, ${num(c.webhook_delivered)} delivered in 24 hours`)
      : c.webhook_retrying ? badge('warning', `${num(c.webhook_retrying)} waiting, ${num(c.webhook_delivered)} delivered in 24 hours`)
        : c.webhook_delivered ? badge('good', `${num(c.webhook_delivered)} delivered in 24 hours`) : 'Nothing to deliver in 24 hours';
  }
  return [
    heading(title, text, pause),
    c.approvals > 0 && h('section', { class: 'panel' }, h('div', { class: 'row spread' },
      h('p', null, plural(c.approvals, 'message is', 'messages are') + ' waiting for approval.'),
      h('button', { class: 'primary', onclick: () => { location.hash = 'approvals'; } }, 'Review'))),
    linkPanel(o.status),
    h('section', null, h('dl', { class: 'figures', 'aria-label': 'Last 24 hours' },
      figure('Requests, 24 h', c.calls), figure('Messages sent, 24 h', c.sends), figure('Blocked, 24 h', c.denied), figure('Failed, 24 h', c.errors))),
    volumePanel(o),
    h('section', { class: 'panel' }, h('h2', null, 'Setup'), h('dl', { class: 'facts' },
      h('dt', null, 'Sending'), h('dd', null, sendingText(o.policy)),
      h('dt', null, 'Webhook'), h('dd', null, webhook),
      h('dt', null, 'Privacy'), h('dd', null, o.reveal_available ? 'Names and messages are masked until you show them' : 'Strict: names, numbers and messages are never sent to this page'),
      h('dt', null, 'Bridge started'), h('dd', null, exact(o.status.started_at)),
      h('dt', null, 'WhatsApp Web version'), h('dd', null, o.status.wa_version || 'Unknown'),
      h('dt', null, 'Database'), h('dd', null, o.status.database))),
    h('section', { class: 'panel' }, h('div', { class: 'row spread' }, h('h2', null, 'Latest activity'), h('a', { class: 'link', href: '#activity' }, 'All activity')),
      activityTable(recent.items.slice(0, 6))),
  ];
}

// ---- Activity ----

function activityRow(e) {
  const [kind, label] = OUTCOMES[e.outcome] || ['neutral', e.outcome];
  return h('tr', null, h('td', { class: 'time' }, time(e.ts)), h('td', null, SOURCES[e.source] || e.source),
    h('td', null, ACTIONS[e.action] || e.action, e.detail && h('span', { class: 'sub' }, DETAILS[e.detail] || e.detail)),
    h('td', null, chatName(e.chat)), h('td', null, badge(kind, label)));
}
const activityTable = (items) => table(['When', 'Who', 'What', 'Chat', 'Result'], items.map(activityRow), 'Nothing yet. Requests from the assistant will show up here.');

async function activity() {
  const query = (before) => 'activity?' + new URLSearchParams({ ...state.filter, ...(before && { before }) });
  const data = await api(query());
  const pick = (key, label, options) => h('label', { class: 'row' }, label, h('select', { onchange: (e) => { state.filter[key] = e.target.value; render(); } },
    Object.entries({ '': 'All', ...options }).map(([v, t]) => h('option', { value: v, selected: state.filter[key] === v }, t))));
  const view = activityTable(data.items);
  const more = data.more && h('button', { onclick: async () => {
    const next = await api(query(data.items.at(-1).ts)).catch((e) => toast(e.message));
    if (!next) return;
    view.querySelector('tbody').append(...next.items.map(activityRow));
    data.items = next.items;
    more.hidden = !next.more;
  } }, 'Show older');
  return [heading('Activity', 'Every request the assistant and other clients made, and every change made here. Kept for 90 days, without message text or search terms.'),
    h('section', { class: 'panel' }, h('div', { class: 'row' }, pick('source', 'Who', SOURCES), pick('outcome', 'Result', { ok: 'Done', denied: 'Blocked', pending: 'Needs approval', error: 'Failed' })),
      view, more && h('div', null, more))];
}

// ---- Approvals ----

const RESULTS = { sent: ['good', 'Sent'], rejected: ['neutral', 'Rejected'], failed: ['critical', 'Failed'], expired: ['neutral', 'Expired'], sending: ['warning', 'Sending'] };

async function approvals() {
  const data = await api('approvals');
  const pending = data.items.filter((a) => a.status === 'pending'), decided = data.items.filter((a) => a.status !== 'pending');
  setBadge(pending.length);
  return [heading('Approvals', 'Messages the assistant wants to send. They expire after 24 hours.'),
    h('section', { class: 'panel' }, h('h2', null, 'Waiting'), !pending.length && h('p', { class: 'empty' }, 'Nothing is waiting for approval.'),
      pending.length > 0 && !state.reveal && h('p', { class: 'muted' }, data.approve_available ? 'Turn on “Show names and messages” to read and approve.' : 'Privacy is strict, so messages can only be rejected here.'),
      pending.map((a) => {
        const box = state.reveal && h('textarea', { 'aria-label': 'Message text', value: a.message || '', 'data-keep': a.id });
        return h('div', { class: 'approval' },
          h('div', { class: 'row spread' }, h('p', null, 'To ', h('b', null, state.reveal && a.chat.jid ? (a.chat.name || a.chat.jid.split('@')[0]) : a.chat.label)), h('span', { class: 'muted' }, time(a.created_at))),
          a.has_media && h('p', { class: 'muted' }, 'With a file' + (a.media_name ? ': ' + a.media_name : '') + ' (' + num(Math.ceil(a.media_size / 1024)) + ' KB)'),
          box,
          h('div', { class: 'row' },
            box && h('button', { class: 'primary', onclick: act(() => api(`approvals/${a.id}/approve`, { method: 'POST', body: { message: box.value } }), 'Message sent') }, 'Approve and send'),
            h('button', { onclick: act(() => api(`approvals/${a.id}/reject`, { method: 'POST' }), 'Message rejected') }, 'Reject')));
      })),
    h('section', { class: 'panel' }, h('h2', null, 'Decided'), table(['When', 'To', 'Result'], decided.map((a) => {
      const [kind, label] = RESULTS[a.status] || ['neutral', a.status];
      return h('tr', null, h('td', { class: 'time' }, time(a.decided_at)), h('td', null, chatName(a.chat)),
        h('td', null, badge(kind, label), a.status !== 'sent' && a.result && h('span', { class: 'sub' }, a.result)));
    }), 'No decisions yet.'))];
}

// ---- Chats ----

let chatQuery = '';
async function chats() {
  if (state.arg) return chatMessages(state.arg);
  const query = (offset) => 'chats?' + new URLSearchParams({ offset, ...(state.reveal && chatQuery && { q: chatQuery }) });
  const data = await api(query(0));
  const flag = (c, key, label) => h('input', { type: 'checkbox', checked: c[key], 'aria-label': `${label}: ${c.chat.name || c.chat.label}`, onchange: async (e) => {
    const box = e.target;
    try {
      await api('chats/' + c.chat.key, { method: 'PATCH', body: { [key]: box.checked } });
      toast(label + (box.checked ? ': on' : ': off'));
    } catch (err) { box.checked = !box.checked; toast(err.message); }
  } });
  const row = (c) => h('tr', null,
    h('td', null, h('a', { class: 'link', href: '#chats/' + c.chat.key }, c.chat.jid ? c.chat.name || c.chat.jid.split('@')[0] : c.chat.label), c.chat.jid && c.chat.kind !== 'direct' && h('span', { class: 'sub' }, { group: 'Group', status: 'Status updates', channel: 'Channel' }[c.chat.kind])),
    h('td', { class: 'time' }, c.last_active ? time(c.last_active) : 'never'),
    h('td', { class: 'num' }, num(c.messages)), h('td', { class: 'num' }, num(c.sent)), h('td', { class: 'num' }, num(c.media)),
    h('td', null, flag(c, 'hidden', 'Hide from assistant')), h('td', null, flag(c, 'allowed', 'On allowlist')));
  const view = table(['Chat', 'Last active', '#Messages', '#Sent', '#Files', 'Hide from assistant', 'On allowlist'], data.items.map(row), chatQuery ? 'No chat matches.' : 'No chats yet.');
  let offset = data.items.length;
  const more = data.more && h('button', { onclick: async () => {
    const next = await api(query(offset)).catch((e) => toast(e.message));
    if (!next) return;
    view.querySelector('tbody').append(...next.items.map(row));
    offset += next.items.length;
    more.hidden = !next.more;
  } }, 'Show more');
  return [heading('Chats', 'A hidden chat disappears for the assistant: it can’t list, read or message it. Webhooks still receive its messages.'),
    h('section', { class: 'panel' },
      state.reveal && h('form', { class: 'row', onsubmit: (e) => { e.preventDefault(); chatQuery = e.target.q.value; render(); } },
        h('input', { name: 'q', type: 'search', value: chatQuery, 'aria-label': 'Name or number', placeholder: 'Name or number' }), h('button', null, 'Search')),
      !data.allowlist_enabled && h('p', { class: 'muted' }, 'The allowlist is off, so “On allowlist” has no effect yet. Turn it on in Settings.'),
      view, more && h('div', null, more))];
}

const KINDS = { text: 'Text', image: 'Image', video: 'Video', audio: 'Audio', document: 'Document' };

async function chatMessages(key) {
  const page = (n) => api(`chats/${encodeURIComponent(key)}/messages?page=${n}`);
  const data = await page(0);
  const row = (m) => {
    const cell = h('td', null, m.content && h('span', { class: 'content' }, m.content));
    if (state.reveal && m.kind !== 'text') {
      const src = `api/chats/${encodeURIComponent(key)}/media/${encodeURIComponent(m.id)}?reveal=1`;
      cell.append(m.kind === 'image'
        ? h('button', { class: 'link', onclick: (e) => e.target.replaceWith(h('img', { class: 'media', src, alt: 'Image from this chat', onerror: (x) => x.target.replaceWith('This file is no longer available.') })) }, 'Show image')
        : h('a', { class: 'link', href: src, target: '_blank', rel: 'noopener' }, 'Open file'));
    }
    return h('tr', null, h('td', { class: 'time' }, exact(m.ts)), h('td', null, m.from_me ? 'Sent' : 'Received', m.sender && h('span', { class: 'sub' }, m.sender)),
      h('td', null, KINDS[m.kind] || m.kind), state.reveal && cell);
  };
  const view = table(['Time', 'Direction', 'Type', ...(state.reveal ? ['Message'] : [])], data.items.map(row), 'No messages stored for this chat.');
  let n = 0;
  const more = data.more && h('button', { onclick: async () => {
    const next = await page(n + 1).catch((e) => toast(e.message));
    if (!next) return;
    n += 1;
    view.querySelector('tbody').append(...next.items.map(row));
    more.hidden = !next.more;
  } }, 'Show older');
  return [heading('Messages in this chat', state.reveal ? 'Viewing is recorded in the activity log.' : 'Only time, direction and type are shown.', h('button', { onclick: () => { location.hash = 'chats'; } }, 'Back to chats')),
    h('section', { class: 'panel' }, view, more && h('div', null, more))];
}

// ---- Webhooks ----

const DELIVERY = { delivered: ['good', 'Delivered'], failed: ['critical', 'Failed'], retrying: ['warning', 'Will retry'], sending: ['neutral', 'Sending'] };

async function webhooks() {
  const data = await api('webhooks');
  if (!data.configured) return [heading('Webhook', 'No webhook is set up. Set WEBHOOK_URL on the server to forward incoming messages.')];
  return [heading('Webhook', `Incoming messages go to ${data.host}. Deliveries are retried for 15 minutes when the receiver can’t be reached. After a timeout or an error they are not, because the receiver may already have acted on the message.`,
    h('button', { onclick: act(async () => {
      if (!confirm('Send a test message to the live webhook? Its automation will run.')) throw new ApiError('Test cancelled');
      await api('webhooks/test', { method: 'POST' });
    }, 'Test sent') }, 'Send test')),
  h('section', { class: 'panel' }, table(['When', 'Chat', 'Result', '#Attempts', ''], data.items.map((d) => {
    const [kind, label] = DELIVERY[d.status] || ['neutral', d.status];
    return h('tr', null, h('td', { class: 'time' }, time(d.created_at)), h('td', null, d.chat ? chatName(d.chat) : 'Test'),
      h('td', null, badge(kind, label), d.error && h('span', { class: 'sub' }, d.error)), h('td', { class: 'num' }, d.attempts),
      h('td', null, d.status === 'failed' && h('button', { onclick: act(() => api(`webhooks/${d.id}/retry`, { method: 'POST' }), 'Sent again') }, 'Send again')));
  }), 'No deliveries in the last 7 days.'))];
}

// ---- Settings ----

async function settings() {
  const [p, o] = await Promise.all([api('policy'), api('overview')]);
  const save = (body, done) => async (e) => {
    const input = e.target;
    try { await api('policy', { method: 'PUT', body }); toast(done); } catch (err) { toast(err.message); }
    input.blur();
    render();
  };
  const option = (mode, title, text, disabled) => h('label', { class: 'option' },
    h('input', { type: 'radio', name: 'mode', checked: p.mode === mode, disabled: disabled || p.env_read_only, onchange: save({ mode }, 'Sending: ' + MODES[mode]) }),
    h('span', null, h('b', null, title), h('span', null, text)));
  const unlinkInput = h('input', { 'aria-label': 'Type UNLINK to confirm', placeholder: 'UNLINK', size: 10, autocomplete: 'off' });
  return [heading('Settings', 'These can only tighten the limits set on the server, never loosen them.'),
    h('section', { class: 'panel' }, h('h2', null, 'Sending'),
      p.env_read_only && h('p', null, badge('warning', 'READ_ONLY is on, so the server refuses every send.')),
      h('fieldset', { class: 'options' },
        option('allow', 'Send right away', 'The assistant’s messages go out immediately.'),
        option('approval', 'Ask me first', p.approval_available ? 'Each message waits under Approvals until you approve, edit or reject it.' : 'Needs DASHBOARD_PRIVACY=reveal on the server, so that you can read what you approve.', !p.approval_available),
        option('blocked', 'Pause sending', 'Nothing is sent. Reading still works.'))),
    h('section', { class: 'panel' }, h('h2', null, 'Allowlist'),
      h('label', { class: 'option' }, h('input', { type: 'checkbox', checked: p.allowlist_enabled, onchange: (e) => save({ allowlist_enabled: e.target.checked }, 'Allowlist updated')(e) }),
        h('span', null, h('b', null, 'Only send to these recipients'), h('span', null, 'When on, an empty list blocks every recipient.'))),
      p.env_allowlist && h('p', { class: 'muted' }, 'SEND_ALLOWLIST is also set on the server. A recipient must pass both.'),
      p.allowlist.length ? h('ul', { class: 'list' }, p.allowlist.map((a) => h('li', null, h('span', null, a.chat.jid ? chatName(a.chat) : `${a.chat.label} (${a.masked})`),
        h('button', { onclick: act(() => api('allowlist/' + a.chat.key, { method: 'DELETE' }), 'Recipient removed') }, 'Remove')))) : h('p', { class: 'empty' }, 'The list is empty.'),
      h('form', { class: 'row', onsubmit: async (e) => {
        e.preventDefault();
        try { await api('allowlist', { method: 'POST', body: { recipient: e.target.recipient.value } }); toast('Recipient added'); e.target.reset(); document.activeElement.blur(); render(); } catch (err) { toast(err.message); }
      } }, h('input', { name: 'recipient', required: true, 'aria-label': 'Phone number or chat JID', placeholder: 'Number with country code', autocomplete: 'off' }), h('button', null, 'Add recipient'))),
    linkPanel(o.status),
    o.status.logged_in && h('section', { class: 'panel' }, h('h2', null, 'Unlink WhatsApp'),
      h('p', null, 'This signs the bridge out of the account. No messages arrive until someone scans a new QR code with the phone. Stored history is kept.'),
      h('div', { class: 'row' }, unlinkInput, h('button', { class: 'danger', onclick: act(() => api('unlink', { method: 'POST', body: { confirm: unlinkInput.value } }), 'WhatsApp unlinked') }, 'Unlink')))];
}

// ---- Shell ----

const VIEWS = { overview: ['Overview', overview], activity: ['Activity', activity], approvals: ['Approvals', approvals], chats: ['Chats', chats], webhooks: ['Webhook', webhooks], settings: ['Settings', settings] };

function setBadge(n) {
  const link = $('nav').querySelector('[href="#approvals"]');
  link.replaceChildren('Approvals', ...(n ? [h('span', { class: 'badge' }, n)] : []));
}

async function render({ moved = false } = {}) {
  const seq = ++state.seq;
  const main = $('view');
  let nodes;
  try {
    nodes = await VIEWS[state.view][1]();
  } catch (err) {
    if ($('app').hidden) return;
    nodes = [heading('Could not load this page', err.message, h('button', { onclick: () => render() }, 'Try again'))];
  }
  if (seq !== state.seq) return; // a newer render has started
  // Keep text someone is editing when a live update redraws the page.
  const edits = moved ? [] : [...main.querySelectorAll('[data-keep]')].map((el) => [el.dataset.keep, el.value, el === document.activeElement]);
  main.replaceChildren(...nodes.flat(Infinity).filter(Boolean));
  for (const [id, value, focused] of edits) {
    const el = main.querySelector(`[data-keep="${id}"]`);
    if (el) { el.value = value; if (focused) el.focus(); }
  }
  if (moved) { main.focus({ preventScroll: true }); scrollTo(0, 0); }
}

function route() {
  const [view, arg = ''] = location.hash.slice(1).split('/');
  state.view = VIEWS[view] ? view : 'overview';
  state.arg = arg;
  for (const a of $('nav').children) {
    if (a.hash === '#' + state.view) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
  document.title = VIEWS[state.view][0] + ' – WhatsApp bridge';
  render({ moved: true });
}

const LIVE = { overview: ['activity', 'status', 'messages', 'approvals', 'webhooks'], approvals: ['approvals'], webhooks: ['webhooks'], settings: ['status'], activity: [], chats: [] };
let liveTimer;
function connectStream() {
  state.stream?.close();
  state.stream = new EventSource('api/events');
  state.stream.onmessage = ({ data }) => {
    if (data === 'approvals' && state.view !== 'approvals') api('approvals').then((d) => setBadge(d.items.filter((a) => a.status === 'pending').length)).catch(() => {});
    if (!LIVE[state.view].includes(data)) return;
    clearTimeout(liveTimer);
    liveTimer = setTimeout(() => {
      // Don't redraw a form while someone is filling it in.
      if (state.view === 'settings' && /^(INPUT|TEXTAREA)$/.test(document.activeElement?.tagName)) return;
      render();
    }, 700);
  };
}

function showLogin() {
  state.stream?.close();
  state.reveal = false;
  $('reveal').checked = false;
  $('view').replaceChildren();
  $('app').hidden = true;
  $('login').hidden = false;
  $('password').focus();
}

async function start() {
  const o = await api('overview').catch((err) => { if ($('login').hidden) toast(err.message); });
  if (!o) return;
  $('login').hidden = true;
  $('app').hidden = false;
  $('reveal-wrap').hidden = !o.reveal_available;
  connectStream();
  route();
}

$('nav').append(...Object.entries(VIEWS).map(([id, [label]]) => h('a', { href: '#' + id }, label)));
$('login').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('login-error').textContent = '';
  try {
    await api('login', { method: 'POST', body: { password: $('password').value } });
    $('password').value = '';
    start();
  } catch (err) { $('login-error').textContent = err.message; }
});
$('logout').addEventListener('click', async () => { await api('logout', { method: 'POST' }).catch(() => {}); showLogin(); });
$('reveal').addEventListener('change', (e) => { state.reveal = e.target.checked; render(); });
window.addEventListener('hashchange', route);
let resizeTimer, lastWidth = innerWidth;
window.addEventListener('resize', () => {
  if (innerWidth === lastWidth || state.view !== 'overview' || $('app').hidden) return;
  lastWidth = innerWidth;
  clearTimeout(resizeTimer);
  resizeTimer = setTimeout(() => render(), 200);
});
start();
