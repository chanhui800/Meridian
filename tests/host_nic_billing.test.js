const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

function readJS(rel) {
  return fs.readFileSync(path.join(__dirname, '..', rel), 'utf8');
}

test('dashboard trend chart supports nic scope with dashed Meridian comparison overlay', () => {
  const src = readJS('web/static/js/components/dashboard-trend-chart.js');
  assert.match(src, /function buildSeriesDefinitions\(metric, tokens, scope\)/);
  assert.match(src, /key: 'meridian'/);
  assert.match(src, /dashed: \[5, 4\]/);
  assert.match(src, /网卡入站 \(RX\)/);
  assert.match(src, /整机网卡流量/);
  assert.match(src, /state\.scope = next\.scope === 'nic' \? 'nic' : 'proxy'/);
});

test('dashboard.js exposes dual-plane scope switcher, NIC target selector, and attribution panel', () => {
  const src = readJS('web/static/js/pages/dashboard.js');
  assert.match(src, /id="dashboard-nic-section"/);
  assert.match(src, /id="dashboard-scope-proxy"/);
  assert.match(src, /id="dashboard-scope-nic"/);
  assert.match(src, /id="dashboard-trend-nic-target"/);
  assert.match(src, /function renderDashboardNICOverview\(\)/);
  assert.match(src, /function dashboardProjectPointForNICTarget\(/);
  assert.match(src, /nic_machine_rates/);
});

test('nodes.js supports 4 NIC billing modes, billing interface selection, and one-click vendor calibration', () => {
  const src = readJS('web/static/js/pages/nodes.js');
  const sandbox = { console };
  vm.createContext(sandbox);
  const helpers = src.match(/function nodeBillingModeLabel[\s\S]*?^}\r?\n\r?\nfunction nodeBillingInterfaceLabel[\s\S]*?^}/m);
  assert.ok(helpers, 'expected nodeBillingModeLabel and nodeBillingInterfaceLabel helpers');
  vm.runInContext(helpers[0], sandbox);
  assert.equal(sandbox.nodeBillingModeLabel('outbound'), '单向出站（上行 TX）');
  assert.equal(sandbox.nodeBillingModeLabel('inbound'), '单向入站（下行 RX）');
  assert.equal(sandbox.nodeBillingModeLabel('bidirectional'), '双向（上下行 RX+TX）');
  assert.equal(sandbox.nodeBillingModeLabel('max'), '取较大方向 max(RX,TX)');
  assert.equal(sandbox.nodeBillingInterfaceLabel({ billing_interfaces: ['eth0', 'eth1'] }), '指定网卡：eth0 + eth1');
  assert.equal(sandbox.nodeBillingInterfaceLabel({ interface_name: 'ens5', billing_interfaces: [] }), '自动网卡：ens5');

  assert.match(src, /id="node-billing-iface-mode"/);
  assert.match(src, /id="node-calibrate-used"/);
  assert.match(src, /payload\.calibrated_used_bytes/);
  assert.match(src, /billing_interfaces: selectedBillingIfaces/);
});

test('global-settings.js renders host NIC billing panel and submits calibrated_used_bytes cleanly', () => {
  const src = readJS('web/static/js/pages/global-settings.js');
  assert.match(src, /id="host-traffic-section"/);
  assert.match(src, /id="host-traffic-billing-mode"/);
  assert.match(src, /id="host-traffic-calibrate"/);
  assert.match(src, /id="host-traffic-iface-mode"/);
  assert.match(src, /API\.getHostTraffic/);
  assert.match(src, /API\.saveHostTraffic/);
});

test('NIC trend overlay uses per-machine nic_meridian_bps and nic_meridian_traffic_bytes including explicit zero', () => {
  const chartSrc = readJS('web/static/js/components/dashboard-trend-chart.js');
  assert.match(chartSrc, /point\.nic_meridian_bps != null/);
  assert.match(chartSrc, /point\.nic_meridian_traffic_bytes != null/);

  const dashSrc = readJS('web/static/js/pages/dashboard.js');
  const fnMatch = dashSrc.match(/function dashboardProjectPointForNICTarget[\s\S]*?^}/m);
  assert.ok(fnMatch, 'expected dashboardProjectPointForNICTarget function');
  const sandbox = { console };
  vm.createContext(sandbox);
  vm.runInContext(fnMatch[0], sandbox);

  const sample = {
    download_bps: 9000,
    upload_bps: 1000,
    nic_machine_rates: {
      host: { download_bps: 500, upload_bps: 300, meridian_bps: 0, available: true },
      'node:1': { download_bps: 4000, upload_bps: 2000, meridian_bps: 3500, available: true },
    },
  };
  const hostPt = sandbox.dashboardProjectPointForNICTarget(sample, 'host');
  assert.equal(hostPt.nic_meridian_bps, 0);
  assert.equal(hostPt.nic_download_bps, 500);
  const node1Pt = sandbox.dashboardProjectPointForNICTarget(sample, 'node:1');
  assert.equal(node1Pt.nic_meridian_bps, 3500);
  const missingPt = sandbox.dashboardProjectPointForNICTarget(sample, 'node:99');
  assert.equal(missingPt.nic_meridian_bps, 0);
  assert.equal(missingPt.nic_traffic_bytes, 0);
  assert.match(dashSrc, /if \(dashboardTrendState\.scope === 'nic' \|\| dashboardTrendState\.siteId !== 'all'\) return null;/);
  assert.match(readJS('web/static/js/pages/global-settings.js'), /esc\(selectedIfaces\.join\(', '\)\)/);
});
