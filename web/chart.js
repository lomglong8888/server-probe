(() => {
  'use strict';

  // 与服务端 handleHistory 降采样点数保持一致
  const HISTORY_MAX_POINTS = 480;

  function token(name) {
    return getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  }

  function hexRgba(hex, a) {
    const m = /^#?([a-f\d]{2})([a-f\d]{2})([a-f\d]{2})$/i.exec((hex || '').trim());
    if (!m) return `rgba(128,128,128,${a})`;
    const [r, g, b] = [1, 2, 3].map((i) => parseInt(m[i], 16));
    return `rgba(${r},${g},${b},${a})`;
  }

  function niceMax(v) {
    if (v <= 0) return 1;
    const exp = Math.floor(Math.log10(v));
    const base = Math.pow(10, exp);
    const n = v / base;
    const step = n <= 1 ? 1 : n <= 2 ? 2 : n <= 5 ? 5 : 10;
    return step * base;
  }

  function fmtAxisTime(ts, range) {
    const d = new Date(ts * 1000);
    const p = (x) => String(x).padStart(2, '0');
    if (range === '1h' || range === '6h' || range === '24h') {
      return `${p(d.getHours())}:${p(d.getMinutes())}`;
    }
    return `${p(d.getMonth() + 1)}-${p(d.getDate())}`;
  }

  // 详情页与首页卡片共用的历史曲线绘制：固定时间轴、缺失时段置灰、不跨缺口连线
  function drawChart(canvas, pts, cfg) {
    const w = canvas.clientWidth;
    const h = canvas.clientHeight;
    if (!w || !h) return;

    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    const pw = Math.round(w * dpr);
    const ph = Math.round(h * dpr);
    if (canvas.width !== pw || canvas.height !== ph) {
      canvas.width = pw;
      canvas.height = ph;
    }
    const ctx = canvas.getContext('2d');
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, w, h);
    pts = Array.isArray(pts) ? pts : [];
    const hasPoints = pts.length > 0;

    const padL = cfg.ticks ? 54 : 46, padR = 10, padT = 10, padB = 22;
    const plotW = Math.max(10, w - padL - padR);
    const plotH = Math.max(10, h - padT - padB);

    // 横轴固定为所选时间范围；没有采样点的时间段用灰色表示，不做连线补全
    const rangeSec = cfg.rangeSec || 3600;
    const lastT = hasPoints ? pts[pts.length - 1].t : 0;
    const anchorNow = Number(cfg.now) || Date.now() / 1000;
    const t1 = hasPoints ? Math.max(lastT, anchorNow) : anchorNow;
    const t0 = t1 - rangeSec;
    const span = Math.max(1, t1 - t0);
    const xOf = (t) => padL + ((t - t0) / span) * plotW;
    const clampX = (t) => Math.max(padL, Math.min(padL + plotW, xOf(t)));

    // 正常采样间隔（考虑服务端降采样的桶宽），超过 1.8 倍视为该时段未统计到数据
    const expected = Math.max(Number(cfg.interval) || 5, rangeSec / HISTORY_MAX_POINTS);
    // 同一条曲线可包含小时均值与近期采样。只在涉及汇总点时放宽间距。
    const gapLimit = (a, b) => Math.max(expected, a?.hourly || b?.hourly ? 3600 : 0) * 1.8;

    // 按时间间隔切分连续片段，缺口处不连成一条线
    const segments = [];
    const gaps = [];
    if (hasPoints) {
      let seg = [pts[0]];
      for (let i = 1; i < pts.length; i++) {
        if (pts[i].t - pts[i - 1].t > gapLimit(pts[i - 1], pts[i])) {
          segments.push(seg);
          seg = [pts[i]];
          gaps.push([pts[i - 1].t, pts[i].t]);
        } else {
          seg.push(pts[i]);
        }
      }
      segments.push(seg);

      // 范围起点到首点、末点到范围终点之间的缺失区间
      if (pts[0].t - t0 > gapLimit(pts[0])) gaps.push([t0, pts[0].t]);
      if (t1 - lastT > gapLimit(pts[pts.length - 1])) gaps.push([lastT, t1]);
    } else {
      gaps.push([t0, t1]);
    }

    let maxV = cfg.yMax;
    if (maxV === 'auto') {
      let m = 0;
      for (const p of pts) {
        for (const s of cfg.series) m = Math.max(m, Number(p[s.key]) || 0);
      }
      maxV = niceMax(m);
    }
    const yOf = (v) => padT + plotH - (Math.max(0, Math.min(maxV, Number(v) || 0)) / maxV) * plotH;

    // 未统计到数据的时间段置灰
    ctx.fillStyle = hexRgba(token('--md-sys-color-outline-variant'), 0.32);
    for (const [a, b] of gaps) {
      const x1 = clampX(a);
      const x2 = clampX(b);
      if (x2 > x1) ctx.fillRect(x1, padT, x2 - x1, plotH);
    }

    // 网格与 Y 轴刻度
    ctx.strokeStyle = hexRgba(token('--md-sys-color-outline-variant'), 0.5);
    ctx.lineWidth = 1;
    ctx.fillStyle = hexRgba(token('--md-sys-color-on-surface-variant'), 0.85);
    ctx.font = '10px ' + (token('--md-sys-typescale-font') || 'system-ui, sans-serif');
    ctx.textAlign = 'right';
    ctx.textBaseline = 'middle';
    for (let i = 0; i <= 4; i++) {
      const ratio = i / 4;
      const y = Math.round(padT + plotH * ratio) + 0.5;
      ctx.beginPath();
      ctx.moveTo(padL, y);
      ctx.lineTo(padL + plotW, y);
      ctx.stroke();
      ctx.fillText(cfg.fmtY(maxV * (1 - ratio)), padL - 6, y);
    }

    // X 轴时间刻度
    ctx.textAlign = 'center';
    ctx.textBaseline = 'top';
    if (cfg.ticks) {
      // 流量只在有记录的日期标注刻度，窄屏优先保留首末日期。
      let previous = -Infinity;
      for (const p of pts) {
        const x = Math.min(w - 24, Math.max(padL + 20, xOf(p.t)));
        if (p !== pts[pts.length - 1] && (x - previous < 64 || w - 24 - x < 64)) continue;
        ctx.fillText(cfg.ticks(p), x, padT + plotH + 6);
        previous = x;
      }
    } else {
      ctx.fillText(fmtAxisTime(t0, cfg.range), padL + 16, padT + plotH + 6);
      ctx.fillText(fmtAxisTime(t0 + span / 2, cfg.range), padL + plotW / 2, padT + plotH + 6);
      ctx.fillText(fmtAxisTime(t1, cfg.range), padL + plotW - 16, padT + plotH + 6);
    }

    if (!hasPoints) {
      ctx.fillStyle = hexRgba(token('--md-sys-color-on-surface-variant'), 0.75);
      ctx.font = '12px ' + (token('--md-sys-typescale-font') || 'system-ui, sans-serif');
      ctx.textAlign = 'center';
      ctx.textBaseline = 'middle';
      ctx.fillText('该时间段暂无历史采样数据', padL + plotW / 2, padT + plotH / 2);
      return;
    }

    // 曲线：只绘制有数据的连续片段
    for (const s of cfg.series) {
      const color = token(s.colorVar);
      for (const part of segments) {
        if (part.length >= 2) {
          let top = padT + plotH;
          ctx.beginPath();
          part.forEach((p, i) => {
            const x = clampX(p.t);
            const y = yOf(p[s.key]);
            top = Math.min(top, y);
            if (i) ctx.lineTo(x, y); else ctx.moveTo(x, y);
          });
          ctx.strokeStyle = color;
          ctx.lineWidth = 2;
          ctx.lineJoin = 'round';
          ctx.lineCap = 'round';
          const dashed = s.colorVar === '--md-sys-color-tertiary';
          if (dashed) ctx.setLineDash([6, 5]);
          ctx.stroke();
          if (dashed) ctx.setLineDash([]);

          if (s.fill && top < padT + plotH) {
            // 从该段曲线的峰值开始渐变，低占用率也能保留色带。
            const grad = ctx.createLinearGradient(0, top, 0, padT + plotH);
            grad.addColorStop(0, hexRgba(color, 0.28));
            grad.addColorStop(1, hexRgba(color, 0));
            ctx.lineTo(clampX(part[part.length - 1].t), padT + plotH);
            ctx.lineTo(clampX(part[0].t), padT + plotH);
            ctx.closePath();
            ctx.fillStyle = grad;
            ctx.fill();
          }
        } else {
          // 连续片段只有一个采样点时画一个点
          const p = part[0];
          ctx.beginPath();
          ctx.arc(clampX(p.t), yOf(p[s.key]), 2.2, 0, Math.PI * 2);
          ctx.fillStyle = color;
          ctx.fill();
        }
      }
    }

    if (cfg.selected) {
      const x = xOf(cfg.selected.t);
      ctx.beginPath();
      ctx.moveTo(x, padT);
      ctx.lineTo(x, padT + plotH);
      ctx.strokeStyle = token('--md-sys-color-outline');
      ctx.lineWidth = 1;
      ctx.setLineDash([3, 4]);
      ctx.stroke();
      ctx.setLineDash([]);
      for (const s of cfg.series) {
        ctx.fillStyle = token(s.colorVar);
        for (const p of pts) {
          ctx.beginPath();
          ctx.arc(xOf(p.t), yOf(p[s.key]), p === cfg.selected ? 4 : 2.3, 0, Math.PI * 2);
          ctx.fill();
        }
      }
      return pts.map(p => xOf(p.t));
    }

    // 末点
    const dotSeries = cfg.dotSeries || cfg.series[0];
    ctx.beginPath();
    ctx.arc(clampX(lastT), yOf(pts[pts.length - 1][dotSeries.key]), 2.8, 0, Math.PI * 2);
    ctx.fillStyle = token(dotSeries.colorVar);
    ctx.fill();
  }

  // CPU / 内存历史图（详情页主图与首页卡片共用同一配置）
  function drawCpuMem(canvas, pts, { range, rangeSec, now, interval }) {
    drawChart(canvas, pts, {
      range,
      rangeSec,
      now,
      interval,
      yMax: 100,
      fmtY: (v) => Math.round(v) + '%',
      series: [
        { key: 'mem', colorVar: '--md-sys-color-tertiary', fill: false },
        { key: 'cpu', colorVar: '--md-sys-color-primary', fill: true },
      ],
      dotSeries: { key: 'cpu', colorVar: '--md-sys-color-primary' },
    });
  }

  // 温度历史图：只绘制详情页，纵轴按最高温度自动取整
  function drawTemp(canvas, pts, { range, rangeSec, now, interval }) {
    drawChart(canvas, pts, {
      range,
      rangeSec,
      now,
      interval,
      yMax: 'auto',
      fmtY: (v) => Math.round(v) + '°',
      series: [{ key: 'temp', colorVar: '--md-sys-color-primary', fill: true }],
    });
  }

  window.ProbeChart = { drawChart, drawCpuMem, drawTemp };
})();
