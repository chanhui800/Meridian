'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const STATIC_JS = path.join(__dirname, '..', 'web', 'static', 'js');

// Loads api.js into a sandbox where fetch/window are injected per test, the
// same way a browser page provides them.
function loadAPIClient() {
  const sandbox = { window: {}, URLSearchParams };
  vm.createContext(sandbox);
  vm.runInContext(
    fs.readFileSync(path.join(STATIC_JS, 'api.js'), 'utf8'),
    sandbox,
    { filename: 'api.js' },
  );
  return sandbox;
}

test('401 on a protected call logs out, reloads, and stops the request flow', async () => {
  const sandbox = loadAPIClient();
  let reloads = 0;
  let logoutCalled = false;
  let bodyParsed = false;
  sandbox.window.location = { reload() { reloads++; } };
  sandbox.fetch = async (url) => {
    if (String(url).endsWith('/api/auth/logout')) {
      logoutCalled = true;
      return { status: 200, ok: true, json: async () => ({}) };
    }
    return {
      status: 401,
      ok: false,
      statusText: 'Unauthorized',
      json: async () => {
        bodyParsed = true;
        return { error: 'session expired' };
      },
    };
  };

  const result = await vm.runInContext('API.request("GET", "/api/dashboard")', sandbox);

  assert.equal(logoutCalled, true, 'logout must be triggered on 401');
  assert.equal(reloads, 1, 'page must reload on 401');
  assert.equal(bodyParsed, false, 'the stale 401 body must not be parsed after logout/reload');
  assert.equal(result, undefined, 'the request must terminate instead of resolving with a value');
});

test('401 on the login endpoint is an ordinary failure the caller can report', async () => {
  const sandbox = loadAPIClient();
  let reloads = 0;
  sandbox.window.location = { reload() { reloads++; } };
  sandbox.fetch = async () => ({
    status: 401,
    ok: false,
    statusText: 'Unauthorized',
    json: async () => ({ error: '用户名或密码错误' }),
  });

  await assert.rejects(
    vm.runInContext('API.request("POST", "/api/auth/login", { username: "a", password: "b" })', sandbox),
    /用户名或密码错误/,
  );
  assert.equal(reloads, 0, 'a failed login must not reload the page');
});

test('dynamic discovery API calls use the exact authenticated paths and verbs', async () => {
  const sandbox = loadAPIClient();
  const requests = [];
  sandbox.fetch = async (url, options) => {
    requests.push({ url, options });
    return {
      status: 200,
      ok: true,
      json: async () => ({ observations: [], dropped_observations: 0 }),
    };
  };

  await vm.runInContext('API.getDynamicObservations("site/42 ?")', sandbox);
  await vm.runInContext('API.deleteDynamicObservations("site/42 ?")', sandbox);

  assert.deepEqual(requests.map(request => [request.options.method, request.url]), [
    ['GET', '/api/sites/site%2F42%20%3F/dynamic-observations'],
    ['DELETE', '/api/sites/site%2F42%20%3F/dynamic-observations'],
  ]);
  for (const request of requests) {
    assert.equal(request.options.credentials, 'same-origin');
    assert.equal(request.options.body, undefined, 'read/clear calls must not send a request body');
    assert.equal(Object.keys(request.options.headers).length, 0);
  }
});

test('account API reads and updates the authenticated administrator', async () => {
  const sandbox = loadAPIClient();
  const requests = [];
  sandbox.fetch = async (url, options) => {
    requests.push({ url: String(url), options });
    return {
      status: 200,
      ok: true,
      statusText: 'OK',
      json: async () => ({ username: 'renamed-admin', role: '管理员' }),
    };
  };

  await vm.runInContext('API.getAccount()', sandbox);
  await vm.runInContext(`API.updateAccount({
    username: "renamed-admin",
    current_password: "current password",
    new_password: "new password value"
  })`, sandbox);

  assert.deepEqual(requests.map(request => [request.options.method, request.url]), [
    ['GET', '/api/account'],
    ['PUT', '/api/account'],
  ]);
  assert.equal(requests[0].options.body, undefined);
  assert.deepEqual(JSON.parse(requests[1].options.body), {
    username: 'renamed-admin',
    current_password: 'current password',
    new_password: 'new password value',
  });
});

test('dashboard trends API encodes a custom minute-precision time range', async () => {
  const sandbox = loadAPIClient();
  const requests = [];
  sandbox.fetch = async (url) => {
    requests.push(String(url));
    return { status: 200, ok: true, json: async () => ({ points: [] }) };
  };

  await vm.runInContext('API.dashboardTrends("all", "custom", "2026-08-18T09:05", "2026-08-18T12:34")', sandbox);
  assert.equal(
    requests[0],
    '/api/dashboard-trends?site_id=all&range=custom&start=2026-08-18T09%3A05&end=2026-08-18T12%3A34',
  );
});

test('only historical NIC requests opt in to machine attribution, including the whole cluster', async () => {
  const sandbox = loadAPIClient();
  const urls = [];
  sandbox.fetch = async url => {
    urls.push(String(url));
    return { status: 200, ok: true, json: async () => ({}) };
  };
  const api = vm.runInContext('API', sandbox);
  for (const [range, target] of [['hour'], ['hour', 'all'], ['day', 'host'], ['7d', 'node:4'], ['realtime', 'node:4']]) {
    await api.dashboardTrends('all', range, '', '', undefined, target);
  }
  assert.deepEqual(urls.map(url => new URLSearchParams(url.split('?')[1]).get('nic_target')), [null, 'all', 'host', 'node:4', null]);
});

test('polls resume once after the last tab, modal or editor blocker clears, including after a focus transfer', async () => {
  const s = loadAPIClient();
  const events = new Map();
  const classes = new Set();
  let resumed = 0, editor = false, observeBody;
  s.document = {
    body: { classList: { contains: name => classes.has(name) } },
    addEventListener: (type, listener) => events.set(type, listener),
    removeEventListener: type => events.delete(type),
  };
  s.MutationObserver = class {
    constructor(callback) { observeBody = callback; }
    observe() {}
    disconnect() { observeBody = null; }
  };
  let details = 0;
  const unsubscribe = s.meridianOnPollingResume(() => { resumed++; }, {
    editing: () => editor,
    resumeDetail: () => { details++; },
  });
  s.document.hidden = true;
  events.get('visibilitychange')();
  classes.add('modal-open');
  observeBody();
  s.document.hidden = false;
  events.get('visibilitychange')();
  assert.equal(resumed, 0);
  assert.equal(details, 1);
  s.document.activeElement = { matches: () => true };
  classes.clear();
  observeBody();
  events.get('focusout')();
  events.get('focusin')();
  await new Promise(setImmediate);
  assert.equal(resumed, 0);
  s.document.activeElement = null;
  events.get('focusout')();
  events.get('click')();
  await new Promise(setImmediate);
  assert.equal(resumed, 1);
  editor = true;
  events.get('change')();
  await new Promise(setImmediate);
  editor = false;
  events.get('click')();
  await new Promise(setImmediate);
  assert.equal(resumed, 2);
  for (const modal of ['watch-history-modal-open', 'watch-history-dialog-open', 'watch-history-image-open']) {
    classes.add(modal);
    assert.equal(s.meridianPollingPaused(), true);
    classes.clear();
  }
  s.document.activeElement = { matches: () => true };
  events.get('focusin')();
  s.document.activeElement = null;
  events.get('focusout')();
  unsubscribe();
  await new Promise(setImmediate);
  assert.equal(resumed, 2);
  assert.equal(events.size, 0);
  assert.equal(observeBody, null);
});

test('list polls wait for editing to finish; a playing item can update independently of its list', async () => {
  const s = loadAPIClient();
  const calls = [];
  const routes = ['sites', 'nodes', 'request-logs', 'watch-history'];
  const fields = new Map();
  const classes = new Set(['modal-open']);
  const body = { classList: { contains: name => classes.has(name) } };
  const modal = { classList: { contains: name => name === 'site-live-modal' } };
  const overlay = { classList: { contains: name => name === 'active' } };
  fields.set('modal', modal);
  fields.set('modal-overlay', overlay);
  fields.set('page-sites', { isConnected: true });
  fields.set('page-watch-history', { isConnected: true });
  fields.set('request-log-body', {});
  s.document = { body, getElementById: id => fields.get(id), querySelectorAll: () => [] };
  s.Router = { current: 'sites' };
  s.isModalIntentCurrent = () => true;
  s.window.setTimeout = callback => { s.tick = callback; return 1; };
  s.window.clearTimeout = () => {};
  for (const route of routes) {
    vm.runInContext(fs.readFileSync(path.join(STATIC_JS, 'pages', `${route}.js`), 'utf8'), s);
  }
  const api = vm.runInContext('API', s);
  api.request = async (method, url) => { calls.push(url); return {}; };
  const background = { background: true };
  await s.loadSites(background);
  s.Router.current = 'nodes';
  await s.loadNodes(false, background);
  s.Router.current = 'request-logs';
  await s.loadRequestLogs(background);
  s.Router.current = 'watch-history';
  await s.loadWatchHistory(true, background);
  assert.deepEqual(calls, []);
  s.Router.current = 'sites';
  vm.runInContext(`siteLiveDetail = { siteID: 11, itemID: 'sample', intent: {} };`, s);
  s.refreshSiteLiveDetails = async () => { calls.push('detail refreshed'); };
  s.scheduleSitesRefresh();
  s.tick();
  await new Promise(setImmediate);
  assert.deepEqual(calls, ['/api/watch-history/active?site_id=11', 'detail refreshed']);
  classes.clear();
  s.Router.current = 'nodes';
  vm.runInContext(`nodesActiveTab = 'routes'; siteScheduleOpen.add(2);`, s);
  await s.loadNodes(false, background);
  assert.equal(calls.length, 2);
  vm.runInContext('siteScheduleOpen.clear()', s);
  await s.loadNodes(false, background);
  assert.ok(calls.includes('/api/nodes'));
});

test('mobile credential inputs disable keyboard text transformations', () => {
  const html = fs.readFileSync(path.join(__dirname, '..', 'web', 'static', 'index.html'), 'utf8');

  for (const id of ['inp-username', 'inp-password', 'inp-setup-token', 'account-username', 'account-current-password', 'account-new-password', 'account-confirm-password']) {
    const source = id.startsWith('account-')
      ? fs.readFileSync(path.join(__dirname, '..', 'web', 'static', 'js', 'pages', 'account.js'), 'utf8')
      : html;
    const input = source.match(new RegExp(`<input\\b(?=[^>]*\\bid="${id}")[^>]*>`));
    assert.ok(input, `missing ${id} input`);
    assert.match(input[0], /\bautocapitalize="none"/);
    assert.match(input[0], /\bautocorrect="off"/);
    assert.match(input[0], /\bspellcheck="false"/);
  }
});

test('API client forwards low fetch priority and supports batch request-log region resolution', async () => {
  const sandbox = loadAPIClient();
  const requests = [];
  sandbox.fetch = async (url, options) => {
    requests.push({ url: String(url), options });
    return { status: 200, ok: true, json: async () => ({ regions: { '1.2.3.4': '中国 · 上海' } }) };
  };

  await vm.runInContext('API.resolveRequestLogRegions(["1.2.3.4"], { priority: "low" })', sandbox);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, '/api/request-logs/regions');
  assert.equal(requests[0].options.method, 'POST');
  assert.equal(requests[0].options.priority, 'low');
  assert.deepEqual(JSON.parse(requests[0].options.body), { ips: ['1.2.3.4'] });
});

test('visibility and backoff helpers pause when hidden and cap retry delays', () => {
  const listeners = new Set();
  const sandbox = {
    window: {},
    URLSearchParams,
    document: {
      hidden: true,
      visibilityState: 'hidden',
      addEventListener(type, fn) { if (type === 'visibilitychange') listeners.add(fn); },
      removeEventListener(type, fn) { if (type === 'visibilitychange') listeners.delete(fn); },
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(fs.readFileSync(path.join(STATIC_JS, 'api.js'), 'utf8'), sandbox, { filename: 'api.js' });

  assert.equal(sandbox.meridianIsPageHidden(), true);
  let resumed = 0;
  const unsub = sandbox.meridianOnPageVisible(() => { resumed += 1; });
  for (const fn of listeners) fn();
  assert.equal(resumed, 0);

  sandbox.document.hidden = false;
  sandbox.document.visibilityState = 'visible';
  assert.equal(sandbox.meridianIsPageHidden(), false);
  for (const fn of listeners) fn();
  assert.equal(resumed, 1);

  unsub();
  assert.equal(listeners.size, 0);
  assert.equal(sandbox.meridianBackoffDelay(5000, 0, 30000), 5000);
  assert.equal(sandbox.meridianBackoffDelay(5000, 1, 30000), 10000);
  assert.equal(sandbox.meridianBackoffDelay(5000, 2, 30000), 20000);
  assert.equal(sandbox.meridianBackoffDelay(5000, 5, 30000), 30000);
});
