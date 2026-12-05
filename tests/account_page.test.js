'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const root = path.join(__dirname, '..');
const accountScript = fs.readFileSync(path.join(root, 'web', 'static', 'js', 'pages', 'account.js'), 'utf8');

test('account entry navigates to an account page and logout is presented as a red account action', () => {
  const html = fs.readFileSync(path.join(root, 'web', 'static', 'index.html'), 'utf8');
  const app = fs.readFileSync(path.join(root, 'web', 'static', 'js', 'app.js'), 'utf8');
  const css = fs.readFileSync(path.join(root, 'web', 'static', 'css', 'style.css'), 'utf8');

  assert.match(html, /id="avatar-btn"[^>]*href="#account"[^>]*aria-label="打开账户页面"/);
  assert.match(html, /id="page-account"/);
  assert.match(html, /pages\/account\.js/);
  assert.match(app, /getElementById\('avatar-btn'\)\.addEventListener/);
  assert.match(accountScript, /id="account-logout"/);
  assert.match(css, /\.account-logout-button[\s\S]*?background:\s*var\(--red\)/);
});

test('configured login no longer exposes a manual administrator registration link', () => {
  const app = fs.readFileSync(path.join(root, 'web', 'static', 'js', 'app.js'), 'utf8');
  assert.doesNotMatch(app, /id="link-register"/);
  assert.doesNotMatch(app, /创建管理员账户|创建管理员账号<\/a>/);
  assert.match(app, /用户名或密码错误/);
});

test('account page translates credential validation errors for the administrator', () => {
  const sandbox = { window: {}, API: {}, document: {}, Router: {}, Toast: {}, esc: value => String(value) };
  vm.createContext(sandbox);
  vm.runInContext(accountScript, sandbox, { filename: 'account.js' });

  assert.equal(sandbox.accountErrorMessage(new Error('current password is incorrect')), '当前密码不正确');
  assert.equal(sandbox.accountErrorMessage(new Error('password must be 12-72 bytes')), '新密码需要为 12–72 个字符');
});

test('account created_at converts SQLite UTC timestamps into configured panel timezone', () => {
  const apiScript = fs.readFileSync(path.join(root, 'web', 'static', 'js', 'api.js'), 'utf8');
  const sandbox = {
    window: {},
    localStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
    location: { origin: 'http://127.0.0.1:8080', reload: () => {} },
    fetch: () => Promise.resolve({ ok: true, json: () => Promise.resolve({}) }),
    document: {},
    Router: {},
    Toast: {},
    esc: value => String(value),
  };
  vm.createContext(sandbox);
  vm.runInContext(apiScript, sandbox, { filename: 'api.js' });
  vm.runInContext(accountScript, sandbox, { filename: 'account.js' });

  sandbox.meridianSetTimezoneOffset(480);
  assert.equal(sandbox.formatAccountCreatedAt('2026-08-05 12:00:00'), '2026-08-05 20:00:00');
  assert.equal(sandbox.formatAccountCreatedAt('2026-08-05T12:00:00Z'), '2026-08-05 20:00:00');
  assert.equal(sandbox.formatAccountCreatedAt('2026-08-05T14:00:00+02:00'), '2026-08-05 20:00:00');
});

test('second-pass frontend regressions: KPI zero render, polling teardown, TMDB status classes, and white tokens', () => {
  const appScript = fs.readFileSync(path.join(root, 'web', 'static', 'js', 'app.js'), 'utf8');
  const routerScript = fs.readFileSync(path.join(root, 'web', 'static', 'js', 'router.js'), 'utf8');
  const dashScript = fs.readFileSync(path.join(root, 'web', 'static', 'js', 'pages', 'dashboard.js'), 'utf8');
  const tmdbScript = fs.readFileSync(path.join(root, 'web', 'static', 'js', 'pages', 'tmdb-settings.js'), 'utf8');
  const styleCSS = fs.readFileSync(path.join(root, 'web', 'static', 'css', 'style.css'), 'utf8');

  assert.match(appScript, /stopRequestLogRefresh/);
  assert.match(appScript, /stopTMDBCacheRefresh/);
  assert.match(routerScript, /previous === 'settings-tmdb'[\s\S]*stopTMDBCacheRefresh/);
  assert.match(tmdbScript, /status\.classList\.remove\('is-unconfigured', 'is-error', 'is-disabled'\)/);
  assert.match(styleCSS, /--white-80:/);
  assert.match(styleCSS, /--white-72:/);
  assert.match(styleCSS, /--white-70:/);

  // animateValue must update placeholder '—' to 0 instead of returning early.
  const el = { textContent: '—', style: {} };
  const dashSandbox = {
    document: { getElementById: id => (id === 's-running' ? el : null) },
    setTimeout: () => {},
  };
  vm.createContext(dashSandbox);
  const fnMatch = dashScript.match(/function animateValue\([\s\S]*?\n\}/);
  assert.ok(fnMatch, 'animateValue function must exist');
  vm.runInContext(fnMatch[0], dashSandbox);
  dashSandbox.animateValue('s-running', 0);
  assert.equal(el.textContent, 0);
});
