let dashSSE = null;
let dashAbortController = null;
let dashRetryTimer = null;
let dashboardBootstrapPromise = null;
let dashboardBootstrapAbortController = null;
let dashboardSecondaryPromise = null;
let dashboardTrendAbortController = null;
let dashboardSecondaryRefreshTimer = null;
let dashboardTrendRefreshTimer = null;
let dashboardVisibilityUnsub = null;
let dashboardLastSecondaryRefreshMS = 0;
let dashboardTrendThemeObserver = null;
let dashboardTrendChartInstance = null;
let dashboardTrendState = { siteId: 'all', range: 'realtime', customStart: '', customEnd: '', scope: 'proxy', nicTarget: 'all' };
let dashboardTrendData = null;
let dashboardTrendDataKey = '';
let dashboardClusterNIC = null;
let dashboardSites = [];
let dashboardSitesInitialized = false;
let dashboardSpeedSamples = new Map();
let dashboardLiveSpeeds = new Map();
let dashboardRealtimeTrendSamples = new Map();
let dashboardRealtimeTrendSiteSamples = new Map();
let dashboardLatestRatesBySite = new Map();
let dashboardBillingMode = null;
// Once the Controller exposes its authoritative realtime sequence, the
// browser only renders/merges those points. The local path remains as a
// compatibility fallback for older Controllers and unit harnesses.
let dashboardControllerRealtimeEnabled = false;
let dashboardRealtimeEpoch = '';
let dashboardRealtimeRevision = 0;
let dashboardRealtimeSiteRevisions = new Map();
let dashboardRealtimeProtocolObserved = false;
let dashboardRealtimeRetiredEpochs = new Set();
let dashboardRealtimeNeedsRecovery = false;
let dashboardRealtimeRecoveryAbortController = null;
let dashboardRealtimeLastRecoveryMS = 0;
let dashboardLastSnapshotMS = 0;
let dashboardLastObservedSiteCount = -1;
let dashboardConsoleMetric = 'speed';
let dashboardConsoleQuery = '';
let dashboardConsoleExpandedSites = new Set();

const dashboardRealtimeSampleIntervalMS = 2000;
const dashboardRealtimeWindowDurationMS = 5 * 60 * 1000;
const dashboardRealtimeMaxPoints = 150;

const DASHBOARD_TREND_RANGES = [
  { value: 'realtime', label: '实时' },
  { value: 'hour', label: '1小时' },
  { value: '6h', label: '6小时' },
  { value: 'day', label: '24小时' },
  { value: '7d', label: '7天' },
  { value: 'month', label: '本月' },
  { value: 'custom', label: '自定义' },
];

function dashboardCreateAbortController() {
  if (typeof AbortController === 'function') return new AbortController();
  const signal = { aborted: false };
  return { signal, abort() { signal.aborted = true; } };
}

function dashboardSelectConsoleMetric(metric, focus = false) {
  if (!['speed', 'requests', 'traffic'].includes(metric)) return;
  dashboardConsoleMetric = metric;
  ['speed', 'requests', 'traffic'].forEach(key => {
    const tab = document.getElementById(`console-tab-${key}`);
    if (tab) {
      tab.setAttribute('aria-selected', String(key === metric));
      tab.tabIndex = key === metric ? 0 : -1;
      if (key === metric && focus) tab.focus();
    }
  });
  dashboardSyncScopeButtons();
  dashboardSyncNICCardSelection();
  dashboardUpdateTrendSummaryBar();
  renderDashboardTrendChart();
}

function dashboardNICBillingLabel(mode) {
  switch (String(mode || '').toLowerCase()) {
    case 'bidirectional': return '双向';
    case 'inbound': return '入站';
    case 'max': return '取大';
    default: return '出站';
  }
}

function dashboardSyncScopeButtons() {
  const isNIC = dashboardTrendState.scope === 'nic';
  const globalRequests = isNIC && dashboardConsoleMetric === 'requests';
  document.querySelectorAll('[data-trend-scope]').forEach(btn => {
    const active = btn.dataset.trendScope === (isNIC ? 'nic' : 'proxy');
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-checked', String(active));
    btn.tabIndex = active ? 0 : -1;
  });
  const siteWrap = document.getElementById('dashboard-trend-site-wrap');
  const nicWrap = document.getElementById('dashboard-trend-nic-wrap');
  if (siteWrap) siteWrap.hidden = isNIC;
  if (nicWrap) nicWrap.hidden = !isNIC || globalRequests;
  const nicSelect = document.getElementById('dashboard-trend-nic-target');
  if (nicSelect) nicSelect.disabled = globalRequests;
  const reqTab = document.getElementById('console-tab-requests');
  if (reqTab) reqTab.textContent = isNIC ? '全站请求' : '请求';
  dashboardSyncLegendButtons();
}

function dashboardSyncLegendButtons() {
  const legendEl = document.getElementById('dashboard-trend-legend');
  if (!legendEl) return;
  const isNIC = dashboardTrendState.scope === 'nic';
  const showLegend = dashboardConsoleMetric === 'speed' || (isNIC && dashboardConsoleMetric === 'traffic');
  legendEl.hidden = !showLegend;
  if (!showLegend) return;
  const items = isNIC
    ? (dashboardConsoleMetric === 'speed'
      ? [
        { key: 'download', label: '入站 RX', cls: 'is-download' },
        { key: 'upload', label: '出站 TX', cls: 'is-upload' },
        { key: 'meridian', label: 'Meridian', cls: 'is-meridian' },
      ]
      : [
        { key: 'traffic', label: '整机网卡', cls: 'is-download' },
        { key: 'meridian', label: 'Meridian', cls: 'is-meridian' },
      ])
    : [
      { key: 'download', label: '下载', cls: 'is-download' },
      { key: 'upload', label: '上传', cls: 'is-upload' },
    ];
  legendEl.innerHTML = items.map(item => {
    const hidden = dashboardTrendChartInstance && typeof dashboardTrendChartInstance.isSeriesHidden === 'function'
      ? dashboardTrendChartInstance.isSeriesHidden(item.key, dashboardTrendState.scope, dashboardConsoleMetric)
      : false;
    return `<button type="button" class="console-legend-toggle${hidden ? ' is-muted' : ''}" data-legend-series="${item.key}" aria-pressed="${String(!hidden)}"><i class="dtc-legend-dot ${item.cls}"></i>${item.label}</button>`;
  }).join('');
  legendEl.querySelectorAll('[data-legend-series]').forEach(btn => {
    btn.onclick = () => {
      if (!dashboardTrendChartInstance) return;
      const key = btn.dataset.legendSeries;
      const visible = dashboardTrendChartInstance.toggleSeries(key);
      const isHidden = dashboardTrendChartInstance.isSeriesHidden(key);
      btn.setAttribute('aria-pressed', String(!isHidden));
      btn.classList.toggle('is-muted', isHidden);
      return visible;
    };
  });
}

function dashboardSyncRangeButtons() {
  const active = dashboardTrendState.range || 'realtime';
  document.querySelectorAll('[data-trend-range]').forEach(btn => {
    const isActive = btn.dataset.trendRange === active;
    btn.classList.toggle('is-active', isActive);
    btn.setAttribute('aria-checked', String(isActive));
    btn.tabIndex = isActive ? 0 : -1;
  });
  const customBar = document.getElementById('dashboard-trend-custom');
  if (customBar) customBar.hidden = active !== 'custom';
}

function dashboardDefaultCustomRange() {
  const now = Date.now();
  const end = now - (now % 60000);
  const start = end - 6 * 60 * 60 * 1000;
  const formatLocalInput = ms => {
    if (typeof meridianDateTimeLocalValue === 'function') return meridianDateTimeLocalValue(ms);
    const d = new Date(ms);
    const pad = n => String(n).padStart(2, '0');
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  };
  return { start: formatLocalInput(start), end: formatLocalInput(end) };
}

function dashboardParseCustomInputMS(value) {
  if (!value) return NaN;
  const trimmed = String(value).trim();
  if (typeof meridianParseDateTimeLocal === 'function') {
    return meridianParseDateTimeLocal(trimmed);
  }
  const match = trimmed.match(/^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})$/);
  if (!match) return NaN;
  const d = new Date(Number(match[1]), Number(match[2]) - 1, Number(match[3]), Number(match[4]), Number(match[5]), 0, 0);
  return d.getTime();
}

function dashboardSetCustomError(message) {
  const errEl = document.getElementById('dashboard-trend-custom-error');
  if (!errEl) return;
  errEl.textContent = message || '';
  errEl.hidden = !message;
}

function dashboardTrendQuery() {
  const { scope, range, siteId, nicTarget, customStart, customEnd } = dashboardTrendState;
  const isNIC = scope === 'nic';
  // All realtime host filters operate on the same, unprojected cluster window.
  return {
    scope: isNIC ? 'nic' : 'proxy',
    site: isNIC ? 'all' : String(siteId || 'all'),
    nic: isNIC && range !== 'realtime' ? String(nicTarget || 'all') : undefined,
    range,
    start: range === 'custom' ? customStart : '',
    end: range === 'custom' ? customEnd : '',
  };
}

function dashboardSyncNICCardSelection() {
  const section = document.getElementById('dashboard-nic-section');
  if (!section) return;
  const active = dashboardTrendState.scope === 'nic' && dashboardConsoleMetric !== 'requests';
  section.querySelectorAll('.console-nic-card[data-nic-target]').forEach(card => {
    const selected = active && card.dataset.nicTarget === dashboardTrendState.nicTarget;
    card.classList.toggle('is-selected', selected);
    card.setAttribute('aria-pressed', String(selected));
  });
}

function dashboardSelectNICTarget(target) {
  const changedScope = dashboardTrendState.scope !== 'nic';
  dashboardTrendState.scope = 'nic';
  dashboardTrendState.nicTarget = target;
  const select = document.getElementById('dashboard-trend-nic-target');
  if (select) select.value = target;
  if (dashboardConsoleMetric === 'requests') dashboardSelectConsoleMetric('speed');
  else {
    dashboardSyncScopeButtons();
    dashboardSyncNICCardSelection();
  }
  if (dashboardTrendState.range === 'realtime' && !changedScope) updateDashboardTrendRealtime();
  else void loadDashboardTrends();
}

function setupDashboardTrendControls() {
  const siteSelect = document.getElementById('dashboard-trend-site');
  if (siteSelect) {
    siteSelect.value = dashboardTrendState.siteId;
    siteSelect.onchange = () => {
      dashboardTrendState.siteId = siteSelect.value || 'all';
      if (dashboardTrendState.range === 'custom' && (!dashboardTrendState.customStart || !dashboardTrendState.customEnd)) {
        return;
      }
      void loadDashboardTrends();
    };
  }
  const nicSelect = document.getElementById('dashboard-trend-nic-target');
  if (nicSelect) {
    nicSelect.value = dashboardTrendState.nicTarget || 'all';
    nicSelect.onchange = () => dashboardSelectNICTarget(nicSelect.value || 'all');
  }
  const scopeButtons = Array.from(document.querySelectorAll('[data-trend-scope]'));
  scopeButtons.forEach((btn, idx) => {
    btn.onclick = () => {
      const nextScope = btn.dataset.trendScope === 'nic' ? 'nic' : 'proxy';
      if (dashboardTrendState.scope === nextScope) return;
      dashboardTrendState.scope = nextScope;
      dashboardSyncScopeButtons();
      dashboardSyncNICCardSelection();
      void loadDashboardTrends();
    };
    btn.onkeydown = event => {
      if (event.key === 'ArrowRight' || event.key === 'ArrowLeft') {
        event.preventDefault();
        const nextBtn = scopeButtons[(idx + 1) % scopeButtons.length];
        nextBtn.focus();
        nextBtn.click();
      }
    };
  });
  const initialStartInput = document.getElementById('dashboard-trend-start');
  const initialEndInput = document.getElementById('dashboard-trend-end');
  if (initialStartInput && dashboardTrendState.customStart) initialStartInput.value = dashboardTrendState.customStart;
  if (initialEndInput && dashboardTrendState.customEnd) initialEndInput.value = dashboardTrendState.customEnd;

  const rangeButtons = Array.from(document.querySelectorAll('[data-trend-range]'));
  rangeButtons.forEach((btn, idx) => {
    btn.onclick = () => {
      const value = btn.dataset.trendRange || 'realtime';
      dashboardTrendState.range = value;
      dashboardSetCustomError('');
      dashboardSyncRangeButtons();
      if (value === 'custom') {
        if (dashboardTrendAbortController) {
          dashboardTrendAbortController.abort();
          dashboardTrendAbortController = null;
        }
        if (dashboardRealtimeRecoveryAbortController) {
          dashboardRealtimeRecoveryAbortController.abort();
          dashboardRealtimeRecoveryAbortController = null;
        }
        const loading = document.getElementById('console-trend-loading');
        if (loading) loading.hidden = true;
        const startInput = document.getElementById('dashboard-trend-start');
        const endInput = document.getElementById('dashboard-trend-end');
        if (startInput && endInput && (!startInput.value || !endInput.value)) {
          const def = dashboardDefaultCustomRange();
          if (!startInput.value) startInput.value = dashboardTrendState.customStart || def.start;
          if (!endInput.value) endInput.value = dashboardTrendState.customEnd || def.end;
        }
        return;
      }
      void loadDashboardTrends();
    };
    btn.onkeydown = event => {
      const nextIdx = event.key === 'ArrowRight' ? (idx + 1) % rangeButtons.length
        : event.key === 'ArrowLeft' ? (idx + rangeButtons.length - 1) % rangeButtons.length
        : event.key === 'Home' ? 0 : event.key === 'End' ? rangeButtons.length - 1 : -1;
      if (nextIdx >= 0) {
        event.preventDefault();
        rangeButtons[nextIdx].focus();
        rangeButtons[nextIdx].click();
      }
    };
  });

  const applyBtn = document.getElementById('dashboard-trend-apply');
  if (applyBtn) {
    applyBtn.onclick = () => {
      const startVal = (document.getElementById('dashboard-trend-start')?.value || '').trim();
      const endVal = (document.getElementById('dashboard-trend-end')?.value || '').trim();
      const startMS = dashboardParseCustomInputMS(startVal);
      const endMS = dashboardParseCustomInputMS(endVal);
      if (!Number.isFinite(startMS) || !Number.isFinite(endMS)) {
        dashboardSetCustomError('请选择完整的开始和结束时间');
        return;
      }
      if (endMS <= startMS) {
        dashboardSetCustomError('结束时间必须晚于开始时间');
        return;
      }
      if (endMS - startMS > 366 * 24 * 60 * 60 * 1000) {
        dashboardSetCustomError('自定义时间跨度不能超过 366 天');
        return;
      }
      dashboardSetCustomError('');
      dashboardTrendState.range = 'custom';
      dashboardTrendState.customStart = startVal;
      dashboardTrendState.customEnd = endVal;
      dashboardSyncRangeButtons();
      void loadDashboardTrends();
    };
  }

  dashboardSyncRangeButtons();
  dashboardSyncScopeButtons();
}

function setupDashboardConsoleControls() {
  const metrics = ['speed', 'requests', 'traffic'];
  metrics.forEach((metric, index) => {
    const tab = document.getElementById(`console-tab-${metric}`);
    if (!tab) return;
    tab.onclick = () => dashboardSelectConsoleMetric(metric);
    tab.onkeydown = event => {
      const next = event.key === 'ArrowRight' ? metrics[(index + 1) % metrics.length]
        : event.key === 'ArrowLeft' ? metrics[(index + metrics.length - 1) % metrics.length]
        : event.key === 'Home' ? metrics[0] : event.key === 'End' ? metrics.at(-1) : null;
      if (next) { event.preventDefault(); dashboardSelectConsoleMetric(next, true); }
    };
  });
  const search = document.getElementById('console-site-search');
  if (search) search.oninput = () => {
    dashboardConsoleQuery = search.value.trim().toLocaleLowerCase();
    renderDashboardTableRows();
  };
  const retrySites = document.getElementById('console-bootstrap-retry');
  const retryTrends = document.getElementById('console-trend-retry');
  if (retrySites) retrySites.onclick = () => { void loadDashboardBootstrap(); };
  if (retryTrends) retryTrends.onclick = () => { void loadDashboardTrends(); };
  const sites = document.getElementById('dash-table');
  if (sites) sites.addEventListener('toggle', event => {
    if (event.target?.isConnected === false) return;
    const siteID = Number(event.target?.dataset?.consoleSite);
    if (!siteID) return;
    if (event.target.open) dashboardConsoleExpandedSites.add(siteID);
    else dashboardConsoleExpandedSites.delete(siteID);
  }, true);
}

function mergeDashboardSiteLive(site, live, speed) {
  const { _liveSpeed, ...base } = site;
  const merged = {
    ...base,
    ...live,
    agent_runtime: live.agent_runtime === true,
    agent_node_id: Number(live.agent_node_id || 0),
    agent_sampled_at_ms: Number(live.agent_sampled_at_ms || 0),
    agent_received_at_ms: Number(live.agent_received_at_ms || 0),
    agent_rate_received_at_ms: Number(live.agent_rate_received_at_ms || 0),
    agent_rate_valid: live.agent_rate_valid === true,
    agent_download_bps: Number(live.agent_download_bps || 0),
    agent_upload_bps: Number(live.agent_upload_bps || 0),
  };
  if (speed) merged._liveSpeed = speed;
  return merged;
}

function dashboardUpdateConsoleRates() {
  const downEl = document.getElementById('console-current-download');
  const upEl = document.getElementById('console-current-upload');
  if (!downEl && !upEl) return;
  let down = 0, up = 0, runningCount = 0, availableCount = 0, unavailableCount = 0;
  dashboardSites.forEach(site => {
    if (!site.running) return;
    runningCount++;
    const speed = site._liveSpeed;
    const agentGaugeUnavailable = dashboardSiteRateUnavailable(site);
    if (!speed || agentGaugeUnavailable) {
      unavailableCount++;
      return;
    }
    availableCount++;
    down += Math.max(0, Number(speed.down || 0));
    up += Math.max(0, Number(speed.up || 0));
  });
  const allUnavailable = runningCount > 0 && availableCount === 0 && unavailableCount > 0;
  if (downEl) downEl.textContent = allUnavailable ? '暂不可用' : formatRate(down);
  if (upEl) {
    if (allUnavailable) upEl.textContent = '等待实时采样';
    else if (unavailableCount > 0) upEl.textContent = `上传 ${formatRate(up)} · ${unavailableCount} 个节点暂不可用`;
    else upEl.textContent = `上传 ${formatRate(up)}`;
  }
}

function dashboardMountTrendChart() {
  if (dashboardTrendChartInstance) {
    dashboardTrendChartInstance.destroy();
    dashboardTrendChartInstance = null;
  }
  const host = document.getElementById('dashboard-trend-chart-host');
  if (!host || typeof DashboardTrendChart === 'undefined' || typeof DashboardTrendChart.create !== 'function') return;
  dashboardTrendChartInstance = DashboardTrendChart.create(host, {
    getSiteBreakdown: (point, index, metric) => dashboardBuildSiteBreakdown(point, index, metric),
  });
  if (dashboardTrendThemeObserver) {
    dashboardTrendThemeObserver.disconnect();
    dashboardTrendThemeObserver = null;
  }
  if (typeof MutationObserver === 'function' && document.documentElement) {
    dashboardTrendThemeObserver = new MutationObserver(() => {
      if (Router.current === 'dashboard' && dashboardTrendChartInstance) {
        dashboardTrendChartInstance.resize();
      }
    });
    dashboardTrendThemeObserver.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ['data-theme', 'class'],
    });
  }
}

function renderDashboard() {
  const page = document.getElementById('page-dashboard');
  dashboardConsoleMetric = 'speed';
  dashboardConsoleQuery = '';
  dashboardConsoleExpandedSites = new Set();
  const rangeButtonsHTML = DASHBOARD_TREND_RANGES.map(item => `
    <button type="button" class="console-range-btn${item.value === dashboardTrendState.range ? ' is-active' : ''}" role="radio" aria-checked="${item.value === dashboardTrendState.range ? 'true' : 'false'}" tabindex="${item.value === dashboardTrendState.range ? '0' : '-1'}" data-trend-range="${item.value}">${item.label}</button>
  `).join('');

  page.innerHTML = `
    <div class="console-page">
      <header class="console-heading">
        <div><div class="console-eyebrow">Meridian / overview</div><h1>仪表盘</h1><p class="console-lead">站点运行情况与流量变化，一目了然。</p></div>
        <div class="console-heading-actions"><span class="console-status" id="sse-status">正在连接</span><a class="console-button" href="#sites">管理站点<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M5 12h14M13 6l6 6-6 6"/></svg></a></div>
      </header>
      <section class="console-metrics" aria-label="运行摘要">
        <div class="console-metric">
          <div class="console-metric-top">
            <span class="console-metric-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><rect x="3" y="4" width="18" height="6" rx="2"/><rect x="3" y="14" width="18" height="6" rx="2"/><circle cx="7" cy="7" r="1"/><circle cx="7" cy="17" r="1"/></svg></span>
            <span class="console-metric-badge">在线</span>
          </div>
          <div>
            <div class="console-metric-label">运行站点</div>
            <div class="console-metric-value"><strong id="s-running">—</strong><span class="console-metric-fraction">/ <span id="s-total">—</span></span></div>
            <div class="console-metric-note">已启用的反代入口</div>
          </div>
        </div>
        <div class="console-metric">
          <div class="console-metric-top">
            <span class="console-metric-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><path d="M12 3v18"/><path d="M17 8l-5-5-5 5"/><path d="M7 16l5 5 5-5"/></svg></span>
            <span class="console-metric-badge">流量</span>
          </div>
          <div>
            <div class="console-metric-label" id="s-traffic-title">已用流量</div>
            <div class="console-metric-value" id="s-traffic">—</div>
            <div class="console-metric-note" id="console-cycle-label">当前计费周期</div>
          </div>
        </div>
        <div class="console-metric">
          <div class="console-metric-top">
            <span class="console-metric-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><polyline points="3 12 7 12 10 5 14 19 17 12 21 12"/></svg></span>
            <span class="console-metric-badge">月度</span>
          </div>
          <div>
            <div class="console-metric-label">本月请求</div>
            <div class="console-metric-value" id="s-requests">—</div>
            <div class="console-metric-note">全部站点 · 自然月</div>
          </div>
        </div>
        <div class="console-metric">
          <div class="console-metric-top">
            <span class="console-metric-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><path d="M12 3v12"/><path d="m7 11 5 5 5-5"/><path d="M4 20h16"/></svg></span>
            <span class="console-metric-badge">实时</span>
          </div>
          <div>
            <div class="console-metric-label">当前下载</div>
            <div class="console-metric-value" id="console-current-download">—</div>
            <div class="console-metric-note" id="console-current-upload">上传 —</div>
          </div>
        </div>
      </section>
      <div class="console-load-error" id="console-bootstrap-error" role="alert" hidden><span>站点信息暂时无法读取，稍后重试。</span><button type="button" class="console-button" id="console-bootstrap-retry">重新读取</button></div>
      <section class="console-panel console-nic-panel" id="dashboard-nic-section" aria-label="主机物理网卡账单与业务占比" hidden></section>
      <div class="console-dashboard-body">
        <section class="console-panel console-trend-panel" aria-label="数据趋势">
          <div class="console-panel-heading console-trend-head">
            <div><h2>流量与访问</h2><p>实时与历史流量趋势</p></div>
            <div class="console-trend-filters">
              <span class="console-trend-warn" id="dashboard-trend-warn" hidden></span>
              <div class="console-scope-group" role="radiogroup" aria-label="统计口径">
                <button type="button" class="console-range-btn is-active" id="dashboard-scope-proxy" role="radio" aria-checked="true" tabindex="0" data-trend-scope="proxy">Meridian</button>
                <button type="button" class="console-range-btn" id="dashboard-scope-nic" role="radio" aria-checked="false" tabindex="-1" data-trend-scope="nic">整机网卡</button>
              </div>
              <label id="dashboard-trend-site-wrap"><span class="sr-only">站点</span><select id="dashboard-trend-site" class="form-select" aria-label="选择趋势站点"><option value="all">全部站点</option></select></label>
              <label id="dashboard-trend-nic-wrap" hidden><span class="sr-only">主机网卡目标</span><select id="dashboard-trend-nic-target" class="form-select" aria-label="选择网卡主机"><option value="all">全部主机网卡</option><option value="host">主控本机</option></select></label>
            </div>
          </div>
          <div class="console-trend-toolbar">
            <div class="console-trend-tabs" role="tablist" aria-label="趋势指标">
              <button type="button" class="console-trend-tab" id="console-tab-speed" role="tab" aria-controls="dashboard-trend-stage" aria-selected="true" tabindex="0" data-console-metric="speed">网速</button>
              <button type="button" class="console-trend-tab" id="console-tab-requests" role="tab" aria-controls="dashboard-trend-stage" aria-selected="false" tabindex="-1" data-console-metric="requests">请求</button>
              <button type="button" class="console-trend-tab" id="console-tab-traffic" role="tab" aria-controls="dashboard-trend-stage" aria-selected="false" tabindex="-1" data-console-metric="traffic">计费流量</button>
            </div>
            <div class="console-range-group" role="radiogroup" aria-label="时间范围">${rangeButtonsHTML}</div>
          </div>
          <div class="dashboard-trend-custom" id="dashboard-trend-custom" hidden>
            <label>开始时间<input type="datetime-local" id="dashboard-trend-start" class="form-input" step="60" aria-label="趋势开始时间"></label><span class="dashboard-trend-custom-separator" aria-hidden="true">至</span>
            <label>结束时间<input type="datetime-local" id="dashboard-trend-end" class="form-input" step="60" aria-label="趋势结束时间"></label><button type="button" class="console-button is-primary" id="dashboard-trend-apply">应用</button>
          </div>
          <div class="console-trend-error" id="dashboard-trend-custom-error" role="alert" hidden></div>
          <div class="console-load-error" id="console-trend-load-error" role="alert" hidden><span>趋势暂时无法读取，请重试。</span><button type="button" class="console-button" id="console-trend-retry">重试</button></div>
          <div class="console-trend-summary-bar" id="dashboard-trend-summary-bar">
            <div class="console-trend-kpis" id="dashboard-trend-kpis">
              <div class="console-trend-kpi"><span class="console-trend-kpi-label" id="dashboard-kpi-label-1">当前速率</span><strong class="console-trend-kpi-val" id="dashboard-kpi-val-1">—</strong></div>
              <div class="console-trend-kpi"><span class="console-trend-kpi-label" id="dashboard-kpi-label-2">5 分钟峰值</span><strong class="console-trend-kpi-val" id="dashboard-kpi-val-2">—</strong></div>
              <div class="console-trend-kpi"><span class="console-trend-kpi-label" id="dashboard-kpi-label-3">5 分钟均值</span><strong class="console-trend-kpi-val" id="dashboard-kpi-val-3">—</strong></div>
            </div>
            <div class="console-trend-legend" id="dashboard-trend-legend">
              <button type="button" class="console-legend-toggle" data-legend-series="download" aria-pressed="true"><i class="dtc-legend-dot is-download"></i>下载</button>
              <button type="button" class="console-legend-toggle" data-legend-series="upload" aria-pressed="true"><i class="dtc-legend-dot is-upload"></i>上传</button>
            </div>
            <span class="sr-only" id="dashboard-speed-summary">—</span>
            <span class="sr-only" id="dashboard-requests-summary">—</span>
            <span class="sr-only" id="dashboard-traffic-summary">—</span>
          </div>
          <div class="console-trend-stage" id="dashboard-trend-stage" role="tabpanel">
            <div class="console-trend-loading" id="console-trend-loading" role="status" hidden>正在读取趋势…</div>
            <div class="dashboard-trend-chart-host" id="dashboard-trend-chart-host"></div>
          </div>
          <div class="console-trend-help" id="dashboard-trend-help">数据时间 <span id="dashboard-trend-timezone">UTC+08:00</span></div>
        </section>
        <section class="console-panel" aria-label="站点运行状态">
          <div class="console-panel-heading"><div><h2>站点状态</h2><p>展开站点可查看入口与回源信息</p></div><label><span class="sr-only">搜索站点</span><input class="console-site-search" type="search" id="console-site-search" placeholder="搜索站点" autocomplete="off"></label></div>
          <div class="console-sites-head" aria-hidden="true"><span>站点</span><span>状态</span><span>实时网速</span><span style="text-align:right">已用流量</span><span></span></div>
          <div id="dash-table"><div class="console-empty">正在读取站点…</div></div>
        </section>
      </div>
      <details class="console-system"><summary><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M3 12h4l3-7 4 14 3-7h4"/></svg><span>系统状态</span><span class="console-system-meta">运行 <span id="s-uptime">—</span> · 缓存 <span id="s-cache">—</span></span></summary>
        <div class="console-system-grid"><section id="dashboard-log-health"><div class="dashboard-insight-head"><h2>日志写入</h2><span class="dashboard-health-dot is-disabled" aria-hidden="true"></span></div><p>正在读取…</p></section><section id="dashboard-schedule-health"><div class="dashboard-insight-head"><h2>定时任务</h2><span class="dashboard-health-dot is-disabled" aria-hidden="true"></span></div><p>正在读取…</p></section></div>
      </details>
      <footer class="console-page-foot"><span>面板入口 <span id="s-panel-domain" class="console-mono">—</span></span><span>Meridian · 服务控制台</span></footer>
    </div>`;

  startDashSSE();
  startDashboardRefreshTimers();
  dashboardMountTrendChart();
  setupDashboardTrendControls();
  setupDashboardConsoleControls();
  renderDashboardTrendSites();
  void loadDashboardBootstrap();
  const deferTrends = typeof requestAnimationFrame === 'function' ? requestAnimationFrame : fn => setTimeout(fn, 0);
  deferTrends(() => { if (Router.current === 'dashboard') void loadDashboardTrends(); });
}

function applyDashboardInsights(insights) {
  if (!insights || Router.current !== 'dashboard') return;
  const setHealthState = (id, state) => {
    const dot = document.querySelector(`#${id} .dashboard-health-dot`);
    if (!dot) return;
    dot.classList.remove('is-healthy', 'is-degraded', 'is-disabled', 'is-error');
    dot.classList.add(`is-${state || 'disabled'}`);
  };
  const log = document.querySelector('#dashboard-log-health p');
  const schedule = document.querySelector('#dashboard-schedule-health p');
  const latestLog = insights.latest_log_ms ? meridianFormatDateTime(insights.latest_log_ms) : '暂无记录';
  const logStatus = insights.log_status || (insights.log_healthy ? (insights.dropped_logs ? 'degraded' : 'healthy') : 'disabled');
  const scheduleStatus = insights.schedule_status || (insights.schedule_enabled ? 'healthy' : 'disabled');
  setHealthState('dashboard-log-health', logStatus);
  setHealthState('dashboard-schedule-health', scheduleStatus);
  if (log) log.textContent = insights.log_healthy ? `今日写入 ${formatNumber(insights.log_count_today || 0)} 条 · 最近写入 ${latestLog}` : '已关闭';
  if (log && logStatus === 'degraded') log.textContent += ' · 有日志丢弃';
  if (schedule) schedule.textContent = insights.schedule_enabled ? `Telegram 日报 · ${insights.schedule_label || '已启用'}` : 'Telegram 日报 · 未启用';
}

function reconcileDashboardTrendSiteSelection() {
  if (dashboardTrendState.siteId === 'all' || !dashboardSitesInitialized) return false;
  const exists = dashboardSites.some(site => String(site.id) === String(dashboardTrendState.siteId));
  if (exists) return false;
  dashboardTrendState.siteId = 'all';
  return true;
}

const DASHBOARD_LIVE_TELEMETRY_FIELDS = [
  '_liveSpeed',
  'running',
  'monthly_traffic',
  'traffic_used',
  'agent_runtime',
  'agent_node_id',
  'agent_sampled_at_ms',
  'agent_received_at_ms',
  'agent_rate_received_at_ms',
  'agent_rate_valid',
  'agent_download_bps',
  'agent_upload_bps',
  'cache_size_bytes',
];

function dashboardBootstrapSnapshotIsStale(snapshot) {
  if (!snapshot) {
    return dashboardRealtimeRevision > 0 || dashboardLastSnapshotMS > 0;
  }
  const metadata = dashboardRealtimeMetadata(snapshot);
  if (!metadata && dashboardRealtimeProtocolObserved) return true;
  if (metadata) {
    if (dashboardRealtimeRetiredEpochs.has(metadata.epoch)) return true;
    if (dashboardRealtimeEpoch === metadata.epoch && metadata.revision < dashboardRealtimeRevision) return true;
  }
  const generatedAt = Number(snapshot.generated_at_ms || 0);
  if (generatedAt > 0 && generatedAt < dashboardLastSnapshotMS) return true;
  return false;
}

async function loadDashboardBootstrap() {
  if (dashboardBootstrapPromise) return dashboardBootstrapPromise;
  const loadError = document.getElementById('console-bootstrap-error');
  if (loadError) loadError.hidden = true;
  dashboardBootstrapAbortController = dashboardCreateAbortController();
  const signal = dashboardBootstrapAbortController.signal;
  dashboardBootstrapPromise = API.dashboardBootstrap(signal).then(data => {
    if (signal.aborted || !data || Router.current !== 'dashboard') return data;
    const prevByID = new Map(dashboardSites.map(site => [Number(site.id), site]));
    const preserveLiveTelemetry = dashboardBootstrapSnapshotIsStale(data.snapshot);
    dashboardSites = Array.isArray(data.sites) ? data.sites.map(site => {
      const siteID = Number(site.id);
      const current = prevByID.get(siteID);
      const merged = { ...site };
      if (preserveLiveTelemetry && current) {
        for (const field of DASHBOARD_LIVE_TELEMETRY_FIELDS) {
          if (current[field] !== undefined) merged[field] = current[field];
        }
      }
      const speed = dashboardLiveSpeeds.get(siteID) || current?._liveSpeed;
      if (speed) merged._liveSpeed = speed;
      return merged;
    }) : [];
    dashboardSitesInitialized = true;
    const selectionReset = reconcileDashboardTrendSiteSelection();
    const cacheEl = document.getElementById('s-cache');
    if (cacheEl) cacheEl.textContent = formatBytes(dashboardSites.reduce((total, site) => total + Number(site.cache_size_bytes || 0), 0));
    if (data.snapshot) updateDashboardLive(data.snapshot);
    applyDashboardInsights(data.insights);
    renderDashboardTrendSites();
    renderDashboardTableRows();
    if (selectionReset && dashboardTrendState.range) void loadDashboardTrends();
    return data;
  }).catch(error => {
    if (error && error.name === 'AbortError') return null;
    if (signal.aborted || Router.current !== 'dashboard') return null;
    console.warn('Dashboard bootstrap load error', error);
    if (loadError) loadError.hidden = false;
    const sites = document.getElementById('dash-table');
    if (sites && !dashboardSitesInitialized) sites.innerHTML = '<div class="console-empty">暂时无法读取站点信息</div>';
    return null;
  }).finally(() => {
    if (dashboardBootstrapAbortController?.signal === signal) {
      dashboardBootstrapAbortController = null;
      dashboardBootstrapPromise = null;
    }
  });
  return dashboardBootstrapPromise;
}

// --- Authoritative Realtime Ring Buffer & SSE Epoch/Revision Sync ---

function dashboardNormalizeRealtimePoint(point) {
  if (!point || !Number.isFinite(Number(point.timestamp_ms))) return null;
  const normalized = {
    timestamp_ms: Number(point.timestamp_ms),
    download_bps: Math.max(0, Number(point.download_bps) || 0),
    upload_bps: Math.max(0, Number(point.upload_bps) || 0),
    bytes_in: Math.max(0, Number(point.bytes_in) || 0),
    bytes_out: Math.max(0, Number(point.bytes_out) || 0),
    requests: Math.max(0, Number(point.requests) || 0),
    traffic_bytes: Math.max(0, Number(point.traffic_bytes) || 0),
  };
  if (point.bucket_end_ms) normalized.bucket_end_ms = Number(point.bucket_end_ms);
  if (point.speed_unavailable) normalized.speed_unavailable = true;
  if (Number(point.unavailable_sites || 0) > 0) normalized.unavailable_sites = Number(point.unavailable_sites);
  if (Number(point.total_agent_sites || 0) > 0) normalized.total_agent_sites = Number(point.total_agent_sites);
  if (point.nic_machine_rates || point.nic_available || point.nic_rx_bytes != null || point.nic_tx_bytes != null || point.nic_download_bps != null || point.nic_upload_bps != null || point.nic_traffic_bytes != null || point.nic_meridian_bps != null || point.nic_meridian_traffic_bytes != null) {
    normalized.nic_available = Boolean(point.nic_available);
    normalized.nic_download_bps = Math.max(0, Number(point.nic_download_bps) || 0);
    normalized.nic_upload_bps = Math.max(0, Number(point.nic_upload_bps) || 0);
    normalized.nic_rx_bytes = Math.max(0, Number(point.nic_rx_bytes) || 0);
    normalized.nic_tx_bytes = Math.max(0, Number(point.nic_tx_bytes) || 0);
    normalized.nic_traffic_bytes = Math.max(0, Number(point.nic_traffic_bytes) || 0);
    if (point.nic_meridian_bps != null) normalized.nic_meridian_bps = Math.max(0, Number(point.nic_meridian_bps) || 0);
    if (point.nic_meridian_traffic_bytes != null) normalized.nic_meridian_traffic_bytes = Math.max(0, Number(point.nic_meridian_traffic_bytes) || 0);
  }
  if (point.nic_machine_rates && typeof point.nic_machine_rates === 'object') {
    normalized.nic_machine_rates = point.nic_machine_rates;
  }
  if (point.site_contributions && typeof point.site_contributions === 'object') {
    const contributions = {};
    for (const [siteKey, contribution] of Object.entries(point.site_contributions)) {
      const normalizedSite = dashboardNormalizeRealtimePoint({
        ...contribution,
        timestamp_ms: contribution?.timestamp_ms || normalized.timestamp_ms,
      });
      if (normalizedSite) contributions[String(siteKey)] = normalizedSite;
    }
    if (Object.keys(contributions).length) normalized.site_contributions = contributions;
  }
  return normalized;
}

function upsertDashboardRealtimeSample(samples, point) {
  if (!point || !Number.isFinite(point.timestamp_ms)) return;
  let idx = samples.length - 1;
  while (idx >= 0 && samples[idx].timestamp_ms > point.timestamp_ms) idx--;
  if (idx >= 0 && samples[idx].timestamp_ms === point.timestamp_ms) {
    samples[idx] = point;
  } else {
    samples.splice(idx + 1, 0, point);
  }
}

function pruneDashboardRealtimeSamples(samples, referenceMS) {
  if (!Array.isArray(samples) || samples.length === 0) return;
  const lastTS = samples[samples.length - 1]?.timestamp_ms || 0;
  const newest = Number(referenceMS) > 0
    ? Math.max(Number(referenceMS), lastTS)
    : (lastTS > 0 ? lastTS : Date.now());
  const cutoff = newest - dashboardRealtimeWindowDurationMS;
  while (samples.length > 0 && samples[0].timestamp_ms < cutoff) {
    samples.shift();
  }
  if (samples.length > dashboardRealtimeMaxPoints) {
    samples.splice(0, samples.length - dashboardRealtimeMaxPoints);
  }
}

function dashboardRealtimeMetadata(payload) {
  const epoch = typeof payload?.realtime_epoch === 'string' ? payload.realtime_epoch.trim() : '';
  const revision = Number(payload?.realtime_revision || 0);
  if (!epoch || !Number.isFinite(revision) || revision <= 0) return null;
  const baseRevision = Number(payload?.realtime_base_revision || 0);
  return { epoch, revision, baseRevision: Number.isFinite(baseRevision) ? baseRevision : 0 };
}

function dashboardResetRealtimeEpoch(nextEpoch) {
  if (dashboardRealtimeEpoch && dashboardRealtimeEpoch !== nextEpoch) {
    dashboardRealtimeRetiredEpochs.add(dashboardRealtimeEpoch);
  }
  if (dashboardRealtimeRecoveryAbortController) {
    dashboardRealtimeRecoveryAbortController.abort();
    dashboardRealtimeRecoveryAbortController = null;
  }
  dashboardRealtimeEpoch = nextEpoch || '';
  dashboardRealtimeRevision = 0;
  dashboardRealtimeSiteRevisions = new Map();
  dashboardRealtimeTrendSamples = new Map();
  dashboardRealtimeTrendSiteSamples = new Map();
  dashboardRealtimeNeedsRecovery = false;
  dashboardRealtimeLastRecoveryMS = 0;
}

function dashboardAcceptRealtimeEpoch(metadata) {
  if (!metadata) return false;
  if (dashboardRealtimeRetiredEpochs.has(metadata.epoch)) return false;
  dashboardRealtimeProtocolObserved = true;
  dashboardControllerRealtimeEnabled = true;
  if (dashboardRealtimeEpoch !== metadata.epoch) {
    dashboardResetRealtimeEpoch(metadata.epoch);
  }
  return true;
}

function dashboardTriggerRealtimeRecovery() {
  if (Router.current !== 'dashboard' || dashboardTrendState.range !== 'realtime') return;
  if (typeof meridianPollingPaused === 'function' && meridianPollingPaused()) return;
  const now = Date.now();
  if (dashboardRealtimeRecoveryAbortController || (dashboardRealtimeLastRecoveryMS > 0 && now - dashboardRealtimeLastRecoveryMS < 4000)) {
    return;
  }
  dashboardRealtimeLastRecoveryMS = now;
  const controller = dashboardCreateAbortController();
  dashboardRealtimeRecoveryAbortController = controller;
  const requestedEpoch = dashboardRealtimeEpoch;
  const query = dashboardTrendQuery();
  const requestKey = JSON.stringify(query);
  API.dashboardTrends(query.site, 'realtime', '', '', controller.signal)
    .then(data => {
      if (controller.signal.aborted || !data || Router.current !== 'dashboard') return;
      if (dashboardRealtimeRecoveryAbortController !== controller || JSON.stringify(dashboardTrendQuery()) !== requestKey) return;
      if (!dashboardMergeServerRealtimePoints(data, requestedEpoch, query.site)) return;
      dashboardTrendData = data;
      dashboardTrendDataKey = requestKey;
      dashboardUpdateTrendSummaryBar();
      renderDashboardTrendChart();
    })
    .catch(() => {})
    .finally(() => {
      if (dashboardRealtimeRecoveryAbortController === controller) {
        dashboardRealtimeRecoveryAbortController = null;
      }
    });
}

function dashboardAppendServerRealtimeTrendSample(point, skipSites) {
  const normalized = dashboardNormalizeRealtimePoint(point);
  if (!normalized) return;
  const allSamples = dashboardRealtimeTrendSamples.get('all') || [];
  upsertDashboardRealtimeSample(allSamples, normalized);
  pruneDashboardRealtimeSamples(allSamples, normalized.timestamp_ms);
  dashboardRealtimeTrendSamples.set('all', allSamples);

  if (normalized.site_contributions) {
    for (const [siteKey, contribution] of Object.entries(normalized.site_contributions)) {
      if (skipSites && skipSites.has(siteKey)) continue;
      const siteSamples = dashboardRealtimeTrendSamples.get(siteKey) || [];
      upsertDashboardRealtimeSample(siteSamples, contribution);
      pruneDashboardRealtimeSamples(siteSamples, contribution.timestamp_ms);
      dashboardRealtimeTrendSamples.set(siteKey, siteSamples);

      const mapSamples = dashboardRealtimeTrendSiteSamples.get(siteKey) || [];
      upsertDashboardRealtimeSample(mapSamples, contribution);
      pruneDashboardRealtimeSamples(mapSamples, contribution.timestamp_ms);
      dashboardRealtimeTrendSiteSamples.set(siteKey, mapSamples);
    }
  }
}

function dashboardApplyRealtimePacket(stats, metadata) {
  if (!metadata) return;
  const updates = Array.isArray(stats?.realtime_updates) && stats.realtime_updates.length
    ? stats.realtime_updates
    : (stats?.realtime_trend ? [stats.realtime_trend] : []);
  if (!updates.length) return;

  const previousRevision = dashboardRealtimeRevision;
  const hasGap = previousRevision > 0 && metadata.baseRevision > previousRevision;
  const needsInitialSeed = previousRevision === 0 && metadata.revision > 1 && !(dashboardRealtimeTrendSamples.get('all')?.length);

  // Selected site may already have a higher HTTP revision; don't overwrite it with older SSE updates
  const skipSites = new Set();
  for (const [siteKey, siteRev] of dashboardRealtimeSiteRevisions.entries()) {
    if (siteKey !== 'all' && siteRev >= metadata.revision) {
      skipSites.add(siteKey);
    }
  }

  for (const raw of updates) {
    dashboardAppendServerRealtimeTrendSample(raw, skipSites);
  }
  if (metadata.revision > dashboardRealtimeRevision) {
    dashboardRealtimeRevision = metadata.revision;
  }
  const allRev = dashboardRealtimeSiteRevisions.get('all') || 0;
  if (metadata.revision > allRev) {
    dashboardRealtimeSiteRevisions.set('all', metadata.revision);
  }
  if (hasGap || needsInitialSeed) {
    dashboardRealtimeNeedsRecovery = true;
    dashboardTriggerRealtimeRecovery();
  }
}

function dashboardMergeServerRealtimePoints(data, requestedEpoch, requestedKey) {
  if (!data) return false;
  const metadata = dashboardRealtimeMetadata(data);
  const scopeKey = String(data.site_id || requestedKey || dashboardTrendState.siteId || 'all');

  if (metadata) {
    if (!dashboardAcceptRealtimeEpoch(metadata)) return false;
    const currentScopeRev = scopeKey === 'all'
      ? Math.max(dashboardRealtimeRevision, dashboardRealtimeSiteRevisions.get('all') || 0)
      : Math.max(dashboardRealtimeSiteRevisions.get(scopeKey) || 0, dashboardRealtimeRevision);
    if (metadata.revision < currentScopeRev) {
      // Stale HTTP response — never overwrite newer SSE points/corrections, but
      // backfill missing older timestamps if this scope had not yet seeded its
      // full 5-minute history (e.g., right after switching the site dropdown).
      if (Array.isArray(data.realtime_points) && data.realtime_points.length) {
        const existing = dashboardRealtimeTrendSamples.get(scopeKey) || [];
        const existingTS = new Set(existing.map(pt => pt.timestamp_ms));
        let added = false;
        for (const raw of data.realtime_points) {
          const normalized = dashboardNormalizeRealtimePoint(raw);
          if (!normalized || existingTS.has(normalized.timestamp_ms)) continue;
          upsertDashboardRealtimeSample(existing, normalized);
          existingTS.add(normalized.timestamp_ms);
          added = true;
        }
        if (added) {
          pruneDashboardRealtimeSamples(existing);
          dashboardRealtimeTrendSamples.set(scopeKey, existing);
          if (scopeKey !== 'all') dashboardRealtimeTrendSiteSamples.set(scopeKey, existing.slice());
        }
      }
      return true;
    }
    if (scopeKey === 'all') {
      dashboardRealtimeRevision = Math.max(dashboardRealtimeRevision, metadata.revision);
    }
    dashboardRealtimeSiteRevisions.set(scopeKey, Math.max(dashboardRealtimeSiteRevisions.get(scopeKey) || 0, metadata.revision));
    dashboardRealtimeNeedsRecovery = false;
  } else if (requestedEpoch && dashboardRealtimeEpoch && requestedEpoch !== dashboardRealtimeEpoch) {
    return false;
  }

  if (Array.isArray(data.realtime_points)) {
    dashboardControllerRealtimeEnabled = true;
    const normalizedPoints = data.realtime_points.map(dashboardNormalizeRealtimePoint).filter(Boolean);
    pruneDashboardRealtimeSamples(normalizedPoints);
    dashboardRealtimeTrendSamples.set(scopeKey, normalizedPoints);

    if (scopeKey === 'all') {
      const bySite = new Map();
      for (const pt of normalizedPoints) {
        if (!pt.site_contributions) continue;
        for (const [siteKey, contrib] of Object.entries(pt.site_contributions)) {
          if (!bySite.has(siteKey)) bySite.set(siteKey, []);
          bySite.get(siteKey).push(contrib);
        }
      }
      for (const [siteKey, list] of bySite.entries()) {
        const siteRev = dashboardRealtimeSiteRevisions.get(siteKey) || 0;
        if (metadata && siteRev > metadata.revision) continue;
        pruneDashboardRealtimeSamples(list);
        dashboardRealtimeTrendSiteSamples.set(siteKey, list);
        dashboardRealtimeTrendSamples.set(siteKey, list.slice());
      }
    } else {
      dashboardRealtimeTrendSiteSamples.set(scopeKey, normalizedPoints.slice());
    }
  }
  return true;
}

function dashboardProjectPointForNICTarget(pt, nicTarget) {
  if (!pt || !nicTarget || nicTarget === 'all') return pt;
  const rates = pt.nic_machine_rates;
  if (!rates || typeof rates !== 'object') return pt;
  const entry = rates[nicTarget];
  if (!entry) {
    return {
      ...pt,
      nic_download_bps: 0,
      nic_upload_bps: 0,
      nic_rx_bytes: 0,
      nic_tx_bytes: 0,
      nic_traffic_bytes: 0,
      nic_meridian_bps: 0,
      nic_meridian_traffic_bytes: 0,
      nic_available: false,
    };
  }
  return {
    ...pt,
    nic_download_bps: Math.max(0, Number(entry.download_bps) || 0),
    nic_upload_bps: Math.max(0, Number(entry.upload_bps) || 0),
    nic_rx_bytes: Math.max(0, Number(entry.rx_bytes) || 0),
    nic_tx_bytes: Math.max(0, Number(entry.tx_bytes) || 0),
    nic_traffic_bytes: Math.max(0, Number(entry.traffic_bytes) || 0),
    nic_meridian_bps: Math.max(0, Number(entry.meridian_bps) || 0),
    nic_meridian_traffic_bytes: Math.max(0, Number(entry.meridian_traffic_bytes) || 0),
    nic_available: Boolean(entry.available),
  };
}

function dashboardTrendChartPoints() {
  const isNIC = dashboardTrendState.scope === 'nic';
  const key = dashboardTrendQuery().site;
  if (dashboardTrendState.range === 'realtime') {
    const samples = dashboardRealtimeTrendSamples.get(key) || [];
    if (isNIC && dashboardTrendState.nicTarget && dashboardTrendState.nicTarget !== 'all') {
      return samples.map(pt => dashboardProjectPointForNICTarget(pt, dashboardTrendState.nicTarget));
    }
    return samples.slice();
  }
  return Array.isArray(dashboardTrendData?.points) ? dashboardTrendData.points : [];
}

function dashboardRealtimeChartBounds(points) {
  const latestSampleMS = points.length ? Number(points[points.length - 1].timestamp_ms || 0) : 0;
  const end = latestSampleMS > 0 ? latestSampleMS : Date.now();
  return { start: end - dashboardRealtimeWindowDurationMS, end };
}

function dashboardComputeRealtimeSummary(points, nicTarget = 'all') {
  const summary = {
    total_traffic: 0,
    total_bytes_in: 0,
    total_bytes_out: 0,
    total_requests: 0,
    peak_download_bps: 0,
    peak_upload_bps: 0,
    avg_download_bps: 0,
    avg_upload_bps: 0,
    current_download_bps: 0,
    current_upload_bps: 0,
    peak_requests: 0,
    peak_traffic: 0,
    unavailable_sites: 0,
    total_agent_sites: 0,
    nic_total_traffic: 0,
    nic_total_rx: 0,
    nic_total_tx: 0,
    nic_peak_download_bps: 0,
    nic_peak_upload_bps: 0,
    nic_avg_download_bps: 0,
    nic_avg_upload_bps: 0,
    nic_current_download_bps: 0,
    nic_current_upload_bps: 0,
    nic_available: false,
  };
  if (!points || !points.length) return summary;
  let validSpeed = 0;
  let sumDown = 0;
  let sumUp = 0;
  let validNIC = 0;
  let sumNICDown = 0;
  let sumNICUp = 0;
  const maxByMachine = new Map();
  for (const pt of points) {
    const traffic = Math.max(0, Number(pt.traffic_bytes) || 0);
    const req = Math.max(0, Number(pt.requests) || 0);
    const bytesIn = Math.max(0, Number(pt.bytes_in) || 0);
    const bytesOut = Math.max(0, Number(pt.bytes_out) || 0);
    summary.total_traffic += traffic;
    summary.total_bytes_in += bytesIn;
    summary.total_bytes_out += bytesOut;
    summary.total_requests += req;
    if (req > summary.peak_requests) summary.peak_requests = req;
    if (traffic > summary.peak_traffic) summary.peak_traffic = traffic;
    if (!pt.speed_unavailable) {
      validSpeed++;
      const down = Math.max(0, Number(pt.download_bps) || 0);
      const up = Math.max(0, Number(pt.upload_bps) || 0);
      sumDown += down;
      sumUp += up;
      if (down > summary.peak_download_bps) summary.peak_download_bps = down;
      if (up > summary.peak_upload_bps) summary.peak_upload_bps = up;
    }
    // A max(RX,TX) tariff applies once per machine across the window. Keep
    // aggregate-only points from older Controllers at their reported value.
    const rates = pt.nic_machine_rates;
    let hasMachineBilling = false;
    if (rates) {
      const entries = nicTarget === 'all' ? Object.entries(rates) : [[nicTarget, rates[nicTarget]]];
      for (const [target, rate] of entries) {
        if (!rate || (!rate.billing_mode && rate.traffic_bytes == null)) continue;
        hasMachineBilling = true;
        if (rate.billing_mode === 'max') {
          const totals = maxByMachine.get(target) || { rx: 0, tx: 0 };
          totals.rx += Math.max(0, Number(rate.rx_bytes) || 0);
          totals.tx += Math.max(0, Number(rate.tx_bytes) || 0);
          maxByMachine.set(target, totals);
        } else {
          summary.nic_total_traffic += Math.max(0, Number(rate.traffic_bytes) || 0);
        }
      }
    }
    if (!hasMachineBilling) {
      summary.nic_total_traffic += Math.max(0, Number(pt.nic_traffic_bytes) || 0);
    }
    summary.nic_total_rx += Math.max(0, Number(pt.nic_rx_bytes) || 0);
    summary.nic_total_tx += Math.max(0, Number(pt.nic_tx_bytes) || 0);
    if (pt.nic_available) {
      validNIC++;
      const nd = Math.max(0, Number(pt.nic_download_bps) || 0);
      const nu = Math.max(0, Number(pt.nic_upload_bps) || 0);
      sumNICDown += nd;
      sumNICUp += nu;
      if (nd > summary.nic_peak_download_bps) summary.nic_peak_download_bps = nd;
      if (nu > summary.nic_peak_upload_bps) summary.nic_peak_upload_bps = nu;
    }
  }
  for (const totals of maxByMachine.values()) summary.nic_total_traffic += Math.max(totals.rx, totals.tx);
  const last = points[points.length - 1];
  summary.current_download_bps = last.speed_unavailable ? 0 : Math.max(0, Number(last.download_bps) || 0);
  summary.current_upload_bps = last.speed_unavailable ? 0 : Math.max(0, Number(last.upload_bps) || 0);
  summary.unavailable_sites = Number(last.unavailable_sites || 0);
  summary.total_agent_sites = Number(last.total_agent_sites || 0);
  if (validSpeed > 0) {
    summary.avg_download_bps = sumDown / validSpeed;
    summary.avg_upload_bps = sumUp / validSpeed;
  }
  summary.nic_available = Boolean(last.nic_available);
  summary.nic_current_download_bps = last.nic_available ? Math.max(0, Number(last.nic_download_bps) || 0) : 0;
  summary.nic_current_upload_bps = last.nic_available ? Math.max(0, Number(last.nic_upload_bps) || 0) : 0;
  if (validNIC > 0) {
    summary.nic_avg_download_bps = sumNICDown / validNIC;
    summary.nic_avg_upload_bps = sumNICUp / validNIC;
  }
  return summary;
}

function dashboardBucketGranularityLabel(seconds) {
  const s = Number(seconds || 0);
  if (s <= 0) return '2 秒';
  if (s < 60) return `${s} 秒`;
  if (s < 3600) return `${Math.round(s / 60)} 分钟`;
  if (s < 86400) return `${Math.round(s / 3600)} 小时`;
  return `${Math.round(s / 86400)} 天`;
}

function dashboardUpdateTrendSummaryBar() {
  const isRealtime = dashboardTrendState.range === 'realtime';
  const isNIC = dashboardTrendState.scope === 'nic';
  const globalRequests = isNIC && dashboardConsoleMetric === 'requests';
  const points = dashboardTrendChartPoints();
  const summary = isRealtime
    ? dashboardComputeRealtimeSummary(points, isNIC ? dashboardTrendState.nicTarget : 'all')
    : (dashboardTrendData?.summary || dashboardComputeRealtimeSummary(points));

  const speedText = `↓ ${formatRate(summary.peak_download_bps)} · ↑ ${formatRate(summary.peak_upload_bps)}`;
  const reqText = `${formatNumber(summary.total_requests)} 次`;
  const trafficText = formatBytes(summary.total_traffic);

  const speedEl = document.getElementById('dashboard-speed-summary');
  const reqEl = document.getElementById('dashboard-requests-summary');
  const trafficEl = document.getElementById('dashboard-traffic-summary');
  if (speedEl) speedEl.textContent = speedText;
  if (reqEl) reqEl.textContent = isNIC ? `全站请求 ${reqText}` : reqText;
  if (trafficEl) trafficEl.textContent = trafficText;

  const warnEl = document.getElementById('dashboard-trend-warn');
  if (warnEl) {
    const unavailable = Number(summary.unavailable_sites || 0);
    const paused = isNIC && !globalRequests && dashboardClusterNIC?.machines?.some(m =>
      m.interface_name === 'unavailable' && (dashboardTrendState.nicTarget === 'all' || m.target === dashboardTrendState.nicTarget));
    if (paused) {
      warnEl.textContent = dashboardTrendState.nicTarget === 'all' ? '部分网卡不可用，计费暂停' : '网卡不可用，计费暂停';
      warnEl.hidden = false;
    } else if (isRealtime && !isNIC && unavailable > 0) {
      warnEl.textContent = `${unavailable} 个节点实时采样暂不可用`;
      warnEl.hidden = false;
    } else {
      warnEl.hidden = true;
    }
  }

  const setKPI = (slot, label, value) => {
    const lEl = document.getElementById(`dashboard-kpi-label-${slot}`);
    const vEl = document.getElementById(`dashboard-kpi-val-${slot}`);
    if (lEl) lEl.textContent = label;
    if (vEl) vEl.textContent = isRealtime || dashboardTrendData ? value : '—';
  };

  if (isNIC) {
    if (globalRequests) {
      setKPI(1, isRealtime ? '5 分钟全站请求' : '区间全站请求', reqText);
      setKPI(2, '全站请求峰值', `${formatNumber(summary.peak_requests)} 次`);
      setKPI(3, '采样粒度', isRealtime ? '2 秒' : dashboardBucketGranularityLabel(dashboardTrendData?.bucket_seconds));
      return;
    }
    let meridianAvgBPS = 0;
    let meridianBPSSamples = 0;
    let meridianTotalBytes = 0;
    let hasScopedMeridianBytes = false;
    for (const pt of points) {
      if (pt && pt.nic_meridian_bps != null) {
        meridianAvgBPS += Math.max(0, Number(pt.nic_meridian_bps) || 0);
        meridianBPSSamples++;
      }
      if (pt && pt.nic_meridian_traffic_bytes != null) {
        meridianTotalBytes += Math.max(0, Number(pt.nic_meridian_traffic_bytes) || 0);
        hasScopedMeridianBytes = true;
      }
    }
    const meridianAvgRate = meridianBPSSamples > 0
      ? meridianAvgBPS / meridianBPSSamples
      : (Number(summary.avg_download_bps) || 0) + (Number(summary.avg_upload_bps) || 0);
    if (dashboardConsoleMetric === 'speed') {
      if (isRealtime) {
        setKPI(1, '当前网卡', summary.nic_available ? `↓ ${formatRate(summary.nic_current_download_bps)} · ↑ ${formatRate(summary.nic_current_upload_bps)}` : '等待采样');
        setKPI(2, '5 分钟峰值', `↓ ${formatRate(summary.nic_peak_download_bps)} · ↑ ${formatRate(summary.nic_peak_upload_bps)}`);
        setKPI(3, 'Meridian 均值', formatRate(meridianAvgRate));
      } else {
        setKPI(1, '分钟峰值', `↓ ${formatRate(summary.nic_peak_download_bps)} · ↑ ${formatRate(summary.nic_peak_upload_bps)}`);
        setKPI(2, '区间均速', `↓ ${formatRate(summary.nic_avg_download_bps)} · ↑ ${formatRate(summary.nic_avg_upload_bps)}`);
        setKPI(3, '采样粒度', dashboardBucketGranularityLabel(dashboardTrendData?.bucket_seconds));
      }
    } else {
      const nicTotal = Math.max(0, Number(summary.nic_total_traffic) || 0);
      const meridianTotal = hasScopedMeridianBytes ? meridianTotalBytes : Math.max(0, Number(summary.total_traffic) || 0);
      const otherTotal = Math.max(0, nicTotal - meridianTotal);
      setKPI(1, isRealtime ? '5 分钟整机流量' : '整机流量', formatBytes(nicTotal));
      setKPI(2, '收发 RX / TX', `↓ ${formatBytes(summary.nic_total_rx)} · ↑ ${formatBytes(summary.nic_total_tx)}`);
      setKPI(3, 'Meridian / 其他', `${formatBytes(meridianTotal)} / ${formatBytes(otherTotal)}`);
    }
    return;
  }

  if (dashboardConsoleMetric === 'speed') {
    if (isRealtime) {
      const lastUnavailable = points.length > 0 && points[points.length - 1]?.speed_unavailable;
      setKPI(1, '当前速率', lastUnavailable ? '暂不可用' : `↓ ${formatRate(summary.current_download_bps)} · ↑ ${formatRate(summary.current_upload_bps)}`);
      setKPI(2, '5 分钟峰值', speedText);
      setKPI(3, '5 分钟均值', `↓ ${formatRate(summary.avg_download_bps)} · ↑ ${formatRate(summary.avg_upload_bps)}`);
    } else {
      setKPI(1, '时段峰值速率', speedText);
      setKPI(2, '区间平均速率', `↓ ${formatRate(summary.avg_download_bps)} · ↑ ${formatRate(summary.avg_upload_bps)}`);
      setKPI(3, '采样粒度', dashboardBucketGranularityLabel(dashboardTrendData?.bucket_seconds));
    }
  } else if (dashboardConsoleMetric === 'requests') {
    setKPI(1, isRealtime ? '5 分钟总请求' : '区间总请求', reqText);
    setKPI(2, '单时段峰值', `${formatNumber(summary.peak_requests)} 次`);
    setKPI(3, '采样粒度', isRealtime ? '2 秒' : dashboardBucketGranularityLabel(dashboardTrendData?.bucket_seconds));
  } else {
    const modeLabel = (dashboardTrendData?.billing_mode || dashboardBillingMode) === 'outbound' ? '单向出站计费' : '双向计费';
    setKPI(1, isRealtime ? `5 分钟计费流量 (${modeLabel})` : `区间计费流量 (${modeLabel})`, trafficText);
    setKPI(2, '下载流量 (下行)', formatBytes(summary.total_bytes_out));
    setKPI(3, '上传流量 (上行)', formatBytes(summary.total_bytes_in));
  }
}

function dashboardSiteNameById(siteId) {
  const idStr = String(siteId);
  const found = dashboardSites.find(site => String(site.id) === idStr);
  if (found && found.name) return found.name;
  const fromSeries = (dashboardTrendData?.site_series || []).find(s => String(s.site_id) === idStr);
  return fromSeries?.site_name || `站点 #${idStr}`;
}

function dashboardBuildSiteBreakdown(point, index, metric) {
  if (dashboardTrendState.scope === 'nic' || dashboardTrendState.siteId !== 'all') return null;
  const rows = [];

  if (dashboardTrendState.range === 'realtime') {
    const contribs = point?.site_contributions;
    if (contribs && typeof contribs === 'object') {
      for (const [siteKey, sitePt] of Object.entries(contribs)) {
        rows.push(dashboardFormatSiteBreakdownRow(dashboardSiteNameById(siteKey), sitePt, metric));
      }
      return rows;
    }
    // Fallback to per-site realtime sample map aligned by latest timestamp <= point.timestamp_ms
    const ts = Number(point?.timestamp_ms || 0);
    for (const [siteKey, list] of dashboardRealtimeTrendSiteSamples.entries()) {
      if (!list || !list.length) continue;
      let matched = null;
      for (let i = list.length - 1; i >= 0; i--) {
        if (list[i].timestamp_ms <= ts) {
          matched = list[i];
          break;
        }
      }
      if (matched) {
        rows.push(dashboardFormatSiteBreakdownRow(dashboardSiteNameById(siteKey), matched, metric));
      }
    }
    return rows;
  }

  const seriesList = dashboardTrendData?.site_series || [];
  for (const siteSeries of seriesList) {
    const sitePt = siteSeries?.points?.[index];
    if (!sitePt) continue;
    rows.push(dashboardFormatSiteBreakdownRow(siteSeries.site_name || dashboardSiteNameById(siteSeries.site_id), sitePt, metric));
  }
  return rows;
}

function dashboardFormatSiteBreakdownRow(name, sitePt, metric) {
  const down = Math.max(0, Number(sitePt?.download_bps) || 0);
  const up = Math.max(0, Number(sitePt?.upload_bps) || 0);
  const requests = Math.max(0, Number(sitePt?.requests) || 0);
  const traffic = Math.max(0, Number(sitePt?.traffic_bytes) || 0);
  if (metric === 'speed') {
    if (sitePt?.speed_unavailable) {
      return { name, down: 0, up: 0, sortValue: 0, unavailable: true, valueText: '暂不可用' };
    }
    return {
      name,
      down,
      up,
      sortValue: down + up,
      valueText: `↓ ${formatRate(down)} · ↑ ${formatRate(up)}`,
    };
  }
  if (metric === 'requests') {
    return {
      name,
      requests,
      sortValue: requests,
      valueText: `${formatNumber(requests)} 次`,
    };
  }
  return {
    name,
    traffic,
    sortValue: traffic,
    valueText: formatBytes(traffic),
  };
}

function renderDashboardTrendChart() {
  if (!dashboardTrendChartInstance) return;
  const isRealtime = dashboardTrendState.range === 'realtime';
  const points = dashboardTrendChartPoints();
  let startMS = Number(dashboardTrendData?.start_ms || 0);
  let endMS = Number(dashboardTrendData?.end_ms || 0);
  let bucketSeconds = Number(dashboardTrendData?.bucket_seconds || 60);
  if (isRealtime) {
    const bounds = dashboardRealtimeChartBounds(points);
    startMS = bounds.start;
    endMS = bounds.end;
    bucketSeconds = 2;
  }
  dashboardTrendChartInstance.update({
    metric: dashboardConsoleMetric,
    scope: dashboardTrendState.scope,
    range: dashboardTrendState.range,
    bucketSeconds,
    startMS,
    endMS,
    points,
    loading: Boolean(dashboardTrendAbortController && !dashboardTrendData && !points.length),
    emptyText: isRealtime ? '等待实时采样数据…' : '所选时间范围内暂无数据',
  });
}

function dashboardUpdateTrendHelp(resetEnabled, telemetry) {
  const helpEl = document.getElementById('dashboard-trend-help');
  if (!helpEl) return;
  const tzText = document.getElementById('dashboard-trend-timezone')?.textContent || 'UTC+08:00';
  const parts = [`时区 <span id="dashboard-trend-timezone">${esc(tzText)}</span>`];
  if (telemetry && Number(telemetry.agent_sites || 0) > 0 && Number(telemetry.stale_sites || 0) > 0) {
    parts.push(`${Number(telemetry.stale_sites)}/${Number(telemetry.agent_sites)} 个节点延迟`);
  }
  helpEl.innerHTML = parts.join(' · ');
}

async function loadDashboardTrends() {
  if (dashboardTrendAbortController) {
    dashboardTrendAbortController.abort();
    dashboardTrendAbortController = null;
  }
  if (dashboardRealtimeRecoveryAbortController) {
    dashboardRealtimeRecoveryAbortController.abort();
    dashboardRealtimeRecoveryAbortController = null;
  }
  const loadError = document.getElementById('console-trend-load-error');
  const loading = document.getElementById('console-trend-loading');
  if (loadError) loadError.hidden = true;
  const query = dashboardTrendQuery();
  const requestKey = JSON.stringify(query);
  const changed = !dashboardTrendData || requestKey !== dashboardTrendDataKey;
  if (changed) dashboardTrendData = null;
  if (dashboardTrendState.range === 'custom' && (!dashboardTrendState.customStart || !dashboardTrendState.customEnd)) {
    if (loading) loading.hidden = true;
    const startInput = document.getElementById('dashboard-trend-start');
    const endInput = document.getElementById('dashboard-trend-end');
    if (startInput && endInput && (!startInput.value || !endInput.value)) {
      const def = dashboardDefaultCustomRange();
      startInput.value = dashboardTrendState.customStart || def.start;
      endInput.value = dashboardTrendState.customEnd || def.end;
    }
    dashboardUpdateTrendSummaryBar();
    renderDashboardTrendChart();
    return;
  }
  dashboardTrendAbortController = dashboardCreateAbortController();
  const signal = dashboardTrendAbortController.signal;
  if (loading) loading.hidden = Boolean(dashboardTrendData);
  const requestedEpoch = dashboardRealtimeEpoch;
  const requestedCluster = dashboardClusterNIC;
  const isCurrent = () => !signal.aborted && dashboardTrendAbortController?.signal === signal
    && Router.current === 'dashboard' && JSON.stringify(dashboardTrendQuery()) === requestKey;
  if (changed) {
    dashboardUpdateTrendSummaryBar();
    renderDashboardTrendChart();
  }
  try {
    const data = await API.dashboardTrends(query.site, query.range, query.start, query.end, signal, query.nic);
    if (!isCurrent() || !data) return;
    const metadata = dashboardRealtimeMetadata(data);
    const sameEpoch = metadata?.epoch === dashboardRealtimeEpoch;
    const outdatedCluster = metadata && (dashboardRealtimeRetiredEpochs.has(metadata.epoch)
      || (sameEpoch && metadata.revision < dashboardRealtimeRevision));
    // A later SSE can introduce a machine while HTTP is still in flight. The
    // historical points remain useful, but an old host list must not deselect it.
    if (data.cluster_nic && !outdatedCluster && dashboardClusterNIC === requestedCluster) {
      dashboardClusterNIC = data.cluster_nic;
      renderDashboardNICTargets();
      renderDashboardNICOverview();
      if (!isCurrent()) return;
    }
    if (typeof meridianSetTimezoneOffset === 'function') meridianSetTimezoneOffset(data.timezone_offset_minutes);
    const timezone = document.getElementById('dashboard-trend-timezone');
    if (timezone && typeof meridianTimezoneLabel === 'function') timezone.textContent = meridianTimezoneLabel(data.timezone_offset_minutes);
    const startInput = document.getElementById('dashboard-trend-start');
    const endInput = document.getElementById('dashboard-trend-end');
    if (dashboardTrendState.customStart || dashboardTrendState.customEnd) {
      if (startInput && !startInput.value && dashboardTrendState.customStart) startInput.value = dashboardTrendState.customStart;
      if (endInput && !endInput.value && dashboardTrendState.customEnd) endInput.value = dashboardTrendState.customEnd;
    } else if (startInput && endInput && (!startInput.value || !endInput.value)) {
      const customDefault = dashboardDefaultCustomRange();
      if (!startInput.value) startInput.value = customDefault.start;
      if (!endInput.value) endInput.value = customDefault.end;
    }
    // Never overwrite the unprojected cluster-wide 'all' realtime ring buffer
    // with single-machine projected points; client-side projection handles nicTarget.
    const skipRealtimeMerge = query.nic && query.nic !== 'all';
    if (!skipRealtimeMerge && !dashboardMergeServerRealtimePoints(data, requestedEpoch, query.site)) return;
    dashboardTrendData = data;
    dashboardTrendDataKey = requestKey;
    const selectionReset = reconcileDashboardTrendSiteSelection();
    if (selectionReset) {
      renderDashboardTrendSites();
      void loadDashboardTrends();
      return;
    }
    dashboardUpdateTrendSummaryBar();
    renderDashboardTrendChart();
  } catch (error) {
    if (error && error.name === 'AbortError') return;
    if (!isCurrent()) return;
    console.warn('Dashboard trends load error', error);
    if (loadError) loadError.hidden = false;
  } finally {
    if (dashboardTrendAbortController?.signal === signal) {
      dashboardTrendAbortController = null;
      if (loading) loading.hidden = true;
      if (!dashboardTrendData && Router.current === 'dashboard') renderDashboardTrendChart();
    }
  }
}

function renderDashboardNICTargets() {
  const select = document.getElementById('dashboard-trend-nic-target');
  if (!select) return;
  const machines = Array.isArray(dashboardClusterNIC?.machines) ? dashboardClusterNIC.machines : [];
  const options = ['<option value="all">全部主机网卡</option>'];
  for (const m of machines) {
    const iface = m.interface_name === 'unavailable' ? '计费暂停' : m.interface_name;
    const label = iface ? `${m.name} (${iface})` : m.name;
    options.push(`<option value="${esc(m.target)}">${esc(label)}</option>`);
  }
  const desired = dashboardTrendState.nicTarget || 'all';
  const html = options.join('');
  if (select.innerHTML !== html) select.innerHTML = html;
  const hasDesired = desired === 'all' || machines.some(m => m.target === desired);
  select.value = hasDesired ? desired : 'all';
  if (!hasDesired) {
    dashboardTrendState.nicTarget = 'all';
    if (dashboardTrendState.scope === 'nic' && dashboardTrendState.range !== 'realtime') void loadDashboardTrends();
  }
}

function dashboardNICStructureSignature(machines) {
  return JSON.stringify(machines.map(m => [m.target, m.kind]));
}

function dashboardNICIconMarkup(machine) {
  const host = machine.kind === 'host';
  if (machine.icon_url) {
    const alt = host ? machine.icon_name || '主控本机' : '';
    return `<img class="console-nic-node-icon" src="${esc(machine.icon_url)}" alt="${esc(alt)}" loading="lazy" decoding="async" referrerpolicy="no-referrer">`;
  }
  return host ? '<svg class="console-nic-host-placeholder" viewBox="0 0 24 24" aria-hidden="true"><rect x="4" y="3" width="16" height="7" rx="2"/><rect x="4" y="14" width="16" height="7" rx="2"/><path d="M8 6.5h.01M8 17.5h.01M12 6.5h4M12 17.5h4"/></svg>' : '';
}

function renderDashboardNICOverview() {
  const section = document.getElementById('dashboard-nic-section');
  if (!section) return;
  const cluster = dashboardClusterNIC;
  const machines = Array.isArray(cluster?.machines) ? cluster.machines : [];
  if (!machines.length) {
    section.hidden = true;
    section.dataset.nicStructureSig = '';
    return;
  }
  section.hidden = false;
  const totalUsed = Math.max(0, Number(cluster.total_used_bytes || 0));
  const meridianPct = Math.max(0, Math.min(100, Number(cluster.meridian_share_percent || 0)));
  const rateText = cluster.rate_available
    ? `↓ ${formatRate(cluster.current_download_bps || 0)} · ↑ ${formatRate(cluster.current_upload_bps || 0)}`
    : '';
  const activeTarget = dashboardTrendState.scope === 'nic' && dashboardConsoleMetric !== 'requests' ? String(dashboardTrendState.nicTarget || 'all') : '';
  const structureSig = dashboardNICStructureSignature(machines);

  const computeCardMetrics = (m) => {
    const target = String(m.target || '');
    const isSelected = activeTarget !== '' && activeTarget === target;
    const quota = Math.max(0, Number(m.traffic_quota || 0));
    const used = Math.max(0, Number(m.traffic_used || 0));
    const ratio = quota > 0 ? Math.min(100, Math.max(0, used / quota * 100)) : 0;
    const mPct = Math.max(0, Math.min(100, Number(m.meridian_share_percent || 0)));
    const oPct = used > 0 ? Math.max(0, 100 - mPct) : 0;
    const barMeridianW = (quota > 0 ? (mPct * ratio / 100) : mPct).toFixed(2);
    const barOtherW = (quota > 0 ? (oPct * ratio / 100) : 0).toFixed(2);
    const paused = m.interface_name === 'unavailable';
    const statusClass = paused ? 'is-warn' : m.kind === 'host'
      ? (m.network_scope === 'container' ? 'is-warn' : 'is-host')
      : (m.online ? 'is-ok' : 'is-muted');
    const statusLabel = paused ? '网卡不可用，计费暂停' : m.kind === 'host'
      ? (m.network_scope === 'container' ? '容器网卡' : '宿主机')
      : (m.online ? '在线' : '离线');
    const rightMeta = !paused && m.rate_valid && (m.online || m.kind === 'host')
      ? `↓ ${formatRate(m.current_download_bps || 0)} · ↑ ${formatRate(m.current_upload_bps || 0)}`
      : '';
    const meterLabel = `${m.name} 网卡用量：Meridian ${mPct.toFixed(1)}%，其他业务 ${oPct.toFixed(1)}%`;
    const iconKey = JSON.stringify([m.icon_url || '', m.icon_name || '']);
    return { target, isSelected, quota, used, ratio, mPct, barMeridianW, barOtherW, paused, statusClass, statusLabel, rightMeta, meterLabel, iconKey };
  };

  // In-place update path: preserves DOM nodes, keyboard focus, in-flight clicks,
  // and modal return-focus triggers across 2-second SSE live ticks.
  if (section.dataset.nicStructureSig === structureSig && section.querySelector('.console-nic-strip')) {
    const totalEl = section.querySelector('[data-nic-total]');
    if (totalEl) totalEl.innerHTML = `总计 <strong>${formatBytes(totalUsed)}</strong> · Meridian ${meridianPct.toFixed(1)}%`;
    const livePill = section.querySelector('[data-nic-live-pill]');
    if (livePill) {
      livePill.textContent = rateText;
      livePill.hidden = !rateText;
    }
    const cards = new Map(Array.from(section.querySelectorAll('.console-nic-card[data-nic-target]'), card => [card.dataset.nicTarget, card]));
    machines.forEach(m => {
      const vm = computeCardMetrics(m);
      const card = cards.get(vm.target);
      if (!card) return;
      card.classList.toggle('is-depleted', !!m.depleted);
      card.classList.toggle('is-warning', !m.depleted && vm.quota > 0 && vm.ratio >= 85);
      card.classList.toggle('is-selected', vm.isSelected);
      card.setAttribute('aria-pressed', String(vm.isSelected));
      const name = card.querySelector('[data-nic-name]');
      if (name && name.textContent !== m.name) {
        name.textContent = m.name;
        card.setAttribute('aria-label', `查看 ${m.name} 整机网卡趋势`);
      }
      const iface = card.querySelector('.console-nic-iface');
      if (iface) iface.textContent = vm.paused ? '网卡不可用' : m.interface_name || '自动';
      const icon = card.querySelector('[data-nic-icon]');
      if (icon && icon.dataset.nicIcon !== vm.iconKey) {
        icon.dataset.nicIcon = vm.iconKey;
        icon.innerHTML = dashboardNICIconMarkup(m);
        icon.hidden = m.kind !== 'host' && !m.icon_url;
        if (typeof bindNodeIconImageFallbacks === 'function') bindNodeIconImageFallbacks(icon);
      }
      const dot = card.querySelector('.console-nic-dot');
      if (dot) { dot.className = `console-nic-dot ${vm.statusClass}`; dot.title = vm.statusLabel; }
      const modeEl = card.querySelector('.console-nic-mode-text');
      if (modeEl) modeEl.textContent = vm.paused ? '计费暂停' : dashboardNICBillingLabel(m.billing_mode);
      const usedEl = card.querySelector('[data-nic-used]');
      if (usedEl) usedEl.textContent = formatBytes(vm.used);
      const quotaEl = card.querySelector('[data-nic-quota]');
      if (quotaEl) quotaEl.textContent = vm.quota > 0 ? `/ ${formatBytes(vm.quota)}` : '/ 不限';
      const pctEl = card.querySelector('.console-nic-pct');
      if (pctEl) pctEl.textContent = vm.quota > 0 ? `${vm.ratio.toFixed(1)}%` : vm.paused ? dashboardNICBillingLabel(m.billing_mode) : vm.statusLabel;
      const track = card.querySelector('.console-nic-split-track');
      if (track) {
        track.setAttribute('aria-label', vm.meterLabel);
        track.setAttribute('aria-valuenow', String(Math.round(vm.quota > 0 ? vm.ratio : vm.mPct)));
      }
      const mBar = card.querySelector('.console-nic-split-track > i.is-meridian');
      if (mBar) mBar.style.width = `${vm.barMeridianW}%`;
      const oBar = card.querySelector('.console-nic-split-track > i.is-other');
      if (oBar) { oBar.style.width = `${vm.barOtherW}%`; oBar.hidden = !(vm.quota > 0); }
      const mText = card.querySelector('[data-nic-meridian-text]');
      if (mText) mText.textContent = `Meridian ${formatBytes(m.meridian_traffic_bytes || 0)}`;
      const oText = card.querySelector('[data-nic-other-text]');
      if (oText) oText.textContent = `其他 ${formatBytes(m.other_traffic_bytes || 0)}`;
      const rateEl = card.querySelector('.console-nic-rate');
      if (rateEl) { rateEl.textContent = vm.rightMeta; rateEl.hidden = !vm.rightMeta; }
    });
    return;
  }

  const cardsHTML = machines.map(m => {
    const vm = computeCardMetrics(m);
    const cardStateClass = (m.depleted ? ' is-depleted' : (vm.quota > 0 && vm.ratio >= 85 ? ' is-warning' : '')) + (vm.isSelected ? ' is-selected' : '');
    return `<article class="console-nic-card${cardStateClass}" data-nic-target="${esc(vm.target)}" role="button" tabindex="0" aria-pressed="${vm.isSelected}" aria-label="查看 ${esc(m.name)} 整机网卡趋势">
      <div class="console-nic-card-head">
        <div class="console-nic-identity">
          <span class="console-nic-dot ${vm.statusClass}" title="${esc(vm.statusLabel)}" aria-hidden="true"></span>
          ${m.kind === 'host'
            ? `<button type="button" class="console-nic-icon-btn" data-action="edit-host-icon" data-nic-icon="${esc(vm.iconKey)}" title="点击更换主控图标" aria-label="更换主控本机图标">${dashboardNICIconMarkup(m)}</button>`
            : `<span data-nic-icon="${esc(vm.iconKey)}"${m.icon_url ? '' : ' hidden'}>${dashboardNICIconMarkup(m)}</span>`}<strong data-nic-name>${esc(m.name)}</strong>
          <span class="console-mono console-nic-iface">${vm.paused ? '网卡不可用' : esc(m.interface_name || '自动')}</span>
        </div>
        <span class="console-nic-mode-text">${vm.paused ? '计费暂停' : esc(dashboardNICBillingLabel(m.billing_mode))}</span>
      </div>
      <div class="console-nic-card-usage">
        <div class="console-nic-usage-main">
          <strong data-nic-used>${formatBytes(vm.used)}</strong>
          <span data-nic-quota>${vm.quota > 0 ? `/ ${formatBytes(vm.quota)}` : '/ 不限'}</span>
        </div>
        <span class="console-nic-pct">${vm.quota > 0 ? `${vm.ratio.toFixed(1)}%` : vm.paused ? esc(dashboardNICBillingLabel(m.billing_mode)) : esc(vm.statusLabel)}</span>
      </div>
      <div class="console-nic-split-track" role="meter" aria-label="${esc(vm.meterLabel)}" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(vm.quota > 0 ? vm.ratio : vm.mPct)}">
        <i class="is-meridian" style="width:${vm.barMeridianW}%"></i>
        <i class="is-other" style="width:${vm.barOtherW}%"${vm.quota > 0 ? '' : ' hidden'}></i>
      </div>
      <div class="console-nic-card-foot">
        <span class="console-nic-breakdown">
          <span data-nic-meridian-text>Meridian ${formatBytes(m.meridian_traffic_bytes || 0)}</span>
          <span data-nic-other-text>其他 ${formatBytes(m.other_traffic_bytes || 0)}</span>
        </span>
        <span class="console-mono console-nic-rate"${vm.rightMeta ? '' : ' hidden'}>${esc(vm.rightMeta)}</span>
      </div>
    </article>`;
  }).join('');

  section.dataset.nicStructureSig = structureSig;
  section.innerHTML = `
    <div class="console-panel-heading console-nic-head">
      <div>
        <h2>物理网卡账单</h2>
        <p data-nic-total>总计 <strong>${formatBytes(totalUsed)}</strong> · Meridian ${meridianPct.toFixed(1)}%</p>
      </div>
      <div class="console-nic-head-right"><span class="console-nic-live-pill console-mono" data-nic-live-pill${rateText ? '' : ' hidden'}>${esc(rateText)}</span></div>
    </div>
    <div class="console-nic-strip" data-machine-count="${machines.length}">${cardsHTML}</div>`;
  if (typeof bindNodeIconImageFallbacks === 'function') bindNodeIconImageFallbacks(section);

  section.querySelectorAll('[data-action="edit-host-icon"]').forEach(btn => {
    btn.addEventListener('click', event => {
      event.stopPropagation();
      if (typeof openProviderIconQuickModal !== 'function') return;
      const hostMachine = (dashboardClusterNIC?.machines || []).find(item => item.kind === 'host');
      openProviderIconQuickModal({
        title: '更换主控本机图标',
        iconName: hostMachine?.icon_name || '',
        iconURL: hostMachine?.icon_url || '',
        intentOwner: 'dashboard',
        onSave: async (nextName, nextURL, intent) => {
          const updated = await API.updateHostTrafficIcon(nextName, nextURL);
          if (!updated || !isModalIntentCurrent(intent)) return false;
          if (dashboardClusterNIC?.machines) {
            const refreshed = dashboardClusterNIC.machines.map(item => item.kind === 'host'
              ? { ...item, icon_name: updated.icon_name || '', icon_url: updated.icon_url || '' } : item);
            dashboardClusterNIC = { ...dashboardClusterNIC, machines: refreshed };
          }
          renderDashboardNICOverview();
          Toast.success(updated.icon_url ? '主控图标已更新' : '已恢复默认主控图标');
          return true;
        },
      });
    });
  });

  section.querySelectorAll('.console-nic-card[data-nic-target]').forEach(card => {
    const activate = () => {
      const target = card.dataset.nicTarget || 'all';
      dashboardSelectNICTarget(card.classList.contains('is-selected') ? 'all' : target);
    };
    card.onclick = activate;
    card.onkeydown = event => {
      if (event.target !== card) return;
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        activate();
      }
    };
  });
}

function renderDashboardTrendSites() {
  const select = document.getElementById('dashboard-trend-site');
  if (!select) return;
  select.innerHTML = '<option value="all">全部站点</option>' + dashboardSites.map(site => `<option value="${Number(site.id)}">${esc(site.name)}</option>`).join('');
  select.value = dashboardTrendState.siteId;
}

function updateDashboardTrendRealtime() {
  if (dashboardTrendState.range !== 'realtime') return;
  dashboardUpdateTrendSummaryBar();
  renderDashboardTrendChart();
}

function startDashSSE() {
  stopDashSSE();
  startFetchSSE();
}

function queueDashSSERetry() {
  if (dashRetryTimer) clearTimeout(dashRetryTimer);
  dashRetryTimer = setTimeout(() => {
    if (Router.current === 'dashboard' && API.authenticated) startFetchSSE();
  }, 5000);
}

async function startFetchSSE() {
  const statusEl = document.getElementById('sse-status');
  const controller = new AbortController();
  dashAbortController = controller;

  try {
    const resp = await fetch('/api/events', {
      credentials: 'same-origin',
      signal: controller.signal,
    });

    if (resp.status === 401) {
      await API.logout();
      window.location.reload();
      return;
    }
    if (!resp.ok) throw new Error('SSE failed');
    if (dashAbortController !== controller) return;

    if (statusEl) { statusEl.style.color = 'var(--console-accent, var(--green))'; statusEl.textContent = '实时连接'; }

    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buffer = '';

    while (true) {
      const { done, value } = await reader.read();
      if (done || controller.signal.aborted) break;

      buffer += decoder.decode(value, { stream: true });
      const lines = buffer.split('\n');
      buffer = lines.pop();

      for (const line of lines) {
        if (!line.startsWith('data: ')) continue;
        try {
          updateDashboardLive(JSON.parse(line.slice(6)));
        } catch (e) {
          // Skip malformed chunks and keep stream alive.
        }
      }
    }

    if (!controller.signal.aborted && dashAbortController === controller && Router.current === 'dashboard') {
      if (statusEl) { statusEl.style.color = 'var(--red)'; statusEl.textContent = '连接中断'; }
      queueDashSSERetry();
    }
  } catch (e) {
    if (controller.signal.aborted || dashAbortController !== controller) return;
    console.warn('SSE connection lost, retrying in 5s...', e);
    if (statusEl) { statusEl.style.color = 'var(--red)'; statusEl.textContent = '正在重连'; }
    queueDashSSERetry();
  }
}

function updateDashboardLive(stats) {
  const metadata = dashboardRealtimeMetadata(stats);
  if (!metadata && dashboardRealtimeProtocolObserved) return;
  if (metadata) {
    if (!dashboardAcceptRealtimeEpoch(metadata) || metadata.revision < dashboardRealtimeRevision) return;
  } else if (dashboardRealtimeEpoch && !dashboardRealtimeProtocolObserved) {
    dashboardResetRealtimeEpoch('');
  }
  const generatedAt = Number(stats?.generated_at_ms || 0);
  if (generatedAt > 0 && generatedAt < dashboardLastSnapshotMS) return;
  if (generatedAt > 0) dashboardLastSnapshotMS = generatedAt;

  const incomingBillingMode = String(stats?.billing_mode || '').toLowerCase();
  if (incomingBillingMode === 'outbound' || incomingBillingMode === 'bidirectional') {
    if (dashboardBillingMode && dashboardBillingMode !== incomingBillingMode) {
      dashboardRealtimeTrendSamples = new Map();
      dashboardRealtimeTrendSiteSamples = new Map();
    }
    dashboardBillingMode = incomingBillingMode;
    if (metadata && dashboardTrendData && dashboardTrendState.range === 'realtime') {
      dashboardTrendData = { ...dashboardTrendData, billing_mode: incomingBillingMode };
    }
  }

  const panelDomainEl = document.getElementById('s-panel-domain');
  const currentPanelURL = dashboardCurrentPanelURL(stats.panel_access_url);
  if (panelDomainEl && currentPanelURL) panelDomainEl.textContent = currentPanelURL;
  animateValue('s-total', stats.total_sites || 0);
  animateValue('s-running', stats.running_sites || 0);

  const totalSites = Number(stats?.total_sites);
  if (Number.isFinite(totalSites)) {
    if (dashboardLastObservedSiteCount >= 0 && dashboardLastObservedSiteCount !== totalSites && dashboardSitesInitialized && dashboardSites.length !== totalSites) {
      void refreshDashboardSecondary();
    }
    dashboardLastObservedSiteCount = totalSites;
  }

  const trafficEl = document.getElementById('s-traffic');
  if (trafficEl) trafficEl.textContent = formatBytes(stats.monthly_traffic != null ? stats.monthly_traffic : (stats.total_traffic || 0));
  const resetEnabled = Number(stats.traffic_reset_day == null ? 1 : stats.traffic_reset_day) !== 0;
  const trafficTitle = document.getElementById('s-traffic-title');
  if (trafficTitle) trafficTitle.textContent = '已用流量';
  const cycleLabel = document.getElementById('console-cycle-label');
  if (cycleLabel) cycleLabel.textContent = resetEnabled ? `每月 ${Number(stats.traffic_reset_day || 1)} 日重置` : '累计流量 · 不自动重置';
  dashboardUpdateTrendHelp(resetEnabled, stats?.realtime_telemetry);

  const uptimeEl = document.getElementById('s-uptime');
  if (uptimeEl) uptimeEl.textContent = formatUptime(stats.uptime_seconds || 0);

  dashboardUpdateMonthlyRequestSummary(stats);
  if (stats?.cluster_nic) {
    dashboardClusterNIC = stats.cluster_nic;
    renderDashboardNICTargets();
    renderDashboardNICOverview();
  }
  if (stats?.realtime_trend) dashboardControllerRealtimeEnabled = true;
  updateDashboardSiteSpeeds(stats.live_sites || [], generatedAt, dashboardBillingMode);
  dashboardUpdateConsoleRates();
  if (metadata) dashboardApplyRealtimePacket(stats, metadata);
  else if (stats?.realtime_trend) dashboardAppendServerRealtimeTrendSample(stats.realtime_trend);
  updateDashboardTrendRealtime();
}

function dashboardUpdateMonthlyRequestSummary(stats) {
  const requestsEl = document.getElementById('s-requests');
  if (!requestsEl) return;
  if (stats?.monthly_requests == null) {
    requestsEl.textContent = '—';
    return;
  }
  requestsEl.textContent = `${formatNumber(stats.monthly_requests)} 请求`;
}

function updateDashboardSiteSpeeds(liveSites, snapshotMS, billingModeOverride) {
  const snapshotValue = Number(snapshotMS || 0);
  const liveMap = new Map();
  const trendDeltas = new Map();
  const rateSamples = new Map();
  const changedSiteIDs = new Set();
  let totalDeltaIn = 0;
  let totalDeltaOut = 0;
  let totalRateIn = 0;
  let totalRateOut = 0;
  let totalDeltaRequests = 0;

  const billingMode = billingModeOverride === undefined
    ? (dashboardBillingMode || dashboardTrendData?.billing_mode || null)
    : billingModeOverride;
  const billingKnown = billingMode === 'outbound' || billingMode === 'bidirectional';
  const freshnessWindowMS = 45 * 1000;

  for (const site of (liveSites || [])) {
    const siteID = Number(site.id);
    if (!Number.isFinite(siteID)) continue;
    liveMap.set(siteID, site);
    const sourceTimestamp = Number(site.sampled_at_ms || snapshotValue || Date.now());
    const running = site.running === undefined ? true : site.running === true;
    const fresh = running && sourceTimestamp > 0 && (snapshotValue <= 0 || (sourceTimestamp <= snapshotValue + 5000 && snapshotValue - sourceTimestamp <= freshnessWindowMS));
    const gaugeReceivedAt = Number(site.agent_rate_received_at_ms || site.agent_received_at_ms || 0);
    const hasAgentGauge = gaugeReceivedAt > 0;
    const current = {
      trafficUsed: Number(site.monthly_traffic != null ? site.monthly_traffic : (site.traffic_used || 0)),
      bytesIn: Number(site.cumulative_bytes_in != null ? site.cumulative_bytes_in : (site.bytes_in || site.bytes_in_total || 0)),
      bytesOut: Number(site.cumulative_bytes_out != null ? site.cumulative_bytes_out : (site.bytes_out || site.bytes_out_total || 0)),
      requests: Number(site.requests || 0),
      timestamp: sourceTimestamp,
      running,
      fresh,
      agentRuntime: site.agent_runtime === true || hasAgentGauge,
      agentNodeID: Number(site.agent_node_id || 0),
    };
    const previous = dashboardSpeedSamples.get(siteID);
    const sourceChanged = Boolean(previous) && (
      current.agentRuntime !== Boolean(previous.agentRuntime) ||
      (current.agentRuntime && current.agentNodeID !== Number(previous.agentNodeID || 0))
    );
    if (!previous) {
      dashboardLiveSpeeds.set(siteID, { down: 0, up: 0 });
      changedSiteIDs.add(siteID);
      rateSamples.set(String(siteID), { download_bps: 0, upload_bps: 0 });
      trendDeltas.set(siteID, { bytesIn: 0, bytesOut: 0, requests: 0 });
    } else if (!fresh) {
      if (previous.running || previous.fresh || (dashboardLiveSpeeds.get(siteID)?.down || 0) !== 0 || (dashboardLiveSpeeds.get(siteID)?.up || 0) !== 0) {
        changedSiteIDs.add(siteID);
        rateSamples.set(String(siteID), { download_bps: 0, upload_bps: 0 });
        trendDeltas.set(siteID, { bytesIn: 0, bytesOut: 0, requests: 0 });
      }
      dashboardLiveSpeeds.set(siteID, { down: 0, up: 0 });
    } else if (sourceChanged) {
      dashboardLiveSpeeds.set(siteID, { down: 0, up: 0 });
      changedSiteIDs.add(siteID);
      rateSamples.set(String(siteID), { download_bps: 0, upload_bps: 0 });
      trendDeltas.set(siteID, { bytesIn: 0, bytesOut: 0, requests: 0 });
    } else if (current.timestamp > previous.timestamp) {
      changedSiteIDs.add(siteID);
      const recovering = previous.running !== true || previous.fresh !== true;
      const seconds = (current.timestamp - previous.timestamp) / 1000;
      const down = current.bytesOut - previous.bytesOut;
      const up = current.bytesIn - previous.bytesIn;
      if (!recovering && seconds > 0 && down >= 0 && up >= 0) {
        const downRate = down / seconds;
        const upRate = up / seconds;
        dashboardLiveSpeeds.set(siteID, { down: downRate, up: upRate });
        rateSamples.set(String(siteID), { download_bps: downRate, upload_bps: upRate });
        const requests = Math.max(0, current.requests - previous.requests);
        trendDeltas.set(siteID, { bytesIn: up, bytesOut: down, requests });
        totalDeltaIn += up;
        totalDeltaOut += down;
        totalDeltaRequests += requests;
      } else {
        dashboardLiveSpeeds.set(siteID, { down: 0, up: 0 });
        rateSamples.set(String(siteID), { download_bps: 0, upload_bps: 0 });
        trendDeltas.set(siteID, { bytesIn: 0, bytesOut: 0, requests: 0 });
      }
    } else if (current.timestamp === previous.timestamp) {
      if (current.fresh && previous.fresh) {
        const existing = dashboardLiveSpeeds.get(siteID) || { down: 0, up: 0 };
        dashboardLiveSpeeds.set(siteID, existing);
      }
    } else {
      if (!hasAgentGauge) continue;
    }
    if (hasAgentGauge) {
      const gaugeFresh = site.agent_rate_valid === true && gaugeReceivedAt > 0 &&
        (snapshotValue <= 0 || (snapshotValue - gaugeReceivedAt >= -500 && snapshotValue - gaugeReceivedAt <= 6000));
      const measuredDown = Number(site.agent_download_bps || 0);
      const measuredUp = Number(site.agent_upload_bps || 0);
      const down = gaugeFresh && Number.isFinite(measuredDown) && measuredDown >= 0 ? measuredDown : 0;
      const up = gaugeFresh && Number.isFinite(measuredUp) && measuredUp >= 0 ? measuredUp : 0;
      dashboardLiveSpeeds.set(siteID, { down, up });
      changedSiteIDs.add(siteID);
      rateSamples.set(String(siteID), { download_bps: down, upload_bps: up });
    }
    if (!previous || sourceChanged || current.timestamp >= previous.timestamp) dashboardSpeedSamples.set(siteID, current);
    const speed = dashboardLiveSpeeds.get(siteID) || { down: 0, up: 0 };
    dashboardLatestRatesBySite.set(siteID, { down: speed.down || 0, up: speed.up || 0, sampledAt: current.timestamp, running: current.running, fresh: current.fresh });
  }

  for (const [siteID, latest] of dashboardLatestRatesBySite) {
    const current = liveMap.get(siteID);
    if (current) {
      const timestamp = Number(current.sampled_at_ms || snapshotValue || latest.sampledAt || 0);
      latest.running = current.running === undefined ? latest.running : current.running === true;
      latest.fresh = latest.running && timestamp > 0 && (snapshotValue <= 0 || (timestamp <= snapshotValue + 5000 && snapshotValue - timestamp <= freshnessWindowMS));
      latest.sampledAt = timestamp || latest.sampledAt;
    } else if (snapshotValue > 0 && latest.sampledAt > 0 && snapshotValue - latest.sampledAt > freshnessWindowMS) {
      const wasActive = latest.running && latest.fresh;
      latest.running = false;
      latest.fresh = false;
      const baseline = dashboardSpeedSamples.get(siteID);
      if (baseline) {
        baseline.running = false;
        baseline.fresh = false;
      }
      const existingSpeed = dashboardLiveSpeeds.get(siteID) || { down: 0, up: 0 };
      if (wasActive || existingSpeed.down !== 0 || existingSpeed.up !== 0) {
        dashboardLiveSpeeds.set(siteID, { down: 0, up: 0 });
        changedSiteIDs.add(siteID);
        rateSamples.set(String(siteID), { download_bps: 0, upload_bps: 0 });
        trendDeltas.set(siteID, { bytesIn: 0, bytesOut: 0, requests: 0 });
      }
    }
    if (latest.running && latest.fresh) {
      totalRateOut += Math.max(0, Number(latest.down || 0));
      totalRateIn += Math.max(0, Number(latest.up || 0));
    }
  }

  const sampledAt = Number(snapshotMS || Date.now());
  if (dashboardControllerRealtimeEnabled) {
    dashboardSites = dashboardSites.map(site => {
      const siteID = Number(site.id);
      const live = liveMap.get(siteID);
      if (!live) return site;
      return mergeDashboardSiteLive(site, live, dashboardLiveSpeeds.get(siteID));
    });
    renderDashboardTableRows();
    return;
  }

  // Fallback for legacy controllers / unit harnesses without server realtime_trend
  const appendLocalSample = (key, sample, ts, contributions) => {
    const samples = dashboardRealtimeTrendSamples.get(key) || [];
    const bytesIn = Math.max(0, Number(sample?.bytesIn || 0));
    const bytesOut = Math.max(0, Number(sample?.bytesOut || 0));
    const pt = {
      timestamp_ms: Number(ts || sampledAt),
      download_bps: Math.max(0, Number(sample?.download_bps || 0)),
      upload_bps: Math.max(0, Number(sample?.upload_bps || 0)),
      bytes_in: bytesIn,
      bytes_out: bytesOut,
      requests: Math.max(0, Number(sample?.requests || 0)),
    };
    if (billingKnown) pt.traffic_bytes = billingMode === 'outbound' ? bytesOut : 2 * (bytesIn + bytesOut);
    if (contributions && Object.keys(contributions).length) pt.site_contributions = contributions;
    upsertDashboardRealtimeSample(samples, pt);
    pruneDashboardRealtimeSamples(samples, pt.timestamp_ms);
    dashboardRealtimeTrendSamples.set(key, samples);
  };

  const contributions = {};
  for (const siteID of changedSiteIDs) {
    const delta = trendDeltas.get(siteID) || {};
    const rate = rateSamples.get(String(siteID)) || {};
    contributions[String(siteID)] = {
      timestamp_ms: sampledAt,
      download_bps: Math.max(0, Number(rate.download_bps || 0)),
      upload_bps: Math.max(0, Number(rate.upload_bps || 0)),
      bytes_in: Math.max(0, Number(delta.bytesIn || 0)),
      bytes_out: Math.max(0, Number(delta.bytesOut || 0)),
      requests: Math.max(0, Number(delta.requests || 0)),
    };
    if (billingKnown) {
      contributions[String(siteID)].traffic_bytes = billingMode === 'outbound'
        ? contributions[String(siteID)].bytes_out
        : 2 * (contributions[String(siteID)].bytes_in + contributions[String(siteID)].bytes_out);
    }
  }
  appendLocalSample('all', {
    download_bps: totalRateOut,
    upload_bps: totalRateIn,
    bytesIn: totalDeltaIn,
    bytesOut: totalDeltaOut,
    requests: totalDeltaRequests,
  }, sampledAt, contributions);

  for (const [siteID, latest] of dashboardLatestRatesBySite) {
    const delta = trendDeltas.get(siteID) || {};
    const siteSample = {
      timestamp_ms: sampledAt,
      download_bps: Math.max(0, Number(latest?.down || 0)),
      upload_bps: Math.max(0, Number(latest?.up || 0)),
      bytes_in: Math.max(0, Number(delta.bytesIn || 0)),
      bytes_out: Math.max(0, Number(delta.bytesOut || 0)),
      requests: Math.max(0, Number(delta.requests || 0)),
    };
    if (billingKnown) siteSample.traffic_bytes = billingMode === 'outbound' ? siteSample.bytes_out : 2 * (siteSample.bytes_in + siteSample.bytes_out);
    appendLocalSample(String(siteID), {
      download_bps: siteSample.download_bps,
      upload_bps: siteSample.upload_bps,
      bytesIn: siteSample.bytes_in,
      bytesOut: siteSample.bytes_out,
      requests: siteSample.requests,
    }, sampledAt);
    const siteList = dashboardRealtimeTrendSiteSamples.get(String(siteID)) || [];
    upsertDashboardRealtimeSample(siteList, siteSample);
    pruneDashboardRealtimeSamples(siteList, sampledAt);
    dashboardRealtimeTrendSiteSamples.set(String(siteID), siteList);
  }

  dashboardSites = dashboardSites.map(site => {
    const siteID = Number(site.id);
    const live = liveMap.get(siteID);
    if (!live) return site;
    return mergeDashboardSiteLive(site, live, dashboardLiveSpeeds.get(siteID));
  });
  renderDashboardTableRows();
}

function dashboardCurrentPanelURL(fallback) {
  if (typeof window !== 'undefined' && window.location && /^https?:$/.test(window.location.protocol) && window.location.host) {
    return `${window.location.protocol}//${window.location.host}`;
  }
  return fallback || '';
}

function formatUptime(seconds) {
  if (seconds < 60) return seconds + 's';
  if (seconds < 3600) return Math.floor(seconds / 60) + '分';
  if (seconds < 86400) return Math.floor(seconds / 3600) + '时' + Math.floor((seconds % 3600) / 60) + '分';
  return Math.floor(seconds / 86400) + '天' + Math.floor((seconds % 86400) / 3600) + '时';
}

function formatNumber(n) {
  return Number(n || 0).toLocaleString();
}

function animateValue(id, newVal) {
  const el = document.getElementById(id);
  if (!el) return;
  const trimmed = String(el.textContent || '').trim();
  const parsed = Number.parseInt(trimmed, 10);
  if (!Number.isNaN(parsed) && trimmed === String(newVal)) return;
  el.textContent = newVal;
  el.style.transition = 'transform .15s';
  el.style.transform = 'scale(1.08)';
  setTimeout(() => { el.style.transform = ''; }, 150);
}

function stopDashSSE() {
  dashboardSpeedSamples = new Map();
  dashboardLiveSpeeds = new Map();
  dashboardLatestRatesBySite = new Map();
  dashboardBillingMode = null;
  dashboardRealtimeTrendSamples = new Map();
  dashboardRealtimeTrendSiteSamples = new Map();
  dashboardControllerRealtimeEnabled = false;
  dashboardRealtimeEpoch = '';
  dashboardRealtimeRevision = 0;
  dashboardRealtimeSiteRevisions = new Map();
  dashboardRealtimeProtocolObserved = false;
  dashboardRealtimeRetiredEpochs = new Set();
  dashboardRealtimeNeedsRecovery = false;
  dashboardRealtimeLastRecoveryMS = 0;
  if (dashboardRealtimeRecoveryAbortController) {
    dashboardRealtimeRecoveryAbortController.abort();
    dashboardRealtimeRecoveryAbortController = null;
  }
  dashboardLastSnapshotMS = 0;
  dashboardLastObservedSiteCount = -1;
  dashboardTrendData = null;
  dashboardTrendDataKey = '';
  dashboardSitesInitialized = false;
  if (dashboardTrendChartInstance) {
    dashboardTrendChartInstance.destroy();
    dashboardTrendChartInstance = null;
  }
  if (dashboardTrendThemeObserver) {
    dashboardTrendThemeObserver.disconnect();
    dashboardTrendThemeObserver = null;
  }
  if (dashRetryTimer) {
    clearTimeout(dashRetryTimer);
    dashRetryTimer = null;
  }
  if (dashAbortController) {
    dashAbortController.abort();
    dashAbortController = null;
  }
  if (dashboardTrendAbortController) {
    dashboardTrendAbortController.abort();
    dashboardTrendAbortController = null;
  }
  if (dashboardBootstrapAbortController) {
    dashboardBootstrapAbortController.abort();
    dashboardBootstrapAbortController = null;
    dashboardBootstrapPromise = null;
  }
  dashboardSecondaryPromise = null;
  // Refresh intervals are deliberately NOT cleared here (see audit_v1100.test.js).
  // Teardown stops them explicitly via stopDashboardRefreshTimers().
  if (dashSSE) {
    dashSSE.close();
    dashSSE = null;
  }
}

async function loadDashboardTable() {
  try {
    const sites = await API.listSites();
    const tbody = document.getElementById('dash-table');
    if (!tbody) return;

    const totalCache = (sites || []).reduce((total, site) => total + Number(site.cache_size_bytes || 0), 0);
    const cacheEl = document.getElementById('s-cache');
    if (cacheEl) cacheEl.textContent = formatBytes(totalCache);

    if (!sites || sites.length === 0) {
      dashboardSites = [];
      dashboardSitesInitialized = true;
      renderDashboardTableRows();
      return;
    }

    const currentSites = new Map(dashboardSites.map(site => [Number(site.id), site]));
    dashboardSites = sites.map(site => {
      const siteID = Number(site.id);
      const current = currentSites.get(siteID);
      const speed = dashboardLiveSpeeds.get(siteID) || (current && current._liveSpeed);
      return speed ? { ...site, _liveSpeed: speed } : site;
    });
    renderDashboardTableRows();
  } catch (e) {
    console.error('Dashboard table load error:', e);
  }
}

function dashboardSiteIconMarkup(site) {
  if (typeof renderSiteIcon === 'function') return renderSiteIcon(site, 'dashboard-site-icon');
  const name = String(site && site.name || '?').trim();
  const iconName = String(site && site.icon_name || '').trim();
  const iconURL = String(site && site.icon_url || '').trim();
  const fallback = esc(Array.from(name)[0] || '?');
  if (!iconName || !/^https:\/\//i.test(iconURL)) {
    return `<span class="site-icon dashboard-site-icon" aria-hidden="true"><span class="site-icon-fallback">${fallback}</span></span>`;
  }
  return `<span class="site-icon dashboard-site-icon" title="${esc(iconName)}"><img class="site-icon-image" src="${esc(iconURL)}" alt="" loading="lazy" referrerpolicy="no-referrer"><span class="site-icon-fallback" hidden>${fallback}</span></span>`;
}

function bindDashboardSiteIconFallbacks(root) {
  if (!root || typeof root.querySelectorAll !== 'function') return;
  root.querySelectorAll('.dashboard-site-icon .site-icon-image').forEach(image => {
    image.addEventListener('error', () => {
      image.hidden = true;
      const fallback = image.parentElement && image.parentElement.querySelector('.site-icon-fallback');
      if (fallback) fallback.hidden = false;
    }, { once: true });
  });
}

function dashboardTableStructureSignature(sites) {
  return sites.map(s => JSON.stringify([
    Number(s.id),
    s.name || '',
    s.public_host || '',
    s.target_url || '',
    s.ingress_mode || '',
    s.path_prefix || '',
    Number(s.listen_port || 0),
    s.ua_mode || '',
    s.icon_name || '',
    s.icon_url || '',
  ])).join('\n');
}

function dashboardSiteRateUnavailable(s) {
  const received = Number(s.agent_received_at_ms || 0);
  if (received <= 0) return false;
  const gaugeReceived = Number(s.agent_rate_received_at_ms || received || 0);
  const snapshotMS = dashboardLastSnapshotMS || Date.now();
  return s.agent_rate_valid !== true || gaugeReceived <= 0 ||
    snapshotMS - gaugeReceived < -500 || snapshotMS - gaugeReceived > 6000;
}

function updateDashboardTableRowsInPlace(tbody, visible) {
  if (typeof tbody.querySelectorAll !== 'function') return false;
  const rows = Array.from(tbody.querySelectorAll('details[data-console-site]'));
  if (rows.length !== visible.length) return false;
  const byID = new Map();
  for (const row of rows) {
    byID.set(Number(row.dataset?.consoleSite), row);
  }
  for (let i = 0; i < visible.length; i++) {
    const s = visible[i];
    const row = rows[i];
    if (!row || Number(row.dataset?.consoleSite) !== Number(s.id) || typeof row.querySelector !== 'function') {
      return false;
    }
    const subtitleEl = row.querySelector('[data-dash-field="subtitle"]');
    const statusEl = row.querySelector('[data-dash-field="status"]');
    const rateEl = row.querySelector('[data-dash-field="rate"]');
    const trafficEl = row.querySelector('[data-dash-field="traffic"]');
    const cacheEl = row.querySelector('[data-dash-field="cache"]');
    const detailTrafficEl = row.querySelector('[data-dash-field="detail-traffic"]');
    if (!subtitleEl || !statusEl || !rateEl || !trafficEl || !cacheEl || !detailTrafficEl) {
      return false;
    }
    const statusText = s.running ? '运行中' : '已停止';
    const nextSubtitle = `${statusText} · ${s.public_host || '独立入口'}`;
    if (subtitleEl.textContent !== nextSubtitle) subtitleEl.textContent = nextSubtitle;
    if (statusEl.textContent !== statusText) statusEl.textContent = statusText;
    statusEl.classList?.toggle?.('is-online', Boolean(s.running));
    const unavailable = dashboardSiteRateUnavailable(s);
    const nextRateHTML = unavailable && s.running
      ? '<span class="console-muted">实时数据暂不可用</span>'
      : dashboardSpeedMarkup(s._liveSpeed);
    if (rateEl.innerHTML !== nextRateHTML) rateEl.innerHTML = nextRateHTML;
    const nextTraffic = formatBytes(s.monthly_traffic != null ? s.monthly_traffic : s.traffic_used);
    if (trafficEl.textContent !== nextTraffic) trafficEl.textContent = nextTraffic;
    if (detailTrafficEl.textContent !== nextTraffic) detailTrafficEl.textContent = nextTraffic;
    const nextCache = formatBytes(s.cache_size_bytes);
    if (cacheEl.textContent !== nextCache) cacheEl.textContent = nextCache;
  }
  return byID.size === visible.length;
}

function renderDashboardTableRows() {
  const tbody = document.getElementById('dash-table');
  if (!tbody) return;
  if (typeof tbody.querySelectorAll === 'function') {
    tbody.querySelectorAll('details[data-console-site]').forEach(detail => {
      const siteID = Number(detail.dataset.consoleSite);
      if (detail.open) dashboardConsoleExpandedSites.add(siteID);
      else dashboardConsoleExpandedSites.delete(siteID);
    });
  }
  if (!dashboardSites.length) {
    if (!dashboardSitesInitialized) return;
    dashboardSpeedSamples.clear();
    dashboardLiveSpeeds.clear();
    dashboardLatestRatesBySite.clear();
    dashboardRealtimeTrendSiteSamples.clear();
    tbody._dashStructureSignature = '';
    tbody.innerHTML = '<div class="console-empty">暂无站点，<a href="#sites">前往站点管理添加</a></div>';
    return;
  }
  const known = new Set(dashboardSites.map(site => Number(site.id)));
  for (const map of [dashboardSpeedSamples, dashboardLiveSpeeds, dashboardLatestRatesBySite]) {
    for (const siteID of map.keys()) if (!known.has(siteID)) map.delete(siteID);
  }
  for (const siteID of dashboardRealtimeTrendSiteSamples.keys()) if (!known.has(Number(siteID))) dashboardRealtimeTrendSiteSamples.delete(siteID);
  const visible = dashboardSites.filter(site => !dashboardConsoleQuery ||
    `${site.name || ''} ${site.public_host || ''}`.toLocaleLowerCase().includes(dashboardConsoleQuery));
  const structureSignature = visible.length ? dashboardTableStructureSignature(visible) : '';
  if (visible.length && tbody._dashStructureSignature === structureSignature && updateDashboardTableRowsInPlace(tbody, visible)) {
    return;
  }
  const activeEl = document.activeElement;
  const focusedSite = Number(activeEl?.closest?.('[data-console-site]')?.dataset?.consoleSite);
  const focusedSettingsLink = Boolean(focusedSite && (activeEl?.matches?.('a[href="#sites"]') || activeEl?.tagName === 'A'));
  tbody.innerHTML = visible.length ? visible.map(s => {
    const unavailable = dashboardSiteRateUnavailable(s);
    const trafficText = formatBytes(s.monthly_traffic != null ? s.monthly_traffic : s.traffic_used);
    return `<details class="console-site" data-console-site="${Number(s.id)}" ${dashboardConsoleExpandedSites.has(Number(s.id)) ? 'open' : ''}>
      <summary>
        <span class="dashboard-site-identity">${dashboardSiteIconMarkup(s)}<span><span class="dashboard-site-name">${esc(s.name)}</span><small data-dash-field="subtitle">${s.running ? '运行中' : '已停止'} · ${esc(s.public_host || '独立入口')}</small></span></span>
        <span class="console-status ${s.running ? 'is-online' : ''}" data-dash-field="status">${s.running ? '运行中' : '已停止'}</span>
        <span class="console-site-rate" data-dash-field="rate">${unavailable && s.running ? '<span class="console-muted">实时数据暂不可用</span>' : dashboardSpeedMarkup(s._liveSpeed)}</span>
        <span class="console-site-traffic" data-dash-field="traffic">${trafficText}</span>
        <svg class="console-site-chevron" viewBox="0 0 24 24" aria-hidden="true"><path d="M9 5l7 7-7 7"/></svg>
      </summary>
      <dl class="console-site-detail">
        <div class="console-site-detail-wide"><dt>回源地址</dt><dd class="console-mono">${esc(s.target_url || '—')}</dd></div>
        <div class="console-site-detail-wide"><dt>入口</dt><dd class="console-mono">${dashboardIngressLabel(s)}</dd></div>
        <div><dt>客户端标识</dt><dd>${esc(uaNameMap[s.ua_mode] || s.ua_mode || '—')}</dd></div>
        <div><dt>缓存</dt><dd data-dash-field="cache">${formatBytes(s.cache_size_bytes)}</dd></div>
        <div><dt>已用流量</dt><dd data-dash-field="detail-traffic">${trafficText}</dd></div>
        <div><dt>站点管理</dt><dd><a href="#sites">查看设置 →</a></dd></div>
      </dl>
    </details>`;
  }).join('') : '<div class="console-empty">没有匹配的站点</div>';
  tbody._dashStructureSignature = structureSignature;
  if (focusedSite && typeof tbody.querySelector === 'function') {
    const restoreSelector = focusedSettingsLink
      ? `[data-console-site="${focusedSite}"] a[href="#sites"]`
      : `[data-console-site="${focusedSite}"] > summary`;
    tbody.querySelector(restoreSelector)?.focus({ preventScroll: true });
  }
  bindDashboardSiteIconFallbacks(tbody);
}

function dashboardSpeedMarkup(speed) {
  if (!speed) speed = { down: 0, up: 0 };
  return `<span class="dashboard-speed"><span>↓ ${formatRate(speed.down)}</span><span>↑ ${formatRate(speed.up)}</span></span>`;
}

function formatRate(bytesPerSecond) {
  return `${formatBytes(Math.max(0, Number(bytesPerSecond) || 0))}/s`;
}

function dashboardIngressLabel(site) {
  const mode = String(site.ingress_mode || (site.public_host ? 'host' : 'port')).toLowerCase();
  if (mode === 'host') return `Host: ${esc(site.public_host || '')}`;
  if (mode === 'path') return `Path: ${esc(site.path_prefix || '')}`;
  if (mode === 'both') return `Host + :${site.listen_port}`;
  return `:${site.listen_port}`;
}

async function loadDashboardData() {
  if (Router.current === 'dashboard') {
    await refreshDashboardSecondary();
  }
}

function refreshDashboardSecondary() {
  if (dashboardSecondaryPromise) return dashboardSecondaryPromise;
  let promise;
  promise = loadDashboardBootstrap().finally(() => {
    if (dashboardSecondaryPromise === promise) dashboardSecondaryPromise = null;
  });
  dashboardSecondaryPromise = promise;
  return dashboardSecondaryPromise;
}

function startDashboardRefreshTimers() {
  if (dashboardSecondaryRefreshTimer) clearInterval(dashboardSecondaryRefreshTimer);
  if (dashboardTrendRefreshTimer) clearInterval(dashboardTrendRefreshTimer);
  if (dashboardVisibilityUnsub) dashboardVisibilityUnsub();
  dashboardLastSecondaryRefreshMS = Date.now();
  dashboardSecondaryRefreshTimer = setInterval(() => {
    if (Router.current !== 'dashboard') return;
    if (typeof meridianPollingPaused === 'function' && meridianPollingPaused()) return;
    dashboardLastSecondaryRefreshMS = Date.now();
    void refreshDashboardSecondary();
  }, 60000);
  dashboardTrendRefreshTimer = setInterval(() => {
    if (Router.current !== 'dashboard' || dashboardTrendState.range !== 'realtime') return;
    if (typeof meridianPollingPaused === 'function' && meridianPollingPaused()) return;
    void loadDashboardTrends();
  }, 15000);
  dashboardVisibilityUnsub = typeof meridianOnPollingResume === 'function'
    ? meridianOnPollingResume(() => {
      if (Router.current !== 'dashboard') return;
      if (dashboardTrendState.range === 'realtime') void loadDashboardTrends();
      if (Date.now() - dashboardLastSecondaryRefreshMS >= 30000) {
        dashboardLastSecondaryRefreshMS = Date.now();
        void refreshDashboardSecondary();
      }
    })
    : null;
}

function stopDashboardRefreshTimers() {
  if (dashboardSecondaryRefreshTimer) clearInterval(dashboardSecondaryRefreshTimer);
  if (dashboardTrendRefreshTimer) clearInterval(dashboardTrendRefreshTimer);
  if (dashboardVisibilityUnsub) {
    dashboardVisibilityUnsub();
    dashboardVisibilityUnsub = null;
  }
  dashboardSecondaryRefreshTimer = null;
  dashboardTrendRefreshTimer = null;
}

const uaClassMap = { infuse: 'pill-blue', web: 'pill-green', client: 'pill-orange', custom: 'pill-purple', passthrough: 'pill-blue' };
const uaNameMap = { infuse: 'Infuse', web: 'Web', client: '客户端', custom: '自定义', passthrough: '透传' };

function formatBytes(bytes) {
  const value = Math.max(0, Number(bytes) || 0);
  if (value === 0) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB', 'EB'];
  const i = Math.min(units.length - 1, Math.floor(Math.log(value) / Math.log(1024)));
  return (value / Math.pow(1024, i)).toFixed(i > 1 ? 1 : 0) + ' ' + units[i];
}
