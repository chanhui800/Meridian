const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const JS_ROOT = path.join(__dirname, '..', 'web', 'static', 'js');

function makeEl(id, extra = {}) {
  const attrs = new Map();
  const classes = new Set();
  return {
    id,
    value: '',
    textContent: '',
    innerHTML: '',
    hidden: false,
    tabIndex: 0,
    dataset: {},
    style: {},
    classList: {
      add(c) { classes.add(c); },
      remove(c) { classes.delete(c); },
      toggle(c, force) {
        const next = force === undefined ? !classes.has(c) : Boolean(force);
        if (next) classes.add(c); else classes.delete(c);
        return next;
      },
      contains(c) { return classes.has(c); },
    },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.get(k); },
    addEventListener() {},
    ...extra,
  };
}

function makeDashboardSandbox() {
  const rangeButtons = ['realtime', 'hour', '6h', 'day', '7d', 'month', 'custom'].map(v =>
    makeEl(`range-${v}`, { dataset: { trendRange: v } }),
  );
  const elements = {
    'dashboard-trend-site': makeEl('dashboard-trend-site', { value: 'all' }),
    'dashboard-trend-custom': makeEl('dashboard-trend-custom', { hidden: true }),
    'dashboard-trend-start': makeEl('dashboard-trend-start'),
    'dashboard-trend-end': makeEl('dashboard-trend-end'),
    'dashboard-trend-apply': makeEl('dashboard-trend-apply'),
    'dashboard-trend-custom-error': makeEl('dashboard-trend-custom-error', { hidden: true }),
    'dashboard-speed-summary': makeEl('dashboard-speed-summary'),
    'dashboard-requests-summary': makeEl('dashboard-requests-summary'),
    'dashboard-traffic-summary': makeEl('dashboard-traffic-summary'),
    'dashboard-kpi-label-1': makeEl('dashboard-kpi-label-1'),
    'dashboard-kpi-val-1': makeEl('dashboard-kpi-val-1'),
    'dashboard-kpi-label-2': makeEl('dashboard-kpi-label-2'),
    'dashboard-kpi-val-2': makeEl('dashboard-kpi-val-2'),
    'dashboard-kpi-label-3': makeEl('dashboard-kpi-label-3'),
    'dashboard-kpi-val-3': makeEl('dashboard-kpi-val-3'),
    'dashboard-trend-warn': makeEl('dashboard-trend-warn', { hidden: true }),
  };

  const trendCalls = [];
  const sandbox = {
    console,
    Date,
    Math,
    Number,
    String,
    Array,
    Object,
    Set,
    Map,
    window: { devicePixelRatio: 1 },
    Router: { current: 'dashboard' },
    Toast: { error() {}, success() {}, info() {} },
    esc: s => String(s == null ? '' : s),
    API: {
      dashboardTrends: async (...args) => {
        trendCalls.push(args);
        return { range: args[1], site_id: args[0], points: [], realtime_points: [], summary: {} };
      },
    },
    document: {
      getElementById: id => elements[id] || null,
      querySelectorAll: sel => (sel === '[data-trend-range]' ? rangeButtons : []),
      documentElement: { getAttribute: () => 'light' },
      body: { classList: { contains: () => false } },
    },
    setInterval() { return 1; },
    clearInterval() {},
    setTimeout() { return 0; },
    clearTimeout() {},
  };
  sandbox.globalThis = sandbox;
  vm.createContext(sandbox);
  for (const rel of ['components/dashboard-trend-chart.js', 'pages/dashboard.js']) {
    const src = fs.readFileSync(path.join(JS_ROOT, rel), 'utf8');
    vm.runInContext(src, sandbox, { filename: rel });
  }
  return { sandbox, elements, rangeButtons, trendCalls };
}

test('dashboard trend controls expose segmented range buttons and minute-precision custom inputs', () => {
  const source = fs.readFileSync(path.join(JS_ROOT, 'pages', 'dashboard.js'), 'utf8');
  assert.match(source, /data-trend-range=/);
  assert.match(source, /id="dashboard-trend-start"[^>]*type="datetime-local"|type="datetime-local"[^>]*id="dashboard-trend-start"/);
  assert.match(source, /id="dashboard-trend-end"[^>]*type="datetime-local"|type="datetime-local"[^>]*id="dashboard-trend-end"/);
  assert.match(source, /id="dashboard-trend-apply"/);
  assert.match(source, /id="dashboard-trend-chart-host"/);
});

test('dashboard custom range validates ordering and span before loading', async () => {
  const { sandbox, elements, rangeButtons, trendCalls } = makeDashboardSandbox();
  vm.runInContext('setupDashboardTrendControls()', sandbox);

  const customBtn = rangeButtons.find(b => b.dataset.trendRange === 'custom');
  customBtn.onclick();
  assert.equal(elements['dashboard-trend-custom'].hidden, false);

  // Reversed range rejected
  elements['dashboard-trend-start'].value = '2026-08-18T12:00';
  elements['dashboard-trend-end'].value = '2026-08-18T11:00';
  elements['dashboard-trend-apply'].onclick();
  assert.equal(elements['dashboard-trend-custom-error'].hidden, false);
  assert.equal(trendCalls.length, 0);

  // Valid minute-precision range triggers API call
  elements['dashboard-trend-start'].value = '2026-08-18T09:05';
  elements['dashboard-trend-end'].value = '2026-08-18T12:34';
  elements['dashboard-trend-apply'].onclick();
  assert.equal(elements['dashboard-trend-custom-error'].hidden, true);
  assert.equal(trendCalls.length, 1);
  assert.deepEqual(trendCalls[0].slice(0, 4), ['all', 'custom', '2026-08-18T09:05', '2026-08-18T12:34']);
});

test('dashboard trend tooltip sorts non-zero sites descending and rolls up beyond Top 6', () => {
  const { sandbox } = makeDashboardSandbox();
  const sites = Array.from({ length: 8 }, (_, idx) => ({
    name: `Site-${idx + 1}`,
    traffic: (idx + 1) * 1024,
    sortValue: (idx + 1) * 1024,
    valueText: `${idx + 1} KB`,
  }));
  sites.push({ name: 'IdleSite', traffic: 0, sortValue: 0, valueText: '0 B' });

  const html = sandbox.DashboardTrendChart.buildTooltipHTML({
    metric: 'traffic',
    range: 'hour',
    bucketSeconds: 60,
    tokens: { downloadColor: '#148267', uploadColor: '#3b82f6', requestsColor: '#4f46e5', trafficColor: '#148267' },
    points: [{ timestamp_ms: Date.UTC(2026, 8, 16, 10, 0, 0), bucket_end_ms: Date.UTC(2026, 8, 16, 10, 1, 0), traffic_bytes: 36 * 1024, bytes_out: 30 * 1024, bytes_in: 6 * 1024 }],
  }, 0, sites);

  assert.ok(html.includes('Site-8'), 'highest site must appear');
  assert.ok(html.includes('Site-3'), '6th highest site must appear');
  assert.ok(!html.includes('Site-2'), '7th site should be rolled up into 其他');
  assert.ok(!html.includes('IdleSite'), 'zero-activity sites must be excluded');
  assert.match(html, /其他 2 个站点/);
});

test('dashboard realtime trend uses a bounded fixed five-minute FIFO', () => {
  const { sandbox } = makeDashboardSandbox();
  const count = vm.runInContext(`(() => {
    const samples = [];
    for (let i = 0; i < 200; i++) {
      upsertDashboardRealtimeSample(samples, { timestamp_ms: 1_000_000 + i * 2000, download_bps: i });
      pruneDashboardRealtimeSamples(samples, 1_000_000 + i * 2000);
    }
    return { len: samples.length, first: samples[0].download_bps, last: samples[samples.length - 1].download_bps };
  })()`, sandbox);
  assert.equal(count.len, 150);
  assert.equal(count.first, 50);
  assert.equal(count.last, 199);
});

test('dashboard realtime bounds anchor right edge to latest server sample even when browser clock is ahead', () => {
  const { sandbox } = makeDashboardSandbox();
  // Browser clock is 30 seconds ahead of server sample timestamps
  sandbox.Date = class extends Date { static now() { return 1_030_000; } };
  const result = vm.runInContext(`(() => {
    const samples = [
      { timestamp_ms: 700_000, download_bps: 10 },
      { timestamp_ms: 850_000, download_bps: 20 },
      { timestamp_ms: 1_000_000, download_bps: 30 },
    ];
    pruneDashboardRealtimeSamples(samples);
    const bounds = dashboardRealtimeChartBounds(samples);
    return { len: samples.length, start: bounds.start, end: bounds.end };
  })()`, sandbox);
  assert.equal(result.len, 3);
  assert.equal(result.end, 1_000_000);
  assert.equal(result.start, 700_000);
});

test('dashboard summary bar updates all metric summaries regardless of active tab', () => {
  const { sandbox, elements } = makeDashboardSandbox();
  vm.runInContext(`(() => {
    dashboardConsoleMetric = 'traffic';
    dashboardTrendState = { siteId: 'all', range: 'month', customStart: '', customEnd: '' };
    dashboardTrendData = {
      range: 'month',
      billing_mode: 'bidirectional',
      bucket_seconds: 3600,
      points: [{ timestamp_ms: 1000, traffic_bytes: 2048, bytes_in: 512, bytes_out: 512, requests: 12, download_bps: 1024, upload_bps: 256 }],
      summary: {
        total_traffic: 2048,
        total_bytes_in: 512,
        total_bytes_out: 512,
        total_requests: 12,
        peak_download_bps: 1024,
        peak_upload_bps: 256,
        avg_download_bps: 512,
        avg_upload_bps: 128,
        peak_requests: 12,
      },
    };
    dashboardUpdateTrendSummaryBar();
  })()`, sandbox);
  assert.equal(elements['dashboard-speed-summary'].textContent, '↓ 1 KB/s · ↑ 256 B/s');
  assert.equal(elements['dashboard-requests-summary'].textContent, '12 次');
  assert.equal(elements['dashboard-traffic-summary'].textContent, '2 KB');
  assert.equal(elements['dashboard-kpi-val-1'].textContent, '2 KB');
});

test('stale HTTP site realtime response backfills missing history without overwriting newer SSE points', () => {
  const { sandbox } = makeDashboardSandbox();
  sandbox.Date = class extends Date { static now() { return 200000; } };
  const result = vm.runInContext(`(() => {
    dashboardTrendState = { siteId: '2', range: 'realtime', customStart: '', customEnd: '' };
    dashboardRealtimeEpoch = 'ep-1';
    dashboardRealtimeRevision = 51;
    dashboardRealtimeProtocolObserved = true;
    // Site 2 only received the latest SSE tick (rev 51) at t=200000
    dashboardRealtimeTrendSamples.set('2', [
      { timestamp_ms: 200000, download_bps: 999, upload_bps: 10, bytes_in: 20, bytes_out: 1998, requests: 3, traffic_bytes: 4036 },
    ]);
    // Older HTTP response (rev 50) arrives with 5-minute history including older t=196000, t=198000 and stale t=200000
    dashboardMergeServerRealtimePoints({
      site_id: '2',
      realtime_epoch: 'ep-1',
      realtime_revision: 50,
      realtime_points: [
        { timestamp_ms: 196000, download_bps: 100, upload_bps: 5, bytes_in: 10, bytes_out: 200, requests: 1, traffic_bytes: 420 },
        { timestamp_ms: 198000, download_bps: 200, upload_bps: 5, bytes_in: 10, bytes_out: 400, requests: 1, traffic_bytes: 820 },
        { timestamp_ms: 200000, download_bps: 1, upload_bps: 1, bytes_in: 2, bytes_out: 2, requests: 0, traffic_bytes: 8 },
      ],
    });
    return dashboardRealtimeTrendSamples.get('2').map(p => ({ ts: p.timestamp_ms, down: p.download_bps }));
  })()`, sandbox);
  assert.deepEqual(Array.from(result, p => ({ ...p })), [
    { ts: 196000, down: 100 },
    { ts: 198000, down: 200 },
    { ts: 200000, down: 999 },
  ]);
});

test('dashboard custom range uses meridianTimezoneDate/DateTimeLocal helpers and skips API on site switch before Apply', async () => {
  const { sandbox, elements, rangeButtons, trendCalls } = makeDashboardSandbox();
  // Inject a fixed UTC+02:00 timezone offset helper (distinct from UTC and UTC+8)
  sandbox.meridianTimezoneDate = ts => new Date(Number(ts) + 120 * 60000);
  sandbox.meridianDateTimeLocalValue = ts => {
    const d = sandbox.meridianTimezoneDate(ts);
    const pad = n => String(n).padStart(2, '0');
    return `${d.getUTCFullYear()}-${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())}T${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}`;
  };
  sandbox.meridianParseDateTimeLocal = value => {
    const m = String(value).match(/^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})$/);
    if (!m) return NaN;
    return Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3]), Number(m[4]), Number(m[5])) - 120 * 60000;
  };
  sandbox.Date = class extends Date { static now() { return Date.UTC(2026, 7, 18, 10, 0, 0); } };

  vm.runInContext('setupDashboardTrendControls()', sandbox);
  const customBtn = rangeButtons.find(b => b.dataset.trendRange === 'custom');
  customBtn.onclick();
  assert.equal(elements['dashboard-trend-start'].value, '2026-08-18T06:00');
  assert.equal(elements['dashboard-trend-end'].value, '2026-08-18T12:00');

  // Switching site while custom range has not been applied must not fire an empty custom API call
  elements['dashboard-trend-site'].value = '7';
  elements['dashboard-trend-site'].onchange();
  assert.equal(trendCalls.length, 0);

  // Chart ticks & interval labels honor meridianTimezoneDate (+02:00)
  const ticks = sandbox.DashboardTrendChart.computeTimeTicks(
    Date.UTC(2026, 7, 18, 10, 0, 0),
    Date.UTC(2026, 7, 18, 11, 0, 0),
    600,
    'hour',
  );
  assert.equal(ticks[0].label, '12:00');
  assert.equal(ticks[ticks.length - 1].label, '13:00');
  const interval = sandbox.DashboardTrendChart.formatIntervalLabel(
    { timestamp_ms: Date.UTC(2026, 7, 18, 10, 0, 0), bucket_end_ms: Date.UTC(2026, 7, 18, 10, 5, 0) },
    '6h',
    300,
  );
  assert.equal(interval, '2026-08-18 12:00 - 12:05');
});

test('dashboard realtime recovery ignores stale response after switching away from realtime', async () => {
  const { sandbox } = makeDashboardSandbox();
  let resolveRecovery;
  sandbox.API.dashboardTrends = () => new Promise(resolve => { resolveRecovery = resolve; });
  vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime', customStart: '', customEnd: '' };
    dashboardRealtimeEpoch = 'ep-1';
    dashboardRealtimeLastRecoveryMS = 0;
    dashboardTriggerRealtimeRecovery();
    // User switches to 7d before recovery resolves
    dashboardTrendState.range = '7d';
    dashboardTrendData = { range: '7d', site_id: 'all', points: [{ timestamp_ms: 1 }] };
  })()`, sandbox);
  resolveRecovery({ range: 'realtime', site_id: 'all', realtime_epoch: 'ep-1', realtime_revision: 5, realtime_points: [] });
  await new Promise(resolve => setImmediate(resolve));
  const currentRange = vm.runInContext('dashboardTrendData.range', sandbox);
  assert.equal(currentRange, '7d');
});

test('dashboard trend chart destroy removes pointerup listener and cancels fallback timer', () => {
  const { sandbox } = makeDashboardSandbox();
  const listeners = new Map();
  let clearedTimer = null;
  sandbox.setTimeout = () => 999;
  sandbox.clearTimeout = id => { clearedTimer = id; };
  const makeCtx = () => ({
    setTransform() {}, clearRect() {}, save() {}, restore() {},
    beginPath() {}, moveTo() {}, lineTo() {}, bezierCurveTo() {},
    closePath() {}, stroke() {}, fill() {}, arc() {}, fillText() {},
    measureText: () => ({ width: 20 }),
    createLinearGradient: () => ({ addColorStop() {} }),
    setLineDash() {},
  });
  const baseCanvas = { width: 400, height: 200, style: {}, getContext: () => makeCtx() };
  const overlayCanvas = {
    width: 400, height: 200, style: {},
    getContext: () => makeCtx(),
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 400, height: 200, right: 400, bottom: 200 }),
    addEventListener(type, fn) { listeners.set(type, fn); },
    removeEventListener(type, fn) { if (listeners.get(type) === fn) listeners.delete(type); },
  };
  const tooltipEl = { hidden: true, style: {}, innerHTML: '', offsetWidth: 160, offsetHeight: 80 };
  const emptyEl = { hidden: true, textContent: '' };
  const container = {
    clientWidth: 400,
    clientHeight: 200,
    innerHTML: '',
    querySelector(sel) {
      if (sel === '.dtc-base-canvas') return baseCanvas;
      if (sel === '.dtc-overlay-canvas') return overlayCanvas;
      if (sel === '.dtc-tooltip') return tooltipEl;
      if (sel === '.dtc-empty') return emptyEl;
      return null;
    },
  };
  const chart = sandbox.DashboardTrendChart.create(container);
  chart.update({ metric: 'speed', range: 'realtime', startMS: 1000, endMS: 5000, points: [{ timestamp_ms: 2000, download_bps: 100, upload_bps: 50 }] });
  assert.ok(listeners.has('pointerup'), 'pointerup listener must be registered');
  listeners.get('pointermove')({ clientX: 120, clientY: 100, pointerType: 'mouse' });
  chart.destroy();
  assert.equal(listeners.size, 0, 'all pointer listeners including pointerup must be removed on destroy');
  assert.equal(clearedTimer, 999, 'fallback setTimeout must be cleared on destroy');
});

test('switching a site from Edge Agent to Controller-local clears stale agent fields and prevents phantom speed spike', () => {
  const { sandbox } = makeDashboardSandbox();
  const result = vm.runInContext(`(() => {
    dashboardControllerRealtimeEnabled = true;
    dashboardSites = [{ id: 1, name: 'Media', running: true }];
    dashboardLastSnapshotMS = 10000;
    // Tick 1: site served by Edge Agent with 10 GiB cumulative out and live gauge
    updateDashboardSiteSpeeds([{
      id: 1, name: 'Media', running: true,
      agent_runtime: true, agent_node_id: 24,
      cumulative_bytes_in: 0, cumulative_bytes_out: 10 * 1024 * 1024 * 1024,
      sampled_at_ms: 10000, agent_sampled_at_ms: 10000,
      agent_received_at_ms: 10000, agent_rate_received_at_ms: 10000,
      agent_rate_valid: true, agent_download_bps: 2048, agent_upload_bps: 128,
    }], 10000, 'outbound');

    // Tick 2: site switched back to Controller-local whose cumulative counter is 50 GiB;
    // omitempty omits all agent_* fields from the JSON payload.
    dashboardLastSnapshotMS = 20000;
    updateDashboardSiteSpeeds([{
      id: 1, name: 'Media', running: true,
      cumulative_bytes_in: 0, cumulative_bytes_out: 50 * 1024 * 1024 * 1024,
      sampled_at_ms: 20000,
    }], 20000, 'outbound');

    const switched = dashboardSites[0];
    const transitionSpeed = switched._liveSpeed;
    const unavailableAfterSwitch = dashboardSiteRateUnavailable(switched);

    // Tick 3: normal local increment (+4096 B over 2s -> 2048 B/s)
    dashboardLastSnapshotMS = 22000;
    updateDashboardSiteSpeeds([{
      id: 1, name: 'Media', running: true,
      cumulative_bytes_in: 0, cumulative_bytes_out: 50 * 1024 * 1024 * 1024 + 4096,
      sampled_at_ms: 22000,
    }], 22000, 'outbound');

    return {
      staleAgentReceived: switched.agent_received_at_ms,
      staleAgentRateValid: switched.agent_rate_valid,
      transitionDown: transitionSpeed.down,
      unavailableAfterSwitch,
      steadyDown: dashboardSites[0]._liveSpeed.down,
    };
  })()`, sandbox);
  assert.equal(result.staleAgentReceived, 0);
  assert.equal(result.staleAgentRateValid, false);
  assert.equal(result.transitionDown, 0);
  assert.equal(result.unavailableAfterSwitch, false);
  assert.equal(result.steadyDown, 2048);
});

test('legacy Agent gauge omitting agent_rate_received_at_ms falls back to agent_received_at_ms consistently', () => {
  const { sandbox } = makeDashboardSandbox();
  const result = vm.runInContext(`(() => {
    dashboardControllerRealtimeEnabled = true;
    dashboardSites = [{ id: 2, name: 'LegacyEdge', running: true }];
    dashboardLastSnapshotMS = 30000;
    updateDashboardSiteSpeeds([{
      id: 2, name: 'LegacyEdge', running: true,
      agent_runtime: true, agent_node_id: 9,
      cumulative_bytes_in: 0, cumulative_bytes_out: 10000,
      sampled_at_ms: 30000, agent_received_at_ms: 29500,
      agent_rate_valid: true, agent_download_bps: 4096, agent_upload_bps: 512,
    }], 30000, 'outbound');
    return {
      down: dashboardSites[0]._liveSpeed.down,
      up: dashboardSites[0]._liveSpeed.up,
      unavailable: dashboardSiteRateUnavailable(dashboardSites[0]),
    };
  })()`, sandbox);
  assert.equal(result.down, 4096);
  assert.equal(result.up, 512);
  assert.equal(result.unavailable, false);
});
