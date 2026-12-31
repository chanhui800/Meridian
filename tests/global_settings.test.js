'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

function deferred() {
  let resolve, reject;
  const promise = new Promise((fulfill, fail) => { resolve = fulfill; reject = fail; });
  return { promise, resolve, reject };
}

function settingsHarness() {
  const elements = new Map(), styles = new Map(), saved = [], messages = [], reads = [], statusReads = [], timers = new Map();
  let nextTimer = 0, statusCalls = 0;
  const settings = { ui_radius: 6, traffic_billing_mode: 'bidirectional', traffic_reset_day: 1,
    probe_timeout_ms: 8000, ping_cache_minutes: 5, schedule_timezone_offset: 480,
    log_enabled: true, log_level: 'info', log_retention_days: 30, log_batch_size: 50,
    log_retry_count: 3, log_retry_backoff_ms: 100 };
  const attrs = text => Object.fromEntries([...text.matchAll(/([\w-]+)(?:="([^"]*)")?/g)]
    .map(([, key, value]) => [key, value === undefined ? true : value]));
  const createElement = (tag, attributes = {}) => {
    const listeners = new Map(), classes = new Set(String(attributes.class || '').split(/\s+/));
    const element = {
      tagName: tag.toUpperCase(), id: attributes.id || '', isConnected: true,
      value: String(attributes.value ?? ''), checked: attributes.checked === true,
      disabled: attributes.disabled === true, textContent: '', dataset: {}, children: [],
      classList: { toggle(name, active) { if (active) classes.add(name); else classes.delete(name); }, contains: name => classes.has(name) },
      setAttribute() {},
      addEventListener(name, listener) { if (!listeners.has(name)) listeners.set(name, []); listeners.get(name).push(listener); },
      dispatch(name) { for (const listener of listeners.get(name) || []) listener({ target: this }); },
      closest(selector) {
        return selector === '#host-traffic-section' && this.id.startsWith('host-traffic-') ? elements.get('host-traffic-section') : null;
      },
      querySelector(selector) {
        if (selector.startsWith('#')) return elements.get(selector.slice(1)) || null;
        return this.children.find(child => child.classList.contains(selector.slice(1))) || null;
      },
      querySelectorAll(selector) {
        if (selector.includes('[data-settings-section]')) return this.children.filter(child => child.dataset.settingsSection);
        if (selector.includes('[data-setting-choice]')) return [];
        if (selector.includes('input') || selector.includes('select') || selector.includes('textarea')) return [...elements.values()].filter(child => ['INPUT', 'SELECT', 'TEXTAREA'].includes(child.tagName));
        return [];
      },
    };
    for (const [key, value] of Object.entries(attributes)) if (key.startsWith('data-')) element.dataset[key.slice(5).replace(/-([a-z])/g, (_, letter) => letter.toUpperCase())] = value;
    let markup = '';
    const parse = html => {
      markup = String(html);
      element.children = [];
      for (const [, childTag, text] of markup.matchAll(/<([a-z][\w-]*)\b([^>]*)>/gi)) {
        const attributes = attrs(text);
        if (!attributes.id && !attributes['data-settings-section'] && !String(attributes.class || '').includes('settings-content') && !String(attributes.class || '').includes('settings-section-nav')) continue;
        const child = createElement(childTag, attributes);
        element.children.push(child);
      }
      for (const [, text, contents] of markup.matchAll(/<textarea\b([^>]*)>([\s\S]*?)<\/textarea>/g)) {
        const child = elements.get(attrs(text).id);
        if (child) child.value = contents.replaceAll('&lt;', '<').replaceAll('&gt;', '>').replaceAll('&quot;', '"').replaceAll('&amp;', '&');
      }
      for (const [, text, contents] of markup.matchAll(/<select\b([^>]*)>([\s\S]*?)<\/select>/g)) {
        const child = elements.get(attrs(text).id);
        if (!child) continue;
        const options = [...contents.matchAll(/<option\b([^>]*)>/g)].map(([, attributes]) => attrs(attributes));
        child.value = String((options.find(option => option.selected === true) || options[0] || {}).value || '');
      }
    };
    Object.defineProperty(element, 'innerHTML', { get: () => markup, set: parse });
    Object.defineProperty(element, 'outerHTML', { set: parse });
    if (element.id) {
      const old = elements.get(element.id);
      if (old) old.isConnected = false;
      elements.set(element.id, element);
    }
    return element;
  };
  const page = createElement('div', { id: 'page-global-settings' });
  const sandbox = {
    console, Router: { current: 'global-settings' }, esc: value => String(value ?? '').replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;'),
    setTimeout(callback) { const id = ++nextTimer; timers.set(id, callback); return id; },
    clearTimeout(id) { timers.delete(id); },
    document: {
      getElementById: id => elements.get(id) || null,
      querySelector: () => null,
      documentElement: { style: { setProperty(name, value) { styles.set(name, value); } } },
    },
    API: {
      async getSystemSettings() { return reads.length ? reads.shift() : { ...settings }; },
      async saveSystemSettings(payload) { saved.push(JSON.parse(JSON.stringify(payload))); Object.assign(settings, payload); return { ...settings }; },
      async getClientAccessStatus() { statusCalls++; return statusReads.length ? statusReads.shift() : { revision: settings.client_access_revision || 1, nodes: [] }; },
    },
    Toast: { success: message => messages.push(message), error: message => messages.push(message) },
  };
  vm.createContext(sandbox);
  vm.runInContext(fs.readFileSync(path.join(__dirname, '../web/static/js/pages/global-settings.js'), 'utf8'), sandbox);
  return { sandbox, page, settings, saved, messages, reads, statusReads, timers, styles, statusCalls: () => statusCalls, input: id => elements.get(id),
    edit(id, value) { const input = elements.get(id); input.value = String(value); input.dispatch('input'); },
    chooseSection(section) {
      const button = page.querySelectorAll('[data-settings-section]').find(button => button.dataset.settingsSection === section);
      assert.ok(button, `missing ${section} navigation`); button.onclick();
    },
  };
}

const flush = async () => { for (let index = 0; index < 5; index++) await Promise.resolve(); };

test('reopening the host form merges changed fields over the latest server values before enabling save', async () => {
  const h = settingsHarness();
  const original = { traffic_quota: 100 * 2 ** 30, traffic_manual_offset_bytes: 5 * 2 ** 20, billing_mode: 'max', reset_day: 12 };
  const saved = [];
  h.sandbox.API.getHostTraffic = async () => original;
  h.sandbox.API.saveHostTraffic = async payload => { saved.push(payload); return payload; };
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings();
  await flush();
  const latest = deferred();
  h.sandbox.API.getHostTraffic = () => latest.promise;
  h.sandbox.renderGlobalSettings();
  h.edit('host-traffic-quota', 120);
  assert.equal(h.input('host-traffic-save').disabled, true);
  await h.input('host-traffic-save').onclick();
  assert.equal(saved.length, 0);
  latest.resolve({ ...original, reset_day: 18, billing_mode: 'inbound', traffic_manual_offset_bytes: -321321 });
  await flush();
  assert.equal(h.input('host-traffic-save').disabled, false);
  assert.equal(h.input('host-traffic-reset-day').value, '18');
  assert.equal(h.input('host-traffic-billing-mode').value, 'inbound');
  assert.equal(h.input('host-traffic-quota').value, '120');
  await h.input('host-traffic-save').onclick();
  assert.equal(saved.length, 1);
  assert.equal(saved[0].traffic_quota, 120 * 2 ** 30);
  assert.equal(saved[0].reset_day, 18);
  assert.equal(saved[0].billing_mode, 'inbound');
  assert.equal(saved[0].traffic_manual_offset_bytes, -321321);
});

test('host PUT uses the latest billing cycle and carries only non-usage drafts across a rollover', async () => {
  const h = settingsHarness();
  const api = h.sandbox.API;
  const saved = [];
  let state = { billing_mode: 'max', reset_day: 1, traffic_quota: 2 ** 30, traffic_manual_offset_bytes: 5 * 2 ** 20 };
  api.getHostTraffic = async () => state;
  api.saveHostTraffic = async payload => { saved.push(payload); return state; };
  h.sandbox.renderGlobalSettings();
  await flush();
  await h.input('host-traffic-save').onclick();
  assert.equal(Object.hasOwn(saved[0], 'expected_cycle_start_ms'), false);
  state = { ...state, cycle_started_at_ms: 0 };
  h.sandbox.renderGlobalSettings();
  await flush();
  await h.input('host-traffic-save').onclick();
  assert.equal(saved[1].expected_cycle_start_ms, 0);
  h.edit('host-traffic-offset', '1.5');
  h.edit('host-traffic-calibrate', '20');
  h.edit('host-traffic-quota', '120');
  state = { ...state, cycle_started_at_ms: 1800000000000, traffic_manual_offset_bytes: 0 };
  h.sandbox.renderGlobalSettings();
  await flush();
  assert.match(h.messages.at(-1), /账期已更新/);
  await h.input('host-traffic-save').onclick();
  assert.equal(saved[2].expected_cycle_start_ms, state.cycle_started_at_ms);
  assert.equal(saved[2].traffic_quota, 120 * 2 ** 30);
  assert.equal(saved[2].traffic_manual_offset_bytes, 0);
  assert.equal(Object.hasOwn(saved[2], 'calibrated_used_bytes'), false);
});

test('a failed host reload cannot submit the cached billing form and a retry restores the draft', async () => {
  const h = settingsHarness();
  const original = { billing_mode: 'outbound', reset_day: 12, traffic_quota: 2 ** 30 };
  h.sandbox.API.getHostTraffic = async () => original;
  h.sandbox.renderGlobalSettings();
  await flush();
  h.edit('host-traffic-quota', 3);
  h.sandbox.API.getHostTraffic = async () => { throw Error('temporary'); };
  h.sandbox.renderGlobalSettings();
  await flush();
  assert.ok(h.input('host-traffic-retry'));
  h.sandbox.API.getHostTraffic = async () => ({ ...original, reset_day: 21 });
  await h.input('host-traffic-retry').onclick();
  assert.equal(h.input('host-traffic-reset-day').value, '21');
  assert.equal(h.input('host-traffic-quota').value, '3');
  assert.equal(h.input('host-traffic-save').disabled, false);
});

test('host reset day requires an explicit zero and unrelated settings retain byte-precise quota and offset', async () => {
  const h = settingsHarness();
  const original = { traffic_quota: 100 * 2 ** 30 + 357, traffic_manual_offset_bytes: 5 * 2 ** 20, billing_mode: 'max', reset_day: 12 };
  const saved = [];
  h.sandbox.API.getHostTraffic = async () => original;
  h.sandbox.API.saveHostTraffic = async payload => { saved.push(payload); return payload; };
  h.sandbox.renderGlobalSettings();
  await flush();
  h.edit('host-traffic-reset-day', '');
  await h.input('host-traffic-save').onclick();
  assert.equal(saved.length, 0);
  assert.match(h.messages.at(-1), /重置日/);
  h.edit('host-traffic-reset-day', '0');
  await h.input('host-traffic-save').onclick();
  assert.equal(saved[0].reset_day, 0);
  assert.equal(saved[0].traffic_quota, original.traffic_quota);
  assert.equal(saved[0].traffic_manual_offset_bytes, original.traffic_manual_offset_bytes);
  h.edit('host-traffic-offset', '-1.25');
  await h.input('host-traffic-save').onclick();
  assert.equal(saved[1].traffic_manual_offset_bytes, -1.25 * 2 ** 30);
});

test('host billing preserves drafts across unrelated saves and ignores stale reads after a billing save', async () => {
  const h = settingsHarness();
  const api = h.sandbox.API;
  const field = 'host-traffic-quota';
  const quota = () => Number(h.input(field).value);
  const state = val => ({ traffic_quota: val * 1073741824, billing_mode: 'outbound', reset_day: 1 });
  api.getHostTraffic = async () => state(12);
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings();
  await flush();
  assert.equal(quota(), 12);
  h.edit(field, 66);
  h.edit('host-traffic-calibrate', '0');
  h.chooseSection('logs');
  h.chooseSection('system-ui');
  assert.equal(quota(), 66);
  h.edit(field, 77);
  await h.input('settings-save').onclick();
  assert.equal(quota(), 77);
  assert.equal(h.input('host-traffic-calibrate').value, '0');
  const write = deferred();
  api.saveHostTraffic = payload => {
    assert.equal(payload.calibrated_used_bytes, 0);
    assert.equal(payload.traffic_quota, 88 * 1073741824);
    return write.promise;
  };
  h.edit(field, 88);
  const saved = h.input('host-traffic-save').onclick();
  h.edit(field, 99);
  write.resolve(state(88));
  await saved;
  assert.equal(quota(), 99);
  assert.equal(h.input('host-traffic-calibrate').value, '');
  const read = deferred();
  api.getHostTraffic = () => read.promise;
  const pending = h.sandbox.loadGlobalSettings(h.page);
  api.saveHostTraffic = async () => state(111);
  h.edit(field, 111);
  await h.input('host-traffic-save').onclick();
  assert.equal(quota(), 111);
  read.resolve(state(12));
  await pending;
  assert.equal(quota(), 111);
});

test('unavailable host interface reports paused billing while keeping a missing selection removable', () => {
  const { sandbox } = settingsHarness();
  const panel = sandbox.renderHostTrafficPanel({
    interface_name: 'unavailable', billing_interfaces: ['eth7'], available_interfaces: [{ name: 'eth0' }],
  });
  assert.match(panel, /网卡不可用，计费暂停/);
  assert.match(panel, /value="eth7" checked/);
  assert.match(panel, /value="eth0"/);
  assert.doesNotMatch(panel, /unavailable/);
});

test('a delayed settings read cannot undo a successful save or leak its old UI value into a logs save', async () => {
  const h = settingsHarness(), pending = deferred();
  await h.sandbox.loadAppliedSystemSettings();
  h.reads.push(pending.promise);
  h.sandbox.renderGlobalSettings();
  h.edit('setting-ui-radius', 18);
  await h.input('settings-save').onclick();
  assert.equal(h.settings.ui_radius, 18);
  pending.resolve({ ...h.settings, ui_radius: 6 });
  await flush();
  assert.equal(h.input('setting-ui-radius').value, '18');
  assert.equal(h.styles.get('--ui-radius'), '18px');
  h.chooseSection('logs');
  await h.input('settings-save').onclick();
  assert.equal(h.settings.ui_radius, 18);
  assert.equal(Object.hasOwn(h.saved[1], 'ui_radius'), false, 'the logs form must not overwrite unrelated settings');
});

test('an unsaved UI draft survives a status read and a round trip through the logs section', async () => {
  const h = settingsHarness(), pending = deferred();
  await h.sandbox.loadAppliedSystemSettings();
  h.reads.push(pending.promise);
  h.sandbox.renderGlobalSettings();
  h.edit('setting-ui-radius', 18);
  pending.resolve({ ...h.settings, log_retention_days: 60 });
  await flush();
  assert.equal(h.input('setting-ui-radius').value, '18');
  h.chooseSection('logs');
  assert.equal(h.input('setting-log-retention').value, '60');
  h.chooseSection('system-ui');
  assert.equal(h.input('setting-ui-radius').value, '18');
  await h.input('settings-save').onclick();
  assert.equal(Object.hasOwn(h.saved[0], 'log_retention_days'), false);
});

test('an edit made during a save remains a draft after that save completes', async () => {
  const h = settingsHarness(), pending = deferred();
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings();
  await flush();
  h.edit('setting-ui-radius', 18);
  h.sandbox.API.saveSystemSettings = payload => { h.saved.push({ ...payload }); return pending.promise; };
  const save = h.input('settings-save').onclick();
  h.edit('setting-ui-radius', 20);
  pending.resolve({ ...h.settings, ui_radius: 18 });
  await save;
  assert.equal(h.input('setting-ui-radius').value, '20');
  assert.equal(h.styles.get('--ui-radius'), '18px');
});

test('an old bootstrap settings response cannot replace the newer settings page snapshot', async () => {
  const h = settingsHarness(), pending = deferred();
  h.reads.push(pending.promise, { ...h.settings, ui_radius: 18 });
  const bootstrap = h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings();
  await flush();
  pending.resolve({ ...h.settings, ui_radius: 6 });
  await bootstrap;
  assert.equal(h.input('setting-ui-radius').value, '18');
  assert.equal(h.styles.get('--ui-radius'), '18px');
});

test('the logs form submits every visible policy checkbox without unrelated UI fields', async () => {
  const h = settingsHarness();
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings();
  await flush();
  h.chooseSection('logs');
  const policies = [
    ['node', 'node'], ['category', 'category'], ['status', 'status'], ['ip', 'client_ip'],
    ['ua', 'ua'], ['upstream-ua', 'upstream_ua'], ['backend-address', 'backend_address'], ['timeline', 'timeline'],
  ];
  const resourceTypes = ['playback', 'video', 'image', 'metadata', 'api', 'auth', 'subtitle', 'asset', 'websocket'];
  for (const [id] of policies) {
    for (const action of ['write', 'display']) h.input(`setting-${action}-${id}`).checked = false;
  }
  for (const id of resourceTypes) h.input(`setting-write-${id}`).checked = false;
  await h.input('settings-save').onclick();
  for (const [, field] of policies) {
    for (const action of ['write', 'display']) assert.equal(h.saved[0][`log_${action}_${field}`], false, `${action} ${field}`);
  }
  for (const id of resourceTypes) assert.equal(h.saved[0][`log_write_${id}`], false, id);
  assert.equal(Object.hasOwn(h.saved[0], 'ui_radius'), false);
});

test('saving a no-reset billing cycle submits zero and retains the current log policy', async () => {
  const h = settingsHarness();
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings();
  await flush();
  h.edit('setting-traffic-reset-day', 0);
  await h.input('settings-save').onclick();
  assert.equal(h.saved[0].traffic_reset_day, 0);
  assert.equal(h.settings.traffic_reset_day, 0);
  assert.equal(h.settings.log_retention_days, 30);
  assert.equal(Object.hasOwn(h.saved[0], 'log_retention_days'), false);
});

test('country admission is opt-in and saves only its explicit policy with a text allowlist', async () => {
  const h = settingsHarness();
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings(); await flush();
  h.chooseSection('access');
  assert.equal(h.input('setting-client-access-enabled').checked, false);
  assert.equal(h.input('setting-client-access-unknown').checked, false);
  assert.equal(h.input('setting-client-access-countries').value, 'CN');
  h.input('setting-client-access-enabled').checked = true;
  h.edit('setting-client-access-countries', 'CN,HK');
  await h.input('settings-save').onclick();
  assert.deepEqual(h.saved[0], { client_access_enabled: true,
    client_access_allowed_countries: 'CN,HK', client_access_allow_unknown: false,
    client_access_lookup_mode: 'strict', client_access_relay_cidrs: '' });
  const nav = h.sandbox.globalSettingsNav('access');
  assert.ok(nav.indexOf('data-settings-section="access"') < nav.indexOf('data-settings-section="update"'));
  assert.match(nav, /data-settings-section="update"[^>]*>更新<\/button>\s*<\/nav>/);
});

test('an unsaved country allowlist and unknown policy survive section navigation', async () => {
  const h = settingsHarness();
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings(); await flush();
  h.chooseSection('access');
  h.edit('setting-client-access-countries', 'CN,SG');
  h.input('setting-client-access-unknown').checked = true;
  h.input('setting-client-access-unknown').dispatch('change');
  h.chooseSection('logs'); h.chooseSection('access');
  assert.equal(h.input('setting-client-access-countries').value, 'CN,SG');
  assert.equal(h.input('setting-client-access-unknown').checked, true);
});

test('country policy saves and notifies without an application status card or polling', async () => {
  const h = settingsHarness();
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings(); await flush();
  h.chooseSection('access'); await flush();
  assert.equal(h.input('client-access-status'), undefined);
  assert.equal(h.input('client-access-status-refresh'), undefined);
  assert.equal(h.statusCalls(), 0);
  assert.equal(h.timers.size, 0);
  h.input('setting-client-access-enabled').checked = true;
  await h.input('settings-save').onclick();
  assert.equal(h.saved[0].client_access_enabled, true);
  assert.equal(h.messages.at(-1), '地区策略已保存，已通知在线 Agent 拉取');
  assert.equal(h.statusCalls(), 0);
  assert.equal(h.timers.size, 0);
  h.chooseSection('logs');
  h.chooseSection('access'); await flush();
  assert.equal(h.statusCalls(), 0);
  assert.equal(h.timers.size, 0);
});

test('country mode and relay exceptions retain unsaved values across navigation', async () => {
  const h = settingsHarness();
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings(); await flush(); h.chooseSection('access');
  h.edit('setting-client-access-mode', 'availability');
  h.edit('setting-client-access-relays', '192.0.2.4');
  h.chooseSection('logs'); h.chooseSection('access');
  assert.equal(h.input('setting-client-access-mode').value, 'availability');
  assert.equal(h.input('setting-client-access-relays').value, '192.0.2.4');
  await h.input('settings-save').onclick();
  assert.equal(h.saved[0].client_access_relay_cidrs, '192.0.2.4');
  assert.match(h.messages.at(-1), /已保存.*已通知在线 Agent 拉取/);
});


test('relay field shows plain hosts and retains IPv4 and IPv6 CIDR networks', async () => {
  const h = settingsHarness();
  h.settings.client_access_relay_cidrs = '192.0.2.4/32,2001:db8::4/128,10.0.0.0/8,2001:db8:1234::/64';
  await h.sandbox.loadAppliedSystemSettings();
  h.sandbox.renderGlobalSettings(); await flush(); h.chooseSection('access');
  const input = h.input('setting-client-access-relays');
  assert.equal(input.value, '192.0.2.4,2001:db8::4,10.0.0.0/8,2001:db8:1234::/64');
  const form = h.sandbox.renderClientAccessForm(h.settings);
  assert.doesNotMatch(form, /IPv4 \/32|IPv6 \/128|建议单个 IP/);
  assert.match(form, /单个 IP 直接填写/);
  const draft = '192.0.2.5\n10.0.0.0/8\n2001:db8:1234::/64';
  h.edit('setting-client-access-relays', draft);
  h.chooseSection('logs'); h.chooseSection('access');
  assert.equal(h.input('setting-client-access-relays').value, draft);
  await h.input('settings-save').onclick();
  assert.equal(h.saved[0].client_access_relay_cidrs, draft);
});


test('relay presentation converts only host prefixes and preserves separators and network masks', () => {
  const h = settingsHarness();
  assert.equal(h.sandbox.clientAccessRelayDisplay(' 192.0.2.4/32 \r\n2001:db8::4/128\n10.0.0.0/8,2001:db8:1234::/64'),
    ' 192.0.2.4 \r\n2001:db8::4\n10.0.0.0/8,2001:db8:1234::/64');
  assert.equal(h.sandbox.clientAccessRelayDisplay(null), '');
});
