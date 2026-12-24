const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const root = path.resolve(__dirname, '..');
const api = fs.readFileSync(path.join(root, 'web/static/js/api.js'), 'utf8');
const nodes = fs.readFileSync(path.join(root, 'web/static/js/pages/nodes.js'), 'utf8');
const dashboard = fs.readFileSync(path.join(root, 'web/static/js/pages/dashboard.js'), 'utf8');
const css = fs.readFileSync(path.join(root, 'web/static/css/glass-theme.css'), 'utf8');
const catalog = JSON.parse(fs.readFileSync(path.join(root, 'web/provider-logos/index.json'), 'utf8'));

test('provider logo catalog contains 422 unique PNG assets', () => {
  assert.equal(catalog.length, 422);
  assert.equal(new Set(catalog.map(item => item.file)).size, 422);
  assert.ok(catalog.every(item => item.file.endsWith('.png')));
});

test('node icon API exposes catalog search and multipart upload', () => {
  assert.match(api, /searchProviderLogos\(q = ''\)/);
  assert.match(api, /GET', '\/api\/provider-logos/);
  assert.match(api, /uploadNodeIcon\(file\)/);
  assert.match(api, /new FormData\(\)/);
  assert.match(api, /\/api\/node-icons\/upload/);
});

test('node form includes picker, upload, custom HTTPS and icon payload', () => {
  assert.match(nodes, /搜索 422 家服务商/);
  assert.match(nodes, /node-icon-grid/);
  assert.match(nodes, /accept="image\/png,image\/jpeg,image\/webp"/);
  assert.match(nodes, /自定义 HTTPS 地址/);
  assert.match(nodes, /icon_name: iconSelection\.name/);
  assert.match(nodes, /icon_url: iconSelection\.url/);
  assert.match(nodes, /nodeProviderLogoCatalogPromise/);
});

test('node and NIC icon rendering is CSP-safe', () => {
  assert.match(nodes, /fleet-symbol-img/);
  assert.match(dashboard, /console-nic-node-icon/);
  assert.match(nodes, /addEventListener\('error'/);
  assert.doesNotMatch(nodes, /onerror\s*=/i);
  assert.doesNotMatch(dashboard, /onerror\s*=/i);
});

test('light and dark glass styles cover icon controls', () => {
  for (const selector of ['.fleet-symbol-img', '.fleet-symbol-button', '.node-icon-field', '.node-icon-picker', '.node-icon-grid', '.node-icon-option', '.console-nic-node-icon']) {
    assert.ok(css.includes(selector), `missing ${selector}`);
  }
  assert.match(css, /data-theme="dark"/);
});

test('clicking node avatar opens quick icon modal and saves via dedicated icon endpoint', () => {
  assert.match(api, /updateNodeIcon\(id, iconName, iconURL\)/);
  assert.match(api, /updateHostTrafficIcon\(iconName, iconURL\)/);
  assert.match(api, /\/icon'/);
  assert.match(nodes, /class="fleet-symbol fleet-symbol-button" data-action="icon"/);
  assert.match(nodes, /if \(button\.dataset\.action === 'icon'\) return openNodeIconModal\(node\);/);
  assert.match(nodes, /function openProviderIconQuickModal\(/);
  assert.match(nodes, /function openNodeIconModal\(node\)/);
  assert.match(nodes, /API\.updateNodeIcon\(nodeID, nextName, nextURL\)/);
  assert.match(dashboard, /data-action="edit-host-icon"/);
  assert.match(dashboard, /API\.updateHostTrafficIcon/);
  assert.match(nodes, /route-site-icon/);
  assert.match(nodes, /bindSiteIconFallbacks\(container\)/);
  assert.match(dashboard, /function dashboardNICStructureSignature\(/);
  assert.match(dashboard, /dataset\.nicStructureSig === structureSig/);
  assert.match(api, /JSON\.parse\(text\)/);
  assert.match(nodes, /fleet-symbol-img[^>]+referrerpolicy="no-referrer"/);
});
