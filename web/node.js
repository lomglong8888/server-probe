(() => {
  'use strict';

  const R = 36;
  const CIRC = 2 * Math.PI * R;
  const $ = (sel, root = document) => root.querySelector(sel);

  // 与服务端 handleHistory 的 range 参数及降采样点数保持一致
  const RANGE_SECONDS = {
    '1h': 3600,
    '6h': 21600,
    '24h': 86400,
    '7d': 604800,
    '30d': 2592000,
  };
  const nodeId = (new URLSearchParams(location.search).get('id') || '').trim();

  let currentRange = '1h';
  let historyPts = [];
  let historyRequest = null;
  let nodePending = false;
  let historyNow = 0;       // 服务端返回的时间轴右端（Unix 秒）
  let agentInterval = 5;    // 节点上报间隔（秒）
  let stopped = false;

  const els = {
    detail: $('#detail'),
    notFound: $('#not-found'),
    title: $('#node-title'),
    subtitle: $('#node-subtitle'),
    card: $('#current-card'),
    status: $('#node-status'),
    connection: $('#conn-pill'),
    connText: $('#conn-text'),
    cpuModel: $('#node-cpu'),
    os: $('#node-os'),
    chips: $('#node-chips'),
    mounts: $('#mount-list'),
    mountSummary: $('#mount-summary'),
    rangeTabs: $('#range-tabs'),
    historyEmpty: $('#history-empty'),
    historyNote: $('#history-note'),
    historyCharts: $('#history-charts'),
    chartMain: $('#chart-main'),
    chartDisk: $('#chart-disk'),
    chartTemp: $('#chart-temp'),
    chartNet: $('#chart-net'),
    trafficDays: $('#traffic-days'),
    trafficMonths: $('#traffic-months'),
  };

  const gauges = {};
  for (const g of document.querySelectorAll('.gauge')) {
    gauges[g.dataset.k] = { box: g, bar: $('.bar', g), val: $('.gauge__val', g), info: $('.gauge__info', g) };
  }

  const ios = {};
  for (const v of document.querySelectorAll('.io__val')) ios[v.dataset.k] = v;

  /* ---------------- 格式化 ---------------- */

  function fmtBytes(n) {
    n = Number(n) || 0;
    const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
    let i = 0;
    while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
    const d = n >= 100 ? 0 : n >= 10 ? 1 : 2;
    return n.toFixed(i === 0 ? 0 : d) + ' ' + units[i];
  }

  const fmtRate = (n) => fmtBytes(n) + '/s';
  const pct = (v) => Math.max(0, Math.min(100, Math.round(Number(v) || 0)));

  function fmtUptime(sec) {
    sec = Math.max(0, Number(sec) || 0);
    const d = Math.floor(sec / 86400);
    const h = Math.floor((sec % 86400) / 3600);
    const m = Math.floor((sec % 3600) / 60);
    if (d > 0) return `${d} 天 ${h} 小时`;
    if (h > 0) return `${h} 小时 ${m} 分`;
    return `${m} 分钟`;
  }

  function fmtAgo(sec) {
    sec = Math.max(0, Math.round(sec));
    if (sec < 60) return `${sec} 秒`;
    if (sec < 3600) return `${Math.floor(sec / 60)} 分钟`;
    return `${Math.floor(sec / 3600)} 小时`;
  }

  function escapeHtml(s) {
    return String(s ?? '').replace(/[&<>"']/g, (c) => (
      { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
    ));
  }

  function chip(text, cls = '') {
    return `<span class="chip ${cls}">${escapeHtml(text)}</span>`;
  }

  /* ---------------- 当前状态 ---------------- */

  function fmtCapacity(resource) {
    if (!resource?.total || resource.used == null) return '';
    const [used, unit] = fmtBytes(resource.used).split(' ');
    const total = fmtBytes(resource.total);
    return `${total.endsWith(' ' + unit) ? used : used + ' ' + unit} / ${total}`;
  }

  function setGauge(key, value, info) {
    const g = gauges[key];
    if (!g) return;
    const p = pct(value);
    g.bar.style.strokeDashoffset = (CIRC * (1 - p / 100)).toFixed(1);
    g.val.innerHTML = `${p}<span>%</span>`;
    if (key === 'cpu') g.box.classList.toggle('is-hot', p >= 85);
    g.info.textContent = info;
    g.box.setAttribute('aria-label', `${$('.gauge__label', g.box).textContent} ${p}% ${info}`.trim());
  }

  function renderMounts(mounts = []) {
    els.mountSummary.textContent = `磁盘分区 (${mounts.length})`;
    els.mounts.innerHTML = mounts.map((m) => {
      const p = pct(m.percent);
      return `
        <div class="mount">
          <span class="mount__name" title="${escapeHtml(m.path)}">${escapeHtml(m.path)}</span>
          <span class="mount__meta">${fmtBytes(m.used)} / ${fmtBytes(m.total)}</span>
          <span class="mount__fs">${escapeHtml(m.fs)}</span>
          <span class="mount__meta">${p}%</span>
          <span class="bar"><i class="${p >= 85 ? 'is-hot' : ''}" style="width:${p}%"></i></span>
        </div>`;
    }).join('') || '<div class="mount__fs">无可用分区</div>';
  }

  function updateNode(n) {
    const hasData = !!n.time;
    const stale = Math.round(Date.now() / 1000 - (n.last_seen || 0));
    const name = n.name || n.id;

    const iv = Number(n.interval) || 5;
    if (iv !== agentInterval) {
      agentInterval = iv;
      if (historyPts.length) renderCharts();
    }

    document.title = `${name} · Server Probe`;
    els.title.textContent = name;
    els.title.title = name;
    els.subtitle.textContent = `${n.id} · ${hasData ? [n.host?.os, n.host?.kernel, n.host?.arch].filter(Boolean).join(' · ') : '等待首次上报'}`;
    els.subtitle.title = els.subtitle.textContent;
    const status = !hasData ? '待接入' : n.online ? '在线' : '离线';
    if (els.status.textContent !== status) els.status.textContent = status;
    els.cpuModel.textContent = n.cpu?.model || '';
    els.cpuModel.hidden = !hasData || !n.cpu?.model;
    els.os.textContent = hasData
      ? [n.host?.os, n.host?.kernel, n.host?.arch].filter(Boolean).join(' · ')
      : '已注册，等待 agent 首次上报';
    els.card.classList.toggle('is-offline', !n.online);

    const chips = [];
    if (hasData && n.online) {
      chips.push(chip(`运行 ${fmtUptime(n.uptime)}`));
      chips.push(chip(`负载 ${(n.cpu?.load1 ?? 0).toFixed(2)}`));
      if (n.temp > 0) {
        const sensor = n.temp_sensor ? ` · ${n.temp_sensor}` : '';
        chips.push(chip(`温度 ${n.temp.toFixed(0)}°C${sensor}`));
      }
      if (n.host?.name && n.host.name !== n.id) chips.push(chip(`主机 ${n.host.name}`));
    } else if (hasData) {
      chips.push(chip(`${fmtAgo(stale)}前上报`, 'chip--warn'));
      chips.push(chip(`最后负载 ${(n.cpu?.load1 ?? 0).toFixed(2)}`));
    }
    if (hasData && n.mem?.swap_total != null) {
      const swap = fmtCapacity({ used: n.mem.swap_used, total: n.mem.swap_total });
      if (swap) chips.push(chip(`Swap 已用 ${swap}`));
      else if (n.mem.swap_total === 0) chips.push(chip('Swap 未启用'));
    }
    if (hasData && n.traffic) {
      const t = n.traffic;
      if (t.rx_today || t.tx_today) chips.push(chip(`今日 ↓${fmtBytes(t.rx_today)} ↑${fmtBytes(t.tx_today)}`));
      if (t.rx_month || t.tx_month) chips.push(chip(`本月 ↓${fmtBytes(t.rx_month)} ↑${fmtBytes(t.tx_month)}`));
      if (t.rx_total || t.tx_total) chips.push(chip(`累计 ↓${fmtBytes(t.rx_total)} ↑${fmtBytes(t.tx_total)}`));
    }
    els.chips.hidden = !chips.length;
    els.chips.innerHTML = chips.join('');

    setGauge('cpu', n.cpu?.percent, n.cpu?.cores ? `${n.cpu.cores} 核` : '');
    setGauge('mem', n.mem?.percent, fmtCapacity(n.mem));
    setGauge('disk', n.disk?.percent, fmtCapacity(n.disk));
    renderMounts(n.disk?.mounts || []);

    ios.rx.textContent = fmtRate(n.net?.rx_rate);
    ios.tx.textContent = fmtRate(n.net?.tx_rate);
    ios.ior.textContent = fmtRate(n.io?.read_rate);
    ios.iow.textContent = fmtRate(n.io?.write_rate);
  }

  /* ---------------- 图表绘制 ---------------- */

  function renderCharts() {
    els.historyEmpty.hidden = true;
    els.historyCharts.hidden = false;

    const common = {
      range: currentRange,
      rangeSec: RANGE_SECONDS[currentRange] || 3600,
      now: historyNow,
      interval: agentInterval,
    };

    ProbeChart.drawCpuMem(els.chartMain, historyPts, common);

    ProbeChart.drawChart(els.chartDisk, historyPts, {
      ...common,
      yMax: 100,
      fmtY: (v) => Math.round(v) + '%',
      series: [{ key: 'disk', colorVar: '--md-sys-color-secondary', fill: true }],
    });

    // 早期采样没有记录温度，过滤掉 0 值，让缺失时段显示为灰色
    ProbeChart.drawTemp(els.chartTemp, historyPts.filter((p) => Number(p.temp) > 0), common);

    ProbeChart.drawChart(els.chartNet, historyPts, {
      ...common,
      yMax: 'auto',
      fmtY: (v) => fmtBytes(v),
      series: [
        { key: 'tx', colorVar: '--md-sys-color-tertiary', fill: false },
        { key: 'rx', colorVar: '--md-sys-color-primary', fill: true },
      ],
      dotSeries: { key: 'rx', colorVar: '--md-sys-color-primary' },
    });
  }

  /* ---------------- 每日 / 每月流量 ---------------- */

  function createTrafficChart(canvas, field, query) {
    const panel = canvas.closest('.traffic-panel');
    const readout = $('.traffic-readout', panel);
    const empty = $('.history-empty', panel);
    const daily = field === 'day';
    let points = [];
    let positions = [];
    let selected = -1;  // 默认跟随最新记录

    function draw() {
      if (!points.length) return;
      const index = selected < 0 ? points.length - 1 : selected;
      const point = points[index];
      const date = point[field];
      const rx = fmtBytes(point.rx);
      const tx = fmtBytes(point.tx);
      $('time', readout).textContent = date;
      $('[data-k="rx"]', readout).textContent = rx;
      $('[data-k="tx"]', readout).textContent = tx;
      canvas.setAttribute('aria-valuenow', index);
      canvas.setAttribute('aria-valuetext', `${date}，下行 ${rx}，上行 ${tx}`);

      // 横轴单位为自然日或自然月。单条记录居中显示，不补虚构的零值。
      const last = points[points.length - 1].t;
      positions = ProbeChart.drawChart(canvas, points, {
        now: last + (points.length === 1 ? 0.5 : 0),
        rangeSec: Math.max(1, last - points[0].t),
        interval: 1,
        selected: point,
        ticks: p => daily ? p.day.slice(5) : p.month,
        yMax: 'auto',
        fmtY: fmtBytes,
        series: [
          { key: 'rx', colorVar: '--md-sys-color-primary', fill: true },
          { key: 'tx', colorVar: '--md-sys-color-tertiary' },
        ],
      }) || [];
    }

    function select(i) {
      if (i === selected) return;
      selected = i;
      draw();
    }

    function pick(e) {
      if (!positions.length) return;
      const x = e.clientX - canvas.getBoundingClientRect().left;
      let nearest = 0;
      for (let i = 1; i < positions.length; i++) {
        if (Math.abs(x - positions[i]) < Math.abs(x - positions[nearest])) nearest = i;
      }
      select(nearest);
    }

    canvas.addEventListener('pointerdown', pick);
    canvas.addEventListener('pointermove', pick);
    canvas.addEventListener('pointerleave', e => { if (e.pointerType === 'mouse') select(-1); });
    canvas.addEventListener('blur', () => select(-1));
    canvas.addEventListener('keydown', e => {
      const last = points.length - 1;
      const current = selected < 0 ? last : selected;
      const keys = { Home: 0, End: last, ArrowLeft: current - 1, ArrowDown: current - 1,
        ArrowRight: current + 1, ArrowUp: current + 1 };
      if (!Object.hasOwn(keys, e.key)) return;
      e.preventDefault();
      select(Math.max(0, Math.min(last, keys[e.key])));
    });

    let pending = false;
    async function load() {
      if (stopped || pending) return;
      pending = true;
      try {
        const r = await fetch(`/api/traffic?id=${encodeURIComponent(nodeId)}&${query}`, { cache: 'no-store', signal: AbortSignal.timeout?.(30000) });
        if (!r.ok) throw new Error(r.status);
        const list = await r.json();
        const previous = points[selected]?.[field];
        points = list.map(p => {
          const [year, month, day] = p[field].split('-').map(Number);
          const t = daily ? Date.UTC(year, month - 1, day) / 86400000 : year * 12 + month;
          return { ...p, t };
        });
        selected = points.findIndex(p => p[field] === previous);
        canvas.hidden = readout.hidden = !points.length;
        empty.hidden = !!points.length;
        empty.textContent = '暂无流量记录';
        if (!points.length) return;
        canvas.setAttribute('aria-valuemax', points.length - 1);
        draw();
      } catch (_) {
        if (!points.length) empty.textContent = '流量记录加载失败';
      } finally {
        pending = false;
      }
    }
    return { load, draw };
  }

  const dailyChart = createTrafficChart(els.trafficDays, 'day', 'days=30');
  const monthlyChart = createTrafficChart(els.trafficMonths, 'month', 'months=12');

  function redrawAll() {
    renderCharts();
    dailyChart.draw();
    monthlyChart.draw();
  }

  /* ---------------- 数据拉取 ---------------- */

  function showNotFound() {
    stopped = true;
    historyRequest?.abort();
    els.detail.hidden = true;
    els.notFound.hidden = false;
    els.title.textContent = '服务器不存在';
    els.subtitle.textContent = nodeId ? `节点 ${nodeId} 未注册` : '缺少节点 ID';
  }

  function setConnection(connected) {
    els.connection.classList.toggle('is-live', connected);
    els.connection.classList.toggle('is-down', !connected);
    const label = connected ? '已连接' : '主控断线';
    if (els.connText.textContent !== label) els.connText.textContent = label;
  }

  async function loadNode() {
    if (stopped || nodePending) return;
    nodePending = true;
    try {
      const r = await fetch(`/api/node?id=${encodeURIComponent(nodeId)}`, { cache: 'no-store', signal: AbortSignal.timeout?.(12000) });
      if (r.status === 404) {
        showNotFound();
        return;
      }
      if (!r.ok) throw new Error(r.status);
      const n = await r.json();
      updateNode(n);
      els.status.parentElement.hidden = false;
      setConnection(true);
    } catch (_) {
      setConnection(false);
    } finally {
      nodePending = false;
    }
  }

  async function loadHistory(showLoading = false) {
    // 定时刷新等待上次请求结束，手动切换范围则立即取消旧请求。
    if (stopped || (historyRequest && !showLoading)) return;
    historyRequest?.abort();
    const request = new AbortController();
    historyRequest = request;
    const timer = setTimeout(() => request.abort(), 30000);
    // 切换范围时保留旧图并轻微淡化，等新数据到达后一次性重绘，避免闪出空白
    if (showLoading) els.historyCharts.classList.add('is-loading');
    try {
      const r = await fetch(
        `/api/history?id=${encodeURIComponent(nodeId)}&range=${encodeURIComponent(currentRange)}`,
        { cache: 'no-store', signal: request.signal },
      );
      if (!r.ok) return;
      const srvNow = Number(r.headers.get('X-Server-Now'));
      const pts = await r.json();
      if (request.signal.aborted) return;
      if (srvNow > 0) historyNow = srvNow;
      historyPts = Array.isArray(pts) ? pts : [];
      els.historyNote.hidden = !historyPts.some(p => p.hourly);
      renderCharts();
    } catch (_) {
      /* 忽略单次失败 */
    } finally {
      clearTimeout(timer);
      if (request === historyRequest) {
        historyRequest = null;
        els.historyCharts.classList.remove('is-loading');
      }
    }
  }

  /* ---------------- 交互与启动 ---------------- */

  const rangeIndicator = $('.range-indicator', els.rangeTabs);
  const rangeButtons = els.rangeTabs.querySelectorAll('button');

  function positionIndicator(animate = false) {
    const selected = $('.is-selected', els.rangeTabs).getBoundingClientRect();
    const left = selected.left - els.rangeTabs.getBoundingClientRect().left;
    rangeIndicator.classList.toggle('is-moving', animate);
    rangeIndicator.style.width = selected.width + 'px';
    rangeIndicator.style.transform = 'translateX(' + left + 'px)';
  }

  els.rangeTabs.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-range]');
    if (!btn || btn.dataset.range === currentRange) return;
    currentRange = btn.dataset.range;
    for (const b of rangeButtons) {
      b.classList.toggle('is-selected', b === btn);
      b.setAttribute('aria-pressed', String(b === btn));
    }
    positionIndicator(true);
    loadHistory(true);
  });

  window.addEventListener('resize', redrawAll);
  window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', redrawAll);

  if (!nodeId) {
    showNotFound();
    return;
  }

  els.detail.hidden = false;
  positionIndicator();
  const rangeObserver = new ResizeObserver(() => positionIndicator());
  for (const button of rangeButtons) rangeObserver.observe(button, { box: 'border-box' });
  loadNode();
  loadHistory();
  dailyChart.load();
  monthlyChart.load();
  setInterval(loadNode, 3000);
  setInterval(loadHistory, 15000);
  setInterval(dailyChart.load, 60000);
  setInterval(monthlyChart.load, 60000);
})();
