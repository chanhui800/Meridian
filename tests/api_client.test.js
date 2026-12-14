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
