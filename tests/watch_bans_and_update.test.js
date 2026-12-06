'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const STATIC_JS = path.join(__dirname, '..', 'web', 'static', 'js');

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

function loadWatchHistorySandbox() {
  const sandbox = {
    window: {
      setTimeout,
      clearTimeout,
    },
    setTimeout,
    clearTimeout,
    URL,
    URLSearchParams,
    console,
    esc(value) {
      return String(value ?? '')
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&#39;');
    },
    API: {},
    Toast: { success() {}, error() {} },
    Router: { current: 'watch-history' },
    document: {
      body: {
        classList: { add() {}, remove() {} },
        insertAdjacentHTML() {},
      },
      getElementById() { return null; },
      querySelectorAll() { return []; },
      addEventListener() {},
      removeEventListener() {},
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(
    fs.readFileSync(path.join(STATIC_JS, 'pages', 'watch-history.js'), 'utf8'),
    sandbox,
    { filename: 'watch-history.js' },
  );
  return sandbox;
}

test('API.systemUpdate sends refresh=1 only when force refresh is requested', async () => {
  const sandbox = loadAPIClient();
  const requests = [];
  sandbox.fetch = async (url, init) => {
    requests.push({ url, method: init?.method || 'GET' });
    return { status: 200, ok: true, json: async () => ({ current_version: 'v1.11.23-pre1' }) };
  };

  await vm.runInContext('API.systemUpdate()', sandbox);
  await vm.runInContext('API.systemUpdate({ refresh: false })', sandbox);
  await vm.runInContext('API.systemUpdate({ refresh: true })', sandbox);

  assert.deepEqual(requests, [
    { url: '/api/system/update', method: 'GET' },
    { url: '/api/system/update', method: 'GET' },
    { url: '/api/system/update?refresh=1', method: 'GET' },
  ]);
});

test('global settings manual check button forces update refresh while initial load uses cached check', () => {
  const source = fs.readFileSync(path.join(STATIC_JS, 'pages', 'global-settings.js'), 'utf8');
  assert.match(source, /API\.systemUpdate\(forceRefresh \? \{ refresh: true \} : undefined\)/);
  assert.match(source, /checkButton\.onclick = \(\) => check\(\{ refresh: true \}\)/);
  assert.match(source, /\n\s*check\(\);\r?\n\}/);
});

test('watch ban and user stats API methods encode paths, query parameters, and payloads', async () => {
  const sandbox = loadAPIClient();
  const requests = [];
  sandbox.fetch = async (url, init) => {
    requests.push({
      url,
      method: init?.method || 'GET',
      body: init?.body ? JSON.parse(init.body) : null,
    });
    return { status: 200, ok: true, json: async () => ({ ok: true }) };
  };

  await vm.runInContext('API.getWatchHistoryStats({ period: "week", site_id: 4, q: "alice" })', sandbox);
  await vm.runInContext('API.getWatchHistory({ user_name: "alice", backend_host: "media.example.com", limit: 20 })', sandbox);
  await vm.runInContext('API.listWatchBans()', sandbox);
  await vm.runInContext('API.createWatchBan({ user_name: "alice", backend_host: "media.example.com", reason: "shared", session_id: 9 })', sandbox);
  await vm.runInContext('API.deleteWatchBan(12)', sandbox);

  assert.deepEqual(requests, [
    { url: '/api/watch-history/stats?period=week&site_id=4&q=alice', method: 'GET', body: null },
    { url: '/api/watch-history?user_name=alice&backend_host=media.example.com&limit=20', method: 'GET', body: null },
    { url: '/api/watch-history/bans', method: 'GET', body: null },
    {
      url: '/api/watch-history/bans',
      method: 'POST',
      body: { user_name: 'alice', backend_host: 'media.example.com', reason: 'shared', session_id: 9 },
    },
    { url: '/api/watch-history/bans/12', method: 'DELETE', body: null },
  ]);
});

test('live watch cards show one-click ban button and hide it once banned while escaping user/host', () => {
  const sandbox = loadWatchHistorySandbox();
  const liveCard = sandbox.watchHistoryCardHTML({
    id: 7,
    title: '沙丘 2',
    media_type: 'movie',
    site_name: '主线路',
    user_name: 'alice<script>',
    backend_host: 'origin.example.com',
    client_name: 'Infuse',
    last_seen_at_ms: 1700000000000,
    is_banned: false,
  }, 0, { live: true, source: 'live' });

  assert.match(liveCard, /class="watch-history-card-ban"/);
  assert.match(liveCard, /封禁观看/);
  assert.doesNotMatch(liveCard, /<script>/);

  const bannedLiveCard = sandbox.watchHistoryCardHTML({
    id: 8,
    title: '沙丘 2',
    media_type: 'movie',
    site_name: '主线路',
    user_name: 'alice',
    backend_host: 'origin.example.com',
    client_name: 'Infuse',
    last_seen_at_ms: 1700000000000,
    is_banned: true,
  }, 1, { live: true, source: 'live' });

  assert.match(bannedLiveCard, /已封禁/);
  assert.doesNotMatch(bannedLiveCard, /class="watch-history-card-ban"/);
});

test('watch stats and ban tables render period counts, linked device/token badges, and escaped fields', () => {
  const sandbox = loadWatchHistorySandbox();
  const elements = {
    'watch-history-stats-summary': { innerHTML: '' },
    'watch-history-stats-body': { innerHTML: '', querySelectorAll() { return []; } },
    'watch-history-stats-section': { querySelectorAll() { return []; } },
    'watch-history-bans-section': {},
    'watch-history-bans-count': { textContent: '' },
    'watch-history-bans-body': { innerHTML: '', querySelectorAll() { return []; } },
  };
  sandbox.document.getElementById = id => elements[id] || null;

  vm.runInContext(`
    watchHistoryState.statsPeriod = 'month';
    watchHistoryState.stats = {
      period: 'month',
      summary: { total_users: 2, total_plays: 14, total_watched_seconds: 7500, active_sessions: 1, active_bans: 1 },
      users: [{
        user_name: 'alice',
        play_count: 10,
        unique_media: 6,
        watched_seconds: 5400,
        device_count: 2,
        active_count: 1,
        backend_hosts: ['emby.example.com'],
        banned_hosts: ['emby.example.com'],
        last_seen_at_ms: 1700000000000,
      }],
    };
    watchHistoryState.bans = [{
      id: 42,
      user_name: 'alice',
      backend_host: 'emby.example.com',
      reason: '共享账号',
      linked_user_id_count: 1,
      linked_device_count: 2,
      linked_token_count: 3,
      created_at_ms: 1700000000000,
    }];
    watchHistoryRenderStats();
    watchHistoryRenderBans();
  `, sandbox);

  assert.match(elements['watch-history-stats-summary'].innerHTML, /统计账号/);
  assert.match(elements['watch-history-stats-summary'].innerHTML, />14</);
  assert.match(elements['watch-history-stats-summary'].innerHTML, /2 小时 5 分/);
  assert.match(elements['watch-history-stats-body'].innerHTML, /alice/);
  assert.match(elements['watch-history-stats-body'].innerHTML, /emby\.example\.com/);
  assert.match(elements['watch-history-stats-body'].innerHTML, /已封/);
  assert.match(elements['watch-history-stats-body'].innerHTML, /1 小时 30 分/);

  assert.equal(elements['watch-history-bans-count'].textContent, '1');
  assert.match(elements['watch-history-bans-body'].innerHTML, /2 设备/);
  assert.match(elements['watch-history-bans-body'].innerHTML, /3 Token/);
  assert.match(elements['watch-history-bans-body'].innerHTML, /解封/);
  assert.match(elements['watch-history-bans-body'].innerHTML, /共享账号/);
});

test('request logs page labels watch_banned termination reason', () => {
  const source = fs.readFileSync(path.join(STATIC_JS, 'pages', 'request-logs.js'), 'utf8');
  assert.match(source, /watch_banned:\s*'观看已封禁'/);
});

test('watch history keeps a single add-ban button and single combobox pickers in ban modal', () => {
  const source = fs.readFileSync(path.join(STATIC_JS, 'pages', 'watch-history.js'), 'utf8');
  assert.doesNotMatch(source, /id="watch-history-add-ban"/);
  assert.match(source, /id="watch-history-bans-add"/);
  assert.doesNotMatch(source, /id="watch-ban-username-select"/);
  assert.doesNotMatch(source, /id="watch-ban-user-chips"/);

  const sandbox = loadWatchHistorySandbox();
  const userInput = { value: 'alice', readOnly: false, setAttribute() {} };
  const hostInput = { value: '', readOnly: false, setAttribute() {} };
  const userMenu = { hidden: true, innerHTML: '', querySelectorAll() { return []; } };
  const hostMenu = { hidden: true, innerHTML: '', querySelectorAll() { return []; } };
  const userToggle = { hidden: false };
  const hostToggle = { hidden: false };
  const metaBox = { textContent: '', classList: { toggle() {} } };
  const map = {
    'watch-ban-username': userInput,
    'watch-ban-host': hostInput,
    'watch-ban-username-menu': userMenu,
    'watch-ban-host-menu': hostMenu,
    'watch-ban-username-toggle': userToggle,
    'watch-ban-host-toggle': hostToggle,
    'watch-ban-linked-meta': metaBox,
  };
  sandbox.document.getElementById = id => map[id] || null;

  vm.runInContext(`
    watchHistoryState.banCandidates = {
      users: [
        { user_name: 'alice', backend_hosts: ['alpha.media.example', 'beta.media.example'] },
        { user_name: 'charlie', backend_hosts: ['alpha.media.example'] },
      ],
      backend_hosts: [
        { host: 'alpha.media.example', site_names: ['亚洲高速节点'] },
        { host: 'beta.media.example', site_names: ['欧洲多线节点'] },
        { host: 'gamma.media.example', site_names: ['北美备用节点'] },
      ],
    };
    watchHistoryState.bans = [{ id: 1, user_name: 'alice', backend_host: 'alpha.media.example' }];
    watchHistoryRefreshBanModalPickers();
  `, sandbox);

  assert.match(userMenu.innerHTML, /data-combo-user="alice"/);
  assert.match(userMenu.innerHTML, /data-combo-user="charlie"/);
  assert.match(hostMenu.innerHTML, /该账号关联后端/);
  assert.match(hostMenu.innerHTML, /全部站点后端/);
  assert.match(hostMenu.innerHTML, /亚洲高速节点 · 已封禁/);
  assert.match(hostMenu.innerHTML, /欧洲多线节点/);
  assert.match(hostMenu.innerHTML, /北美备用节点/);
});

test('watch history workspace tabs switch cleanly between playback, stats, and bans panels', () => {
  const sandbox = loadWatchHistorySandbox();
  const makeBtn = tab => ({
    dataset: { historyTab: tab },
    attrs: {},
    classes: new Set(),
    setAttribute(k, v) { this.attrs[k] = v; },
    classList: { toggle(c, on) { if (on) this._set.add(c); else this._set.delete(c); }, _set: new Set() },
  });
  const btns = [makeBtn('history'), makeBtn('stats'), makeBtn('bans')];
  const panels = {
    'watch-history-panel-history': { hidden: false },
    'watch-history-panel-stats': { hidden: true },
    'watch-history-panel-bans': { hidden: true },
    'watch-history-workspace-nav': { querySelectorAll() { return btns; } },
  };
  sandbox.document.getElementById = id => panels[id] || null;

  sandbox.watchHistorySetTab('stats');
  assert.equal(panels['watch-history-panel-history'].hidden, true);
  assert.equal(panels['watch-history-panel-stats'].hidden, false);
  assert.equal(panels['watch-history-panel-bans'].hidden, true);
  assert.equal(btns[1].attrs['aria-selected'], 'true');

  sandbox.watchHistorySetTab('bans');
  assert.equal(panels['watch-history-panel-bans'].hidden, false);
  assert.equal(panels['watch-history-panel-stats'].hidden, true);
  assert.equal(btns[2].attrs['aria-selected'], 'true');
});
