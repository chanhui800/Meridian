const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const JS_ROOT = path.join(__dirname, '..', 'web', 'static', 'js');

function loadChartComponent() {
  const sandbox = {
    console,
    Date,
    Math,
    Number,
    String,
    Array,
    Object,
    Set,
    Map,
    window: {
      devicePixelRatio: 2,
      requestAnimationFrame: fn => { fn(); return 1; },
      cancelAnimationFrame() {},
    },
    document: {
      documentElement: { getAttribute: () => 'dark' },
      body: { classList: { contains: () => false } },
    },
    getComputedStyle: () => ({ getPropertyValue: () => '' }),
    requestAnimationFrame: fn => { fn(); return 1; },
    cancelAnimationFrame() {},
  };
  sandbox.globalThis = sandbox;
  vm.createContext(sandbox);
  const src = fs.readFileSync(path.join(JS_ROOT, 'components', 'dashboard-trend-chart.js'), 'utf8');
  vm.runInContext(src, sandbox, { filename: 'components/dashboard-trend-chart.js' });
  return sandbox;
}

function makeFakeCanvas() {
  const calls = [];
  const listeners = new Map();
  let widthChanges = 0;
  let _width = 0;
  let _height = 0;
  const ctx = {
    save() { calls.push(['save']); },
    restore() { calls.push(['restore']); },
    setTransform(...args) { calls.push(['setTransform', ...args]); },
    clearRect(...args) { calls.push(['clearRect', ...args]); },
    beginPath() { calls.push(['beginPath']); },
    closePath() { calls.push(['closePath']); },
    moveTo(x, y) { calls.push(['moveTo', x, y]); },
    lineTo(x, y) { calls.push(['lineTo', x, y]); },
    bezierCurveTo(...args) { calls.push(['bezierCurveTo', ...args]); },
    arcTo(...args) { calls.push(['arcTo', ...args]); },
    arc(x, y, r) { calls.push(['arc', x, y, r]); },
    stroke() { calls.push(['stroke']); },
    fill() { calls.push(['fill']); },
    fillText(text, x, y) { calls.push(['fillText', String(text), x, y]); },
    setLineDash(dash) { calls.push(['setLineDash', dash]); },
    measureText(text) { return { width: String(text).length * 7 }; },
    createLinearGradient() { return { addColorStop() {} }; },
    font: '',
    strokeStyle: '',
    fillStyle: '',
    lineWidth: 1,
    lineJoin: '',
    lineCap: '',
    textAlign: '',
    textBaseline: '',
  };
  const canvas = {
    get width() { return _width; },
    set width(v) { if (v !== _width) widthChanges++; _width = v; },
    get height() { return _height; },
    set height(v) { if (v !== _height) widthChanges++; _height = v; },
    get widthChanges() { return widthChanges; },
    calls,
    listeners,
    getContext() { return ctx; },
    getBoundingClientRect() { return { left: 0, top: 0, right: 640, bottom: 260, width: 640, height: 260 }; },
    addEventListener(name, fn) { listeners.set(name, fn); },
    removeEventListener(name) { listeners.delete(name); },
  };
  return canvas;
}

function makeChartContainer() {
  const baseCanvas = makeFakeCanvas();
  const overlayCanvas = makeFakeCanvas();
  const tooltip = { hidden: true, innerHTML: '', style: {}, offsetWidth: 200, offsetHeight: 80 };
  const empty = { hidden: true, textContent: '' };
  const container = {
    innerHTML: '',
    clientWidth: 640,
    clientHeight: 260,
    getBoundingClientRect() { return { left: 0, top: 0, width: 640, height: 260 }; },
    querySelector(sel) {
      if (sel === '.dtc-base-canvas') return baseCanvas;
      if (sel === '.dtc-overlay-canvas') return overlayCanvas;
      if (sel === '.dtc-tooltip') return tooltip;
      if (sel === '.dtc-empty') return empty;
      return null;
    },
  };
  return { container, baseCanvas, overlayCanvas, tooltip, empty };
}

test('dual-layer chart computes binary 1024-based scales with /s on speed and integer steps on requests', () => {
  const { DashboardTrendChart: Chart } = loadChartComponent();
  const speedScale = Chart.computeScale(18 * 1024 * 1024, 'speed');
  assert.equal(speedScale.step % (1024 * 1024), 0, 'MB-scale speed step must align to 1024^2');
  assert.equal(Chart.formatAxisValue(speedScale.step, 'speed').endsWith('/s'), true);
  assert.equal(Chart.formatAxisValue(0, 'speed'), '0 B/s');
  assert.equal(Chart.formatAxisValue(1024 * 1024, 'traffic'), '1 MB');

  const reqScale = Chart.computeScale(17, 'requests');
  assert.equal(Number.isInteger(reqScale.step), true);
  assert.ok(reqScale.max >= 17);
  assert.equal(Chart.formatAxisValue(0, 'requests'), '0');
});

test('dual-layer chart never reallocates canvas backing store on pointermove and snaps Y pill to data value', () => {
  const sandbox = loadChartComponent();
  const { container, baseCanvas, overlayCanvas, tooltip } = makeChartContainer();
  const chart = sandbox.DashboardTrendChart.create(container);
  chart.update({
    metric: 'speed',
    range: 'hour',
    bucketSeconds: 60,
    startMS: 1_700_000_000_000,
    endMS: 1_700_000_180_000,
    points: [
      { timestamp_ms: 1_700_000_000_000, bucket_end_ms: 1_700_000_060_000, download_bps: 1024 * 1024, upload_bps: 256 * 1024 },
      { timestamp_ms: 1_700_000_060_000, bucket_end_ms: 1_700_000_120_000, download_bps: 4 * 1024 * 1024, upload_bps: 512 * 1024 },
      { timestamp_ms: 1_700_000_120_000, bucket_end_ms: 1_700_000_180_000, download_bps: 2 * 1024 * 1024, upload_bps: 128 * 1024 },
    ],
  });

  const baseResizesBeforeHover = baseCanvas.widthChanges;
  const overlayResizesBeforeHover = overlayCanvas.widthChanges;
  const baseCallsBeforeHover = baseCanvas.calls.length;

  // Move mouse to the middle point at an arbitrary Y near the bottom of the plot
  const onMove = overlayCanvas.listeners.get('pointermove');
  onMove({ clientX: 350, clientY: 230, pointerType: 'mouse' });
  onMove({ clientX: 352, clientY: 50, pointerType: 'mouse' });

  assert.equal(baseCanvas.widthChanges, baseResizesBeforeHover, 'base canvas must not resize on pointermove');
  assert.equal(overlayCanvas.widthChanges, overlayResizesBeforeHover, 'overlay canvas must not resize on pointermove');
  assert.equal(baseCanvas.calls.length, baseCallsBeforeHover, 'base data layer must not redraw on hover');

  // Y-axis pill on overlay must display the hovered point's exact speed (4 MB/s), NOT the mouse Y pixel
  const pillTexts = overlayCanvas.calls.filter(c => c[0] === 'fillText').map(c => c[1]);
  assert.ok(pillTexts.includes('4 MB/s'), `expected snapped data point label 4 MB/s, got ${JSON.stringify(pillTexts)}`);

  // Hover dots must be drawn on BOTH download and upload series (2 series * 2 arcs each = 4 arcs)
  const arcCalls = overlayCanvas.calls.filter(c => c[0] === 'arc');
  assert.equal(arcCalls.length, 4, 'hover halo + dot must render on both download and upload series');
  assert.equal(tooltip.hidden, false);
  assert.match(tooltip.innerHTML, /4 MB\/s/);
  assert.match(tooltip.innerHTML, /512 KB\/s/);
});

test('dual-layer chart supports uniform line rendering on requests and traffic plus legend toggling', () => {
  const sandbox = loadChartComponent();
  const { container, baseCanvas } = makeChartContainer();
  const chart = sandbox.DashboardTrendChart.create(container);
  const points = [
    { timestamp_ms: 1_700_000_000_000, download_bps: 1000, upload_bps: 500, requests: 12, traffic_bytes: 2048 },
    { timestamp_ms: 1_700_000_060_000, download_bps: 2000, upload_bps: 800, requests: 34, traffic_bytes: 4096 },
    { timestamp_ms: 1_700_000_120_000, download_bps: 1500, upload_bps: 400, requests: 18, traffic_bytes: 3072 },
  ];

  for (const metric of ['speed', 'requests', 'traffic']) {
    baseCanvas.calls.length = 0;
    chart.update({ metric, range: 'hour', bucketSeconds: 60, startMS: points[0].timestamp_ms, endMS: points[2].timestamp_ms + 60000, points });
    assert.ok(baseCanvas.calls.some(c => c[0] === 'bezierCurveTo'), `${metric} tab must render as a smooth monotone line chart`);
  }

  chart.update({ metric: 'speed', range: 'hour', bucketSeconds: 60, startMS: points[0].timestamp_ms, endMS: points[2].timestamp_ms + 60000, points });
  assert.equal(chart.toggleSeries('upload'), false);
  assert.equal(chart.isSeriesHidden('upload'), true);
  // Cannot hide the last remaining visible series
  assert.equal(chart.toggleSeries('download'), false);
  assert.equal(chart.isSeriesHidden('download'), false);
});

test('time ticks are evenly distributed in both realtime and historical modes', () => {
  const { DashboardTrendChart: Chart } = loadChartComponent();
  const rtTicks = Chart.computeTimeTicks(0, 300_000, 600, 'realtime');
  assert.ok(rtTicks.length >= 5, `realtime should show evenly spaced ticks, got ${rtTicks.length}`);
  assert.equal(rtTicks[0].ratio, 0);
  assert.equal(rtTicks[rtTicks.length - 1].ratio, 1);

  const dayTicks = Chart.computeTimeTicks(0, 24 * 3600_000, 600, 'day');
  assert.ok(dayTicks.length >= 5);
  assert.equal(dayTicks[0].timestampMS, 0);
  assert.equal(dayTicks[dayTicks.length - 1].timestampMS, 24 * 3600_000);
});

test('legend choices persist per scope and metric without hiding the only proxy traffic curve', () => {
  const { baseCanvas, container } = makeChartContainer();
  const chart = loadChartComponent().DashboardTrendChart.create(container);
  const points = [1, 2, 3].map(n => ({
    timestamp_ms: 1700000000000 + n * 60000, traffic_bytes: n * 10,
    nic_available: true, nic_traffic_bytes: n * 20, nic_meridian_traffic_bytes: n * 5,
  }));
  const draw = (scope, metric = 'traffic') => {
    baseCanvas.calls.length = 0;
    chart.update({ scope, metric, range: 'hour', bucketSeconds: 60, startMS: points[0].timestamp_ms, endMS: points[2].timestamp_ms + 60000, points });
    return baseCanvas.calls.filter(call => call[0] === 'bezierCurveTo').length;
  };
  const count = draw('proxy');
  assert.ok(count > 0);
  draw('nic');
  chart.toggleSeries('traffic');
  assert.equal(draw('proxy'), count);
  assert.equal(chart.isSeriesHidden('traffic'), false);
  draw('nic', 'speed');
  chart.toggleSeries('meridian');
  draw('nic');
  assert.equal(chart.isSeriesHidden('traffic'), true);
  assert.equal(chart.isSeriesHidden('meridian'), false);
  draw('nic', 'speed');
  assert.equal(chart.isSeriesHidden('meridian'), true);
});

test('dashboard 2s SSE ticks update site rows in place without rebuilding innerHTML or stealing link focus', () => {
  const src = fs.readFileSync(path.join(JS_ROOT, 'pages', 'dashboard.js'), 'utf8');
  let innerHTMLWrites = 0;
  let summaryFocused = 0;
  let linkFocused = 0;
  const makeField = (initial = '') => {
    const classes = new Set();
    return {
      textContent: initial,
      innerHTML: initial,
      classes,
      classList: {
        toggle(name, on) { if (on) classes.add(name); else classes.delete(name); },
      },
    };
  };
  let currentRows = [];
  let activeElement = null;
  const tbody = {
    _html: '',
    get innerHTML() { return this._html; },
    set innerHTML(val) {
      innerHTMLWrites++;
      this._html = val;
      const matches = [...String(val).matchAll(/data-console-site="(\d+)"/g)];
      currentRows = matches.map(m => {
        const fields = {
          subtitle: makeField(),
          status: makeField(),
          rate: makeField(),
          traffic: makeField(),
          cache: makeField(),
          'detail-traffic': makeField(),
        };
        const row = {
          open: true,
          dataset: { consoleSite: m[1] },
          fields,
          summary: { focus() { summaryFocused++; activeElement = row.summary; } },
          link: {
            tagName: 'A',
            matches(sel) { return sel === 'a[href="#sites"]'; },
            closest(sel) { return sel === '[data-console-site]' ? row : null; },
            focus() { linkFocused++; activeElement = row.link; },
          },
          querySelector(sel) {
            const fm = /^\[data-dash-field="([^"]+)"\]$/.exec(sel);
            if (fm) return fields[fm[1]] || null;
            return null;
          },
        };
        return row;
      });
    },
    querySelectorAll(sel) {
      if (sel === 'details[data-console-site]') return currentRows;
      return [];
    },
    querySelector(sel) {
      const m = /^\[data-console-site="(\d+)"\]\s*(.*)$/.exec(sel);
      if (!m) return null;
      const row = currentRows.find(r => r.dataset.consoleSite === m[1]);
      if (!row) return null;
      if (m[2] === '> summary') return row.summary;
      if (m[2] === 'a[href="#sites"]') return row.link;
      return row;
    },
  };
  const sandbox = {
    console, Date, Math, Number, String, Array, Object, Set, Map, JSON,
    window: {},
    document: {
      get activeElement() { return activeElement; },
      getElementById(id) { return id === 'dash-table' ? tbody : null; },
    },
    Router: { current: 'dashboard' },
    esc: v => String(v ?? ''),
    formatBytes: b => `${Number(b || 0)} B`,
    uaNameMap: { passthrough: '透传' },
    dashboardSiteIconMarkup: () => '<i></i>',
    bindDashboardSiteIconFallbacks() {},
  };
  sandbox.globalThis = sandbox;
  vm.createContext(sandbox);
  vm.runInContext(src, sandbox, { filename: 'pages/dashboard.js' });

  vm.runInContext(`
    dashboardSitesInitialized = true;
    dashboardSites = [{
      id: 7, name: 'Media', public_host: 'media.example.test', target_url: 'https://origin.example.test',
      ingress_mode: 'host', ua_mode: 'passthrough', running: true, monthly_traffic: 1000,
      cache_size_bytes: 500, _liveSpeed: { down: 100, up: 20 }
    }];
    renderDashboardTableRows();
  `, sandbox);

  assert.equal(innerHTMLWrites, 1);
  const firstRowNode = currentRows[0];
  activeElement = firstRowNode.link;

  // Simulate a 2-second SSE tick with updated speed, traffic, and cache size.
  vm.runInContext(`
    dashboardSites = [{
      id: 7, name: 'Media', public_host: 'media.example.test', target_url: 'https://origin.example.test',
      ingress_mode: 'host', ua_mode: 'passthrough', running: true, monthly_traffic: 4096,
      cache_size_bytes: 2048, _liveSpeed: { down: 900, up: 300 }
    }];
    renderDashboardTableRows();
  `, sandbox);

  assert.equal(innerHTMLWrites, 1, 'SSE tick with unchanged site metadata must update in-place without rewriting innerHTML');
  assert.equal(currentRows[0], firstRowNode, 'existing <details> DOM node must be preserved');
  assert.equal(activeElement, firstRowNode.link, 'focus inside expanded details must not be stolen');
  assert.equal(summaryFocused, 0, 'summary.focus must not be called during in-place update');
  assert.equal(firstRowNode.fields.traffic.textContent, '4 KB');
  assert.equal(firstRowNode.fields['detail-traffic'].textContent, '4 KB');
  assert.equal(firstRowNode.fields.cache.textContent, '2 KB');
  assert.match(firstRowNode.fields.rate.innerHTML, /900 B\/s/);

  // Structural change (site renamed) triggers rebuild and preserves focus on the settings link.
  vm.runInContext(`
    dashboardSites = [{
      id: 7, name: 'Media Renamed', public_host: 'media.example.test', target_url: 'https://origin.example.test',
      ingress_mode: 'host', ua_mode: 'passthrough', running: true, monthly_traffic: 4096,
      cache_size_bytes: 2048, _liveSpeed: { down: 900, up: 300 }
    }];
    renderDashboardTableRows();
  `, sandbox);

  assert.equal(innerHTMLWrites, 2);
  assert.equal(linkFocused, 1, 'structural rebuild must restore focus to the settings link rather than summary');
  assert.equal(summaryFocused, 0);
});
