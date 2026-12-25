(() => {
  'use strict';

  const $ = (s, r = document) => r.querySelector(s);
  const views = {
    setup: $('#setup-view'),
    login: $('#login-view'),
    panel: $('#panel-view'),
  };

  for (const el of document.querySelectorAll('[data-server-origin]')) {
    el.textContent = location.origin;
  }
  let agentCmd = '';
  let pollTimer = 0;

  /* ---------------- 通用 ---------------- */

  async function api(url, opts = {}) {
    const init = { cache: 'no-store', ...opts };
    if (init.body) init.headers = { 'Content-Type': 'application/json' };
    const res = await fetch(url, init);
    const text = await res.text();
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch (_) { /* 非 JSON 响应 */ }
    if (!res.ok) throw new Error((data && data.error) || `请求失败 (${res.status})`);
    return data;
  }

  function showView(name) {
    for (const [k, el] of Object.entries(views)) el.hidden = k !== name;
    const authed = name === 'panel';
    $('#logout-btn').hidden = !authed;
  }

  function msg(el, text, kind) {
    el.textContent = text || '';
    el.classList.toggle('is-error', kind === 'error');
    el.classList.toggle('is-ok', kind === 'ok');
  }

  let toastTimer = 0;
  function toast(text) {
    const el = $('#toast');
    el.textContent = text;
    el.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { el.hidden = true; }, 2200);
  }

  function fmtAgo(sec) {
    sec = Math.max(0, Math.round(sec));
    if (sec < 60) return `${sec} 秒`;
    if (sec < 3600) return `${Math.floor(sec / 60)} 分钟`;
    if (sec < 86400) return `${Math.floor(sec / 3600)} 小时`;
    return `${Math.floor(sec / 86400)} 天`;
  }

  async function copyText(text) {
    try {
      await navigator.clipboard.writeText(text);
      toast('已复制到剪贴板');
    } catch (_) {
      toast('复制失败，请手动选择文本');
    }
  }

  /* ---------------- 登录 / 初始化 ---------------- */

  async function boot() {
    try {
      const me = await api('/api/admin/me');
      if (me.setup) return showView('setup');
      if (!me.authed) return showView('login');
      enterPanel(me.username);
    } catch (e) {
      msg($('#login-msg'), e.message, 'error');
      showView('login');
    }
  }

  function enterPanel() {
    showView('panel');
    refreshServers();
    loadNotify();
    clearInterval(pollTimer);
    pollTimer = setInterval(refreshServers, 5000);
  }

  $('#setup-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const out = $('#setup-msg');
    if ($('#setup-pass').value !== $('#setup-pass2').value) {
      msg(out, '两次输入的密码不一致', 'error');
      return;
    }
    try {
      const body = JSON.stringify({
        username: $('#setup-user').value.trim(),
        password: $('#setup-pass').value,
      });
      const data = await api('/api/admin/setup', { method: 'POST', body });
      msg(out, '', '');
      enterPanel(data.username);
    } catch (err) {
      msg(out, err.message, 'error');
    }
  });

  $('#login-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const out = $('#login-msg');
    try {
      const body = JSON.stringify({
        username: $('#login-user').value.trim(),
        password: $('#login-pass').value,
      });
      const data = await api('/api/admin/login', { method: 'POST', body });
      msg(out, '', '');
      $('#login-pass').value = '';
      enterPanel(data.username);
    } catch (err) {
      msg(out, err.message, 'error');
    }
  });

  $('#logout-btn').addEventListener('click', async () => {
    try { await api('/api/admin/logout', { method: 'POST' }); } catch (_) { /* 忽略 */ }
    location.reload();
  });

  /* ---------------- 服务器管理 ---------------- */

  let refreshSeq = 0;
  async function refreshServers() {
    const seq = ++refreshSeq;
    try {
      const list = await api('/api/admin/servers?compact=1');
      if (seq === refreshSeq) renderServers(list || []);
    } catch (err) {
      if (/未登录/.test(err.message)) {
        clearInterval(pollTimer);
        showView('login');
        msg($('#login-msg'), '登录已过期，请重新登录', 'error');
      }
    }
  }

  const serverList = $('#srv-list');
  const filters = $('.servers__filters');
  const statusNames = { online: '在线', offline: '离线', pending: '待接入' };
  const rows = new Map();
  let filter = 'all';

  function updateRow(row, server, now) {
    const state = server.online ? 'online' : server.last_seen ? 'offline' : 'pending';
    const name = server.name || server.id;
    row.dataset.state = state;
    const link = $('.srv__link', row);
    link.href = '/node?id=' + encodeURIComponent(server.id);
    link.textContent = name;
    link.title = name;
    const id = $('.srv__id', row);
    id.textContent = id.title = server.id;
    $('.srv__system', row).classList.toggle('is-empty', !server.host && !server.os);
    const host = $('.srv__host', row);
    const os = $('.srv__os', row);
    host.textContent = host.title = server.host || '';
    os.textContent = os.title = server.os || '';
    $('.srv__state-label', row).textContent = statusNames[state];
    $('.srv__seen', row).textContent = server.last_seen
      ? fmtAgo(now - server.last_seen) + '前' : '等待上报';

    $('.srv__key code', row).textContent = server.key.slice(0, 6) + '…';
    for (const button of row.querySelectorAll('[data-act]')) {
      button.setAttribute('aria-label', button.title + ' · ' + name + ' (' + server.id + ')');
    }
  }

  function applyFilter() {
    const counts = { all: rows.size, online: 0, offline: 0, pending: 0 };
    for (const { row } of rows.values()) {
      const state = row.dataset.state;
      counts[state]++;
      row.hidden = filter !== 'all' && state !== filter;
    }
    filters.hidden = !rows.size;
    for (const button of filters.querySelectorAll('button')) {
      const value = button.dataset.filter;
      button.setAttribute('aria-pressed', String(value === filter));
      $('span', button).textContent = counts[value];
    }
    $('.servers__columns').hidden = !counts[filter];
    const empty = $('.srv-empty');
    empty.hidden = !!counts[filter];
    if (!empty.hidden) {
      empty.textContent = rows.size ? '暂无' + statusNames[filter] + '的服务器' : '还没有服务器，先在上方添加一台。';
    }
  }

  filters.addEventListener('click', (event) => {
    const button = event.target.closest('[data-filter]');
    if (!button) return;
    filter = button.dataset.filter;
    applyFilter();
  });

  function renderServers(list) {
    // 按 ID 复用列表项，轮询时保留按钮焦点和筛选状态。
    const ids = new Set(list.map(s => s.id));
    for (const [id, { row }] of rows) {
      if (!ids.has(id)) {
        row.remove();
        rows.delete(id);
      }
    }
    const now = Math.floor(Date.now() / 1000);
    const template = $('#server-row').content.firstElementChild;
    list.forEach((server, index) => {
      const row = rows.get(server.id)?.row || template.cloneNode(true);
      row.dataset.id = server.id;
      updateRow(row, server, now);
      if (serverList.children[index] !== row) {
        serverList.insertBefore(row, serverList.children[index] || null);
      }
      rows.set(server.id, { row, server });
    });
    if (!list.length) filter = 'all';
    applyFilter();
  }

  serverList.addEventListener('click', async (e) => {
    const btn = e.target.closest('button[data-act]');
    if (!btn) return;
    const row = btn.closest('.srv');
    const id = row?.dataset.id;
    const server = rows.get(id)?.server;
    if (!server) return;

    if (btn.dataset.act === 'copy') {
      copyText(server.key);
      return;
    }
    if (btn.dataset.act === 'rename') {
      const cur = server.name || id;
      const input = prompt('修改显示名称', cur);
      if (input === null) return;
      const name = input.trim();
      if (!name) { toast('显示名称不能为空'); return; }
      if (name === cur) return;
      try {
        await api(`/api/admin/server?id=${encodeURIComponent(id)}`, {
          method: 'PATCH',
          body: JSON.stringify({ name }),
        });
        toast('已修改');
        refreshServers();
      } catch (err) {
        toast(err.message);
      }
      return;
    }
    if (btn.dataset.act === 'del') {
      const name = server.name || id;
      if (!confirm(`确定删除服务器「${name}」？\n\n该节点的所有信息（注册信息、密钥、实时快照、历史采样、每日/每月/累计流量）将永久删除，无法恢复。`)) return;
      try {
        await api(`/api/admin/server?id=${encodeURIComponent(id)}`, { method: 'DELETE' });
        toast('已删除');
        refreshServers();
      } catch (err) {
        toast(err.message);
      }
    }
  });

  $('#add-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const out = $('#add-msg');
    const id = $('#add-id').value.trim();
    const name = $('#add-name').value.trim();
    try {
      const srv = await api('/api/admin/servers', {
        method: 'POST',
        body: JSON.stringify({ id, name }),
      });
      msg(out, '', '');
      $('#add-form').reset();
      filter = 'all';
      agentCmd = `./probe-agent -server ${location.origin} -token ${srv.key} -id ${srv.id}`;
      $('#key-text').textContent = agentCmd;
      $('#key-dialog').showModal();
      refreshServers();
    } catch (err) {
      msg(out, err.message, 'error');
    }
  });

  $('#copy-cmd').addEventListener('click', () => copyText(agentCmd));
  $('#close-dialog').addEventListener('click', () => $('#key-dialog').close());

  /* ---------------- 掉线提醒 ---------------- */

  async function loadNotify() {
    try {
      const cfg = await api('/api/admin/notify');
      $('#notify-enabled').checked = !!cfg.enabled;
      $('#notify-server').value = cfg.server || '';
      $('#notify-topic').value = cfg.topic || '';
      $('#notify-token').value = cfg.token || '';
      $('#notify-minutes').value = cfg.minutes || 20;
    } catch (err) {
      msg($('#notify-msg'), err.message, 'error');
    }
  }

  $('#notify-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const out = $('#notify-msg');
    try {
      const cfg = await api('/api/admin/notify', {
        method: 'POST',
        body: JSON.stringify({
          enabled: $('#notify-enabled').checked,
          server: $('#notify-server').value.trim(),
          topic: $('#notify-topic').value.trim(),
          token: $('#notify-token').value.trim(),
          minutes: Number($('#notify-minutes').value),
        }),
      });
      $('#notify-server').value = cfg.server || '';
      $('#notify-minutes').value = cfg.minutes || 20;
      msg(out, '已保存', 'ok');
    } catch (err) {
      msg(out, err.message, 'error');
    }
  });

  /* ---------------- 修改密码 ---------------- */

  $('#pass-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const out = $('#pass-msg');
    try {
      await api('/api/admin/password', {
        method: 'POST',
        body: JSON.stringify({ old: $('#pass-old').value, new: $('#pass-new').value }),
      });
      $('#pass-form').reset();
      msg(out, '密码已更新', 'ok');
    } catch (err) {
      msg(out, err.message, 'error');
    }
  });

  boot();
})();
