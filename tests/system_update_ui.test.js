'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const flush = async () => { for (let index = 0; index < 12; index++) await Promise.resolve(); };
const available = { current_version: 'v1.11.20-pre1', latest_version: 'v1.11.20', update_available: true, update_supported: true };
const ready = { ...available, current_version: 'v1.11.20', update_available: false };

function harness() {
  let now = 0, timerID = 0, reloads = 0, applies = 0, checks = 0;
  const timers = new Map(), messages = [];
  const controls = Object.fromEntries(['update-status', 'update-check', 'update-apply', 'update-notes', 'update-notes-version'].map(id => [id,
    { setAttribute() {}, id, innerHTML: '', textContent: id === 'update-apply' ? '更新到最新版' : '', hidden: id === 'update-apply', disabled: false, isConnected: true }]));
  const root = { querySelector: selector => controls[selector.slice(1)] || null };
  const API = {
    async systemUpdate() { checks++; return { ...available }; },
    async applySystemUpdate() { applies++; return { target_version: available.latest_version }; },
  };
  const sandbox = { API, Router: { current: 'global-settings' },
    esc: value => String(value ?? '').replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;'),
    Toast: { success: message => messages.push(['success', message]), error: message => messages.push(['error', message]) },
    window: { confirm: () => true, location: { reload() { reloads++; } } },
    setTimeout(callback, delay) { const id = ++timerID; timers.set(id, { due: now + delay, callback }); return id; },
    clearTimeout(id) { timers.delete(id); },
  };
  vm.createContext(sandbox);
  vm.runInContext(fs.readFileSync(path.join(__dirname, '../web/static/js/pages/global-settings.js'), 'utf8'), sandbox);
  sandbox.bindUpdateForm(root);
  return { sandbox, API, messages, controls,
    get reloads() { return reloads; }, get applies() { return applies; }, get checks() { return checks; },
    get pendingTimers() { return timers.size; },
    async advance(milliseconds) {
      const end = now + milliseconds;
      while (true) {
        const next = [...timers].filter(([, timer]) => timer.due <= end).sort((a, b) => a[1].due - b[1].due)[0];
        if (!next) break;
        now = next[1].due; timers.delete(next[0]); next[1].callback(); await flush();
      }
      now = end; await flush();
    },
  };
}

test('update waits past six seconds through old versions and downtime before reloading once', async () => {
  const h = harness(); await flush();
  assert.equal(h.checks, 1);
  assert.equal(h.controls['update-apply'].hidden, false);
  const replies = [available, new Error('service restarting'), available, available, ready];
  h.API.systemUpdate = async () => { const reply = replies.shift(); if (reply instanceof Error) throw reply; return reply; };
  const applying = h.controls['update-apply'].onclick(); await flush();
  assert.equal(h.controls['update-check'].disabled, true);
  assert.equal(h.controls['update-apply'].disabled, true);
  await h.controls['update-check'].onclick(); await h.controls['update-apply'].onclick();
  assert.equal(h.applies, 1);
  await h.advance(6000);
  assert.equal(h.reloads, 0);
  assert.match(h.controls['update-status'].innerHTML, /等待服务就绪/);
  await h.advance(2000); await applying;
  assert.equal(h.reloads, 1);
  assert.equal(h.pendingTimers, 0);
  assert.deepEqual(h.messages, [['success', '已更新到 v1.11.20，正在刷新…']]);
  await h.advance(1200000);
  assert.equal(h.reloads, 1);
});

test('readiness uses the server accepted target when a newer release appeared after checking', async () => {
  const h = harness(); await flush();
  h.API.applySystemUpdate = async () => ({ target_version: 'v1.11.21' });
  h.API.systemUpdate = async () => ready;
  const applying = h.controls['update-apply'].onclick(); await flush();
  await h.advance(6000);
  assert.equal(h.reloads, 0);
  assert.match(h.controls['update-status'].innerHTML, /v1\.11\.21/);
  h.API.systemUpdate = async () => ({ ...ready, current_version: 'v1.11.21' });
  await h.advance(2000); await applying;
  assert.equal(h.reloads, 1);
  assert.equal(h.pendingTimers, 0);
});

test('old apply responses without target_version still wait for the checked target', async () => {
  const h = harness(); await flush();
  h.API.applySystemUpdate = async () => ({ updating: true });
  h.API.systemUpdate = async () => ready;
  await h.controls['update-apply'].onclick();
  assert.equal(h.reloads, 1);
  assert.equal(h.pendingTimers, 0);
});

test('a stuck readiness request reaches a bounded timeout and restores controls', async () => {
  const h = harness(); await flush();
  let resolveRead;
  h.API.systemUpdate = () => new Promise(resolve => { resolveRead = resolve; });
  const applying = h.controls['update-apply'].onclick(); await flush();
  await h.advance(12 * 60 * 1000); await applying;
  assert.equal(h.reloads, 0);
  assert.equal(h.controls['update-check'].disabled, false);
  assert.equal(h.controls['update-apply'].disabled, false);
  assert.equal(h.controls['update-apply'].textContent, '更新到最新版');
  assert.match(h.controls['update-status'].innerHTML, /超时/);
  assert.equal(h.pendingTimers, 0);
  resolveRead(ready); await flush();
  assert.equal(h.reloads, 0);
  assert.equal(h.pendingTimers, 0);
  h.API.systemUpdate = async () => ready;
  await h.controls['update-check'].onclick();
  assert.equal(h.controls['update-apply'].hidden, true);
});

test('apply rejection displays the failure inline and restores both controls', async () => {
  const h = harness(); await flush();
  h.API.applySystemUpdate = async () => { throw new Error('synthetic update rejected'); };
  await h.controls['update-apply'].onclick();
  assert.match(h.controls['update-status'].innerHTML, /synthetic update rejected/);
  assert.deepEqual(h.messages, [['error', 'synthetic update rejected']]);
  assert.equal(h.controls['update-check'].disabled, false);
  assert.equal(h.controls['update-apply'].disabled, false);
  assert.equal(h.controls['update-apply'].textContent, '更新到最新版');
  assert.equal(h.reloads, 0);
  assert.equal(h.pendingTimers, 0);
});

test('leaving the update form cancels polling and never reloads another page', async () => {
  for (const navigation of ['route', 'replace']) {
    const h = harness(); await flush();
    const applying = h.controls['update-apply'].onclick(); await flush();
    if (navigation === 'route') h.sandbox.Router.current = 'sites';
    else h.controls['update-status'].isConnected = false;
    h.API.systemUpdate = async () => ready;
    await h.advance(2000); await applying;
    assert.equal(h.reloads, 0);
    assert.equal(h.pendingTimers, 0);
  }
});

test('checking again prevents applying a stale version while the check is pending', async () => {
  const h = harness(); await flush();
  let resolveRead;
  h.API.systemUpdate = () => new Promise(resolve => { resolveRead = resolve; });
  const checking = h.controls['update-check'].onclick();
  assert.equal(h.controls['update-apply'].disabled, true);
  await h.controls['update-apply'].onclick();
  assert.equal(h.applies, 0);
  resolveRead(ready); await checking;
  assert.equal(h.controls['update-check'].disabled, false);
  assert.equal(h.controls['update-apply'].hidden, true);
});

for (const outcome of ['success', 'failure']) {
  test(`a delayed settings ${outcome} preserves the active update form and its readiness polling`, async () => {
    let controls, settleSettings, readyVersion = false, checks = 0, reloads = 0, renders = 0, timerID = 0;
    const timers = new Map();
    const content = {
      querySelector(selector) { return controls?.[selector.slice(1)] || null; },
      set innerHTML(markup) {
        if (controls) Object.values(controls).forEach(control => { control.isConnected = false; });
        controls = null;
        renders++;
        if (markup.includes('id="update-status"')) {
          controls = Object.fromEntries(['update-status', 'update-check', 'update-apply'].map(id => [id,
            { id, isConnected: true, innerHTML: '', disabled: false, hidden: id === 'update-apply' }]));
          sandbox.bindUpdateForm(content);
        }
      },
    };
    const page = { isConnected: true, innerHTML: '', querySelectorAll: () => [],
      querySelector(selector) { return selector === '.settings-content' ? content : content.querySelector(selector); } };
    const sandbox = {
      API: {
        getSystemSettings: () => new Promise((resolve, reject) => { settleSettings = outcome === 'success' ? resolve : reject; }),
        systemUpdate: async () => { checks++; return { ...(readyVersion ? ready : available) }; },
        applySystemUpdate: async () => ({ target_version: available.latest_version }),
      },
      Router: { current: 'global-settings' },
      document: { getElementById: () => page, documentElement: { style: { setProperty() {} } } },
      esc: value => String(value ?? ''), Toast: { success() {}, error() {} },
      window: { confirm: () => true, location: { reload() { reloads++; } } },
      setTimeout(callback, delay) { const id = ++timerID; timers.set(id, { callback, delay }); return id; },
      clearTimeout(id) { timers.delete(id); },
    };
    vm.createContext(sandbox);
    vm.runInContext(fs.readFileSync(path.join(__dirname, '../web/static/js/pages/global-settings.js'), 'utf8'), sandbox);
    vm.runInContext(`globalSettingsSection = 'update'; ${outcome === 'success' ? 'globalSettingsCache = {};' : ''} renderGlobalSettings();`, sandbox);
    if (outcome === 'failure') sandbox.paintGlobalSettings(page);
    await flush();
    const original = controls;
    const applying = original['update-apply'].onclick();
    await flush();
    assert.match(original['update-status'].innerHTML, /等待服务就绪/);
    const checksBeforeSettings = checks;
    settleSettings(outcome === 'success' ? {} : new Error('synthetic settings read failure'));
    await flush();
    sandbox.paintGlobalSettings(page);
    assert.equal(renders, 1, 'neither a late settings response nor selecting Update again replaces the live form');
    assert.equal(controls, original);
    assert.equal(original['update-status'].isConnected, true);
    assert.equal(original['update-check'].disabled, true);
    assert.equal(original['update-apply'].disabled, true);
    assert.equal(checks, checksBeforeSettings, 'the settings response must not trigger another update check');
    readyVersion = true;
    const [pollID, poll] = [...timers].find(([, timer]) => timer.delay === 2000);
    timers.delete(pollID);
    poll.callback();
    await applying;
    assert.equal(reloads, 1);
    assert.equal(timers.size, 0);
  });
}


test('update notes render escaped text and basic release Markdown without active content', async () => {
  const h = harness(); await flush();
  const notes = '# v1.11.21\n\n## 修复\n- 修复 **在线更新**\n- 执行 `install.sh update`\n\n<img src=x onerror=alert(1)>\n<script>alert(1)</script>\n[危险链接](javascript:alert(1))';
  h.API.systemUpdate = async () => ({ ...available, release_notes: notes });
  await h.controls['update-check'].onclick();
  const html = h.controls['update-notes'].innerHTML;
  assert.match(html, /<h3>修复<\/h3>/);
  assert.match(html, /<li>修复 <strong>在线更新<\/strong><\/li>/);
  assert.match(html, /<code>install.sh update<\/code>/);
  assert.match(html, /&lt;script&gt;/);
  assert.doesNotMatch(html, /<(?:script|img|a)\b/i);
  assert.equal(h.controls['update-notes-version'].textContent, available.latest_version);
  assert.equal(h.controls['update-apply'].hidden, false);
});

test('notes refresh with the checked version, show an empty state and survive up-to-date versions', async () => {
  const h = harness(); await flush();
  assert.match(h.controls['update-notes'].innerHTML, /暂无更新日志/);
  h.API.systemUpdate = async () => ({ ...ready, release_notes: '已安装版本的修复说明' });
  await h.controls['update-check'].onclick();
  assert.match(h.controls['update-notes'].innerHTML, /已安装版本的修复说明/);
  assert.equal(h.controls['update-apply'].hidden, true);
  let resolve;
  h.API.systemUpdate = () => new Promise(done => { resolve = done; });
  const pending = h.controls['update-check'].onclick();
  assert.match(h.controls['update-notes'].innerHTML, /正在获取/);
  assert.doesNotMatch(h.controls['update-notes'].innerHTML, /已安装版本的修复说明/);
  resolve({ ...available, latest_version: 'v1.11.22', release_notes: '新版说明' });
  await pending;
  assert.equal(h.controls['update-notes-version'].textContent, 'v1.11.22');
  assert.match(h.controls['update-notes'].innerHTML, /新版说明/);
});

test('failed release checks clear old notes and provide a retry hint', async () => {
  const h = harness(); await flush();
  h.API.systemUpdate = async () => { throw new Error('fixture offline'); };
  await h.controls['update-check'].onclick();
  assert.match(h.controls['update-notes'].innerHTML, /检查更新.*重试/);
  assert.equal(h.controls['update-apply'].hidden, true);
});
