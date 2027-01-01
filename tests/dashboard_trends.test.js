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
  const scopeButtons = ['proxy', 'nic'].map(trendScope => makeEl(trendScope, { dataset: { trendScope } }));
  const rangeButtons = ['realtime', 'hour', '6h', 'day', '7d', 'month', 'custom'].map(v =>
    makeEl(`range-${v}`, { dataset: { trendRange: v } }),
  );
  const elements = {
    'console-tab-requests': makeEl('console-tab-requests'),
    'dashboard-trend-nic-wrap': makeEl('dashboard-trend-nic-wrap'),
    'dashboard-trend-nic-target': makeEl('dashboard-trend-nic-target', { value: 'all' }),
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
      querySelectorAll: sel => sel === '[data-trend-scope]' ? scopeButtons : (sel === '[data-trend-range]' ? rangeButtons : []),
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
  return { sandbox, elements, rangeButtons, scopeButtons, trendCalls };
}

test('historical scope switches restore the selected site and discard late host responses', async () => {
  const { sandbox: s, elements, scopeButtons: [proxy, nic] } = makeDashboardSandbox();
  const queries = [];
  let finishHost;
  s.API.dashboardTrends = async (site, range, start, end, signal, target) => {
    queries.push([site, target]);
    const requests = site === '7' ? 5 : 240;
    const response = { site_id: site, range, points: [{ timestamp_ms: 1700000000000, requests }], summary: { total_requests: requests } };
    if (target === 'host') await new Promise(resolve => { finishHost = resolve; });
    return response;
  };
  vm.runInContext(`dashboardSites = [{ id: 7 }]; dashboardSitesInitialized = true;
    dashboardTrendState.range = 'hour'; dashboardTrendState.siteId = '7'; setupDashboardTrendControls();`, s);
  await s.loadDashboardTrends();
  assert.equal(s.dashboardTrendChartPoints()[0].requests, 5);
  nic.onclick();
  await new Promise(setImmediate);
  assert.equal(s.dashboardTrendChartPoints()[0].requests, 240);
  proxy.onclick();
  await new Promise(setImmediate);
  assert.equal(elements['dashboard-trend-site'].value, '7');
  assert.equal(s.dashboardTrendChartPoints()[0].requests, 5);
  assert.deepEqual(queries, [['7', undefined], ['all', 'all'], ['7', undefined]]);
  nic.onclick();
  await new Promise(setImmediate);
  const target = elements['dashboard-trend-nic-target'];
  target.value = 'host';
  target.onchange();
  proxy.onclick();
  await new Promise(setImmediate);
  finishHost();
  await new Promise(setImmediate);
  assert.equal(s.dashboardTrendChartPoints()[0].requests, 5);
});

test('NIC requests show the global scope without a machine selector and realtime keeps unprojected samples', async () => {
  const { sandbox: s, elements, trendCalls } = makeDashboardSandbox();
  vm.runInContext(`dashboardTrendState.siteId = '7'; dashboardTrendState.scope = 'nic';
    dashboardTrendState.nicTarget = 'node:2'; setupDashboardTrendControls();`, s);
  const samples = [{ timestamp_ms: Date.now(), requests: 240, nic_machine_rates: {
    host: { available: true, download_bps: 3 }, 'node:2': { available: true, download_bps: 5 },
  } }];
  s.API.dashboardTrends = async (...args) => {
    trendCalls.push(args);
    return { site_id: args[0], realtime_points: samples };
  };
  await s.loadDashboardTrends();
  assert.equal(trendCalls[0][0], 'all');
  assert.equal(trendCalls[0][5], undefined);
  assert.equal(s.dashboardTrendChartPoints()[0].nic_download_bps, 5);
  s.dashboardSelectConsoleMetric('requests');
  assert.match(elements['console-tab-requests'].textContent, /全站请求/);
  assert.match(elements['dashboard-kpi-label-1'].textContent, /全站请求/);
  assert.equal(elements['dashboard-kpi-val-1'].textContent, '240 次');
  assert.equal(elements['dashboard-trend-nic-wrap'].hidden, true);
  s.dashboardSelectConsoleMetric('speed');
  const target = elements['dashboard-trend-nic-target'];
  assert.equal(elements['dashboard-trend-nic-wrap'].hidden, false);
  assert.equal(target.disabled, false);
  target.value = 'host';
  target.onchange();
  assert.equal(trendCalls.length, 1);
  assert.equal(s.dashboardTrendChartPoints()[0].nic_download_bps, 3);
});

test('NIC totals take the larger direction once per machine and retain older aggregate-only points', () => {
  const { sandbox: s, elements } = makeDashboardSandbox();
  const samples = [0, 1].map(i => ({
    timestamp_ms: Date.now() + i * 2000,
    nic_traffic_bytes: 180,
    nic_machine_rates: {
      host: { billing_mode: 'max', rx_bytes: i ? 0 : 100, tx_bytes: i ? 100 : 0, traffic_bytes: 100, meridian_traffic_bytes: 20 },
      'node:1': { billing_mode: 'max', rx_bytes: 0, tx_bytes: 50, traffic_bytes: 50 },
      'node:2': { billing_mode: 'outbound', rx_bytes: 400, tx_bytes: 30, traffic_bytes: 30 },
    },
  }));
  assert.equal(s.dashboardComputeRealtimeSummary(samples).nic_total_traffic, 260);
  assert.equal(s.dashboardComputeRealtimeSummary([...samples, { nic_traffic_bytes: 7 }]).nic_total_traffic, 267);
  s.dashboardMergeServerRealtimePoints({ site_id: 'all', realtime_points: samples });
  vm.runInContext(`dashboardTrendState.scope = 'nic'; dashboardTrendState.nicTarget = 'host'; dashboardSelectConsoleMetric('traffic');`, s);
  assert.equal(elements['dashboard-kpi-val-1'].textContent, '100 B');
  assert.equal(elements['dashboard-kpi-val-3'].textContent, '40 B / 60 B');
});

test('late HTTP can backfill samples but cannot drop a newly selected machine or replace its icon', async () => {
  const { sandbox: s, elements } = makeDashboardSandbox();
  const now = Date.now();
  const node = { target: 'node:9', name: 'New', icon_url: '/icons/new.png' };
  const host = { target: 'host', name: 'Host' };
  let resolve;
  s.API.dashboardTrends = () => new Promise(done => { resolve = done; });
  vm.runInContext(`dashboardTrendState.scope = 'nic'; dashboardRealtimeEpoch = 'fleet'; dashboardRealtimeRevision = 8;
    setupDashboardTrendControls()`, s);
  const load = s.loadDashboardTrends();
  const tick = revision => s.updateDashboardLive({
    realtime_epoch: 'fleet', realtime_revision: revision, realtime_base_revision: revision - 1,
    generated_at_ms: now, live_sites: [], realtime_trend: { timestamp_ms: now }, cluster_nic: { machines: [host, node] },
  });
  tick(9);
  tick(10);
  const select = elements['dashboard-trend-nic-target'];
  select.value = node.target;
  select.onchange();
  resolve({ range: 'realtime', site_id: 'all', realtime_epoch: 'fleet', realtime_revision: 9,
    realtime_points: [{ timestamp_ms: now - 2000 }], cluster_nic: { machines: [host] } });
  await load;
  assert.equal(select.value, node.target);
  assert.equal(vm.runInContext('dashboardClusterNIC.machines[1].icon_url', s), node.icon_url);
  assert.equal(s.dashboardTrendChartPoints()[0].timestamp_ms, now - 2000);
  tick(11);
  assert.equal(select.value, node.target);
});

test('the host icon button stays connected across saves and SSE updates refresh the accessible meter', async () => {
  const { sandbox: s, elements } = makeDashboardSandbox();
  const meter = makeEl('meter');
  const name = makeEl('name');
  const iface = makeEl('iface');
  const card = makeEl('card', { dataset: { nicTarget: 'host' } });
  const host = { kind: 'host', target: 'host', name: 'Sample', interface_name: 'eth0', traffic_quota: 100, traffic_used: 40, meridian_share_percent: 15 };
  let icon, modal, writes = 0;
  card.querySelector = selector => ({ '[data-nic-icon]': icon, '[data-nic-name]': name,
    '.console-nic-iface': iface, '.console-nic-split-track': meter })[selector] || null;
  elements['dashboard-nic-section'] = {
    dataset: {},
    set innerHTML(value) {
      writes++;
      if (icon) icon.isConnected = false;
      icon = makeEl('icon', { isConnected: true, addEventListener(type, handler) { this[type] = handler; } });
      meter.setAttribute('aria-label', value.match(/role="meter" aria-label="([^"]+)"/)[1]);
    },
    querySelector: selector => selector === '.console-nic-strip' ? {} : null,
    querySelectorAll: selector => selector.includes('edit-host-icon') ? [icon] : [card],
  };
  s.openProviderIconQuickModal = options => { modal = options; };
  s.isModalIntentCurrent = () => true;
  s.API.updateHostTrafficIcon = async (icon_name, icon_url) => ({ icon_name, icon_url });
  s.updateDashboardLive({ live_sites: [], cluster_nic: { machines: [host] } });
  const trigger = icon;
  trigger.click({ stopPropagation() {} });
  await modal.onSave('Blue', '/icons/blue.png', {});
  assert.equal(trigger.isConnected, true);
  assert.match(trigger.innerHTML, /blue\.png/);
  s.updateDashboardLive({ live_sites: [], cluster_nic: { machines: [{ ...host, interface_name: 'eth1', name: 'New',
    traffic_used: 75, meridian_share_percent: 60, icon_name: 'Blue', icon_url: '/icons/blue.png' }] } });
  assert.equal(writes, 1);
  assert.equal(icon, trigger);
  assert.equal(name.textContent, 'New');
  assert.equal(iface.textContent, 'eth1');
  assert.match(meter.getAttribute('aria-label'), /New.*60\.0%.*40\.0%/);
  assert.equal(meter.getAttribute('aria-valuenow'), '75');
});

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

test('NIC billing cards use unified sans-serif typography and fixed-height non-wrapping slots', () => {
  const { sandbox } = makeDashboardSandbox();
  const rateEl = makeEl('rate-el');
  const card = {
    dataset: { nicTarget: 'node:1' },
    classList: makeEl('card').classList,
    setAttribute() {},
    querySelector: selector => ({ '.console-nic-rate': rateEl })[selector] || null,
  };
  const section = makeEl('dashboard-nic-section', {
    querySelector: selector => selector === '.console-nic-strip' ? {} : null,
    querySelectorAll: selector => selector === '.console-nic-card[data-nic-target]' ? [card] : [],
  });
  sandbox.document.getElementById = id => (id === 'dashboard-nic-section' ? section : null);
  sandbox.formatBytes = v => `${v} B`;
  sandbox.formatRate = v => `${v} B/s`;

  vm.runInContext(`
    dashboardClusterNIC = {
      total_used_bytes: 1024,
      meridian_share_percent: 12.5,
      rate_available: true,
      current_download_bps: 3072,
      current_upload_bps: 9216,
      machines: [
        { target: 'host', kind: 'host', name: 'HostDemo', interface_name: 'eth0', billing_mode: 'both', traffic_used: 512, traffic_quota: 0, meridian_share_percent: 5, meridian_traffic_bytes: 25, other_traffic_bytes: 487, rate_valid: true, current_download_bps: 100, current_upload_bps: 200 },
        { target: 'node:1', kind: 'node', name: 'NodeOffline', interface_name: 'eth1', billing_mode: 'tx', online: false, traffic_used: 512, traffic_quota: 1024, meridian_share_percent: 20, meridian_traffic_bytes: 100, other_traffic_bytes: 412, rate_valid: false },
      ],
    };
    renderDashboardNICOverview();
  `, sandbox);

  assert.doesNotMatch(section.innerHTML, /console-mono/, 'NIC billing overview should not mix monospace into rates or interface pills');
  assert.match(section.innerHTML, /class="console-nic-head-top"/);
  assert.match(section.innerHTML, /class="console-nic-rate is-empty" aria-hidden="true">—<\/span>/);

  // In-place SSE update preserves visible height slot when rate switches on and off
  vm.runInContext(`
    dashboardClusterNIC.machines[1].online = true;
    dashboardClusterNIC.machines[1].rate_valid = true;
    dashboardClusterNIC.machines[1].current_download_bps = 5000;
    dashboardClusterNIC.machines[1].current_upload_bps = 212000;
    renderDashboardNICOverview();
  `, sandbox);
  assert.equal(rateEl.hidden, false);
  assert.equal(rateEl.classList.contains('is-empty'), false);
  assert.equal(rateEl.getAttribute('aria-hidden'), 'false');

  vm.runInContext(`
    dashboardClusterNIC.machines[1].online = false;
    dashboardClusterNIC.machines[1].rate_valid = false;
    renderDashboardNICOverview();
  `, sandbox);
  assert.equal(rateEl.hidden, false);
  assert.equal(rateEl.textContent, '—');
  assert.equal(rateEl.classList.contains('is-empty'), true);

  const consoleCSS = fs.readFileSync(path.join(__dirname, '..', 'web', 'static', 'css', 'console.css'), 'utf8');
  assert.match(consoleCSS, /\.console-nic-card\s*\{[^}]*container-type:\s*inline-size;/);
  assert.match(consoleCSS, /\.console-nic-card-foot\s*\{[^}]*flex-direction:\s*column;/);
  assert.match(consoleCSS, /\.console-nic-identity\s*\{[^}]*flex-wrap:\s*nowrap;/);
  assert.match(consoleCSS, /@container\s*\(min-width:\s*460px\)/);
});

test('dashboard omits duplicate site status section while pruning stale site speed maps', () => {
  const dashSource = fs.readFileSync(path.join(JS_ROOT, 'pages', 'dashboard.js'), 'utf8');
  assert.doesNotMatch(dashSource, /aria-label="站点运行状态"/);
  assert.doesNotMatch(dashSource, /id="dash-table"/);
  const { sandbox } = makeDashboardSandbox();
  const remaining = vm.runInContext(`(() => {
    dashboardSitesInitialized = true;
    dashboardLiveSpeeds.set(1, { down: 100, up: 50 });
    dashboardLiveSpeeds.set(99, { down: 200, up: 80 });
    dashboardSites = [{ id: 1, name: 'ActiveSite' }];
    renderDashboardTableRows();
    return Array.from(dashboardLiveSpeeds.keys());
  })()`, sandbox);
  assert.deepEqual(remaining, [1]);
});

test('formatBytes, formatRate, and trend chart formatBinaryValue clamp sub-1-byte and non-finite inputs cleanly', () => {
  const { sandbox } = makeDashboardSandbox();
  const dashRes = vm.runInContext(`({
    zero: formatBytes(0),
    neg: formatBytes(-10),
    nan: formatBytes(NaN),
    inf: formatBytes(Infinity),
    tinyRate: formatRate(0.001),
    lowFracRate: formatRate(0.3),
    highFracRate: formatRate(0.776),
    nearOneRate: formatRate(0.99),
    oneKB: formatBytes(1024),
    oneMB: formatBytes(1024 * 1024),
  })`, sandbox);
  assert.equal(dashRes.zero, '0 B');
  assert.equal(dashRes.neg, '0 B');
  assert.equal(dashRes.nan, '0 B');
  assert.equal(dashRes.inf, '0 B');
  assert.equal(dashRes.tinyRate, '0 B/s');
  assert.equal(dashRes.lowFracRate, '0 B/s');
  assert.equal(dashRes.highFracRate, '1 B/s');
  assert.equal(dashRes.nearOneRate, '1 B/s');
  assert.equal(dashRes.oneKB, '1 KB');
  assert.equal(dashRes.oneMB, '1.0 MB');
  for (const text of Object.values(dashRes)) {
    assert.doesNotMatch(text, /undefined|NaN|Infinity/i);
  }

  const chartSrc = fs.readFileSync(path.join(JS_ROOT, 'components', 'dashboard-trend-chart.js'), 'utf8');
  const chartSandbox = { window: {}, console, Math, Number, String, Array, Object, Date, Map, Set, Intl };
  chartSandbox.globalThis = chartSandbox;
  vm.createContext(chartSandbox);
  vm.runInContext(chartSrc, chartSandbox);
  const helpers = chartSandbox.window.MeridianTrendChart && chartSandbox.window.MeridianTrendChart._test;
  if (helpers && typeof helpers.formatAxisValue === 'function') {
    for (const sample of [0, -1, NaN, Infinity, 0.001, 0.3, 0.776, 0.99, 1024]) {
      const speedText = helpers.formatAxisValue(sample, 'speed');
      const trafficText = helpers.formatAxisValue(sample, 'traffic');
      assert.doesNotMatch(speedText, /undefined|NaN|Infinity/i);
      assert.doesNotMatch(trafficText, /undefined|NaN|Infinity/i);
    }
    assert.equal(helpers.formatAxisValue(0.776, 'speed'), '1 B/s');
    assert.equal(helpers.formatAxisValue(0.3, 'speed'), '0 B/s');
  } else {
    assert.match(chartSrc, /Math\.max\(0,\s*Math\.min\(BINARY_UNITS\.length - 1,\s*Math\.floor\(Math\.log\(val\) \/ Math\.log\(1024\)\)\)\)/);
  }
});
