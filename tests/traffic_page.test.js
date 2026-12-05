'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const STATIC_JS = path.join(__dirname, '..', 'web', 'static', 'js');

function readScript(relativePath) {
  return fs.readFileSync(path.join(STATIC_JS, relativePath), 'utf8');
}

function loadInto(sandbox, ...relativePaths) {
  for (const relativePath of relativePaths) {
    vm.runInContext(readScript(relativePath), sandbox, { filename: relativePath });
  }
}

function okJson(body) {
  return { status: 200, ok: true, statusText: 'OK', json: async () => body };
}

function makeCanvasContext() {
  return {
    scale() {}, clearRect() {}, beginPath() {}, moveTo() {}, lineTo() {},
    quadraticCurveTo() {}, stroke() {}, fill() {}, save() {}, restore() {},
    closePath() {}, fillText() {},
    createLinearGradient() { return { addColorStop() {} }; },
  };
}

function makeElement(id, opts) {
  opts = opts || {};
  return {
    id,
    value: opts.value !== undefined ? opts.value : '',
    innerHTML: '',
    textContent: '',
    style: {},
    hidden: false,
    required: false,
    disabled: false,
    onchange: null,
    className: '',
    dataset: {},
    classList: { add() {}, remove() {}, toggle() {} },
    setAttribute() {},
    addEventListener() {},
    focus() {},
    getContext() { return makeCanvasContext(); },
    parentElement: { clientWidth: 800 },
    isConnected: true,
    scrollTop: 0,
    width: undefined,
    height: undefined,
  };
}

function makeDocument(elementsById) {
  const elements = new Map(Object.entries(elementsById || {}));
  return {
    getElementById(id) { return elements.get(id) || null; },
    querySelectorAll() { return []; },
    addEventListener() {},
    body: { classList: { add() {}, remove() {} } },
    activeElement: null,
  };
}

// Loads api.js + dashboard.js (for formatBytes) + traffic.js into one sandbox,
// the way index.html evaluates them as classic <script> tags sharing a global.
function makeTrafficHarness(options) {
  options = options || {};
  const elements = {
    'page-traffic': makeElement('page-traffic'),
    'traffic-site-select': makeElement('traffic-site-select', { value: '1' }),
    'traffic-hours-select': makeElement('traffic-hours-select', { value: '24' }),
    'traffic-totals': makeElement('traffic-totals'),
    trafficChart: makeElement('trafficChart'),
    'dashboard-trend-site': makeElement('dashboard-trend-site'),
    's-requests': makeElement('s-requests'),
    'dashboard-requests-summary': makeElement('dashboard-requests-summary'),
  };

  const intervals = [];
  const cleared = [];
  const calls = [];
  let nextTimerId = 1;
  let resizeListeners = 0;

  const sandbox = {
    window: {
      addEventListener(name) { if (name === 'resize') resizeListeners++; },
      devicePixelRatio: 1,
      localStorage: options.localStorage,
    },
    document: makeDocument(elements),
    Toast: { error() {}, success() {}, info() {} },
    console,
    fetch: async (url, opts) => {
      calls.push(String(url));
      if (options.fetch) return options.fetch(url, opts);
      return okJson({});
    },
    setInterval(cb, ms) { const id = nextTimerId++; intervals.push({ id, ms, cb }); return id; },
    clearInterval(id) { cleared.push(id); },
    setTimeout() { return 0; },
    clearTimeout() {},
    confirm: () => true,
    Router: { current: 'traffic' },
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js', 'components/dashboard-trend-chart.js', 'pages/dashboard.js', 'pages/traffic.js');
  return { sandbox, elements, intervals, cleared, calls, resizeListeners };
}

test('getTrafficSnapshot calls the additive snapshot endpoint; getTraffic is kept', async () => {
  const calls = [];
  const sandbox = {
    window: {},
    fetch: async (url) => { calls.push(String(url)); return okJson({ snapshot: { traffic_used: 7 }, logs: [] }); },
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js');

  const data = await vm.runInContext('API.getTrafficSnapshot(7, 24)', sandbox);
  assert.equal(calls[0], '/api/traffic/7/snapshot?hours=24');
  assert.equal(data.snapshot.traffic_used, 7);
  assert.deepEqual(data.logs, []);

  await vm.runInContext('API.getTraffic(7, 24)', sandbox);
  assert.equal(calls[1], '/api/traffic/7?hours=24', 'legacy getTraffic must remain available unchanged');

  await vm.runInContext('API.getTrafficSnapshot(3)', sandbox);
  assert.equal(calls[2], '/api/traffic/3/snapshot?hours=24', 'hours must default to 24');
});

test('minute series fills missing buckets, aggregates requests, and preserves totals when compacted', () => {
  const sandbox = {
    window: { addEventListener() {} },
    document: {},
    console,
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'pages/traffic.js');

  const now = Date.UTC(2026, 7, 6, 12, 34, 45);
  const series = sandbox.buildMinuteTrafficSeries([
    { recorded_at_ms: now - 60_000, bytes_in: 100, bytes_out: 20, requests: 2 },
    { recorded_at_ms: now, bytes_in: 300, bytes_out: 40, requests: 4 },
  ], 1, now);

  assert.equal(series.minuteCount, 60);
  assert.equal(series.inbound.reduce((sum, value) => sum + value, 0), 400);
  assert.equal(series.outbound.reduce((sum, value) => sum + value, 0), 60);
  assert.equal(series.requests.reduce((sum, value) => sum + value, 0), 6);
  assert.equal(series.inbound[58], 100);
  assert.equal(series.inbound[59], 300);
  assert.equal(series.inbound.slice(0, 58).every(value => value === 0), true);

  const compacted = sandbox.compactTrafficSeries(series, 20);
  assert.equal(compacted.inbound.reduce((sum, value) => sum + value, 0), 400);
  assert.equal(compacted.outbound.reduce((sum, value) => sum + value, 0), 60);
  assert.equal(compacted.requests.reduce((sum, value) => sum + value, 0), 6);
  assert.equal(compacted.timestamps[0], series.start + 2 * 60_000);
  assert.equal(compacted.timestamps.at(-1), series.end);
});

test('traffic wall-clock fallback does not interpret a stored Z as a UTC instant', () => {
  const sandbox = {
    window: { addEventListener() {} },
    document: {},
    console,
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'pages/traffic.js');

  const expectedLocal = new Date(2026, 7, 6, 12, 34, 0).getTime();
  assert.equal(
    sandbox.trafficLogTimestamp({ recorded_at: '2026-08-06T12:34:00Z' }),
    expectedLocal,
  );
});

test('traffic page paints totals from the snapshot and the chart from merged logs in one request', async () => {
  const recordedAt = new Date(Date.now() - 3600000).toISOString();
  const h = makeTrafficHarness({
    fetch: async (url) => {
      if (String(url) === '/api/traffic/1/snapshot?hours=24') {
        return okJson({
          snapshot: {
            id: 1, name: 'Alpha', running: true, traffic_used: 1000000, traffic_quota: 5000000,
            persisted_traffic: 0, bytes_in: 1000000, bytes_out: 0, requests: 3,
          },
          logs: [{ id: 9, site_id: 1, bytes_in: 400000, bytes_out: 600000, recorded_at: recordedAt }],
        });
      }
      return okJson({});
    },
  });

  await vm.runInContext('loadTrafficChart()', h.sandbox);

  assert.deepEqual(
    h.calls,
    ['/api/traffic/1/snapshot?hours=24'],
    'the chart must load from a single snapshot request, not a second listSites call',
  );
  const totals = h.elements['traffic-totals'].innerHTML;
  assert.ok(totals.includes(h.sandbox.formatBytes(400000)), 'inbound total must come from the returned logs');
  assert.ok(totals.includes(h.sandbox.formatBytes(600000)), 'outbound total must come from the returned logs');
  assert.ok(totals.includes(h.sandbox.formatBytes(1000000)), 'cumulative total must come from snapshot.traffic_used');
  assert.ok(
    totals.includes('额度') && totals.includes(h.sandbox.formatBytes(5000000)),
    'quota line must come from snapshot.traffic_quota',
  );
  assert.equal(h.elements.trafficChart.width, 800, 'chart must be drawn from the merged logs');
});

test('no quota line is rendered when the site has no quota', async () => {
  const h = makeTrafficHarness({
    fetch: async (url) => {
      if (String(url) === '/api/traffic/1/snapshot?hours=24') {
        return okJson({ snapshot: { traffic_used: 42, traffic_quota: 0 }, logs: [] });
      }
      return okJson({});
    },
  });

  await vm.runInContext('loadTrafficChart()', h.sandbox);

  const totals = h.elements['traffic-totals'].innerHTML;
  assert.ok(totals.includes(h.sandbox.formatBytes(42)), 'cumulative total must still render');
  assert.ok(!totals.includes('额度'), 'a zero quota must not render a quota line');
});

test('traffic refresh timer ticks every 15s and only while the traffic route is active', () => {
  const h = makeTrafficHarness();
  vm.runInContext('startTrafficRefresh()', h.sandbox);
  assert.equal(h.intervals.length, 1);
  assert.equal(h.intervals[0].ms, 15000);

  const tick = h.intervals[0].cb;
  h.sandbox.Router.current = 'dashboard';
  tick();
  assert.equal(h.calls.length, 0, 'timer must not fetch while another route is active');

  h.sandbox.Router.current = 'traffic';
  tick();
  assert.equal(h.calls.length, 1);
  assert.equal(h.calls[0], '/api/traffic/1/snapshot?hours=24');

  vm.runInContext('stopTrafficRefresh()', h.sandbox);
  assert.deepEqual(h.cleared, [h.intervals[0].id], 'stopTrafficRefresh must clear the interval');
});

test('renderTraffic restarts the timer and never re-registers the resize listener', async () => {
  const h = makeTrafficHarness({
    fetch: async (url) => {
      if (String(url) === '/api/sites') return okJson([{ id: 1, name: 'Alpha' }]);
      if (String(url) === '/api/traffic/1/snapshot?hours=24') return okJson({ snapshot: { traffic_used: 0, traffic_quota: 0 }, logs: [] });
      return okJson({});
    },
  });
  assert.equal(h.resizeListeners, 1, 'resize must be registered once when the script loads');

  await vm.runInContext('renderTraffic()', h.sandbox);
  assert.equal(h.intervals.length, 1);
  assert.equal(h.intervals[0].ms, 15000);

  await vm.runInContext('renderTraffic()', h.sandbox);
  assert.equal(h.intervals.length, 2);
  assert.deepEqual(h.cleared, [h.intervals[0].id], 'a re-render must stop the previous timer before starting a new one');
  assert.equal(h.resizeListeners, 1, 're-rendering must not add another resize listener');
});

test('the retired traffic route redirects to the dashboard', () => {
  const cleared = [];
  let nextTimerId = 1;
  const sandbox = {
    window: { addEventListener() {} },
    document: {
      getElementById() { return null; },
      querySelectorAll() { return []; },
    },
    location: { hash: '#traffic' },
    console,
    setInterval() { return nextTimerId++; },
    clearInterval(id) { cleared.push(id); },
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'pages/traffic.js', 'router.js');

  vm.runInContext('Router.resolve()', sandbox);
  assert.equal(sandbox.location.hash, 'dashboard');
  assert.equal(vm.runInContext('Router.current', sandbox), null);
  assert.deepEqual(cleared, []);
});

test('logout tears down the traffic refresh timer', async () => {
  const elementIds = [
    'page-login', 'app-shell', 'login-footer', 'btn-login', 'setup-token-group',
    'setup-token-input', 'inp-setup-token', 'modal-overlay', 'modal-close',
    'loginForm', 'avatar-btn', 'mobile-logout', 'avatar-initial', 'sidebar-username', 'sidebar-version', 'mobile-version', 'inp-username', 'inp-password',
  ];
  const elements = {};
  const listeners = {};
  for (const id of elementIds) {
    const el = makeElement(id);
    el.addEventListener = (event, cb) => {
      (listeners[id] = listeners[id] || {})[event] = cb;
    };
    elements[id] = el;
  }

  const calls = [];
  const cleared = [];
  let nextTimerId = 1;
  const sandbox = {
    window: { addEventListener() {} },
    document: makeDocument(elements),
    Toast: { error() {}, success() {}, info() {} },
    console,
    confirm: () => true,
    // app.js assigns window.closeModal but reads the bare global at load time
    // (modal-close click handler), which this sandbox must provide up front.
    closeModal() {},
    fetch: async (url) => { calls.push(String(url)); return okJson({ app_version: 'v1.8.3' }); },
    setInterval() { return nextTimerId++; },
    clearInterval(id) { cleared.push(id); },
    setTimeout() { return 0; },
    clearTimeout() {},
    location: { hash: '#dashboard' },
  };
  vm.createContext(sandbox);
  // app.js runs checkAuth() at load; the stub reports an unauthenticated session.
  loadInto(sandbox, 'api.js', 'pages/dashboard.js', 'pages/traffic.js', 'app.js');

  vm.runInContext('startTrafficRefresh()', sandbox);
  const timerId = nextTimerId - 1;

  await sandbox.window.logoutMeridian();

  assert.deepEqual(cleared, [timerId], 'logout must stop the traffic refresh timer');
  assert.ok(calls.includes('/api/auth/logout'), 'logout must POST the session away');
  assert.equal(vm.runInContext('API.authenticated', sandbox), false);
});

test('a late snapshot response cannot paint over a different route', async () => {
  const h = makeTrafficHarness();
  let resolveFetch;
  const gate = new Promise(resolve => { resolveFetch = resolve; });
  h.sandbox.fetch = async () => gate;

  const pending = vm.runInContext('loadTrafficChart()', h.sandbox);
  h.sandbox.Router.current = 'sites';
  resolveFetch(okJson({ snapshot: { traffic_used: 999999 }, logs: [] }));
  await pending;

  assert.equal(h.elements['traffic-totals'].innerHTML, '', 'a response arriving after leaving must not paint totals');
  assert.equal(h.elements.trafficChart.width, undefined, 'a response arriving after leaving must not draw the chart');
});

test('a late snapshot response cannot paint over a different site selection', async () => {
  const h = makeTrafficHarness();
  let resolveFetch;
  const gate = new Promise(resolve => { resolveFetch = resolve; });
  h.sandbox.fetch = async () => gate;

  const pending = vm.runInContext('loadTrafficChart()', h.sandbox);
  h.elements['traffic-site-select'].value = '2';
  resolveFetch(okJson({ snapshot: { traffic_used: 999999 }, logs: [] }));
  await pending;

  assert.equal(h.elements['traffic-totals'].innerHTML, '', 'a response for the old selection must not paint');
  assert.equal(h.elements.trafficChart.width, undefined);
});

test('site list responses arriving after leaving the route are dropped', async () => {
  const h = makeTrafficHarness();
  let resolveFetch;
  const gate = new Promise(resolve => { resolveFetch = resolve; });
  h.sandbox.fetch = async () => gate;

  const pending = vm.runInContext('loadTrafficSites()', h.sandbox);
  h.sandbox.Router.current = 'sites';
  h.sandbox.fetch = async () => { h.calls.push('fetched'); return gate; };
  resolveFetch(okJson([{ id: 1, name: 'Alpha' }]));
  await pending;

  assert.equal(h.elements['traffic-site-select'].innerHTML, '', 'sites must not populate after leaving the page');
  assert.deepEqual(h.calls, [], 'no chart request may follow a dropped site list');
});

test('site list populates the select and auto-loads the chart for the first site', async () => {
  const h = makeTrafficHarness({
    fetch: async (url) => {
      if (String(url) === '/api/sites') return okJson([{ id: 1, name: 'Alpha' }]);
      return okJson({ snapshot: { traffic_used: 0, traffic_quota: 0 }, logs: [] });
    },
  });

  await vm.runInContext('loadTrafficSites()', h.sandbox);

  assert.ok(h.elements['traffic-site-select'].innerHTML.includes('Alpha'), 'select must be populated with the site name');
  assert.deepEqual(h.calls, ['/api/sites', '/api/traffic/1/snapshot?hours=24'], 'populating must trigger one chart load');
});

test('dashboard table paints live traffic_used and the running badge from one /api/sites request', async () => {
  const elements = {
    'dash-table': makeElement('dash-table'),
    's-cache': makeElement('s-cache'),
  };
  const calls = [];
  const sandbox = {
    window: {},
    document: makeDocument(elements),
    console,
    Toast: { error() {}, success() {}, info() {} },
    fetch: async (url) => {
      calls.push(String(url));
      return okJson([
        { id: 1, name: 'Alpha', target_url: 'http://a.example', ua_mode: 'infuse', listen_port: 8001, running: true, traffic_used: 1048576, cache_size_bytes: 2048 },
        { id: 2, name: 'Beta', target_url: 'http://b.example', ua_mode: 'web', listen_port: 8002, running: false, traffic_used: 0, cache_size_bytes: 1024 },
      ]);
    },
    Router: { current: 'dashboard' },
    setInterval() { return 1; },
    clearInterval() {},
    setTimeout() { return 0; },
    clearTimeout() {},
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js', 'pages/dashboard.js');

  await vm.runInContext('loadDashboardTable()', sandbox);

  assert.deepEqual(calls, ['/api/sites'], 'the dashboard table must load from exactly one /api/sites request');
  const html = elements['dash-table'].innerHTML;
  assert.ok(html.includes('Alpha') && html.includes('Beta'), 'every site must be rendered');
  assert.ok(html.indexOf('Alpha') < html.indexOf('Beta'), 'dashboard rows must preserve the persisted /api/sites order');
  assert.ok(html.includes(sandbox.formatBytes(1048576)), 'the authoritative traffic_used must be formatted into the row');
  assert.ok(html.includes(sandbox.formatBytes(2048)), 'each site cache size must be formatted into the row');
  assert.equal(elements['s-cache'].textContent, sandbox.formatBytes(3072), 'the dashboard cache card must sum every site');
  assert.ok(html.includes('运行中') && html.includes('已停止'), 'the running flag must drive the status badge');
  assert.ok(html.includes('↓ 0 B/s') && html.includes('↑ 0 B/s'), 'the table must show a stable zero rate before the first SSE sample');
  assert.ok(!html.includes('dashboard-speed-placeholder'), 'the dashboard must not flash a placeholder while sampling');
});

test('dashboard live speed uses consecutive bidirectional SSE counters and rejects negative resets', async () => {
  const elements = { 'dash-table': makeElement('dash-table'), 's-cache': makeElement('s-cache') };
  let now = 1000;
  const sandbox = {
    window: {}, document: makeDocument(elements), console,
    Date: { now: () => now },
    Toast: { error() {}, success() {}, info() {} },
    fetch: async () => okJson([{ id: 1, name: 'Alpha', target_url: 'http://a.example', ua_mode: 'infuse', listen_port: 8001, running: true, traffic_used: 300, cache_size_bytes: 0 }]),
    Router: { current: 'dashboard' },
    setInterval() { return 1; }, clearInterval() {}, setTimeout() { return 0; }, clearTimeout() {},
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js', 'pages/dashboard.js');
  await vm.runInContext('loadDashboardTable()', sandbox);

  vm.runInContext("updateDashboardSiteSpeeds([{id:1, cumulative_bytes_in:100, cumulative_bytes_out:200, bytes_in:100, bytes_out:200, traffic_used:300}], 0, 'bidirectional')", sandbox);
  assert.ok(elements['dash-table'].innerHTML.includes('↓ 0 B/s'));
  now = 3000;
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, cumulative_bytes_in:2148, cumulative_bytes_out:1048776, bytes_in:2148, bytes_out:1048776, traffic_used:1050924}], 0, 'bidirectional')", sandbox);
  const html = elements['dash-table'].innerHTML;
  assert.ok(html.includes('↓ 512 KB/s'), html);
  assert.ok(html.includes('↑ 1 KB/s'), html);
  const billedSample = vm.runInContext("dashboardRealtimeTrendSamples.get('all').at(-1).traffic_bytes", sandbox);
  assert.equal(billedSample, 2 * (2048 + 1048576), 'bidirectional realtime traffic must count both VPS network legs');

  const trendLength = vm.runInContext("dashboardRealtimeTrendSamples.get('all').length", sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:3000, cumulative_bytes_in:2148, cumulative_bytes_out:1048776, requests:0}], 4000, 'bidirectional')", sandbox);
  assert.equal(vm.runInContext("dashboardRealtimeTrendSamples.get('all').length", sandbox), trendLength + 1, 'an unchanged Agent sample must still append the fixed-cadence realtime point');
  assert.equal(vm.runInContext("dashboardRealtimeTrendSamples.get('all').at(-1).download_bps", sandbox), 512 * 1024, 'an unchanged Agent sample must retain the latest valid rate');

  await vm.runInContext('loadDashboardTable()', sandbox);
  const refreshedHTML = elements['dash-table'].innerHTML;
  assert.ok(refreshedHTML.includes('↓ 512 KB/s'), 'periodic site refresh must preserve the last live download speed');
  assert.ok(refreshedHTML.includes('↑ 1 KB/s'), 'periodic site refresh must preserve the last live upload speed');
  assert.ok(!refreshedHTML.includes('dashboard-speed-placeholder'), 'refreshing site metadata must not flash the speed placeholder');

  now = 5000;
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, cumulative_bytes_in:1, cumulative_bytes_out:1, bytes_in:1, bytes_out:1, traffic_used:2}], 0, 'bidirectional')", sandbox);
  assert.ok(elements['dash-table'].innerHTML.includes('↓ 0 B/s'), 'counter reset must render zero instead of a negative speed or placeholder');
  assert.ok(!elements['dash-table'].innerHTML.includes('dashboard-speed-placeholder'));
});

test('dashboard realtime site breakdown aligns sparse site samples by timestamp', () => {
  const h = makeTrafficHarness();
  const rows = vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    dashboardSites = [{ id: 1, name: 'Alpha' }, { id: 2, name: 'Beta' }];
    dashboardTrendData = { points: [], site_series: [] };
    dashboardRealtimeTrendSiteSamples = new Map([
      ['1', [{ timestamp_ms: 1000, download_bps: 100, upload_bps: 0 }]],
      ['2', [{ timestamp_ms: 1000, download_bps: 200, upload_bps: 0 }]],
    ]);
    return dashboardBuildSiteBreakdown({ timestamp_ms: 2000, download_bps: 300, upload_bps: 0 }, 1, 'speed');
  })()`, h.sandbox);
  const byName = new Map(Array.from(rows, r => [r.name, r]));
  assert.equal(byName.get('Alpha').down, 100, 'the first site should use its latest sample at the hovered time');
  assert.equal(byName.get('Beta').down, 200, 'a sparse second site series must not fall back to zero');
});

test('dashboard all-sites speed keeps the latest rate from asynchronous sites', async () => {
  const elements = { 'dash-table': makeElement('dash-table'), 's-cache': makeElement('s-cache') };
  const sandbox = {
    window: {}, document: makeDocument(elements), console,
    Date: { now: () => 3000 },
    Toast: { error() {}, success() {}, info() {} },
    fetch: async () => okJson([
      { id: 1, name: 'Alpha', target_url: 'http://a.example', ua_mode: 'infuse', listen_port: 8001, running: true, traffic_used: 0, cache_size_bytes: 0 },
      { id: 2, name: 'Beta', target_url: 'http://b.example', ua_mode: 'infuse', listen_port: 8002, running: true, traffic_used: 0, cache_size_bytes: 0 },
    ]),
    Router: { current: 'dashboard' },
    setInterval() { return 1; }, clearInterval() {}, setTimeout() { return 0; }, clearTimeout() {},
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js', 'pages/dashboard.js');
  await vm.runInContext('loadDashboardTable()', sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:1000, cumulative_bytes_in:0, cumulative_bytes_out:0, running:true},{id:2, sampled_at_ms:1000, cumulative_bytes_in:0, cumulative_bytes_out:0, running:true}], 1000, 'outbound')", sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:2000, cumulative_bytes_in:0, cumulative_bytes_out:1000, running:true},{id:2, sampled_at_ms:2000, cumulative_bytes_in:0, cumulative_bytes_out:500, running:true}], 2000, 'outbound')", sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:3000, cumulative_bytes_in:0, cumulative_bytes_out:2000, running:true},{id:2, sampled_at_ms:2000, cumulative_bytes_in:0, cumulative_bytes_out:500, running:true}], 3000, 'outbound')", sandbox);
  const aggregate = vm.runInContext("dashboardRealtimeTrendSamples.get('all').at(-1)", sandbox);
  assert.equal(aggregate.download_bps, 1500, 'aggregate speed must include the last valid sample from both sites');
});

test('dashboard clears a stale site speed even when its sample timestamp is unchanged', async () => {
  const elements = { 'dash-table': makeElement('dash-table'), 's-cache': makeElement('s-cache') };
  const sandbox = {
    window: {}, document: makeDocument(elements), console,
    Date: { now: () => 3000 },
    Toast: { error() {}, success() {}, info() {} },
    fetch: async () => okJson([{ id: 1, name: 'Alpha', target_url: 'http://a.example', ua_mode: 'infuse', listen_port: 8001, running: true, traffic_used: 0, cache_size_bytes: 0 }]),
    Router: { current: 'dashboard' },
    setInterval() { return 1; }, clearInterval() {}, setTimeout() { return 0; }, clearTimeout() {},
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js', 'pages/dashboard.js');
  await vm.runInContext('loadDashboardTable()', sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:1000, cumulative_bytes_in:0, cumulative_bytes_out:0, running:true}], 1000, 'outbound')", sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:2000, cumulative_bytes_in:0, cumulative_bytes_out:1000, running:true}], 2000, 'outbound')", sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:2000, cumulative_bytes_in:0, cumulative_bytes_out:1000, running:false}], 3000, 'outbound')", sandbox);
  assert.ok(elements['dash-table'].innerHTML.includes('↓ 0 B/s'), 'offline sites must not retain their old nonzero speed');
});

test('dashboard does not calculate realtime traffic until billing mode is known', async () => {
  const elements = { 'dash-table': makeElement('dash-table'), 's-cache': makeElement('s-cache') };
  const sandbox = {
    window: {}, document: makeDocument(elements), console,
    Date: { now: () => 2000 },
    Toast: { error() {}, success() {}, info() {} },
    fetch: async () => okJson([{ id: 1, name: 'Alpha', target_url: 'http://a.example', ua_mode: 'infuse', listen_port: 8001, running: true, traffic_used: 0, cache_size_bytes: 0 }]),
    Router: { current: 'dashboard' },
    setInterval() { return 1; }, clearInterval() {}, setTimeout() { return 0; }, clearTimeout() {},
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js', 'pages/dashboard.js');
  await vm.runInContext('loadDashboardTable()', sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:1000, cumulative_bytes_in:0, cumulative_bytes_out:0, running:true}], 1000)", sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:2000, cumulative_bytes_in:100, cumulative_bytes_out:200, running:true}], 2000)", sandbox);
  assert.equal(vm.runInContext("dashboardRealtimeTrendSamples.get('all').at(-1).traffic_bytes", sandbox), undefined);
});

test('dashboard keeps SSE samples that arrive before the site list and across partial payloads', async () => {
  const elements = { 'dash-table': makeElement('dash-table'), 's-cache': makeElement('s-cache') };
  let now = 1000;
  const sandbox = {
    window: {}, document: makeDocument(elements), console,
    Date: { now: () => now },
    Toast: { error() {}, success() {}, info() {} },
    fetch: async () => okJson([{ id: 1, name: 'Alpha', target_url: 'http://a.example', ua_mode: 'infuse', listen_port: 8001, running: true, traffic_used: 300, cache_size_bytes: 0 }]),
    Router: { current: 'dashboard' },
    setInterval() { return 1; }, clearInterval() {}, setTimeout() { return 0; }, clearTimeout() {},
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js', 'pages/dashboard.js');

  vm.runInContext("updateDashboardSiteSpeeds([{id:1, cumulative_bytes_in:100, cumulative_bytes_out:200, bytes_in:100, bytes_out:200, traffic_used:300}], 0, 'bidirectional')", sandbox);
  await vm.runInContext('loadDashboardTable()', sandbox);
  assert.ok(elements['dash-table'].innerHTML.includes('↓ 0 B/s'), 'the first pre-list sample should render a stable zero rate');

  now = 2000;
  vm.runInContext("updateDashboardSiteSpeeds([], 2000, 'bidirectional')", sandbox);
  now = 3000;
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, cumulative_bytes_in:2148, cumulative_bytes_out:1048776, bytes_in:0, bytes_out:0, traffic_used:1050924}], 3000, 'bidirectional')", sandbox);
  assert.ok(elements['dash-table'].innerHTML.includes('↓ 512 KB/s'), 'the sample received before /api/sites must be used');
  assert.ok(elements['dash-table'].innerHTML.includes('↑ 1 KB/s'), 'the bidirectional sample must be retained');
});

test('dashboard overview request count stays on the full month while the chart follows its selected range', () => {
  const h = makeTrafficHarness();
  vm.runInContext(`(() => {
    dashboardTrendState = { siteId: '7', range: 'day', customStart: '', customEnd: '' };
    dashboardTrendData = {
      range: 'day',
      summary: { total_requests: 7, total_traffic: 0, peak_download_bps: 0, peak_upload_bps: 0 },
      points: [{ timestamp_ms: 1, requests: 7 }],
    };
    dashboardUpdateMonthlyRequestSummary({ monthly_requests: 4994, total_requests: 675 });
    dashboardUpdateTrendSummaryBar();
  })()`, h.sandbox);

  assert.equal(h.elements['s-requests'].textContent, `${h.sandbox.formatNumber(4994)} 请求`);
  assert.equal(h.elements['dashboard-requests-summary'].textContent, `${h.sandbox.formatNumber(7)} 次`);
});

test('dashboard trends use dual-layer canvas pointer interaction and dashed crosshairs', () => {
  const chartSource = readScript('components/dashboard-trend-chart.js');
  const css = readScript('../css/console.css');
  assert.match(chartSource, /addEventListener\('pointermove'/);
  assert.match(chartSource, /addEventListener\('pointerdown'/);
  assert.match(chartSource, /setLineDash\(\[4, 4\]\)/);
  assert.match(chartSource, /drawRoundedRect/);
  assert.match(chartSource, /computeTimeTicks/);
  assert.match(css, /\.dtc-overlay-canvas/);
  assert.match(css, /touch-action:\s*pan-y/);
});

test('dashboard realtime trend keeps a rolling 5-minute window and replaces duplicate samples', () => {
  const now = 30 * 60 * 1000;
  const h = makeTrafficHarness();
  h.sandbox.Date = { now: () => now };
  vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    const samples = [
      { timestamp_ms: -1, download_bps: 1 },
      { timestamp_ms: ${now - 6 * 60 * 1000}, download_bps: 2 },
      { timestamp_ms: ${now - 1000}, download_bps: 3 },
    ];
    pruneDashboardRealtimeSamples(samples, ${now});
    dashboardRealtimeTrendSamples = new Map([['all', samples]]);
    upsertDashboardRealtimeSample(samples, { timestamp_ms: ${now - 1000}, download_bps: 9 });
  })()`, h.sandbox);
  const samples = vm.runInContext("dashboardRealtimeTrendSamples.get('all')", h.sandbox);
  assert.deepEqual(Array.from(samples, point => point.timestamp_ms), [1_799_000]);
  assert.equal(samples.at(-1).download_bps, 9, 'a newer sample at the same timestamp must replace the previous value');
});

test('dashboard realtime chart uses a fixed five-minute window with evenly distributed time ticks', () => {
  const h = makeTrafficHarness();
  h.sandbox.Date = class extends Date { static now() { return 180000; } };
  const bounds = vm.runInContext(`dashboardRealtimeChartBounds([
    { timestamp_ms: 1000 },
    { timestamp_ms: 61000 },
    { timestamp_ms: 121000 },
  ])`, h.sandbox);
  assert.equal(bounds.start, -179000);
  assert.equal(bounds.end, 121000);
  assert.equal(bounds.end - bounds.start, 300000);
  const ticks = Array.from(vm.runInContext('DashboardTrendChart.computeTimeTicks(-179000, 121000, 800, "realtime")', h.sandbox));
  assert.ok(ticks.length >= 5, 'realtime axis should show multiple evenly spaced time ticks');
  assert.equal(ticks[0].timestampMS, -179000);
  assert.equal(ticks[ticks.length - 1].timestampMS, 121000);
});

test('dashboard consumes one Controller realtime window for every browser', () => {
  const h = makeTrafficHarness();
  const now = Date.now();
  const result = vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    dashboardRealtimeTrendSamples = new Map([['all', [
      { timestamp_ms: ${now - 5000}, download_bps: 999 },
    ]]]);
    dashboardRealtimeTrendSiteSamples = new Map();
    dashboardMergeServerRealtimePoints({
      realtime_points: [{
        timestamp_ms: ${now - 2000},
        download_bps: 120,
        upload_bps: 4,
        bytes_in: 8,
        bytes_out: 24,
        requests: 2,
        traffic_bytes: 64,
        site_contributions: {
          '7': { timestamp_ms: ${now - 2000}, download_bps: 120, bytes_in: 8, bytes_out: 24, requests: 2, traffic_bytes: 64 },
        },
      }],
    });
    return {
      enabled: dashboardControllerRealtimeEnabled,
      all: dashboardRealtimeTrendSamples.get('all'),
      site: dashboardRealtimeTrendSiteSamples.get('7'),
    };
  })()`, h.sandbox);
  assert.equal(result.enabled, true);
  assert.deepEqual(Array.from(result.all, point => point.timestamp_ms), [now - 2000]);
  assert.equal(result.all[0].download_bps, 120);
  assert.equal(result.site.length, 1);
  assert.equal(result.site[0].bytes_out, 24);
});

test('dashboard keeps the selected site chart live from the Controller SSE point', () => {
  const h = makeTrafficHarness();
  const now = Date.now();
  const result = vm.runInContext(`(() => {
    dashboardTrendState = { siteId: '7', range: 'realtime' };
    dashboardControllerRealtimeEnabled = true;
    dashboardAppendServerRealtimeTrendSample({
      timestamp_ms: ${now},
      site_contributions: {
        '7': { timestamp_ms: ${now}, download_bps: 42, bytes_out: 84 },
      },
    });
    return dashboardRealtimeTrendSamples.get('7');
  })()`, h.sandbox);
  assert.equal(result.length, 1);
  assert.equal(result[0].download_bps, 42);
  assert.equal(result[0].bytes_out, 84);
});

test('dashboard stops generating browser-specific trend points after Controller data arrives', async () => {
  const elements = { 'dash-table': makeElement('dash-table'), 's-cache': makeElement('s-cache') };
  const sandbox = {
    window: {}, document: makeDocument(elements), console,
    Date: { now: () => 3000 },
    Toast: { error() {}, success() {}, info() {} },
    fetch: async () => okJson([{ id: 1, name: 'Alpha', target_url: 'http://a.example', ua_mode: 'infuse', listen_port: 8001, running: true, traffic_used: 0, cache_size_bytes: 0 }]),
    Router: { current: 'dashboard' },
    setInterval() { return 1; }, clearInterval() {}, setTimeout() { return 0; }, clearTimeout() {},
  };
  vm.createContext(sandbox);
  loadInto(sandbox, 'api.js', 'components/dashboard-trend-chart.js', 'pages/dashboard.js');
  await vm.runInContext('loadDashboardTable()', sandbox);
  vm.runInContext(`dashboardMergeServerRealtimePoints({ realtime_points: [{ timestamp_ms: 2000, download_bps: 25, site_contributions: {} }] })`, sandbox);
  vm.runInContext("updateDashboardSiteSpeeds([{id:1, sampled_at_ms:3000, cumulative_bytes_in:0, cumulative_bytes_out:1000, running:true}], 3000, 'outbound')", sandbox);
  assert.equal(vm.runInContext("dashboardRealtimeTrendSamples.get('all').length", sandbox), 1, 'SSE live speed refresh must not add a browser-only timestamp');
  assert.equal(vm.runInContext("dashboardRealtimeTrendSamples.get('all')[0].timestamp_ms", sandbox), 2000);
});

test('dashboard trend tooltip avoids the pointer and flips at chart edges', () => {
  const { sandbox } = makeTrafficHarness();
  const rightEdge = vm.runInContext('DashboardTrendChart.computeTooltipPosition(270, 100, 300, 200, 100, 50)', sandbox);
  assert.equal(rightEdge.left, 136, 'the tooltip should move to the pointer left when the right side is full');
  assert.equal(rightEdge.top, 36, 'the tooltip should sit above the pointer when there is room');
  const topEdge = vm.runInContext('DashboardTrendChart.computeTooltipPosition(100, 10, 300, 200, 100, 50)', sandbox);
  assert.equal(topEdge.left, 114, 'the tooltip should default to the pointer right');
  assert.equal(topEdge.top, 24, 'the tooltip should move below the pointer at the top edge');
  const css = readScript('../css/console.css');
  assert.match(css, /\.dtc-tooltip\s*\{[^}]*pointer-events:\s*none/);
});

test('dashboard zero-value trend scales never render negative or invalid labels', () => {
  const { sandbox } = makeTrafficHarness();
  const reqZero = vm.runInContext('DashboardTrendChart.computeScale(0, "requests")', sandbox);
  assert.deepEqual({ max: reqZero.max, step: reqZero.step, ticks: reqZero.ticks }, { max: 4, step: 1, ticks: 4 });
  const seventeenReq = vm.runInContext('DashboardTrendChart.computeScale(17, "requests")', sandbox);
  assert.ok(seventeenReq.max >= 17 && Number.isInteger(seventeenReq.step));
  assert.equal(vm.runInContext('formatBytes(-5)', sandbox), '0 B');
  assert.equal(vm.runInContext('formatBytes(Number.NaN)', sandbox), '0 B');
  assert.equal(vm.runInContext('DashboardTrendChart.formatAxisValue(0, "speed")', sandbox), '0 B/s');
  assert.equal(vm.runInContext('DashboardTrendChart.formatAxisValue(0, "requests")', sandbox), '0');
});

test('dashboard monotone controls stay inside adjacent value ranges and break on null gaps', () => {
  const { sandbox } = makeTrafficHarness();
  const controls = vm.runInContext(`DashboardTrendChart.monotoneControls([
    { x: 0, y: 20 },
    { x: 10, y: 80 },
    { x: 20, y: 30 },
    { x: 30, y: 60 },
  ])`, sandbox);
  Array.from(controls).forEach((control, index) => {
    const values = [20, 80, 30, 60];
    const min = Math.min(values[index], values[index + 1]);
    const max = Math.max(values[index], values[index + 1]);
    assert.ok(control.cp1y >= min && control.cp1y <= max);
    assert.ok(control.cp2y >= min && control.cp2y <= max);
  });
  const segments = vm.runInContext('DashboardTrendChart.splitContinuousSegments([{ x: 0, y: 10 }, null, { x: 20, y: 30 }])', sandbox);
  assert.equal(segments.length, 2, 'unavailable speed points must cleanly break the continuous line');
});

test('dashboard interval label formats both realtime and historical bucket intervals compactly', () => {
  const { sandbox } = makeTrafficHarness();
  const rtLabel = vm.runInContext(`DashboardTrendChart.formatIntervalLabel({
    timestamp_ms: Date.UTC(2026, 8, 16, 10, 0, 6),
    bucket_start_ms: Date.UTC(2026, 8, 16, 10, 0, 0),
    bucket_end_ms: Date.UTC(2026, 8, 16, 10, 0, 6),
  }, 'realtime', 2)`, sandbox);
  assert.match(rtLabel, / - \d{2}:\d{2}:\d{2}$/);
  assert.equal((rtLabel.match(/2026/g) || []).length, 1);

  const histLabel = vm.runInContext(`DashboardTrendChart.formatIntervalLabel({
    timestamp_ms: Date.UTC(2026, 8, 16, 10, 0, 0),
    bucket_end_ms: Date.UTC(2026, 8, 16, 11, 0, 0),
  }, 'day', 3600)`, sandbox);
  assert.match(histLabel, /\d{2}:\d{2} - \d{2}:\d{2}$/);
});

test('global traffic settings expose reset and no-reset billing cycles', () => {
  const source = readScript('pages/global-settings.js');
  assert.match(source, /setting-traffic-reset-day/);
  assert.match(source, /\['traffic_reset_day', 'setting-traffic-reset-day', 'number'\]/);
  assert.match(source, /短月自动使用该月最后一天/);
  assert.match(source, /不重置（累计流量）/);
  assert.match(source, /s\.traffic_reset_day == null \? 1 : s\.traffic_reset_day/);
});

test('dashboard applies SSE backfill corrections before the next HTTP refresh', () => {
  const fixture = JSON.parse(fs.readFileSync(path.join(__dirname, 'fixtures', 'dashboard_realtime_backfill.json'), 'utf8'));
  const { sandbox } = makeTrafficHarness();
  sandbox.Date = { now: () => 106000 };
  sandbox.fixture = fixture;
  const totals = vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    dashboardTrendData = { range: 'realtime', billing_mode: fixture.billing_mode, live_baselines: {}, points: [] };
    fixture.points.forEach((point, index) => {
      updateDashboardLive({
        generated_at_ms: point.timestamp_ms, billing_mode: fixture.billing_mode, live_sites: [],
        realtime_epoch: fixture.epoch, realtime_base_revision: index, realtime_revision: index + 1,
        realtime_trend: point,
        realtime_updates: index === 3 ? [fixture.correction, point] : [point],
      });
    });
    return dashboardTrendChartPoints().reduce((sum, point) => ({
      bytesIn: sum.bytesIn + point.bytes_in, bytesOut: sum.bytesOut + point.bytes_out,
      requests: sum.requests + point.requests, traffic: sum.traffic + point.traffic_bytes,
    }), { bytesIn: 0, bytesOut: 0, requests: 0, traffic: 0 });
  })()`, sandbox);
  assert.deepEqual({ ...totals }, { bytesIn: 80, bytesOut: 150, requests: 3, traffic: 460 });
});

test('dashboard older HTTP windows cannot undo newer SSE corrections for all or selected sites', () => {
  const fixture = JSON.parse(fs.readFileSync(path.join(__dirname, 'fixtures', 'dashboard_realtime_backfill.json'), 'utf8'));
  const { sandbox } = makeTrafficHarness();
  sandbox.Date = { now: () => 106000 };
  sandbox.fixture = fixture;
  const result = vm.runInContext(`(() => {
    const withSite = point => ({ ...point, site_contributions: { '1': { ...point } } });
    const old = fixture.points.slice(0, 3).map(withSite);
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    dashboardTrendData = { range: 'realtime', billing_mode: fixture.billing_mode, live_baselines: {}, points: [] };
    dashboardMergeServerRealtimePoints({ site_id: 'all', realtime_epoch: fixture.epoch, realtime_revision: 3, realtime_points: old });
    const point = withSite(fixture.points[3]);
    updateDashboardLive({
      generated_at_ms: point.timestamp_ms, billing_mode: fixture.billing_mode, live_sites: [],
      realtime_epoch: fixture.epoch, realtime_base_revision: 3, realtime_revision: 4,
      realtime_trend: point, realtime_updates: [withSite(fixture.correction), point],
    });
    dashboardMergeServerRealtimePoints({ site_id: 'all', realtime_epoch: fixture.epoch, realtime_revision: 3, realtime_points: old });
    const total = () => dashboardTrendChartPoints().reduce((sum, value) => sum + value.bytes_out, 0);
    const all = total();
    dashboardTrendState.siteId = '1';
    dashboardMergeServerRealtimePoints({
      site_id: '1', realtime_epoch: fixture.epoch, realtime_revision: 3,
      realtime_points: fixture.points.slice(0, 3),
    });
    return { all, selected: total() };
  })()`, sandbox);
  assert.deepEqual({ ...result }, { all: 150, selected: 150 });
});

test('dashboard new epochs clear old counters and reject retired epoch responses', () => {
  const { sandbox } = makeTrafficHarness();
  sandbox.Date = { now: () => 110000 };
  const result = vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    dashboardTrendData = { range: 'realtime', billing_mode: 'bidirectional', live_baselines: {}, points: [] };
    updateDashboardLive({
      generated_at_ms: 100000, billing_mode: 'bidirectional', live_sites: [],
      realtime_epoch: 'old-process', realtime_base_revision: 0, realtime_revision: 80,
      realtime_trend: { timestamp_ms: 100000, bytes_in: 0, bytes_out: 1000, requests: 10, traffic_bytes: 2000 },
    });
    updateDashboardLive({
      generated_at_ms: 110000, billing_mode: 'outbound', live_sites: [],
      realtime_epoch: 'new-process', realtime_base_revision: 0, realtime_revision: 1,
      realtime_trend: { timestamp_ms: 110000, bytes_in: 0, bytes_out: 20, requests: 1, traffic_bytes: 20 },
    });
    dashboardMergeServerRealtimePoints({
      site_id: 'all', realtime_epoch: 'old-process', realtime_revision: 81,
      realtime_points: [{ timestamp_ms: 110000, bytes_in: 0, bytes_out: 2000, requests: 20, traffic_bytes: 4000 }],
    });
    return dashboardTrendChartPoints().map(point => ({ outbound: point.bytes_out, traffic: point.traffic_bytes }));
  })()`, sandbox);
  assert.deepEqual(Array.from(result, point => ({ ...point })), [{ outbound: 20, traffic: 20 }]);
});

test('dashboard selected HTTP revisions do not suppress aggregate SSE corrections', () => {
  const { sandbox } = makeTrafficHarness();
  sandbox.Date = { now: () => 104000 };
  const result = vm.runInContext(`(() => {
    const point = (timestamp, first, second) => ({
      timestamp_ms: timestamp, bytes_in: 0, bytes_out: first + second, traffic_bytes: first + second, requests: 0,
      site_contributions: {
        '1': { timestamp_ms: timestamp, bytes_in: 0, bytes_out: first, traffic_bytes: first, requests: 0 },
        '2': { timestamp_ms: timestamp, bytes_in: 0, bytes_out: second, traffic_bytes: second, requests: 0 },
      },
    });
    const old = point(100000, 10, 10), corrected = point(100000, 15, 15), current = point(102000, 20, 30);
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    dashboardMergeServerRealtimePoints({ site_id: 'all', billing_mode: 'outbound', realtime_epoch: 'scope-test', realtime_revision: 1, realtime_points: [old] });
    dashboardTrendState.siteId = '1';
    dashboardMergeServerRealtimePoints({
      site_id: '1', billing_mode: 'outbound', realtime_epoch: 'scope-test', realtime_revision: 3,
      realtime_points: [
        { timestamp_ms: 100000, bytes_in: 0, bytes_out: 99, traffic_bytes: 99, requests: 0 },
        current.site_contributions['1'],
      ],
    });
    updateDashboardLive({
      generated_at_ms: 102000, billing_mode: 'outbound', live_sites: [],
      realtime_epoch: 'scope-test', realtime_revision: 2, realtime_base_revision: 1,
      realtime_trend: current, realtime_updates: [corrected, current],
    });
    return {
      all: dashboardRealtimeTrendSamples.get('all').reduce((sum, value) => sum + value.bytes_out, 0),
      other: dashboardRealtimeTrendSamples.get('2').reduce((sum, value) => sum + value.bytes_out, 0),
      selected: dashboardRealtimeTrendSamples.get('1')[0].bytes_out,
    };
  })()`, sandbox);
  assert.deepEqual({ ...result }, { all: 80, other: 45, selected: 99 });
});

test('dashboard epoch changes cancel obsolete recovery and reset its throttle', () => {
  const { sandbox } = makeTrafficHarness();
  let now = 100000;
  sandbox.Date = { now: () => now };
  sandbox.Router.current = 'dashboard';
  const requests = [];
  sandbox.recoveryFetch = (...args) => new Promise(resolve => requests.push({ args, resolve }));
  vm.runInContext("API.dashboardTrends = (...args) => recoveryFetch(...args)", sandbox);
  vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    dashboardMergeServerRealtimePoints({ site_id: 'all', realtime_epoch: 'epoch-a', realtime_revision: 1, realtime_points: [] });
    updateDashboardLive({
      generated_at_ms: 100000, billing_mode: 'outbound', live_sites: [],
      realtime_epoch: 'epoch-a', realtime_revision: 3, realtime_base_revision: 2,
      realtime_trend: { timestamp_ms: 100000, bytes_in: 0, bytes_out: 20, traffic_bytes: 20, requests: 0 },
    });
  })()`, sandbox);
  assert.equal(requests.length, 1);
  const retiredSignal = requests[0].args[4];
  now = 101000;
  vm.runInContext(`updateDashboardLive({
    generated_at_ms: 101000, billing_mode: 'outbound', live_sites: [],
    realtime_epoch: 'epoch-b', realtime_revision: 10, realtime_base_revision: 9,
    realtime_trend: { timestamp_ms: 101000, bytes_in: 0, bytes_out: 30, traffic_bytes: 30, requests: 0 },
  })`, sandbox);
  assert.equal(retiredSignal.aborted, true);
  assert.equal(requests.length, 2, 'a new epoch must recover without waiting for the retired HTTP request');
  vm.runInContext('stopDashSSE()', sandbox);
  assert.equal(requests[1].args[4].aborted, true);
});

test('dashboard observed protocol rejects late legacy live snapshots', () => {
  const { sandbox } = makeTrafficHarness();
  sandbox.Date = { now: () => 100000 };
  vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    updateDashboardLive({
      generated_at_ms: 100000, billing_mode: 'outbound', live_sites: [],
      realtime_epoch: 'current-epoch', realtime_revision: 1, realtime_base_revision: 0,
      realtime_trend: { timestamp_ms: 100000, bytes_in: 0, bytes_out: 30, traffic_bytes: 30, requests: 0 },
    });
    updateDashboardLive({
      generated_at_ms: 100000, billing_mode: 'outbound', live_sites: [],
      realtime_trend: { timestamp_ms: 100000, bytes_in: 0, bytes_out: 2, traffic_bytes: 2, requests: 0 },
    });
  })()`, sandbox);
  assert.equal(vm.runInContext("dashboardRealtimeTrendSamples.get('all')[0].bytes_out", sandbox), 30);
});

test('dashboard authoritative realtime summaries ignore durable baseline movement', () => {
  const { sandbox } = makeTrafficHarness();
  sandbox.Date = { now: () => 110000 };
  const total = vm.runInContext(`(() => {
    dashboardTrendState = { siteId: 'all', range: 'realtime' };
    dashboardMergeServerRealtimePoints({
      site_id: 'all', realtime_epoch: 'summary-test', realtime_revision: 2, billing_mode: 'outbound',
      realtime_points: [
        { timestamp_ms: 100000, bytes_in: 0, bytes_out: 20, traffic_bytes: 20, requests: 1 },
        { timestamp_ms: 102000, bytes_in: 0, bytes_out: 50, traffic_bytes: 50, requests: 2 },
      ],
    });
    dashboardTrendData = {
      range: 'realtime', billing_mode: 'outbound', as_of_ms: 110000,
      points: [{ timestamp_ms: 100000, bytes_out: 5000, traffic_bytes: 5000, requests: 200 }],
      live_baselines: { '1': { sampled_at_ms: 110000, bytes_out: 5000, requests: 200 } },
      site_series: [{ site_id: 1 }],
    };
    return dashboardTrendChartPoints().reduce((sum, point) => sum + point.traffic_bytes, 0);
  })()`, sandbox);
  assert.equal(total, 70);
});

test('dashboard site gauges use Agent rates and their independent freshness', () => {
  const { sandbox } = makeTrafficHarness();
  const result = vm.runInContext(`(() => {
    const site = {
      id: 1, running: true, sampled_at_ms: 1000, agent_received_at_ms: 1000,
      cumulative_bytes_in: 100, cumulative_bytes_out: 200, requests: 3,
      agent_rate_valid: true, agent_rate_received_at_ms: 1000,
      agent_download_bps: 30, agent_upload_bps: 20,
    };
    updateDashboardSiteSpeeds([site], 1000, 'outbound');
    const first = { ...dashboardLiveSpeeds.get(1) };
    updateDashboardSiteSpeeds([{ ...site, agent_rate_received_at_ms: 2000, agent_download_bps: 80, agent_upload_bps: 40 }], 2000, 'outbound');
    const advanced = { ...dashboardLiveSpeeds.get(1) };
    updateDashboardSiteSpeeds([{ ...site, agent_rate_received_at_ms: 2000, agent_download_bps: 80, agent_upload_bps: 40 }], 9001, 'outbound');
    return { first, advanced, expired: { ...dashboardLiveSpeeds.get(1) } };
  })()`, sandbox);
  assert.deepEqual({ ...result.first }, { down: 30, up: 20 });
  assert.deepEqual({ ...result.advanced }, { down: 80, up: 40 });
  assert.deepEqual({ ...result.expired }, { down: 0, up: 0 });
});

test('console metric tabs update active metric, legend visibility, and redraw shared chart without changing its raw window', () => {
  const h = makeTrafficHarness();
  for (const metric of ['speed', 'requests', 'traffic']) {
    h.elements[`console-tab-${metric}`] = makeElement(`console-tab-${metric}`);
  }
  h.elements['dashboard-trend-legend'] = makeElement('dashboard-trend-legend');
  h.sandbox.document = makeDocument(h.elements);
  vm.runInContext(`
    dashboardTrendState.range = 'realtime';
    dashboardRealtimeTrendSamples.set('all', [{ timestamp_ms: Date.now(), bytes_out: 37, requests: 2 }]);
    globalThis.consoleDrawnMetrics = [];
    renderDashboardTrendChart = () => consoleDrawnMetrics.push(dashboardConsoleMetric);
    dashboardSelectConsoleMetric('traffic');
  `, h.sandbox);
  assert.equal(h.elements['console-tab-traffic'].tabIndex, 0);
  assert.equal(h.elements['dashboard-trend-legend'].hidden, true);
  assert.deepEqual(Array.from(h.sandbox.consoleDrawnMetrics), ['traffic']);
  assert.equal(vm.runInContext("dashboardRealtimeTrendSamples.get('all')[0].bytes_out", h.sandbox), 37);
});

test('console site search preserves expanded details and escapes API text', () => {
  const h = makeTrafficHarness();
  h.elements['dash-table'] = makeElement('dash-table');
  h.sandbox.document = makeDocument(h.elements);
  vm.runInContext(`
    dashboardSitesInitialized = true;
    dashboardSites = [
      { id: 1, name: '影院 <script>', target_url: 'https://cinema.example.com/', public_host: 'watch.example.com', ua_mode: 'infuse', running: true, cache_size_bytes: 2048 },
      { id: 2, name: '备用', running: false }
    ];
    dashboardConsoleExpandedSites.add(1);
    dashboardConsoleQuery = '影院';
    renderDashboardTableRows();
  `, h.sandbox);
  const html = h.elements['dash-table'].innerHTML;
  assert.match(html, /data-console-site="1" open/);
  assert.ok(html.includes('影院 &lt;script&gt;'));
  assert.ok(html.includes('https://cinema.example.com/'));
  assert.ok(html.includes('Infuse') && html.includes('2 KB'));
  assert.doesNotMatch(html, /data-console-site="2"/);
});

test('console bootstrap failure is visible and retains the last site view', async () => {
  const h = makeTrafficHarness();
  h.elements['console-bootstrap-error'] = makeElement('console-bootstrap-error');
  h.elements['dash-table'] = makeElement('dash-table');
  h.elements['dash-table'].innerHTML = 'existing site view';
  h.sandbox.document = makeDocument(h.elements);
  h.sandbox.console = { warn() {}, log() {} };
  h.sandbox.Router.current = 'dashboard';
  vm.runInContext(`
    dashboardSitesInitialized = true;
    API.dashboardBootstrap = () => Promise.reject(new Error('synthetic outage'));
  `, h.sandbox);
  assert.equal(await vm.runInContext('loadDashboardBootstrap()', h.sandbox), null);
  assert.equal(h.elements['console-bootstrap-error'].hidden, false);
  assert.equal(h.elements['dash-table'].innerHTML, 'existing site view');
});

test('console aggregate rate reports unavailable when an Agent gauge has expired', () => {
  const h = makeTrafficHarness();
  h.elements['console-current-download'] = makeElement('console-current-download');
  h.elements['console-current-upload'] = makeElement('console-current-upload');
  h.sandbox.document = makeDocument(h.elements);
  vm.runInContext(`
    dashboardLastSnapshotMS = 14000;
    dashboardSites = [{ id: 1, running: true, agent_received_at_ms: 12000,
      agent_rate_received_at_ms: 7000, agent_rate_valid: true, _liveSpeed: { down: 0, up: 0 } }];
    dashboardUpdateConsoleRates();
  `, h.sandbox);
  assert.equal(h.elements['console-current-download'].textContent, '暂不可用');
  assert.equal(h.elements['console-current-upload'].textContent, '等待实时采样');
});

test('console redraw captures a detail closed before its native toggle event', () => {
  const h = makeTrafficHarness();
  h.elements['dash-table'] = makeElement('dash-table');
  h.elements['dash-table'].querySelectorAll = selector => selector === 'details[data-console-site]'
    ? [{ dataset: { consoleSite: '1' }, open: false }] : [];
  h.sandbox.document = makeDocument(h.elements);
  vm.runInContext(`
    dashboardSitesInitialized = true;
    dashboardSites = [{ id: 1, name: '影院', running: true }];
    dashboardConsoleExpandedSites.add(1);
    renderDashboardTableRows();
  `, h.sandbox);
  assert.doesNotMatch(h.elements['dash-table'].innerHTML, /data-console-site="1" open/);
});
