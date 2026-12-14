'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const ROOT = path.join(__dirname, '..');
const JS_ROOT = path.join(ROOT, 'web', 'static', 'js');

function readSource(rel) {
  return fs.readFileSync(path.join(ROOT, rel), 'utf8');
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

const flush = async () => {
  for (let i = 0; i < 10; i++) await Promise.resolve();
};

function makeClassList(initial = []) {
  const set = new Set(initial);
  return {
    add(...names) { names.forEach(n => set.add(n)); },
    remove(...names) { names.forEach(n => set.delete(n)); },
    contains(name) { return set.has(name); },
    toggle(name, force) {
      const next = force === undefined ? !set.has(name) : Boolean(force);
      if (next) set.add(name); else set.delete(name);
      return next;
    },
    _set: set,
  };
}

function makeSimpleEl(id, extra = {}) {
  const attrs = new Map();
  const listeners = new Map();
  return {
    id,
    value: '',
    textContent: '',
    innerHTML: '',
    hidden: false,
    disabled: false,
    checked: false,
    readOnly: false,
    isConnected: true,
    tabIndex: 0,
    dataset: {},
    style: {},
    classList: makeClassList(),
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.get(k) ?? null; },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    dispatch(type, event = {}) {
      const ev = { target: this, preventDefault() {}, stopPropagation() {}, ...event };
      for (const fn of listeners.get(type) || []) fn(ev);
      if (typeof this['on' + type] === 'function') this['on' + type](ev);
    },
    querySelector() { return null; },
    querySelectorAll() { return []; },
    focus() {},
    ...extra,
  };
}

// --- [P1-15] dashboard.js stale bootstrap preserves live SSE Agent telemetry ---

test('P1-15: stale dashboard bootstrap preserves live SSE Agent telemetry fields while updating site metadata', async () => {
  const elements = {
    'console-bootstrap-error': makeSimpleEl('console-bootstrap-error', { hidden: true }),
    's-cache': makeSimpleEl('s-cache'),
    's-total': makeSimpleEl('s-total'),
    's-running': makeSimpleEl('s-running'),
    's-traffic': makeSimpleEl('s-traffic'),
    's-requests': makeSimpleEl('s-requests'),
    's-uptime': makeSimpleEl('s-uptime'),
    'dash-table': makeSimpleEl('dash-table'),
    'dashboard-trend-site': makeSimpleEl('dashboard-trend-site', { value: 'all' }),
    'console-current-download': makeSimpleEl('console-current-download'),
    'console-current-upload': makeSimpleEl('console-current-upload'),
  };
  let bootstrapResponse = null;
  const sandbox = {
    console, Date, Math, Number, String, Array, Object, Set, Map, JSON,
    Router: { current: 'dashboard' },
    Toast: { error() {}, success() {}, info() {} },
    esc: s => String(s ?? ''),
    API: {
      dashboardBootstrap: async () => bootstrapResponse,
      dashboardTrends: async () => ({ range: 'realtime', points: [], realtime_points: [], summary: {} }),
    },
    document: {
      getElementById: id => elements[id] || null,
      querySelector: () => null,
      querySelectorAll: () => [],
      documentElement: { getAttribute: () => 'light' },
      body: { classList: makeClassList() },
    },
    window: { location: { protocol: 'https:', host: 'panel.example.test' } },
    setInterval() { return 1; },
    clearInterval() {},
    setTimeout() { return 0; },
    clearTimeout() {},
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/dashboard.js'), sandbox, { filename: 'dashboard.js' });

  // Seed initial site & apply a newer SSE snapshot (rev 12, ts 50000)
  vm.runInContext(`
    dashboardSites = [{
      id: 7, name: 'Old Name', public_host: 's7.example.test', target_url: 'https://origin.example.test',
      running: true, monthly_traffic: 100, traffic_used: 200, cache_size_bytes: 8192,
    }];
    dashboardSitesInitialized = true;
    updateDashboardLive({
      realtime_epoch: 'ep-1',
      realtime_revision: 12,
      generated_at_ms: 50000,
      billing_mode: 'outbound',
      total_sites: 1,
      running_sites: 1,
      monthly_traffic: 987654,
      live_sites: [{
        id: 7,
        running: true,
        monthly_traffic: 987654,
        traffic_used: 1234567,
        sampled_at_ms: 49900,
        agent_runtime: true,
        agent_node_id: 4,
        agent_sampled_at_ms: 49900,
        agent_received_at_ms: 49950,
        agent_rate_received_at_ms: 49960,
        agent_rate_valid: true,
        agent_download_bps: 4096,
        agent_upload_bps: 1024,
        cache_size_bytes: 8192,
      }],
    });
  `, sandbox);

  // Now a stale bootstrap arrives (rev 9, ts 45000) with updated site name but stale/missing live telemetry
  bootstrapResponse = {
    sites: [{
      id: 7,
      name: 'Renamed Site',
      public_host: 's7.example.test',
      target_url: 'https://origin.example.test',
      running: false,
      monthly_traffic: 100,
      traffic_used: 200,
      cache_size_bytes: 512,
    }],
    snapshot: {
      realtime_epoch: 'ep-1',
      realtime_revision: 9,
      generated_at_ms: 45000,
      total_sites: 1,
      running_sites: 0,
      monthly_traffic: 100,
      live_sites: [{ id: 7, running: false, monthly_traffic: 100, traffic_used: 200 }],
    },
  };
  await sandbox.loadDashboardBootstrap();

  const site = vm.runInContext('dashboardSites[0]', sandbox);
  assert.equal(site.name, 'Renamed Site', 'static metadata from bootstrap should still update');
  assert.equal(site.running, true);
  assert.equal(site.monthly_traffic, 987654);
  assert.equal(site.traffic_used, 1234567);
  assert.equal(site.agent_runtime, true);
  assert.equal(site.agent_node_id, 4);
  assert.equal(site.agent_sampled_at_ms, 49900);
  assert.equal(site.agent_received_at_ms, 49950);
  assert.equal(site.agent_rate_received_at_ms, 49960);
  assert.equal(site.agent_rate_valid, true);
  assert.equal(site.agent_download_bps, 4096);
  assert.equal(site.agent_upload_bps, 1024);
  assert.equal(site.cache_size_bytes, 8192);
  assert.deepEqual(JSON.parse(JSON.stringify(site._liveSpeed)), { down: 4096, up: 1024 });
});

// --- [P2-20] dashboard.js unapplied custom range & stale fetch guard ---

test('P2-20: clicking custom aborts in-flight trend fetch, skips API until Apply, and blocks stale response clobber', async () => {
  const rangeButtons = ['realtime', 'hour', '6h', 'day', '7d', 'month', 'custom'].map(v =>
    makeSimpleEl(`range-${v}`, { dataset: { trendRange: v } }),
  );
  const elements = {
    'dashboard-trend-site': makeSimpleEl('dashboard-trend-site', { value: 'all' }),
    'dashboard-trend-custom': makeSimpleEl('dashboard-trend-custom', { hidden: true }),
    'dashboard-trend-start': makeSimpleEl('dashboard-trend-start'),
    'dashboard-trend-end': makeSimpleEl('dashboard-trend-end'),
    'dashboard-trend-apply': makeSimpleEl('dashboard-trend-apply'),
    'dashboard-trend-custom-error': makeSimpleEl('dashboard-trend-custom-error', { hidden: true }),
    'console-trend-load-error': makeSimpleEl('console-trend-load-error', { hidden: true }),
    'console-trend-loading': makeSimpleEl('console-trend-loading', { hidden: true }),
    'dashboard-trend-timezone': makeSimpleEl('dashboard-trend-timezone'),
  };
  const calls = [];
  const pendingHour = deferred();
  const sandbox = {
    console, Date, Math, Number, String, Array, Object, Set, Map,
    Router: { current: 'dashboard' },
    Toast: { error() {}, success() {}, info() {} },
    esc: s => String(s ?? ''),
    API: {
      dashboardTrends: (siteId, range, start, end, signal) => {
        calls.push({ siteId, range, start, end, signal });
        return pendingHour.promise;
      },
    },
    document: {
      getElementById: id => elements[id] || null,
      querySelectorAll: sel => (sel === '[data-trend-range]' ? rangeButtons : []),
      documentElement: { getAttribute: () => 'light' },
      body: { classList: makeClassList() },
    },
    setInterval() { return 1; },
    clearInterval() {},
    setTimeout() { return 0; },
    clearTimeout() {},
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/dashboard.js'), sandbox, { filename: 'dashboard.js' });

  sandbox.setupDashboardTrendControls();
  const hourBtn = rangeButtons.find(b => b.dataset.trendRange === 'hour');
  const customBtn = rangeButtons.find(b => b.dataset.trendRange === 'custom');

  // Start an hour fetch
  hourBtn.onclick();
  assert.equal(calls.length, 1);
  assert.equal(calls[0].range, 'hour');
  assert.equal(calls[0].signal.aborted, false);

  // Switch to custom: must abort hour fetch immediately and not fire a custom API call
  customBtn.onclick();
  assert.equal(calls[0].signal.aborted, true, 'clicking custom must abort in-flight trend fetch');
  assert.equal(calls.length, 1);
  assert.ok(elements['dashboard-trend-start'].value, 'default start input should be populated');
  assert.ok(elements['dashboard-trend-end'].value, 'default end input should be populated');

  // Calling loadDashboardTrends() directly while custom is unapplied (e.g. re-entry/retry) must skip API
  await sandbox.loadDashboardTrends();
  assert.equal(calls.length, 1, 'unapplied custom range must not send 400 API request');

  // Even if the stale hour promise resolves after user typed custom inputs, it must not clobber inputs or trend data
  elements['dashboard-trend-start'].value = '2026-09-01T01:00';
  elements['dashboard-trend-end'].value = '2026-09-01T05:00';
  // Simulate a fetch implementation that ignores abort signal
  calls[0].signal.aborted = false;
  pendingHour.resolve({ range: 'hour', points: [{ timestamp_ms: 1000 }], summary: {} });
  await flush();
  assert.equal(vm.runInContext('dashboardTrendData', sandbox), null, 'stale hour response must not overwrite dashboardTrendData');
  assert.equal(elements['dashboard-trend-start'].value, '2026-09-01T01:00');
  assert.equal(elements['dashboard-trend-end'].value, '2026-09-01T05:00');
});

// --- [P1-16] & [P2-24] sites.js legacy "both" ingress option & double-submit guard ---

function makeSiteModalHarness(capabilities = {}) {
  const elements = new Map();
  const updates = [];
  const creates = [];
  const errors = [];
  const successes = [];
  const decode = v => String(v || '').replaceAll('&amp;', '&').replaceAll('&quot;', '"').replaceAll('&#39;', "'");
  const parseAttrs = text => Object.fromEntries([...text.matchAll(/([\w-]+)(?:="([^"]*)")?/g)]
    .map(([, k, v]) => [k, v === undefined ? true : decode(v)]));

  function createEl(id, attrs = {}) {
    const listeners = new Map();
    const el = {
      id,
      tagName: '',
      value: attrs.value || '',
      checked: attrs.checked === true,
      disabled: attrs.disabled === true,
      hidden: attrs.hidden === true,
      required: attrs.required === true,
      isConnected: true,
      textContent: '',
      dataset: {},
      style: {},
      classList: makeClassList(),
      ownedIDs: [],
      options: [],
      addEventListener(type, fn) {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      querySelectorAll() { return []; },
      querySelector() { return null; },
      focus() {},
    };
    let html = '';
    Object.defineProperty(el, 'innerHTML', {
      get: () => html,
      set(markup) {
        html = String(markup);
        el.ownedIDs.forEach(oid => {
          const old = elements.get(oid);
          if (old) old.isConnected = false;
          elements.delete(oid);
        });
        el.ownedIDs = [];
        for (const [, tag, text] of html.matchAll(/<([a-z][\w-]*)\b([^>]*)>/gi)) {
          const a = parseAttrs(text);
          if (!a.id) continue;
          const child = createEl(a.id, a);
          child.tagName = tag.toUpperCase();
          el.ownedIDs.push(child.id);
        }
        for (const [, text, contents] of html.matchAll(/<(?:select|textarea)\b([^>]*)>([\s\S]*?)<\/(?:select|textarea)>/g)) {
          const ctrl = elements.get(parseAttrs(text).id);
          if (!ctrl) continue;
          if (ctrl.tagName === 'TEXTAREA') {
            ctrl.value = contents;
          } else {
            const opts = [...contents.matchAll(/<option\b([^>]*)>/g)].map(([, oa]) => parseAttrs(oa));
            ctrl.options = opts;
            let currentVal = String((opts.find(o => o.selected === true) || opts[0] || {}).value || '');
            // Model browser <select>.value semantics: assigning a value not in <option> list yields ''
            Object.defineProperty(ctrl, 'value', {
              get: () => currentVal,
              set(next) {
                const str = String(next ?? '');
                currentVal = opts.some(o => String(o.value) === str) ? str : '';
              },
              configurable: true,
            });
          }
        }
      },
    });
    elements.set(id, el);
    return el;
  }

  const getEl = id => elements.get(id) || createEl(id);
  const sandbox = {
    console, URL, Date, Math, Number, String, Array, Object, Set, Map, JSON,
    window: { location: { protocol: 'https:', hostname: 'panel.example.test', port: '9090', origin: 'https://panel.example.test:9090' }, setTimeout: () => 0, clearTimeout: () => {} },
    document: { getElementById: getEl, querySelectorAll: () => [], querySelector: () => null },
    Router: { current: 'sites' },
    esc: s => String(s ?? ''),
    openModal() {},
    closeModal() {},
    beginModalIntent() { return { id: 1 }; },
    isModalIntentCurrent() { return true; },
    loadSites() {},
    Toast: { error: m => errors.push(m), success: m => successes.push(m), info() {} },
    API: {
      ingressCapabilities: async () => ({
        host_only_available: true,
        domain_prefix_available: true,
        panel_tls_enabled: true,
        route_domain: 'example.test',
        upstream_headers_available: true,
        ...capabilities,
      }),
      listSites: async () => [],
      getActiveWatchHistory: async () => ({ items: [] }),
      updateSite: async (id, data) => { updates.push({ id, data }); return { id, ...data }; },
      createSite: async data => { creates.push(data); return { id: 99, ...data }; },
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/sites.js'), sandbox, { filename: 'sites.js' });
  return { sandbox, getEl, updates, creates, errors, successes };
}

test('P1-16: editing legacy ingress_mode=both site renders option, shows port, and preserves both on save', async () => {
  const h = makeSiteModalHarness();
  await h.sandbox.showSiteModal({
    id: 5,
    name: 'Legacy Both Site',
    target_url: 'https://origin.example.test:443',
    ingress_mode: 'both',
    listen_port: 8443,
    public_host: 'legacy.example.test',
    ua_mode: 'passthrough',
  });

  const ingress = h.getEl('m-ingress-mode');
  assert.ok(ingress.options.some(o => o.value === 'both'), '<option value="both"> must be rendered for legacy both site');
  assert.equal(ingress.value, 'both');
  assert.equal(h.getEl('m-port-group').hidden, false, '#m-port-group must stay visible');
  assert.equal(h.getEl('m-port').value, '8443');
  assert.equal(h.getEl('m-public-host-group').hidden, false);

  await h.getEl('m-submit').onclick();
  assert.deepEqual(h.errors, []);
  assert.equal(h.updates.length, 1);
  assert.equal(h.updates[0].data.ingress_mode, 'both');
  assert.equal(h.updates[0].data.listen_port, 8443);
  assert.equal(h.updates[0].data.public_host, 'legacy.example.test');

  // Create modal must NOT offer legacy 'both'
  await h.sandbox.showSiteModal(null);
  assert.equal(h.getEl('m-ingress-mode').options.some(o => o.value === 'both'), false);
});

test('P2-24: site modal submit prevents double submission and re-enables button after error', async () => {
  const h = makeSiteModalHarness();
  const firstPending = deferred();
  let createCalls = 0;
  h.sandbox.API.createSite = data => {
    createCalls++;
    h.creates.push(data);
    return createCalls === 1 ? firstPending.promise : Promise.resolve({ id: 100 });
  };

  await h.sandbox.showSiteModal(null);
  h.getEl('m-name').value = 'New Site';
  h.getEl('m-target-address').value = 'https://origin.example.test';
  h.getEl('m-target-port').value = '443';
  h.getEl('m-route-prefix').value = 'emby1';

  const submitBtn = h.getEl('m-submit');
  const first = submitBtn.onclick();
  assert.equal(submitBtn.disabled, true, '#m-submit must be disabled while request is in flight');

  // Second click while in flight must be ignored
  const second = submitBtn.onclick();
  await second;
  assert.equal(createCalls, 1, 'double click must not fire a second createSite request');

  // Fail the first request -> button must re-enable and accept retry
  firstPending.reject(new Error('network error'));
  await first;
  assert.equal(submitBtn.disabled, false, '#m-submit must re-enable after error');
  assert.deepEqual(h.errors, ['network error']);

  await submitBtn.onclick();
  assert.equal(createCalls, 2, 'retry after error should succeed');
});

// --- [P1-17], [P2-21], [P2-22] watch-history.js & style.css ---

function makeWatchHistoryHarness() {
  const elements = new Map();
  const errors = [];
  const successes = [];
  const getEl = id => elements.get(id) || null;
  const bodyClasses = makeClassList();
  const sandbox = {
    console, Date, Math, Number, String, Array, Object, Set, Map, JSON, URL, URLSearchParams,
    setTimeout() { return 0; },
    clearTimeout() {},
    window: { setTimeout() { return 0; }, clearTimeout() {} },
    Router: { current: 'watch-history' },
    Toast: { error: m => errors.push(m), success: m => successes.push(m), info() {} },
    esc: s => String(s ?? ''),
    confirm: () => true,
    document: {
      activeElement: null,
      body: { classList: bodyClasses, insertAdjacentHTML() {} },
      getElementById: getEl,
      querySelectorAll: () => [],
      addEventListener() {},
      removeEventListener() {},
    },
    API: {
      listSites: async () => [],
      getTMDBSettings: async () => ({ enabled: false, configured: false }),
      getActiveWatchHistory: async () => ({ items: [] }),
      getWatchHistory: async () => ({ items: [] }),
      getWatchHistoryStats: async () => ({ summary: {}, users: [] }),
      listWatchBans: async () => ({ items: [] }),
      createWatchBan: async () => ({ ok: true }),
      deleteWatchBan: async () => ({ ok: true }),
      clearWatchHistory: async () => ({ ok: true }),
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/watch-history.js'), sandbox, { filename: 'watch-history.js' });
  return { sandbox, elements, errors, successes, bodyClasses };
}

test('P1-17: watch-history Tab 2 search query only filters stats and resets on route re-entry', () => {
  const h = makeWatchHistoryHarness();
  vm.runInContext(`
    watchHistoryState.query = 'alice';
    watchHistoryState.selectedUser = 'bob';
  `, h.sandbox);

  const histFilters = h.sandbox.watchHistoryFilters(true);
  const liveFilters = h.sandbox.watchHistoryLiveFilters();
  const statsFilters = h.sandbox.watchHistoryStatsFilters();

  assert.equal(histFilters.q, undefined, 'Tab 1 history filters must not include Tab 2 query');
  assert.equal(histFilters.user_name, 'bob', 'Tab 1 history filters must still honor selectedUser');
  assert.equal(liveFilters.q, undefined, 'Tab 1 live filters must not include Tab 2 query');
  assert.equal(liveFilters.user_name, 'bob', 'Tab 1 live filters must still honor selectedUser');
  assert.equal(statsFilters.q, 'alice', 'Tab 2 stats filters must include query');

  // Re-entering route resets watchHistoryState.query
  const page = makeSimpleEl('page-watch-history');
  h.elements.set('page-watch-history', page);
  for (const id of [
    'watch-history-site', 'watch-history-type', 'watch-history-range',
    'watch-history-account-search', 'watch-history-refresh',
    'watch-history-clear', 'watch-history-more',
  ]) {
    h.elements.set(id, makeSimpleEl(id));
  }
  h.sandbox.renderWatchHistory();
  assert.equal(vm.runInContext('watchHistoryState.query', h.sandbox), '', 'route re-entry must reset search query');
});

test('P2-21: watch-history async ban/unban/clear guard 401/off-route and loadWatchHistory resets loading in finally', async () => {
  const h = makeWatchHistoryHarness();
  let historyFetches = 0;
  h.sandbox.API.getWatchHistory = async () => { historyFetches++; return { items: [] }; };

  const page = makeSimpleEl('page-watch-history');
  h.elements.set('page-watch-history', page);
  h.elements.set('watch-ban-username', makeSimpleEl('watch-ban-username', { value: 'alice' }));
  h.elements.set('watch-ban-host', makeSimpleEl('watch-ban-host', { value: 'emby.example.test' }));
  h.elements.set('watch-ban-reason', makeSimpleEl('watch-ban-reason', { value: 'shared' }));
  h.elements.set('watch-ban-submit', makeSimpleEl('watch-ban-submit'));
  h.elements.set('watch-history-clear', makeSimpleEl('watch-history-clear'));

  // 1) Ban submit returning null (401) must not toast or reload
  h.sandbox.API.createWatchBan = async () => null;
  await h.sandbox.watchHistorySubmitBanForm({ preventDefault() {} });
  assert.equal(h.successes.length, 0);
  assert.equal(historyFetches, 0);

  // 2) Ban submit resolving after route exit must not toast or reload
  const pendingBan = deferred();
  h.sandbox.API.createWatchBan = () => pendingBan.promise;
  const banTask = h.sandbox.watchHistorySubmitBanForm({ preventDefault() {} });
  h.sandbox.Router.current = 'sites';
  pendingBan.resolve({ ok: true });
  await banTask;
  assert.equal(h.successes.length, 0);
  assert.equal(historyFetches, 0);

  // 3) Unban resolving after route exit must not toast or reload
  h.sandbox.Router.current = 'watch-history';
  const pendingUnban = deferred();
  h.sandbox.API.deleteWatchBan = () => pendingUnban.promise;
  const unbanTask = h.sandbox.watchHistoryUnban({ id: 5, user_name: 'alice', backend_host: 'emby.example.test' });
  h.sandbox.Router.current = 'sites';
  pendingUnban.resolve({ ok: true });
  await unbanTask;
  assert.equal(h.successes.length, 0);
  assert.equal(historyFetches, 0);

  // 4) Clear resolving after route exit must not toast or reload
  h.sandbox.Router.current = 'watch-history';
  const pendingClear = deferred();
  h.sandbox.API.clearWatchHistory = () => pendingClear.promise;
  const clearTask = h.sandbox.clearVisibleWatchHistory();
  h.sandbox.Router.current = 'sites';
  pendingClear.resolve({ ok: true });
  await clearTask;
  assert.equal(h.successes.length, 0);
  assert.equal(historyFetches, 0);

  // 5) loadWatchHistory while off-route returns early without setting loading = true
  h.sandbox.Router.current = 'sites';
  await h.sandbox.loadWatchHistory(true);
  assert.equal(vm.runInContext('watchHistoryState.loading', h.sandbox), false);
  assert.equal(historyFetches, 0);

  // 6) loadWatchHistory that becomes off-route mid-flight resets loading = false in finally
  h.sandbox.Router.current = 'watch-history';
  const pendingLoad = deferred();
  h.sandbox.API.getWatchHistory = () => pendingLoad.promise;
  const loadTask = h.sandbox.loadWatchHistory(true);
  assert.equal(vm.runInContext('watchHistoryState.loading', h.sandbox), true);
  h.sandbox.Router.current = 'sites';
  pendingLoad.resolve({ items: [] });
  await loadTask;
  assert.equal(vm.runInContext('watchHistoryState.loading', h.sandbox), false, 'loading must reset to false in finally');
});

test('P2-22: ban modal scroll lock CSS rule exists and Tab focus trap includes ban modal form controls', () => {
  const css = readSource('web/static/css/style.css');
  assert.match(css, /body\.watch-history-modal-open\s*\{\s*overflow:\s*hidden;\s*\}/);

  const h = makeWatchHistoryHarness();
  let capturedSelector = '';
  const userInput = { hidden: false, offsetParent: {}, focus() { h.sandbox.document.activeElement = userInput; } };
  const submitBtn = { hidden: false, offsetParent: {}, focus() { h.sandbox.document.activeElement = submitBtn; } };
  const dialog = {
    querySelectorAll(sel) {
      capturedSelector = sel;
      return [userInput, submitBtn];
    },
    contains(el) { return el === userInput || el === submitBtn; },
  };
  const banModal = { hidden: false, querySelector: sel => (sel === '[role="dialog"]' ? dialog : null) };
  h.elements.set('watch-history-ban-modal', banModal);

  h.sandbox.document.activeElement = submitBtn;
  let prevented = 0;
  h.sandbox.watchHistoryTrapDialogFocus({ key: 'Tab', shiftKey: false, preventDefault() { prevented++; } });
  assert.match(capturedSelector, /\binput\b/);
  assert.match(capturedSelector, /\bselect\b/);
  assert.match(capturedSelector, /\btextarea\b/);
  assert.equal(h.sandbox.document.activeElement, userInput, 'Tab on last button must wrap to first input in ban modal');

  h.sandbox.watchHistoryTrapDialogFocus({ key: 'Tab', shiftKey: true, preventDefault() { prevented++; } });
  assert.equal(h.sandbox.document.activeElement, submitBtn, 'Shift+Tab on first input must wrap to last button in ban modal');
  assert.equal(prevented, 2);
});

// --- [P2-23] telegram-report.js initial load failure with draft keeps retry UI visible ---

test('P2-23: initial Telegram load failure still shows retry banner even when operator typed a draft', async () => {
  const fields = new Map();
  const toasts = [];
  const getEl = id => {
    if (!fields.has(id)) fields.set(id, makeSimpleEl(id));
    return fields.get(id);
  };
  const pendingLoad = deferred();
  const sandbox = {
    console, Date, Number, String, Object, Array,
    Router: { current: 'telegram-report' },
    Toast: { error: m => toasts.push(m), success() {} },
    esc: s => String(s ?? ''),
    settingsPageFrame: (_a, _t, _d, content) => content,
    bindGlobalSettingsNav() {},
    document: { getElementById: getEl },
    API: {
      getTelegramReportSettings: () => pendingLoad.promise,
      saveTelegramReportSettings: async d => d,
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/telegram-report.js'), sandbox, { filename: 'telegram-report.js' });

  sandbox.renderTelegramReport();
  assert.equal(getEl('telegram-save').disabled, true);
  assert.equal(getEl('telegram-test').disabled, true);

  // User types a draft before initial read settles
  getEl('telegram-chat-id').value = '-100999';

  // Initial load fails (wasLoaded === false)
  pendingLoad.reject(new Error('backend offline'));
  await flush();

  assert.equal(getEl('telegram-load-error').hidden, false, 'retry banner must stay visible on initial load failure');
  assert.match(getEl('telegram-error-message').textContent, /backend offline/);
  assert.equal(getEl('telegram-save').disabled, true);
  assert.ok(toasts.some(m => m.includes('backend offline')));
});

// --- [P2-25] request-logs.js region poll lock & clearRequestLogs off-route guard ---

test('P2-25: stale region poll finally does not clear active lock after re-entry and clearRequestLogs guards off-route', async () => {
  const firstPoll = deferred();
  const secondPoll = deferred();
  const pendingClear = deferred();
  let pollCalls = 0;
  let logCalls = 0;
  const toasts = [];
  const elements = {
    'page-request-logs': makeSimpleEl('page-request-logs'),
    'request-log-from': makeSimpleEl('request-log-from', { value: '2026-08-05' }),
    'request-log-to': makeSimpleEl('request-log-to', { value: '2026-08-06' }),
    'request-log-search': makeSimpleEl('request-log-search', { value: '' }),
    'request-log-body': makeSimpleEl('request-log-body'),
    'request-log-summary': makeSimpleEl('request-log-summary'),
    'request-log-refresh': makeSimpleEl('request-log-refresh'),
    'request-log-clear': makeSimpleEl('request-log-clear'),
    'request-cache-clear': makeSimpleEl('request-cache-clear'),
  };
  const sandbox = {
    console, Date, Number, String, Math, Map, Set, Array, Object,
    Router: { current: 'request-logs' },
    Toast: { error: m => toasts.push(['error', m]), success: m => toasts.push(['success', m]) },
    esc: s => String(s ?? ''),
    confirm: () => true,
    setTimeout() { return 1; },
    clearTimeout() {},
    setInterval() { return 1; },
    clearInterval() {},
    document: {
      getElementById: id => elements[id] || null,
      querySelectorAll: () => [],
      querySelector: () => null,
    },
    API: {
      resolveRequestLogRegions: () => {
        pollCalls++;
        return pollCalls === 1 ? firstPoll.promise : secondPoll.promise;
      },
      clearRequestLogs: () => pendingClear.promise,
      getRequestLogs: async () => { logCalls++; return { logs: [] }; },
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/request-logs.js'), sandbox, { filename: 'request-logs.js' });

  // Seed pending IP and start gen 1 region poll
  vm.runInContext(`
    requestLogEntries.set(1, { id: 1, client_ip: '203.0.113.10', client_region: '查询中' });
  `, sandbox);
  const poll1 = sandbox.requestLogPollPendingRegions();
  assert.equal(vm.runInContext('requestLogPendingRegionLoading', sandbox), true);

  // Route exit + re-entry bumps requestLogRenderGeneration and starts gen 2 poll
  sandbox.stopRequestLogRefresh();
  vm.runInContext(`
    requestLogEntries.set(2, { id: 2, client_ip: '203.0.113.11', client_region: '查询中' });
  `, sandbox);
  const poll2 = sandbox.requestLogPollPendingRegions();
  assert.equal(vm.runInContext('requestLogPendingRegionLoading', sandbox), true);

  // Gen 1 settles while gen 2 is still in flight -> must NOT clear gen 2's lock
  firstPoll.resolve({ regions: { '203.0.113.10': 'CN' } });
  await poll1;
  assert.equal(vm.runInContext('requestLogPendingRegionLoading', sandbox), true, 'gen 1 finally must not clobber gen 2 lock');

  // Gen 2 settles -> lock clears
  secondPoll.resolve({ regions: { '203.0.113.11': 'US' } });
  await poll2;
  assert.equal(vm.runInContext('requestLogPendingRegionLoading', sandbox), false);

  // clearRequestLogs resolving after route exit must not toast or reload
  const clearTask = sandbox.clearRequestLogs();
  sandbox.Router.current = 'sites';
  pendingClear.resolve({ ok: true });
  await clearTask;
  assert.equal(toasts.length, 0);
  assert.equal(logCalls, 0);

  // Direct loadRequestLogs while off-route must return early
  await sandbox.loadRequestLogs();
  assert.equal(logCalls, 0);
});

// --- [P2-26] nodes.js stale handleNodeAction finally does not clobber active nodeActionPending ---

test('P2-26: stale handleNodeAction finally does not delete active nodeActionPending or toast after route re-entry', async () => {
  const deleteGen1 = deferred();
  const deleteGen2 = deferred();
  let deleteCalls = 0;
  let loadNodesCalls = 0;
  const toasts = [];
  const sandbox = {
    console, URL, Date, Number, String, Math, Map, Set, Array, Object,
    location: { origin: 'https://panel.example.test:9090', port: '9090' },
    Router: { current: 'nodes' },
    Toast: {
      error: m => toasts.push(['error', m]),
      success: m => toasts.push(['success', m]),
      info: m => toasts.push(['info', m]),
    },
    esc: s => String(s ?? ''),
    confirm: () => true,
    setInterval() { return 1; },
    clearInterval() {},
    setTimeout() { return 1; },
    clearTimeout() {},
    document: { getElementById: () => null, querySelectorAll: () => [] },
    beginModalIntent() { return { id: 1 }; },
    isModalIntentCurrent() { return true; },
    invalidateModalIntent() { return false; },
    API: {
      deleteNode: () => {
        deleteCalls++;
        return deleteCalls === 1 ? deleteGen1.promise : deleteGen2.promise;
      },
      getNodes: async () => { loadNodesCalls++; return { nodes: [], scheduler: {} }; },
      getSiteSchedules: async () => ({ sites: [] }),
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/nodes.js'), sandbox, { filename: 'nodes.js' });

  vm.runInContext(`nodesSnapshot = { nodes: [{ id: 42, name: 'edge-1' }], scheduler: {} };`, sandbox);
  const btn1 = { dataset: { action: 'delete', id: '42' }, disabled: false, isConnected: true };
  const btn2 = { dataset: { action: 'delete', id: '42' }, disabled: false, isConnected: true };

  // Gen 1 delete starts
  const action1 = sandbox.handleNodeAction({ target: { closest: () => btn1 } });
  assert.equal(vm.runInContext('nodeActionPending.has(42)', sandbox), true);

  // Leave nodes & re-enter (bumps nodesPageGeneration and creates a new nodeActionPending Set)
  sandbox.stopNodesRefresh();
  btn1.isConnected = false;

  // Gen 2 delete starts on the same node ID 42
  const action2 = sandbox.handleNodeAction({ target: { closest: () => btn2 } });
  assert.equal(vm.runInContext('nodeActionPending.has(42)', sandbox), true);

  // Gen 1 rejects while gen 2 is active -> must NOT clear gen 2's pending entry or fire Toast.error
  deleteGen1.reject(new Error('stale gen1 failure'));
  await action1;
  assert.equal(vm.runInContext('nodeActionPending.has(42)', sandbox), true, 'gen 1 finally must not delete gen 2 pending ID');
  assert.equal(toasts.length, 0, 'gen 1 error must not toast after route re-entry');
  assert.equal(btn2.disabled, true);

  // Gen 2 succeeds -> clears gen 2's pending entry
  deleteGen2.resolve({ ok: true });
  await action2;
  assert.equal(vm.runInContext('nodeActionPending.has(42)', sandbox), false);
  assert.ok(toasts.some(([kind]) => kind === 'success'));
  assert.equal(loadNodesCalls, 1);
});

// --- [P2-27] global-settings.js TLS preview port & #p-cert-issue enable after save with draft ---

test('P2-27: TLS initial preview uses status listen_port and save unlocks #p-cert-issue when formRevision changed', async () => {
  const fields = new Map();
  const toasts = [];
  const decode = v => String(v || '').replaceAll('&quot;', '"').replaceAll('&#39;', "'")
    .replaceAll('&lt;', '<').replaceAll('&gt;', '>').replaceAll('&amp;', '&');
  const parseAttrs = src => Object.fromEntries([...src.matchAll(/([\w-]+)(?:="([^"]*)")?/g)]
    .map(([, k, v]) => [k, v === undefined ? true : decode(v)]));

  function buildEl(tag, attrs = {}) {
    const el = makeSimpleEl(attrs.id || '', {
      tagName: tag.toUpperCase(),
      value: String(attrs.value ?? ''),
      checked: attrs.checked === true,
      disabled: attrs.disabled === true,
      hidden: attrs.hidden === true,
      children: [],
    });
    let markup = '';
    Object.defineProperty(el, 'innerHTML', {
      get: () => markup,
      set(val) {
        markup = String(val);
        el.children = [];
        const stack = [el];
        const voids = new Set(['input', 'img', 'br', 'hr']);
        for (const tok of markup.matchAll(/<\/?([a-z][\w-]*)\b([^>]*)>|([^<]+)/gi)) {
          if (!tok[1]) { stack.at(-1).textContent += decode(tok[3] || ''); continue; }
          const t = tok[1].toLowerCase();
          if (tok[0].startsWith('</')) {
            for (let i = stack.length - 1; i > 0; i--) {
              if (stack[i].tagName.toLowerCase() === t) { stack.length = i; break; }
            }
            continue;
          }
          const child = buildEl(t, parseAttrs(tok[2]));
          stack.at(-1).children.push(child);
          if (!voids.has(t) && !tok[0].endsWith('/>')) stack.push(child);
        }
      },
    });
    if (el.id) fields.set(el.id, el);
    return el;
  }

  buildEl('div', { id: 'page-settings-tls' });
  const pendingSave = deferred();
  let certStatus = {
    available: true,
    configured: false,
    settings_configured: false,
    issuing: false,
    panel_domain: 'panel.example.test',
    wildcard_domain: '*.example.test',
    listen_port: 8443,
    active_listen_port: 9090,
    acme_email: '',
    dns_api_token: '',
  };
  const sandbox = {
    console, Date, Number, String, Object, Array, Map, Set,
    Router: { current: 'settings-tls' },
    Toast: { error: m => toasts.push(['error', m]), success: m => toasts.push(['success', m]) },
    esc: s => String(s ?? ''),
    window: { location: { protocol: 'http:', hostname: 'panel.example.test', port: '9090' }, confirm: () => true },
    renderPanelCertificateStatus: () => '<span>status</span>',
    document: {
      getElementById: id => fields.get(id) || null,
      querySelectorAll: () => [],
      querySelector: () => null,
      documentElement: { style: { setProperty() {} } },
    },
    API: {
      panelCertificate: async () => ({ ...certStatus }),
      savePanelSettings: () => pendingSave.promise,
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/global-settings.js'), sandbox, { filename: 'global-settings.js' });

  await sandbox.renderTLSSettings();
  // Initial preview must use listen_port (8443), not window.location.port (9090)
  assert.equal(fields.get('p-panel-address-preview').textContent, 'https://panel.example.test:8443');
  assert.equal(fields.get('p-cert-issue').disabled, true, 'issue button starts disabled before settings_configured');

  // Click Save, then edit ACME email while save is in flight (bumping formRevision)
  const saveTask = fields.get('p-cert-save').onclick();
  fields.get('p-acme-email').value = 'ops@example.test';
  fields.get('p-acme-email').dispatch('input');

  pendingSave.resolve({ ...certStatus, settings_configured: true });
  await saveTask;
  await flush();

  assert.equal(fields.get('p-acme-email').value, 'ops@example.test', 'in-flight ACME email edit must be preserved');
  assert.equal(fields.get('p-cert-issue').disabled, false, '#p-cert-issue must be enabled once settings_configured becomes true');

  // Also verify listen_port=443 omits :443 in initial preview
  certStatus = { ...certStatus, listen_port: 443, settings_configured: true };
  await sandbox.renderTLSSettings();
  assert.equal(fields.get('p-panel-address-preview').textContent, 'https://panel.example.test');
});

test('Pass-2 M5: console.css locks scroll for watch-history modals and routePrefixForSite supports legacy both', () => {
  const consoleCSS = readSource('web/static/css/console.css');
  assert.match(consoleCSS, /body\.console-shell\.watch-history-modal-open[\s\S]*?overflow:\s*hidden/);
  assert.match(consoleCSS, /body\.console-shell\.watch-history-dialog-open[\s\S]*?overflow:\s*hidden/);
  assert.match(consoleCSS, /body\.console-shell\.watch-history-image-open[\s\S]*?overflow:\s*hidden/);

  const h = makeSiteModalHarness();
  assert.equal(
    h.sandbox.routePrefixForSite({ ingress_mode: 'both', public_host: 'legacy.example.test' }, 'example.test'),
    'legacy',
    'legacy both site must populate route prefix in edit modal'
  );
});

test('Pass-2 M5: toggleSiteAction blocks concurrent double-click and guards off-route completion', async () => {
  const h = makeSiteModalHarness();
  const pending = deferred();
  let calls = 0;
  h.sandbox.API.toggleSite = () => {
    calls++;
    return pending.promise;
  };
  const btn = { disabled: false, isConnected: true };
  const first = h.sandbox.window.toggleSiteAction(7, btn);
  const second = h.sandbox.window.toggleSiteAction(7, btn);
  assert.equal(calls, 1, 'second click while in flight must be ignored');
  assert.equal(btn.disabled, true);

  h.sandbox.Router.current = 'dashboard';
  pending.resolve({ enabled: false });
  await Promise.all([first, second]);
  assert.equal(h.successes.length, 0, 'off-route completion must not toast');
  assert.equal(btn.disabled, false);
});

test('Pass-2 M5: request-logs clearRequestLogs/clearAssetCache ignore 401 undefined return', async () => {
  const toasts = [];
  const sandbox = {
    console, Date, Number, String, Object, Array, Map, Set, URLSearchParams,
    Router: { current: 'request-logs' },
    Toast: { error: m => toasts.push(['error', m]), success: m => toasts.push(['success', m]) },
    confirm: () => true,
    window: { setTimeout: () => 0, clearTimeout: () => {}, localStorage: { getItem: () => null, setItem() {} } },
    document: { getElementById: () => null, querySelectorAll: () => [], querySelector: () => null },
    API: {
      clearRequestLogs: async () => undefined,
      clearAssetCache: async () => undefined,
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/request-logs.js'), sandbox, { filename: 'request-logs.js' });
  await sandbox.clearRequestLogs();
  await sandbox.clearAssetCache();
  assert.deepEqual(toasts, [], 'HTTP 401 undefined response must not emit success or error toasts');
});

test('Pass-3 M5: sites.js loadSites/persistSiteOrder handle 401 undefined and toggleSiteAction awaits loadSites', async () => {
  const h = makeSiteModalHarness();
  let scheduled = 0;
  h.sandbox.scheduleSitesRefresh = () => { scheduled += 1; };
  h.sandbox.API.ingressCapabilities = async () => ({});
  h.sandbox.API.getActiveWatchHistory = async () => ({ items: [] });
  h.sandbox.API.listSites = async () => undefined;
  const page = makeSimpleEl('page-sites', { isConnected: true });
  const prevGet = h.sandbox.document.getElementById;
  h.sandbox.document.getElementById = id => (id === 'page-sites' ? page : prevGet(id));
  await h.sandbox.loadSites();
  assert.equal(h.errors.length, 0, '401 undefined listSites must not throw TypeError toast');
  assert.equal(scheduled, 0, '401 undefined listSites must not schedule refresh');

  // persistSiteOrder with 401 undefined must not emit success toast
  h.sandbox.API.reorderSites = async () => undefined;
  const grid = {
    dataset: { siteOrder: '1,2' },
    classList: makeClassList(),
    querySelectorAll: () => [{ dataset: { siteId: '2' } }, { dataset: { siteId: '1' } }],
  };
  await h.sandbox.persistSiteOrder(grid);
  assert.equal(h.successes.length, 0, '401 undefined reorderSites must not toast success');
  assert.equal(grid.dataset.siteOrder, '1,2');
});

test('Pass-3 M5: request-logs stopRequestLogRefresh clears loading and preserves queued incremental options', async () => {
  const firstFetch = deferred();
  const secondFetch = deferred();
  const calls = [];
  const elements = {
    'request-log-body': makeSimpleEl('request-log-body', { querySelector: () => null }),
    'request-log-from': makeSimpleEl('request-log-from', { value: '2026-12-10' }),
    'request-log-to': makeSimpleEl('request-log-to', { value: '2026-12-13' }),
    'request-log-search': makeSimpleEl('request-log-search', { value: '' }),
    'request-log-summary': makeSimpleEl('request-log-summary'),
  };
  const sandbox = {
    console, Date, Math, Number, String, Object, Array, Map, Set, URLSearchParams,
    Router: { current: 'request-logs' },
    Toast: { error() {}, success() {} },
    esc: s => String(s ?? ''),
    closeModal() {},
    clearInterval() {},
    clearTimeout() {},
    setTimeout: () => 0,
    window: { setTimeout: () => 0, clearTimeout: () => {}, localStorage: { getItem: () => null, setItem() {} } },
    document: { getElementById: id => elements[id] || null, querySelectorAll: () => [], querySelector: () => null },
    API: {
      getRequestLogs: (params, opts) => {
        calls.push({ params, opts });
        return calls.length === 1 ? firstFetch.promise : secondFetch.promise;
      },
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/request-logs.js'), sandbox, { filename: 'request-logs.js' });

  const first = sandbox.loadRequestLogs({ showLoading: true });
  assert.equal(calls.length, 1);
  // Navigate away and back immediately while first fetch is still pending:
  sandbox.stopRequestLogRefresh();
  const second = sandbox.loadRequestLogs({ showLoading: false });
  assert.equal(calls.length, 2, 'returning to request-logs must not stay blocked by abandoned loading flag');
  firstFetch.resolve({ items: [], dropped: 0 });
  secondFetch.resolve({ items: [], dropped: 0 });
  await Promise.all([first, second]);
});

test('Pass-3 M5: telegram-report and tmdb-settings ignore 401 undefined and TLS restart restores button after timeout', async () => {
  const tgToasts = [];
  const tgBtn = makeSimpleEl('telegram-save', { textContent: '保存' });
  const tgSandbox = {
    console, Date, Number, String, Object, Array,
    Router: { current: 'telegram-report' },
    Toast: { error: m => tgToasts.push(['error', m]), success: m => tgToasts.push(['success', m]) },
    document: { getElementById: id => (id === 'telegram-save' ? tgBtn : null), querySelectorAll: () => [] },
    API: { saveTelegramReportSettings: async () => undefined },
  };
  vm.createContext(tgSandbox);
  vm.runInContext(readSource('web/static/js/pages/telegram-report.js'), tgSandbox, { filename: 'telegram-report.js' });
  vm.runInContext('telegramReportLoaded = true; telegramReportPayload = () => ({ enabled: true });', tgSandbox);
  await tgSandbox.submitTelegramReport(false);
  assert.deepEqual(tgToasts, [], 'telegram-report must ignore HTTP 401 undefined');

  const tmdbToasts = [];
  const tmdbPage = makeSimpleEl('page-settings-tmdb', { isConnected: true });
  const tmdbBtn = makeSimpleEl('tmdb-cache-clear-all', { isConnected: true });
  const tmdbSandbox = {
    console, Date, Number, String, Object, Array,
    Router: { current: 'settings-tmdb' },
    Toast: { error: m => tmdbToasts.push(['error', m]), success: m => tmdbToasts.push(['success', m]) },
    confirm: () => true,
    document: {
      getElementById: id => (id === 'page-settings-tmdb' ? tmdbPage : id === 'tmdb-cache-clear-all' ? tmdbBtn : null),
      querySelectorAll: () => [],
    },
    API: { clearTMDBCache: async () => undefined },
  };
  vm.createContext(tmdbSandbox);
  vm.runInContext(readSource('web/static/js/pages/tmdb-settings.js'), tmdbSandbox, { filename: 'tmdb-settings.js' });
  await tmdbSandbox.clearTMDBCache(true);
  assert.deepEqual(tmdbToasts, [], 'tmdb-settings must ignore HTTP 401 undefined');

  // global-settings TLS restart button re-enabled when waitForPanelRestart times out normally
  const globalSrc = readSource('web/static/js/pages/global-settings.js');
  assert.match(globalSrc, /waitForPanelRestart\(result\.redirect_url\)[\s\S]*?finally\s*\{[\s\S]*?restartButton\.disabled\s*=\s*false/);
});

test('Pass-4 M5: request-logs has_more clears queued incremental options and sites/global-settings guard 401 undefined', async () => {
  const firstPoll = deferred();
  const resyncCall = deferred();
  const calls = [];
  const elements = {
    'request-log-body': makeSimpleEl('request-log-body', { querySelector: () => null }),
    'request-log-from': makeSimpleEl('request-log-from', { value: '2026-12-10' }),
    'request-log-to': makeSimpleEl('request-log-to', { value: '2026-12-13' }),
    'request-log-search': makeSimpleEl('request-log-search', { value: '' }),
    'request-log-summary': makeSimpleEl('request-log-summary'),
  };
  const sandbox = {
    console, Date, Math, Number, String, Object, Array, Map, Set, URLSearchParams,
    Router: { current: 'request-logs' },
    Toast: { error() {}, success() {} },
    esc: s => String(s ?? ''),
    closeModal() {},
    clearInterval() {},
    clearTimeout() {},
    setTimeout: () => 0,
    window: { setTimeout: () => 0, clearTimeout: () => {}, localStorage: { getItem: () => null, setItem() {} } },
    document: { getElementById: id => elements[id] || null, querySelectorAll: () => [], querySelector: () => null },
    API: {
      getRequestLogs: (params, opts) => {
        calls.push({ params, opts });
        return calls.length === 1 ? firstPoll.promise : resyncCall.promise;
      },
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(readSource('web/static/js/pages/request-logs.js'), sandbox, { filename: 'request-logs.js' });
  vm.runInContext(`requestLogLatestID = 100; requestLogAppliedFilters = JSON.stringify(['2026-12-10','2026-12-13','all','all','']);`, sandbox);

  const p1 = sandbox.loadRequestLogs({ showLoading: false, incremental: true, background: true });
  // Simulate a second background tick arriving while first incremental poll is still in flight:
  await sandbox.loadRequestLogs({ showLoading: false, incremental: true, background: true });
  // First poll returns has_more: true -> queued resync MUST drop incremental/after_id.
  firstPoll.resolve({ has_more: true, logs: [] });
  await p1;
  assert.equal(calls.length, 2, 'has_more resync must fire');
  assert.equal(calls[0].params.after_id, 100);
  assert.equal(calls[1].params.after_id, undefined, 'has_more resync must run full top-500 reload without stale after_id');
  resyncCall.resolve({ logs: [] });
  await flush();

  // sites.js remaining 401 guards
  const h = makeSiteModalHarness();
  let scheduled = 0;
  h.sandbox.scheduleSitesRefresh = () => { scheduled += 1; };
  h.sandbox.API.listSites = async () => undefined;
  await h.sandbox.window.editSiteAction(1);
  assert.equal(h.errors.length, 0, 'editSiteAction must ignore 401 undefined');

  h.sandbox.API.reorderSites = async () => undefined;
  const grid = {
    dataset: { siteOrder: '1,2' },
    classList: makeClassList(),
    querySelectorAll: () => [{ dataset: { siteId: '2' } }, { dataset: { siteId: '1' } }],
  };
  await h.sandbox.persistSiteOrder(grid);
  assert.equal(scheduled, 0, 'persistSiteOrder must not schedule refresh on 401 undefined');

  // global-settings.js bindUpdateForm 401 guards
  const globalSrc = readSource('web/static/js/pages/global-settings.js');
  assert.match(globalSrc, /const result = await API\.applySystemUpdate\(\);\s*if \(!result \|\| !isCurrent\(\)\) return;/);
  assert.match(globalSrc, /const status = await API\.systemUpdate\(forceRefresh \? \{ refresh: true \} : undefined\);\s*if \(!status \|\| !isCurrent\(\)\) return;/);
});
