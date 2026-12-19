(() => {
  'use strict';

  const R = 36;                    // 环形半径
  const CIRC = 2 * Math.PI * R;    // 环形周长
  const POLL_STATE = 3000;         // 状态刷新间隔
  const POLL_HISTORY = 15000;      // 历史曲线刷新间隔

  const cards = new Map();         // id -> 卡片引用
  const $ = (sel, root = document) => root.querySelector(sel);

  const els = {
    nodes: $('#nodes'),
    empty: $('#empty'),
    pill: $('#conn-pill'),
    connText: $('#conn-text'),
    ovOnline: $('#ov-online'),
    ovTotal: $('#ov-total'),
    ovCount: $('#ov-count'),
    ovAlerts: $('#ov-alerts'),
  };

  // 30 分钟平均使用率超过该阈值时在在线节点统计卡中提示
  const LOAD_ALERT_THRESHOLD = 85;
  const LOAD_METRICS = [
    { key: 'cpu', label: '处理器', icon: '<rect x="5" y="5" width="14" height="14" rx="2"/><path d="M9 9h6v6H9zM9 2v3m6-3v3M9 19v3m6-3v3M2 9h3m-3 6h3m14-6h3m-3 6h3"/>' },
    { key: 'mem', label: '内存', icon: '<path d="M2 6h20v11H2zM6 10v3m4-3v3m4-3v3m4-3v3M5 17v2m5-2v2m4-2v2m5-2v2"/>' },
    { key: 'disk', label: '磁盘', icon: '<rect x="2" y="12" width="20" height="8" rx="2"/><path d="M2 14l3-9q.3-1 2-1h10q1.7 0 2 1l3 9M6 16h.01M10 16h.01"/>' },
  ];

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

  const pct = (v) => Math.max(0, Math.min(100, Math.round(Number(v) || 0)));

  // 首页卡片直接复用详情页的 6 小时 处理器/内存图
  const HOME_RANGE = '6h';
  const HOME_RANGE_SEC = 21600;

  /* ---------------- 卡片骨架 ---------------- */

  function gaugeHtml(k, label) {
    return `
      <div class="gauge" data-k="${k}">
        <svg viewBox="0 0 88 88" aria-hidden="true">
          <circle class="track" cx="44" cy="44" r="${R}"></circle>
          <circle class="bar" cx="44" cy="44" r="${R}"
                  stroke-dasharray="${CIRC.toFixed(1)}" stroke-dashoffset="${CIRC.toFixed(1)}"></circle>
        </svg>
        <div class="gauge__val">0<span>%</span></div>
        <div class="gauge__label">${label}</div>
      </div>`;
  }

  function createCard(id) {
    const el = document.createElement('article');
    el.className = 'card card--link';
    el.dataset.id = id;
    el.tabIndex = 0;
    el.setAttribute('role', 'link');
    el.innerHTML = `
      <div class="card__head">
        <span class="dot"></span>
        <div class="card__title">
          <h2 class="card__name"></h2>
          <p class="card__sub"></p>
        </div>
        <span class="card__chev" aria-hidden="true">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor"
               stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M9 6l6 6-6 6"/></svg>
        </span>
      </div>
      <div class="chip-row"></div>
      <div class="gauges">
        ${gaugeHtml('cpu', '处理器')}
        ${gaugeHtml('mem', '内存')}
        ${gaugeHtml('disk', '磁盘')}
      </div>
      <div class="chart">
        <canvas role="img" aria-label="近 6 小时 处理器与内存历史曲线"></canvas>
        <div class="chart__legend">
          <span><i class="legend-dot" style="background:var(--md-sys-color-primary)"></i>处理器</span>
          <span><i class="legend-dot" style="background:var(--md-sys-color-tertiary)"></i>内存</span>
        </div>
      </div>
      <div class="io-grid">
        <div class="io"><span class="io__label">网络下行</span><span class="io__val" data-k="rx">–</span></div>
        <div class="io"><span class="io__label">网络上行</span><span class="io__val" data-k="tx">–</span></div>
        <div class="io"><span class="io__label">磁盘读取</span><span class="io__val" data-k="ior">–</span></div>
        <div class="io"><span class="io__label">磁盘写入</span><span class="io__val" data-k="iow">–</span></div>
      </div>`;

    const refs = {
      el,
      name: $('.card__name', el),
      sub: $('.card__sub', el),
      chips: $('.chip-row', el),
      canvas: $('canvas', el),
      gauges: {},
      ios: {},
      pts: [],
      historyNow: 0,
      historyLoaded: false,
      interval: 5,
    };
    for (const g of el.querySelectorAll('.gauge')) {
      refs.gauges[g.dataset.k] = {
        box: g,
        bar: $('.bar', g),
        val: $('.gauge__val', g),
      };
    }
    for (const v of el.querySelectorAll('.io__val')) refs.ios[v.dataset.k] = v;

    const openDetail = () => {
      window.location.href = `/node?id=${encodeURIComponent(id)}`;
    };
    el.addEventListener('click', openDetail);
    el.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ' ') {
        e.preventDefault();
        openDetail();
      }
    });

    els.nodes.appendChild(el);
    return refs;
  }

  /* ---------------- 卡片更新 ---------------- */

  function setGauge(ref, key, value) {
    const g = ref.gauges[key];
    if (!g) return;
    const p = pct(value);
    g.bar.style.strokeDashoffset = (CIRC * (1 - p / 100)).toFixed(1);
    g.val.innerHTML = `${p}<span>%</span>`;
    if (key === 'cpu') g.box.classList.toggle('is-hot', p >= 85);
    g.box.setAttribute('aria-label', `${g.box.querySelector('.gauge__label').textContent} ${p}%`);
  }

  function escapeHtml(s) {
    return String(s ?? '').replace(/[&<>"']/g, (c) => (
      { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
    ));
  }

  function chip(text, cls = '') {
    return `<span class="chip ${cls}">${escapeHtml(text)}</span>`;
  }

  function updateCard(ref, n) {
    const stale = Math.round(Date.now() / 1000 - (n.last_seen || 0));
    const hasData = !!n.time;
    ref.el.classList.toggle('is-offline', !n.online);

    ref.name.textContent = n.name || n.id;
    ref.el.setAttribute('aria-label', `${n.name || n.id} 详情`);
    ref.sub.textContent = hasData
      ? [n.host?.os, n.host?.kernel, n.host?.arch].filter(Boolean).join(' · ')
      : '已注册，等待 agent 首次上报';

    const chips = [chip(`节点 ${n.id}`)];
    if (!hasData) {
      chips.push(chip('尚未接入', 'chip--warn'));
    } else if (n.online) {
      chips.push(chip(`运行 ${fmtUptime(n.uptime)}`));
      chips.push(chip(`负载 ${(n.cpu?.load1 ?? 0).toFixed(2)}`));
      if (n.temp > 0) {
        const sensor = n.temp_sensor ? ` · ${n.temp_sensor}` : '';
        chips.push(chip(`温度 ${n.temp.toFixed(0)}°C${sensor}`));
      }
      chips.push(chip(`${n.cpu?.cores || 0} 核`));
      if (n.host?.name && n.host.name !== n.id) chips.push(chip(`主机 ${n.host.name}`));
    } else {
      chips.push(chip(`离线 · ${fmtAgo(stale)}前上报`, 'chip--warn'));
      chips.push(chip(`最后负载 ${(n.cpu?.load1 ?? 0).toFixed(2)}`));
    }
    if (hasData && n.traffic) {
      const t = n.traffic;
      if (t.rx_today || t.tx_today) {
        chips.push(chip(`今日 ↓${fmtBytes(t.rx_today)} ↑${fmtBytes(t.tx_today)}`));
      }
      if (t.rx_month || t.tx_month) {
        chips.push(chip(`本月 ↓${fmtBytes(t.rx_month)} ↑${fmtBytes(t.tx_month)}`));
      }
    }
    ref.chips.innerHTML = chips.join('');

    setGauge(ref, 'cpu', n.cpu?.percent);
    setGauge(ref, 'mem', n.mem?.percent);
    setGauge(ref, 'disk', n.disk?.percent);

    ref.ios.rx.textContent = fmtRate(n.net?.rx_rate);
    ref.ios.tx.textContent = fmtRate(n.net?.tx_rate);
    ref.ios.ior.textContent = fmtRate(n.io?.read_rate);
    ref.ios.iow.textContent = fmtRate(n.io?.write_rate);

    // 曲线数据由历史接口单独更新，状态轮询只需处理采样间隔变化。
    const interval = Number(n.interval) || 5;
    if (ref.interval !== interval) {
      ref.interval = interval;
      renderCardChart(ref);
    }
  }

  /* ---------------- 曲线绘制 ---------------- */

  function renderCardChart(ref) {
    if (!ref.historyLoaded) return;
    ProbeChart.drawCpuMem(ref.canvas, ref.pts, {
      range: HOME_RANGE,
      rangeSec: HOME_RANGE_SEC,
      now: ref.historyNow,
      interval: ref.interval,
    });
  }

  /* ---------------- 总览 ---------------- */

  $('#ov-rule').textContent = `近 30 分钟平均使用率超过 ${LOAD_ALERT_THRESHOLD}%`;
  const metricGroups = LOAD_METRICS.map(({ key, label, icon }) => {
    const group = document.createElement('section');
    group.className = 'metric';
    group.dataset.k = key;
    group.innerHTML = `
      <h3 class="metric__head">
        <span class="metric__icon"><svg aria-hidden="true" viewBox="0 0 24 24">${icon}</svg></span>
        ${label}
        <span class="metric__status"></span>
      </h3>
      <ul class="metric__nodes"></ul>
      <div class="metric__peak">最高均值 <span class="metric__bar"><i></i></span><span class="metric__value"></span></div>`;
    els.ovAlerts.appendChild(group);
    return {
      key, group,
      status: $('.metric__status', group),
      nodes: $('.metric__nodes', group),
      peak: $('.metric__peak', group),
      bar: $('.metric__bar i', group),
      value: $('.metric__value', group),
    };
  });

  function updateOverview(list) {
    const total = list.length;
    const online = list.filter((n) => n.online).length;
    els.ovOnline.textContent = online;
    els.ovTotal.textContent = total;

    const affected = new Set();
    // 主控在采样窗口内无记录时会返回全零的 avg30。
    const sampled = list.filter(({ avg30 }) => avg30 && (avg30.cpu || avg30.mem || avg30.disk));
    for (const g of metricGroups) {
      let peak = null;
      let peakName = '';
      let count = 0;
      for (const n of sampled) {
        const avg = Number(n.avg30[g.key]);
        if (!Number.isFinite(avg)) continue;
        if (peak === null || avg > peak) {
          peak = avg;
          peakName = n.name || n.id;
        }
        if (avg <= LOAD_ALERT_THRESHOLD) continue;
        affected.add(n.id);
        // 复用已有行，轮询时保持列表滚动位置。
        let row = g.nodes.children[count];
        count++;
        if (!row) {
          row = document.createElement('li');
          row.innerHTML = '<span></span><span class="metric__value"></span>';
          g.nodes.appendChild(row);
        }
        row.firstElementChild.textContent = n.name || n.id;
        // 避免刚超阈值的读数四舍五入后看起来没有触发告警。
        const rounded = avg.toFixed(1);
        row.lastElementChild.textContent = Number(rounded) > LOAD_ALERT_THRESHOLD
          ? `${rounded}%` : `>${LOAD_ALERT_THRESHOLD}%`;
      }
      while (g.nodes.childElementCount > count) g.nodes.lastElementChild.remove();
      g.group.classList.toggle('is-hot', count > 0);
      g.status.textContent = count ? `${count} 台超限` : peakName || '暂无数据';
      g.status.title = count ? '' : peakName;
      g.nodes.hidden = !count;
      g.peak.hidden = count > 0;
      g.bar.style.width = `${pct(peak)}%`;
      g.value.textContent = peak !== null ? `${peak.toFixed(1)}%` : '–';
    }
    els.ovCount.classList.toggle('is-hot', affected.size > 0);
    els.ovCount.textContent = affected.size ? `${affected.size} 个节点告警`
      : sampled.length ? '暂无告警' : '暂无数据';
  }

  function updateEmpty() {
    const has = cards.size > 0;
    els.empty.hidden = has;
    els.nodes.hidden = !has;
  }

  function setConn(ok) {
    // 轮询时仅在状态变化时更新读屏提示。
    if (els.pill.classList.contains(ok ? 'is-live' : 'is-down')) return;
    els.pill.classList.toggle('is-live', ok);
    els.pill.classList.toggle('is-down', !ok);
    els.connText.textContent = ok ? '已连接' : '主控断线';
  }

  /* ---------------- 数据拉取 ---------------- */

  // 网络变慢时跳过重叠轮询，避免旧响应覆盖新状态。
  let statePending = false;
  async function pollState() {
    if (statePending) return;
    statePending = true;
    try {
      const r = await fetch('/api/state', { cache: 'no-store', signal: AbortSignal.timeout?.(12000) });
      if (!r.ok) throw new Error(r.status);
      const data = await r.json();
      setConn(true);
      render(data.nodes || []);
    } catch (_) {
      setConn(false);
    } finally {
      statePending = false;
    }
  }

  async function pollHistory(id) {
    const ref = cards.get(id);
    if (!ref || ref.historyPending) return;
    ref.historyPending = true;
    try {
      const r = await fetch(
        `/api/history?id=${encodeURIComponent(id)}&range=${HOME_RANGE}`,
        { cache: 'no-store', signal: AbortSignal.timeout?.(30000) },
      );
      if (!r.ok) return;
      const srvNow = Number(r.headers.get('X-Server-Now'));
      const pts = await r.json();
      if (cards.get(id) !== ref) return; // 同 ID 节点可能已删除并重建
      if (srvNow > 0) ref.historyNow = srvNow;
      ref.pts = Array.isArray(pts) ? pts : [];
      ref.historyLoaded = true;
      renderCardChart(ref);
    } catch (_) {
      /* 忽略单次失败 */
    } finally {
      ref.historyPending = false;
    }
  }

  function render(list) {
    const seen = new Set();
    for (const n of list) {
      seen.add(n.id);
      let ref = cards.get(n.id);
      if (!ref) {
        ref = createCard(n.id);
        cards.set(n.id, ref);
        pollHistory(n.id);
      }
      updateCard(ref, n);
    }
    for (const [id, ref] of [...cards]) {
      if (!seen.has(id)) {
        ref.el.remove();
        cards.delete(id);
      }
    }
    updateEmpty();
    updateOverview(list);
  }

  /* ---------------- 启动 ---------------- */

  const redrawAll = () => {
    for (const ref of cards.values()) renderCardChart(ref);
  };

  window.addEventListener('resize', redrawAll);

  // 主题切换后重绘曲线，避免画布沿用旧配色
  window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', redrawAll);


  pollState();
  setInterval(pollState, POLL_STATE);
  setInterval(pollHistoryAll, POLL_HISTORY);

  function pollHistoryAll() {
    for (const id of cards.keys()) pollHistory(id);
  }
})();
