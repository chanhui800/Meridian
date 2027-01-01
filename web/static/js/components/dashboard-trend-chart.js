// Dual-layer Canvas trend chart component for Meridian Dashboard.
// Zero external dependencies, CSP-safe, theme-aware, uniform monotone line/area
// rendering across speed, requests, and billable traffic tabs.
(function (global) {
  'use strict';

  const BINARY_UNITS = ['B', 'KB', 'MB', 'GB', 'TB', 'PB', 'EB'];
  const BINARY_NICE_STEPS = [1, 2, 5, 10, 20, 25, 50, 100, 200, 250, 500, 1024];
  const DECIMAL_NICE_STEPS = [1, 2, 5, 10];
  const TOOLTIP_MAX_SITES = 6;

  function pad2(n) {
    return String(n).padStart(2, '0');
  }

  function escapeHTML(str) {
    return String(str == null ? '' : str)
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  function formatCleanNumber(value, decimals) {
    const fixed = value.toFixed(decimals);
    return decimals > 0 ? fixed.replace(/\.0+$/, '').replace(/(\.\d*?[1-9])0+$/, '$1') : fixed;
  }

  function formatBinaryValue(bytes, suffix) {
    const raw = Number(bytes);
    const val = Number.isFinite(raw) && raw > 0 ? raw : 0;
    const unitSuffix = suffix || '';
    if (val === 0) return `0 B${unitSuffix}`;
    const idx = Math.max(0, Math.min(BINARY_UNITS.length - 1, Math.floor(Math.log(val) / Math.log(1024))));
    const scaled = val / Math.pow(1024, idx);
    const decimals = idx === 0 ? 0 : (scaled >= 100 ? 0 : (scaled >= 10 ? 1 : 2));
    return `${formatCleanNumber(scaled, decimals)} ${BINARY_UNITS[idx]}${unitSuffix}`;
  }

  function formatCountAxis(value) {
    const raw = Math.max(0, Math.round(Number(value) || 0));
    if (raw >= 1000000) return `${formatCleanNumber(raw / 1000000, 1)}M`;
    if (raw >= 10000) return `${formatCleanNumber(raw / 1000, 1)}K`;
    return raw.toLocaleString();
  }

  function formatAxisValue(value, metric) {
    if (metric === 'speed') return formatBinaryValue(value, '/s');
    if (metric === 'traffic') return formatBinaryValue(value, '');
    return formatCountAxis(value);
  }

  function formatDetailedValue(value, metric) {
    if (metric === 'speed') return formatBinaryValue(value, '/s');
    if (metric === 'traffic') return formatBinaryValue(value, '');
    return `${Math.max(0, Math.round(Number(value) || 0)).toLocaleString()} 次`;
  }

  // Binary 1024-based nice scaling for speed/traffic; exact integer scaling for requests.
  function computeScale(maxValue, metric) {
    const rawMax = Math.max(0, Number(maxValue) || 0);
    if (metric === 'requests') {
      if (rawMax <= 0) return { max: 4, step: 1, ticks: 4 };
      const targetMax = rawMax * 1.12;
      const targetTicks = 4;
      const roughStep = Math.max(1, targetMax / targetTicks);
      const power = Math.pow(10, Math.floor(Math.log10(roughStep)));
      let step = power;
      for (const mult of DECIMAL_NICE_STEPS) {
        const candidate = mult * power;
        if (candidate >= roughStep) {
          step = candidate;
          break;
        }
      }
      step = Math.max(1, Math.round(step));
      let ticks = Math.max(4, Math.ceil(targetMax / step));
      if (ticks > 6) {
        step *= 2;
        ticks = Math.max(4, Math.ceil(targetMax / step));
      }
      return { max: step * ticks, step, ticks };
    }

    // Binary scale (1024-aligned steps) for speed & traffic
    if (rawMax <= 0) {
      return { max: 4 * 1024, step: 1024, ticks: 4 };
    }
    const targetMax = rawMax * 1.12;
    const desiredTicks = 4;
    const roughStep = targetMax / desiredTicks;
    const unitIndex = Math.max(
      0,
      Math.min(BINARY_UNITS.length - 1, Math.floor(Math.log(Math.max(1, roughStep)) / Math.log(1024))),
    );
    const unitBase = Math.pow(1024, unitIndex);
    const normalizedStep = roughStep / unitBase;
    let niceMult = BINARY_NICE_STEPS[BINARY_NICE_STEPS.length - 1];
    for (const candidate of BINARY_NICE_STEPS) {
      if (candidate >= normalizedStep) {
        niceMult = candidate;
        break;
      }
    }
    let step = niceMult * unitBase;
    let ticks = Math.max(4, Math.ceil(targetMax / step));
    if (ticks > 5) {
      // Bump to next binary step to keep 4-5 crisp ticks
      const nextIdx = BINARY_NICE_STEPS.indexOf(niceMult) + 1;
      if (nextIdx > 0 && nextIdx < BINARY_NICE_STEPS.length) {
        step = BINARY_NICE_STEPS[nextIdx] * unitBase;
      } else {
        step = step * 2;
      }
      ticks = Math.max(4, Math.ceil(targetMax / step));
    }
    return { max: step * ticks, step, ticks };
  }

  // Fritsch-Carlson monotone cubic Hermite spline control points.
  // Never overshoots above peaks or dips below zero.
  function monotoneControls(points) {
    const n = points.length;
    if (n < 2) return [];
    const dx = new Array(n - 1);
    const dy = new Array(n - 1);
    const m = new Array(n - 1);
    for (let i = 0; i < n - 1; i++) {
      dx[i] = points[i + 1].x - points[i].x;
      dy[i] = points[i + 1].y - points[i].y;
      m[i] = dx[i] > 0 ? dy[i] / dx[i] : 0;
    }
    const tangents = new Array(n);
    tangents[0] = m[0];
    tangents[n - 1] = m[n - 2];
    for (let i = 1; i < n - 1; i++) {
      if (m[i - 1] * m[i] <= 0) {
        tangents[i] = 0;
      } else {
        const w1 = 2 * dx[i] + dx[i - 1];
        const w2 = dx[i] + 2 * dx[i - 1];
        tangents[i] = (w1 + w2) / (w1 / m[i - 1] + w2 / m[i]);
      }
    }
    for (let i = 0; i < n - 1; i++) {
      if (m[i] === 0) {
        tangents[i] = 0;
        tangents[i + 1] = 0;
      } else {
        const alpha = tangents[i] / m[i];
        const beta = tangents[i + 1] / m[i];
        const sq = alpha * alpha + beta * beta;
        if (sq > 9) {
          const tau = 3 / Math.sqrt(sq);
          tangents[i] = tau * alpha * m[i];
          tangents[i + 1] = tau * beta * m[i];
        }
      }
    }
    const controls = new Array(n - 1);
    for (let i = 0; i < n - 1; i++) {
      const h = dx[i] / 3;
      const minY = Math.min(points[i].y, points[i + 1].y);
      const maxY = Math.max(points[i].y, points[i + 1].y);
      const cp1y = Math.max(minY, Math.min(maxY, points[i].y + tangents[i] * h));
      const cp2y = Math.max(minY, Math.min(maxY, points[i + 1].y - tangents[i + 1] * h));
      controls[i] = {
        cp1x: points[i].x + h,
        cp1y,
        cp2x: points[i + 1].x - h,
        cp2y,
      };
    }
    return controls;
  }

  function splitContinuousSegments(canvasPoints) {
    const segments = [];
    let current = [];
    for (const pt of canvasPoints) {
      if (pt && Number.isFinite(pt.x) && Number.isFinite(pt.y)) {
        current.push(pt);
      } else if (current.length) {
        segments.push(current);
        current = [];
      }
    }
    if (current.length) segments.push(current);
    return segments;
  }

  function traceSegmentPath(ctx, segment) {
    if (!segment.length) return;
    ctx.moveTo(segment[0].x, segment[0].y);
    if (segment.length === 1) return;
    if (segment.length === 2) {
      ctx.lineTo(segment[1].x, segment[1].y);
      return;
    }
    const controls = monotoneControls(segment);
    for (let i = 0; i < segment.length - 1; i++) {
      const c = controls[i];
      ctx.bezierCurveTo(c.cp1x, c.cp1y, c.cp2x, c.cp2y, segment[i + 1].x, segment[i + 1].y);
    }
  }

  function timezoneParts(timestampMS) {
    const fn = typeof global.meridianTimezoneDate === 'function'
      ? global.meridianTimezoneDate
      : (typeof meridianTimezoneDate === 'function' ? meridianTimezoneDate : null);
    if (fn) {
      const d = fn(timestampMS);
      if (Number.isNaN(d.getTime())) return null;
      return {
        year: d.getUTCFullYear(),
        month: d.getUTCMonth() + 1,
        day: d.getUTCDate(),
        hours: d.getUTCHours(),
        minutes: d.getUTCMinutes(),
        seconds: d.getUTCSeconds(),
      };
    }
    const d = new Date(timestampMS);
    if (Number.isNaN(d.getTime())) return null;
    return {
      year: d.getFullYear(),
      month: d.getMonth() + 1,
      day: d.getDate(),
      hours: d.getHours(),
      minutes: d.getMinutes(),
      seconds: d.getSeconds(),
    };
  }

  function formatTickTime(timestampMS, range, spanMS) {
    const d = timezoneParts(timestampMS);
    if (!d) return '';
    const hhmm = `${pad2(d.hours)}:${pad2(d.minutes)}`;
    const mmdd = `${pad2(d.month)}-${pad2(d.day)}`;
    if (range === 'realtime') {
      return `${hhmm}:${pad2(d.seconds)}`;
    }
    if (range === 'hour' || range === '6h') {
      return hhmm;
    }
    if (range === 'day') {
      return d.hours === 0 && d.minutes === 0 ? `${mmdd} 00:00` : hhmm;
    }
    if (spanMS >= 5 * 24 * 60 * 60 * 1000) {
      return mmdd;
    }
    return `${mmdd} ${hhmm}`;
  }

  function formatIntervalLabel(point, range, bucketSeconds) {
    const startMS = Number(point?.bucket_start_ms || point?.timestamp_ms || 0);
    if (!startMS) return '—';
    const d1 = timezoneParts(startMS);
    if (!d1) return '—';
    const ymd1 = `${d1.year}-${pad2(d1.month)}-${pad2(d1.day)}`;
    const hms1 = `${pad2(d1.hours)}:${pad2(d1.minutes)}:${pad2(d1.seconds)}`;
    const hm1 = `${pad2(d1.hours)}:${pad2(d1.minutes)}`;
    if (range === 'realtime') {
      const endMS = Number(point?.bucket_end_ms || 0);
      if (endMS > startMS) {
        const d2 = timezoneParts(endMS);
        if (d2) {
          return `${ymd1} ${hms1} - ${pad2(d2.hours)}:${pad2(d2.minutes)}:${pad2(d2.seconds)}`;
        }
      }
      return `${ymd1} ${hms1}`;
    }
    let endMS = Number(point?.bucket_end_ms || 0);
    if (!(endMS > startMS) && Number(bucketSeconds) > 0) {
      endMS = startMS + Number(bucketSeconds) * 1000;
    }
    if (endMS > startMS) {
      const d2 = timezoneParts(endMS);
      if (d2) {
        const ymd2 = `${d2.year}-${pad2(d2.month)}-${pad2(d2.day)}`;
        const hm2 = `${pad2(d2.hours)}:${pad2(d2.minutes)}`;
        if (ymd1 === ymd2) {
          return `${ymd1} ${hm1} - ${hm2}`;
        }
        return `${pad2(d1.month)}-${pad2(d1.day)} ${hm1} - ${pad2(d2.month)}-${pad2(d2.day)} ${hm2}`;
      }
    }
    return `${ymd1} ${hm1}`;
  }

  // Produces evenly distributed time ticks across [startMS, endMS] for both realtime & history.
  function computeTimeTicks(startMS, endMS, plotWidth, range) {
    if (!(endMS > startMS) || plotWidth <= 0) return [];
    const spanMS = endMS - startMS;
    const minSpacing = range === 'realtime' || spanMS > 24 * 60 * 60 * 1000 ? 105 : 84;
    const count = Math.max(2, Math.min(7, Math.floor(plotWidth / minSpacing) + 1));
    const ticks = [];
    for (let i = 0; i < count; i++) {
      const ratio = count === 1 ? 0 : i / (count - 1);
      const ts = Math.round(startMS + spanMS * ratio);
      ticks.push({
        ratio,
        timestampMS: ts,
        label: formatTickTime(ts, range, spanMS),
      });
    }
    return ticks;
  }

  function computeTooltipPosition(pointerX, pointerY, boxW, boxH, tipW, tipH) {
    const gap = 14;
    const pad = 8;
    const w = Math.max(120, Number(tipW) || 200);
    const h = Math.max(48, Number(tipH) || 96);
    const maxLeft = Math.max(pad, boxW - w - pad);
    let left = pointerX + gap;
    if (left + w > boxW - pad) {
      left = pointerX - w - gap;
    }
    left = Math.max(pad, Math.min(maxLeft, left));

    let top = pointerY - h - gap;
    if (top < pad) {
      top = pointerY + gap;
    }
    if (top + h > boxH - pad) {
      const above = pointerY - h - gap;
      if (above >= pad) {
        top = above;
      } else {
        top = Math.max(pad, Math.min(boxH - h - pad, pointerY + gap));
      }
    }
    return { left: Math.round(left), top: Math.round(top) };
  }

  function drawRoundedRect(ctx, x, y, w, h, r) {
    const radius = Math.min(r, w / 2, h / 2);
    ctx.beginPath();
    ctx.moveTo(x + radius, y);
    ctx.arcTo(x + w, y, x + w, y + h, radius);
    ctx.arcTo(x + w, y + h, x, y + h, radius);
    ctx.arcTo(x, y + h, x, y, radius);
    ctx.arcTo(x, y, x + w, y, radius);
    ctx.closePath();
  }

  function readThemeTokens(element) {
    const style = typeof getComputedStyle === 'function' && element ? getComputedStyle(element) : null;
    const get = (name, fallback) => {
      if (!style) return fallback;
      const val = String(style.getPropertyValue(name) || '').trim();
      return val || fallback;
    };
    const isLight = typeof document !== 'undefined' &&
      (document.documentElement?.getAttribute?.('data-theme') === 'light' ||
       document.body?.classList?.contains?.('theme-light'));
    return {
      isLight,
      textMuted: get('--white-60', isLight ? '#64748b' : 'rgba(226, 232, 240, 0.65)'),
      textPrimary: get('--white-87', isLight ? '#0f172a' : 'rgba(248, 250, 252, 0.92)'),
      gridLine: get('--dtc-grid', isLight ? 'rgba(15, 23, 42, 0.08)' : 'rgba(148, 163, 184, 0.14)'),
      axisLine: get('--dtc-axis', isLight ? 'rgba(15, 23, 42, 0.14)' : 'rgba(148, 163, 184, 0.22)'),
      crosshair: get('--dtc-crosshair', isLight ? 'rgba(37, 99, 235, 0.45)' : 'rgba(148, 163, 184, 0.48)'),
      panelBg: get('--panel', isLight ? '#ffffff' : '#111827'),
      downloadColor: get('--dtc-download', isLight ? '#2563eb' : '#38bdf8'),
      uploadColor: get('--dtc-upload', isLight ? '#059669' : '#34d399'),
      requestsColor: get('--dtc-requests', isLight ? '#4f46e5' : '#818cf8'),
      trafficColor: get('--dtc-traffic', isLight ? '#0284c7' : '#22d3ee'),
      pillBg: get('--dtc-pill-bg', isLight ? '#0f172a' : '#e2e8f0'),
      pillText: get('--dtc-pill-text', isLight ? '#ffffff' : '#0f172a'),
      fontFamily: get('--font-sans', 'system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif'),
    };
  }

  function hexOrCssWithAlpha(ctx, color, alpha) {
    // Support #RGB / #RRGGBB directly; fallback to rgba() or CSS color-mix safe parsing
    const trimmed = String(color || '').trim();
    if (/^#[0-9a-f]{6}$/i.test(trimmed)) {
      const r = parseInt(trimmed.slice(1, 3), 16);
      const g = parseInt(trimmed.slice(3, 5), 16);
      const b = parseInt(trimmed.slice(5, 7), 16);
      return `rgba(${r}, ${g}, ${b}, ${alpha})`;
    }
    if (/^#[0-9a-f]{3}$/i.test(trimmed)) {
      const r = parseInt(trimmed[1] + trimmed[1], 16);
      const g = parseInt(trimmed[2] + trimmed[2], 16);
      const b = parseInt(trimmed[3] + trimmed[3], 16);
      return `rgba(${r}, ${g}, ${b}, ${alpha})`;
    }
    const rgbMatch = trimmed.match(/^rgba?\(\s*([\d.]+)\s*,\s*([\d.]+)\s*,\s*([\d.]+)/i);
    if (rgbMatch) {
      return `rgba(${rgbMatch[1]}, ${rgbMatch[2]}, ${rgbMatch[3]}, ${alpha})`;
    }
    return trimmed;
  }

  function buildSeriesDefinitions(metric, tokens, scope) {
    const isNIC = scope === 'nic';
    if (metric === 'speed') {
      if (isNIC) {
        return [
          {
            key: 'download',
            label: '网卡入站 (RX)',
            color: tokens.downloadColor,
            lineWidth: 2,
            areaTopAlpha: tokens.isLight ? 0.18 : 0.22,
            valueOf: point => (point && !point.nic_available ? null : Math.max(0, Number(point?.nic_download_bps) || 0)),
          },
          {
            key: 'upload',
            label: '网卡出站 (TX)',
            color: tokens.uploadColor,
            lineWidth: 1.75,
            areaTopAlpha: tokens.isLight ? 0.10 : 0.14,
            valueOf: point => (point && !point.nic_available ? null : Math.max(0, Number(point?.nic_upload_bps) || 0)),
          },
          {
            key: 'meridian',
            label: 'Meridian 代理',
            color: tokens.trafficColor,
            lineWidth: 1.5,
            dashed: [5, 4],
            areaTopAlpha: 0,
            valueOf: point => {
              if (point && point.nic_meridian_bps != null) {
                return Math.max(0, Number(point.nic_meridian_bps) || 0);
              }
              return (point && point.speed_unavailable ? null : Math.max(0, (Number(point?.download_bps) || 0) + (Number(point?.upload_bps) || 0)));
            },
          },
        ];
      }
      return [
        {
          key: 'download',
          label: '下载',
          color: tokens.downloadColor,
          lineWidth: 2,
          areaTopAlpha: tokens.isLight ? 0.18 : 0.22,
          valueOf: point => (point && point.speed_unavailable ? null : Math.max(0, Number(point?.download_bps) || 0)),
        },
        {
          key: 'upload',
          label: '上传',
          color: tokens.uploadColor,
          lineWidth: 1.75,
          areaTopAlpha: tokens.isLight ? 0.10 : 0.14,
          valueOf: point => (point && point.speed_unavailable ? null : Math.max(0, Number(point?.upload_bps) || 0)),
        },
      ];
    }
    if (metric === 'requests') {
      return [
        {
          key: 'requests',
          label: isNIC ? '全站请求数' : '请求数',
          color: tokens.requestsColor,
          lineWidth: 2,
          areaTopAlpha: tokens.isLight ? 0.16 : 0.22,
          valueOf: point => Math.max(0, Number(point?.requests) || 0),
        },
      ];
    }
    if (isNIC) {
      return [
        {
          key: 'traffic',
          label: '整机网卡流量',
          color: tokens.downloadColor,
          lineWidth: 2,
          areaTopAlpha: tokens.isLight ? 0.18 : 0.22,
          valueOf: point => Math.max(0, Number(point?.nic_traffic_bytes) || 0),
        },
        {
          key: 'meridian',
          label: 'Meridian 代理',
          color: tokens.trafficColor,
          lineWidth: 1.5,
          dashed: [5, 4],
          areaTopAlpha: 0,
          valueOf: point => {
            if (point && point.nic_meridian_traffic_bytes != null) {
              return Math.max(0, Number(point.nic_meridian_traffic_bytes) || 0);
            }
            return Math.max(0, Number(point?.traffic_bytes) || 0);
          },
        },
      ];
    }
    return [
      {
        key: 'traffic',
        label: '计费流量',
        color: tokens.trafficColor,
        lineWidth: 2,
        areaTopAlpha: tokens.isLight ? 0.18 : 0.22,
        valueOf: point => Math.max(0, Number(point?.traffic_bytes) || 0),
      },
    ];
  }

  function buildTooltipHTML(state, index, siteBreakdown) {
    const point = state.points[index];
    if (!point) return '';
    const metric = state.metric;
    const isNIC = state.scope === 'nic';
    const headerTime = formatIntervalLabel(point, state.range, state.bucketSeconds);
    let rowsHTML = '';
    if (metric === 'speed') {
      if (isNIC) {
        if (!point.nic_available) {
          rowsHTML += `<div class="dtc-tip-row"><span class="dtc-tip-label">整机网卡速率</span><span class="dtc-tip-val is-muted">暂不可用</span></div>`;
        } else {
          rowsHTML += `
            <div class="dtc-tip-row">
              <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.downloadColor)}"></i>网卡入站 (RX)</span>
              <span class="dtc-tip-val">${escapeHTML(formatBinaryValue(point.nic_download_bps, '/s'))}</span>
            </div>
            <div class="dtc-tip-row">
              <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.uploadColor)}"></i>网卡出站 (TX)</span>
              <span class="dtc-tip-val">${escapeHTML(formatBinaryValue(point.nic_upload_bps, '/s'))}</span>
            </div>`;
        }
        const meridianTotal = point.nic_meridian_bps != null
          ? Math.max(0, Number(point.nic_meridian_bps) || 0)
          : (Number(point.download_bps) || 0) + (Number(point.upload_bps) || 0);
        rowsHTML += `
          <div class="dtc-tip-row">
            <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.trafficColor)}"></i>Meridian 代理</span>
            <span class="dtc-tip-val">${escapeHTML(formatBinaryValue(meridianTotal, '/s'))}</span>
          </div>`;
      } else {
        if (point.speed_unavailable) {
          rowsHTML += `<div class="dtc-tip-row"><span class="dtc-tip-label">实时速度</span><span class="dtc-tip-val is-muted">暂不可用</span></div>`;
        } else {
          rowsHTML += `
            <div class="dtc-tip-row">
              <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.downloadColor)}"></i>下载</span>
              <span class="dtc-tip-val">${escapeHTML(formatBinaryValue(point.download_bps, '/s'))}</span>
            </div>
            <div class="dtc-tip-row">
              <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.uploadColor)}"></i>上传</span>
              <span class="dtc-tip-val">${escapeHTML(formatBinaryValue(point.upload_bps, '/s'))}</span>
            </div>`;
        }
        if (Number(point.unavailable_sites || 0) > 0 && !point.speed_unavailable) {
          rowsHTML += `<div class="dtc-tip-note">注：${Number(point.unavailable_sites)} 个节点采样暂不可用</div>`;
        }
      }
    } else if (metric === 'requests') {
      rowsHTML += `
        <div class="dtc-tip-row">
          <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.requestsColor)}"></i>${isNIC ? '全站请求数' : '请求数'}</span>
          <span class="dtc-tip-val">${escapeHTML(formatDetailedValue(point.requests, 'requests'))}</span>
        </div>`;
    } else if (isNIC) {
      const nicTotal = Math.max(0, Number(point.nic_traffic_bytes) || 0);
      const meridianTraffic = point.nic_meridian_traffic_bytes != null
        ? Math.max(0, Number(point.nic_meridian_traffic_bytes) || 0)
        : Math.max(0, Number(point.traffic_bytes) || 0);
      const otherEst = Math.max(0, nicTotal - meridianTraffic);
      rowsHTML += `
        <div class="dtc-tip-row">
          <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.downloadColor)}"></i>整机网卡流量</span>
          <span class="dtc-tip-val">${escapeHTML(formatBinaryValue(nicTotal, ''))}</span>
        </div>
        <div class="dtc-tip-row">
          <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.trafficColor)}"></i>Meridian 代理</span>
          <span class="dtc-tip-val">${escapeHTML(formatBinaryValue(meridianTraffic, ''))}</span>
        </div>
        <div class="dtc-tip-subrow">
          <span>RX ${escapeHTML(formatBinaryValue(point.nic_rx_bytes, ''))} · TX ${escapeHTML(formatBinaryValue(point.nic_tx_bytes, ''))}</span>
          <span>其他约 ${escapeHTML(formatBinaryValue(otherEst, ''))}</span>
        </div>`;
    } else {
      rowsHTML += `
        <div class="dtc-tip-row">
          <span class="dtc-tip-label"><i class="dtc-dot" style="background:${escapeHTML(state.tokens.trafficColor)}"></i>计费流量</span>
          <span class="dtc-tip-val">${escapeHTML(formatBinaryValue(point.traffic_bytes, ''))}</span>
        </div>`;
      if (Number(point.bytes_out || 0) > 0 || Number(point.bytes_in || 0) > 0) {
        rowsHTML += `
          <div class="dtc-tip-subrow">
            <span>↓ ${escapeHTML(formatBinaryValue(point.bytes_out, ''))}</span>
            <span>↑ ${escapeHTML(formatBinaryValue(point.bytes_in, ''))}</span>
          </div>`;
      }
    }

    if (siteBreakdown && siteBreakdown.length > 0) {
      const nonZero = siteBreakdown.filter(item => item.sortValue > 0 || item.unavailable);
      if (nonZero.length > 0) {
        nonZero.sort((a, b) => b.sortValue - a.sortValue || a.name.localeCompare(b.name));
        const top = nonZero.slice(0, TOOLTIP_MAX_SITES);
        const rest = nonZero.slice(TOOLTIP_MAX_SITES);
        rowsHTML += '<div class="dtc-tip-divider"></div>';
        for (const item of top) {
          rowsHTML += `
            <div class="dtc-tip-row dtc-tip-site">
              <span class="dtc-tip-label">${escapeHTML(item.name)}</span>
              <span class="dtc-tip-val">${escapeHTML(item.valueText)}</span>
            </div>`;
        }
        if (rest.length > 0) {
          let restText = '';
          if (metric === 'speed') {
            const sumDown = rest.reduce((acc, item) => acc + (item.down || 0), 0);
            const sumUp = rest.reduce((acc, item) => acc + (item.up || 0), 0);
            restText = `↓ ${formatBinaryValue(sumDown, '/s')} · ↑ ${formatBinaryValue(sumUp, '/s')}`;
          } else if (metric === 'requests') {
            const sumReq = rest.reduce((acc, item) => acc + (item.requests || 0), 0);
            restText = formatDetailedValue(sumReq, 'requests');
          } else {
            const sumTraffic = rest.reduce((acc, item) => acc + (item.traffic || 0), 0);
            restText = formatBinaryValue(sumTraffic, '');
          }
          rowsHTML += `
            <div class="dtc-tip-row dtc-tip-site is-muted">
              <span class="dtc-tip-label">其他 ${rest.length} 个站点</span>
              <span class="dtc-tip-val">${escapeHTML(restText)}</span>
            </div>`;
        }
      }
    }

    return `<div class="dtc-tip-time">${escapeHTML(headerTime)}</div>${rowsHTML}`;
  }

  function create(container, options) {
    if (!container) return null;
    const opts = options || {};
    container.innerHTML = `
      <canvas class="dtc-canvas dtc-base-canvas" aria-hidden="true"></canvas>
      <canvas class="dtc-canvas dtc-overlay-canvas" role="img" aria-label="流量趋势折线图"></canvas>
      <div class="dtc-tooltip" hidden></div>
      <div class="dtc-empty" hidden></div>
    `;
    const baseCanvas = container.querySelector('.dtc-base-canvas');
    const overlayCanvas = container.querySelector('.dtc-overlay-canvas');
    const tooltipEl = container.querySelector('.dtc-tooltip');
    const emptyEl = container.querySelector('.dtc-empty');

    const hiddenByView = new Map();
    const state = {
      scope: 'proxy',
      metric: 'speed',
      range: 'realtime',
      bucketSeconds: 2,
      startMS: 0,
      endMS: 0,
      points: [],
      hiddenSeries: new Set(),
      getSiteBreakdown: typeof opts.getSiteBreakdown === 'function' ? opts.getSiteBreakdown : null,
      emptyText: '',
      loading: false,
      width: 0,
      height: 0,
      dpr: 1,
      geometry: null,
      scale: null,
      series: [],
      plottedSeries: [],
      pointXs: [],
      tokens: readThemeTokens(container),
      hoverIndex: -1,
      pointerX: 0,
      pointerY: 0,
      pointerActive: false,
      overlayRAF: 0,
      destroyed: false,
    };

    function hiddenForView(scope = state.scope, metric = state.metric) {
      const view = `${scope}:${metric}`;
      if (!hiddenByView.has(view)) hiddenByView.set(view, new Set());
      return hiddenByView.get(view);
    }

    function syncCanvasSize(canvas, width, height, dpr) {
      if (!canvas) return false;
      const targetW = Math.max(1, Math.round(width * dpr));
      const targetH = Math.max(1, Math.round(height * dpr));
      if (canvas.width !== targetW || canvas.height !== targetH) {
        canvas.width = targetW;
        canvas.height = targetH;
        return true;
      }
      return false;
    }

    function measure() {
      const rect = container.getBoundingClientRect ? container.getBoundingClientRect() : { width: 640, height: 260 };
      const width = Math.max(240, Math.round(rect.width || container.clientWidth || 640));
      const height = Math.max(180, Math.round(rect.height || container.clientHeight || 260));
      const dpr = Math.min(2, Math.max(1, Number(global.devicePixelRatio) || 1));
      const changed = width !== state.width || height !== state.height || dpr !== state.dpr;
      state.width = width;
      state.height = height;
      state.dpr = dpr;
      syncCanvasSize(baseCanvas, width, height, dpr);
      syncCanvasSize(overlayCanvas, width, height, dpr);
      return changed;
    }

    function computePointX(point, index, count, geo) {
      if (state.range === 'realtime' && state.endMS > state.startMS) {
        const ts = Number(point?.timestamp_ms || state.startMS);
        const ratio = (ts - state.startMS) / (state.endMS - state.startMS);
        return geo.left + ratio * geo.plotW;
      }
      if (count <= 1) return geo.left + geo.plotW / 2;
      return geo.left + (index / (count - 1)) * geo.plotW;
    }

    function drawBase() {
      if (state.destroyed || !baseCanvas || typeof baseCanvas.getContext !== 'function') return;
      measure();
      state.tokens = readThemeTokens(container);
      const ctx = baseCanvas.getContext('2d');
      if (!ctx) return;
      ctx.save();
      ctx.setTransform(state.dpr, 0, 0, state.dpr, 0, 0);
      ctx.clearRect(0, 0, state.width, state.height);

      const seriesDefs = buildSeriesDefinitions(state.metric, state.tokens, state.scope);
      state.series = seriesDefs;
      if (seriesDefs.every(s => state.hiddenSeries.has(s.key))) state.hiddenSeries.clear();
      const points = state.points;
      if (!points || points.length === 0) {
        state.geometry = null;
        state.plottedSeries = [];
        state.pointXs = [];
        if (emptyEl) {
          emptyEl.hidden = false;
          emptyEl.textContent = state.loading ? '正在加载趋势数据…' : (state.emptyText || '暂无趋势数据');
        }
        ctx.restore();
        clearOverlay();
        return;
      }
      if (emptyEl) emptyEl.hidden = true;

      // Determine Y-axis max over visible series only
      let maxVal = 0;
      for (const s of seriesDefs) {
        if (state.hiddenSeries.has(s.key)) continue;
        for (const pt of points) {
          const v = s.valueOf(pt);
          if (v != null && Number.isFinite(v) && v > maxVal) maxVal = v;
        }
      }
      const scale = computeScale(maxVal, state.metric);
      state.scale = scale;

      ctx.font = `500 11px ${state.tokens.fontFamily}`;
      // Measure widest Y tick label (plus a decimal sample so hover Y-axis pills
      // like "32.6 MB/s" never clip against the left canvas edge).
      let maxLabelW = 48;
      for (let i = 0; i <= scale.ticks; i++) {
        const label = formatAxisValue(scale.step * i, state.metric);
        const measured = typeof ctx.measureText === 'function' ? ctx.measureText(label).width : label.length * 6.5;
        if (measured > maxLabelW) maxLabelW = measured;
      }
      const decimalSample = formatAxisValue(scale.max * 0.875, state.metric);
      const decimalMeasured = typeof ctx.measureText === 'function' ? ctx.measureText(decimalSample).width : decimalSample.length * 6.5;
      if (decimalMeasured > maxLabelW) maxLabelW = decimalMeasured;

      const left = Math.ceil(maxLabelW) + 20;
      const right = 16;
      const top = 16;
      const bottom = 30;
      const plotW = Math.max(40, state.width - left - right);
      const plotH = Math.max(60, state.height - top - bottom);
      const geo = { left, right, top, bottom, plotW, plotH, width: state.width, height: state.height };
      state.geometry = geo;

      // Horizontal grid lines + Y-axis labels
      ctx.textAlign = 'right';
      ctx.textBaseline = 'middle';
      ctx.lineWidth = 1;
      for (let i = 0; i <= scale.ticks; i++) {
        const val = scale.step * i;
        const y = Math.round(top + plotH - (val / scale.max) * plotH) + 0.5;
        ctx.strokeStyle = i === 0 ? state.tokens.axisLine : state.tokens.gridLine;
        ctx.beginPath();
        ctx.moveTo(left, y);
        ctx.lineTo(left + plotW, y);
        ctx.stroke();

        ctx.fillStyle = state.tokens.textMuted;
        ctx.fillText(formatAxisValue(val, state.metric), left - 10, y);
      }

      // X-axis time ticks (evenly distributed in both realtime and historical modes)
      const axisStartMS = state.startMS > 0 ? state.startMS : Number(points[0]?.timestamp_ms || 0);
      const axisEndMS = state.endMS > axisStartMS
        ? state.endMS
        : Number(points[points.length - 1]?.bucket_end_ms || points[points.length - 1]?.timestamp_ms || axisStartMS + 1000);
      const xTicks = computeTimeTicks(axisStartMS, axisEndMS, plotW, state.range);
      ctx.textBaseline = 'top';
      ctx.fillStyle = state.tokens.textMuted;
      for (let i = 0; i < xTicks.length; i++) {
        const tick = xTicks[i];
        const x = left + tick.ratio * plotW;
        if (i === 0) ctx.textAlign = 'left';
        else if (i === xTicks.length - 1) ctx.textAlign = 'right';
        else ctx.textAlign = 'center';
        ctx.fillText(tick.label, x, top + plotH + 9);
      }

      // Compute point X coordinates once
      const count = points.length;
      const pointXs = new Array(count);
      for (let i = 0; i < count; i++) {
        pointXs[i] = computePointX(points[i], i, count, geo);
      }
      state.pointXs = pointXs;

      // Plot each visible series (secondary first so primary draws cleanly on top)
      const plottedSeries = seriesDefs.map(def => {
        const visible = !state.hiddenSeries.has(def.key);
        const canvasPoints = new Array(count);
        for (let i = 0; i < count; i++) {
          const val = def.valueOf(points[i]);
          if (val == null || !Number.isFinite(val)) {
            canvasPoints[i] = null;
          } else {
            const ratio = Math.max(0, Math.min(1, val / scale.max));
            canvasPoints[i] = {
              x: pointXs[i],
              y: top + plotH - ratio * plotH,
              value: val,
            };
          }
        }
        return { def, visible, canvasPoints };
      });
      state.plottedSeries = plottedSeries;

      // Draw area fills and strokes from back to front (upload behind download),
      // clipped strictly to the plot area so out-of-window timestamps never bleed
      // past the Y-axis or pile up at the left edge.
      ctx.save();
      if (typeof ctx.rect === 'function' && typeof ctx.clip === 'function') {
        ctx.beginPath();
        ctx.rect(left, top - 2, plotW, plotH + 4);
        ctx.clip();
      }
      for (let sIdx = plottedSeries.length - 1; sIdx >= 0; sIdx--) {
        const item = plottedSeries[sIdx];
        if (!item.visible) continue;
        const segments = splitContinuousSegments(item.canvasPoints);
        for (const segment of segments) {
          if (segment.length >= 2) {
            // Gradient area fill (skipped for dashed comparison overlays)
            if (item.def.areaTopAlpha > 0) {
              const grad = ctx.createLinearGradient(0, top, 0, top + plotH);
              grad.addColorStop(0, hexOrCssWithAlpha(ctx, item.def.color, item.def.areaTopAlpha));
              grad.addColorStop(1, hexOrCssWithAlpha(ctx, item.def.color, 0));
              ctx.beginPath();
              traceSegmentPath(ctx, segment);
              ctx.lineTo(segment[segment.length - 1].x, top + plotH);
              ctx.lineTo(segment[0].x, top + plotH);
              ctx.closePath();
              ctx.fillStyle = grad;
              ctx.fill();
            }

            // Monotone smooth stroke
            ctx.beginPath();
            traceSegmentPath(ctx, segment);
            ctx.strokeStyle = item.def.color;
            ctx.lineWidth = item.def.lineWidth;
            ctx.lineJoin = 'round';
            ctx.lineCap = 'round';
            if (typeof ctx.setLineDash === 'function') {
              ctx.setLineDash(Array.isArray(item.def.dashed) ? item.def.dashed : []);
            }
            ctx.stroke();
            if (typeof ctx.setLineDash === 'function') {
              ctx.setLineDash([]);
            }
          } else if (segment.length === 1) {
            ctx.beginPath();
            ctx.arc(segment[0].x, segment[0].y, 3, 0, Math.PI * 2);
            ctx.fillStyle = item.def.color;
            ctx.fill();
          }
        }
      }
      ctx.restore();

      ctx.restore();

      // Update overlay if pointer is active
      if (state.pointerActive && state.hoverIndex >= 0 && state.hoverIndex < state.points.length) {
        drawOverlay();
      } else {
        clearOverlay();
      }
    }

    function clearOverlay() {
      if (overlayCanvas && typeof overlayCanvas.getContext === 'function') {
        const ctx = overlayCanvas.getContext('2d');
        if (ctx) {
          ctx.save();
          ctx.setTransform(state.dpr, 0, 0, state.dpr, 0, 0);
          ctx.clearRect(0, 0, state.width, state.height);
          ctx.restore();
        }
      }
      if (tooltipEl) tooltipEl.hidden = true;
    }

    function findNearestPointIndex(localX) {
      const xs = state.pointXs;
      if (!xs || xs.length === 0) return -1;
      if (xs.length === 1) return 0;
      let lo = 0;
      let hi = xs.length - 1;
      while (lo < hi) {
        const mid = (lo + hi) >> 1;
        if (xs[mid] < localX) lo = mid + 1;
        else hi = mid;
      }
      if (lo > 0 && Math.abs(xs[lo - 1] - localX) <= Math.abs(xs[lo] - localX)) {
        return lo - 1;
      }
      return lo;
    }

    function drawOverlay() {
      if (state.destroyed || !overlayCanvas || typeof overlayCanvas.getContext !== 'function') return;
      const ctx = overlayCanvas.getContext('2d');
      if (!ctx) return;
      ctx.save();
      ctx.setTransform(state.dpr, 0, 0, state.dpr, 0, 0);
      ctx.clearRect(0, 0, state.width, state.height);

      const geo = state.geometry;
      const idx = state.hoverIndex;
      if (!state.pointerActive || !geo || idx < 0 || idx >= state.points.length) {
        ctx.restore();
        if (tooltipEl) tooltipEl.hidden = true;
        return;
      }

      const snapX = Math.round(state.pointXs[idx]) + 0.5;
      // Vertical dashed crosshair snapped to hovered data point
      ctx.save();
      ctx.strokeStyle = state.tokens.crosshair;
      ctx.lineWidth = 1;
      ctx.setLineDash([4, 4]);
      ctx.beginPath();
      ctx.moveTo(snapX, geo.top);
      ctx.lineTo(snapX, geo.top + geo.plotH);
      ctx.stroke();

      // Primary visible series determines horizontal guide & exact Y-axis value pill
      let primaryPoint = null;
      for (const item of state.plottedSeries) {
        if (!item.visible) continue;
        const pt = item.canvasPoints[idx];
        if (pt && Number.isFinite(pt.y)) {
          primaryPoint = { ...pt, color: item.def.color };
          break;
        }
      }

      if (primaryPoint) {
        const snapY = Math.round(primaryPoint.y) + 0.5;
        ctx.beginPath();
        ctx.moveTo(geo.left, snapY);
        ctx.lineTo(geo.left + geo.plotW, snapY);
        ctx.stroke();
        ctx.setLineDash([]);

        // Y-axis snapped value pill displaying the actual data point value
        const label = formatAxisValue(primaryPoint.value, state.metric);
        ctx.font = `600 11px ${state.tokens.fontFamily}`;
        const textW = typeof ctx.measureText === 'function' ? ctx.measureText(label).width : label.length * 6.5;
        const pillW = Math.ceil(textW) + 12;
        const pillH = 20;
        const pillX = Math.max(2, geo.left - pillW - 4);
        const pillY = Math.max(geo.top - 4, Math.min(geo.top + geo.plotH - pillH + 4, Math.round(primaryPoint.y - pillH / 2)));
        drawRoundedRect(ctx, pillX, pillY, pillW, pillH, 5);
        ctx.fillStyle = state.tokens.pillBg;
        ctx.fill();
        ctx.fillStyle = state.tokens.pillText;
        ctx.textAlign = 'center';
        ctx.textBaseline = 'middle';
        ctx.fillText(label, pillX + pillW / 2, pillY + pillH / 2 + 0.5);
      }
      ctx.restore();

      // Draw active hover halo + dot on EVERY visible series at this timestamp
      for (let sIdx = state.plottedSeries.length - 1; sIdx >= 0; sIdx--) {
        const item = state.plottedSeries[sIdx];
        if (!item.visible) continue;
        const pt = item.canvasPoints[idx];
        if (!pt || !Number.isFinite(pt.x) || !Number.isFinite(pt.y)) continue;

        ctx.beginPath();
        ctx.arc(pt.x, pt.y, 7, 0, Math.PI * 2);
        ctx.fillStyle = hexOrCssWithAlpha(ctx, item.def.color, 0.22);
        ctx.fill();

        ctx.beginPath();
        ctx.arc(pt.x, pt.y, 4, 0, Math.PI * 2);
        ctx.fillStyle = item.def.color;
        ctx.fill();

        ctx.lineWidth = 2;
        ctx.strokeStyle = state.tokens.panelBg;
        ctx.stroke();
      }
      ctx.restore();

      // Position and render smart non-occluding tooltip
      if (tooltipEl) {
        const breakdown = state.getSiteBreakdown ? state.getSiteBreakdown(state.points[idx], idx, state.metric) : null;
        tooltipEl.innerHTML = buildTooltipHTML(state, idx, breakdown);
        tooltipEl.hidden = false;
        const tipW = tooltipEl.offsetWidth || 210;
        const tipH = tooltipEl.offsetHeight || 96;
        const anchorY = primaryPoint ? primaryPoint.y : state.pointerY;
        const pos = computeTooltipPosition(snapX, anchorY, state.width, state.height, tipW, tipH);
        tooltipEl.style.left = `${pos.left}px`;
        tooltipEl.style.top = `${pos.top}px`;
      }
    }

    function scheduleOverlayDraw() {
      if (state.overlayRAF || state.overlayTimer || state.destroyed) return;
      if (typeof global.requestAnimationFrame === 'function') {
        state.overlayRAF = global.requestAnimationFrame(() => {
          state.overlayRAF = 0;
          if (!state.destroyed) drawOverlay();
        });
      } else {
        state.overlayTimer = setTimeout(() => {
          state.overlayTimer = 0;
          if (!state.destroyed) drawOverlay();
        }, 0);
      }
    }

    function isInsideRect(rect, event) {
      if (!rect || !event) return false;
      const right = rect.right != null ? rect.right : (rect.left + rect.width);
      const bottom = rect.bottom != null ? rect.bottom : (rect.top + rect.height);
      return event.clientX >= rect.left && event.clientX <= right &&
        event.clientY >= rect.top && event.clientY <= bottom;
    }

    function handlePointerMove(event) {
      if (!state.geometry || !state.points.length) return;
      const rect = overlayCanvas.getBoundingClientRect();
      if (event.pointerType && event.pointerType !== 'mouse' && !isInsideRect(rect, event)) {
        handlePointerLeave();
        return;
      }
      const localX = event.clientX - rect.left;
      const localY = event.clientY - rect.top;
      const clampedX = Math.max(state.geometry.left, Math.min(state.geometry.left + state.geometry.plotW, localX));
      const clampedY = Math.max(state.geometry.top, Math.min(state.geometry.top + state.geometry.plotH, localY));
      const nearest = findNearestPointIndex(clampedX);
      if (nearest < 0) return;
      state.pointerActive = true;
      state.pointerX = clampedX;
      state.pointerY = clampedY;
      state.hoverIndex = nearest;
      scheduleOverlayDraw();
    }

    function handlePointerDown(event) {
      if (event.pointerType && event.pointerType !== 'mouse' && typeof overlayCanvas.setPointerCapture === 'function') {
        try { overlayCanvas.setPointerCapture(event.pointerId); } catch (_) {}
      }
      handlePointerMove(event);
    }

    function handlePointerLeave() {
      state.pointerActive = false;
      state.hoverIndex = -1;
      clearOverlay();
    }

    function handlePointerUp(event) {
      if (event.pointerType && event.pointerType !== 'mouse') handlePointerLeave();
    }

    if (overlayCanvas && typeof overlayCanvas.addEventListener === 'function') {
      overlayCanvas.addEventListener('pointermove', handlePointerMove);
      overlayCanvas.addEventListener('pointerdown', handlePointerDown);
      overlayCanvas.addEventListener('pointerleave', handlePointerLeave);
      overlayCanvas.addEventListener('pointercancel', handlePointerLeave);
      overlayCanvas.addEventListener('pointerup', handlePointerUp);
    }

    let resizeObserver = null;
    if (typeof global.ResizeObserver === 'function') {
      resizeObserver = new global.ResizeObserver(() => {
        if (!state.destroyed && measure()) {
          drawBase();
        }
      });
      resizeObserver.observe(container);
    }

    return {
      update(next) {
        if (state.destroyed) return;
        if (next.metric !== undefined) state.metric = next.metric;
        if (next.scope !== undefined) state.scope = next.scope === 'nic' ? 'nic' : 'proxy';
        if (next.range !== undefined) state.range = next.range;
        if (next.bucketSeconds !== undefined) state.bucketSeconds = Number(next.bucketSeconds) || 2;
        if (next.startMS !== undefined) state.startMS = Number(next.startMS) || 0;
        if (next.endMS !== undefined) state.endMS = Number(next.endMS) || 0;
        if (next.points !== undefined) state.points = Array.isArray(next.points) ? next.points : [];
        if (next.loading !== undefined) state.loading = Boolean(next.loading);
        if (next.emptyText !== undefined) state.emptyText = String(next.emptyText || '');
        state.hiddenSeries = hiddenForView();
        if (next.hiddenSeries instanceof Set) {
          state.hiddenSeries.clear();
          for (const key of next.hiddenSeries) state.hiddenSeries.add(key);
        }
        if (state.hoverIndex >= state.points.length) {
          state.hoverIndex = state.points.length - 1;
        }
        drawBase();
      },
      setSeriesVisible(key, visible) {
        if (visible) state.hiddenSeries.delete(key);
        else state.hiddenSeries.add(key);
        drawBase();
      },
      toggleSeries(key) {
        // Keep at least one series visible
        const visibleCount = state.series.filter(s => !state.hiddenSeries.has(s.key)).length;
        if (!state.hiddenSeries.has(key) && visibleCount <= 1) return false;
        if (state.hiddenSeries.has(key)) state.hiddenSeries.delete(key);
        else state.hiddenSeries.add(key);
        drawBase();
        return !state.hiddenSeries.has(key);
      },
      isSeriesHidden(key, scope, metric) {
        return hiddenForView(scope, metric).has(key);
      },
      resize() {
        if (!state.destroyed) {
          measure();
          drawBase();
        }
      },
      destroy() {
        state.destroyed = true;
        if (state.overlayRAF && typeof global.cancelAnimationFrame === 'function') {
          global.cancelAnimationFrame(state.overlayRAF);
          state.overlayRAF = 0;
        }
        if (state.overlayTimer) {
          clearTimeout(state.overlayTimer);
          state.overlayTimer = 0;
        }
        if (resizeObserver) {
          resizeObserver.disconnect();
          resizeObserver = null;
        }
        if (overlayCanvas && typeof overlayCanvas.removeEventListener === 'function') {
          overlayCanvas.removeEventListener('pointermove', handlePointerMove);
          overlayCanvas.removeEventListener('pointerdown', handlePointerDown);
          overlayCanvas.removeEventListener('pointerleave', handlePointerLeave);
          overlayCanvas.removeEventListener('pointercancel', handlePointerLeave);
          overlayCanvas.removeEventListener('pointerup', handlePointerUp);
        }
      },
    };
  }

  const api = {
    create,
    computeScale,
    formatAxisValue,
    formatBinaryValue,
    formatDetailedValue,
    formatIntervalLabel,
    computeTimeTicks,
    computeTooltipPosition,
    monotoneControls,
    splitContinuousSegments,
    buildTooltipHTML,
  };
  global.DashboardTrendChart = api;
  if (typeof globalThis !== 'undefined' && globalThis !== global) {
    globalThis.DashboardTrendChart = api;
  }
})(typeof window !== 'undefined' ? window : globalThis);
