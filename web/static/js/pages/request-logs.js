let requestLogCategoryFilter = 'all';
let requestLogStatusFilter = 'all';
let requestLogDatePreset = '24h';
let requestLogSearchTimer = null;
let requestLogRefreshTimer = null;
let requestLogPendingRegionTimer = null;
let requestLogPendingRegionAttempts = 0;
let requestLogPendingRegionLoading = false;
let requestLogConsecutiveFailures = 0;
let requestLogBackoffUntilMS = 0;
let requestLogVisibilityUnsub = null;
let requestLogLoadGeneration = 0;
let requestLogActiveLoadGeneration = 0;
let requestLogRenderGeneration = 0;
let requestLogLoading = false;
let requestLogReloadQueued = false;
let requestLogQueuedOptions = null;
let requestLogLatestID = 0;
let requestLogLatestCursor = '';
let requestLogLatestCursorAtMS = 0;
let requestLogLatestCursorID = 0;
let requestLogAppliedFilters = '';
let requestLogDisplaySettings = { node: true, user: true, category: true, status: true, client_ip: true, ua: true, upstream_ua: true, backend_address: true, timeline: true };
let requestLogLastDisplaySettings = null;
let requestLogEntries = new Map();
let requestLogDetailEntry = null;
const requestLogUAWidthStorageKey = 'meridian-request-log-ua-width';
const REQUEST_LOG_PENDING_REGION_LABEL = '查询中';
const REQUEST_LOG_PENDING_REGION_DELAYS_MS = [450, 800, 1200, 2000, 3000, 5000];

function requestLogDateOnlyValue(value) {
  if (typeof meridianDateOnlyValue === 'function') return meridianDateOnlyValue(value);
  const date = value instanceof Date ? value : new Date(value);
  const pad = number => String(number).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

function requestLogParseDateOnly(value, endOfDay) {
  if (typeof meridianParseDateOnly === 'function') return meridianParseDateOnly(value, endOfDay);
  const date = new Date(`${value}T${endOfDay ? '23:59:59.999' : '00:00:00'}`);
  return date.getTime();
}

function requestLogFormatDateTime(timestamp) {
  if (typeof meridianFormatDateTime === 'function') return meridianFormatDateTime(timestamp);
  return new Date(Number(timestamp)).toLocaleString('zh-CN', { hour12: false });
}

function requestLogFormatDate(timestamp) {
  if (typeof meridianFormatDate === 'function') return meridianFormatDate(timestamp);
  return new Date(Number(timestamp)).toLocaleDateString('zh-CN');
}

const requestLogFixedColumnWidths = {
  site: 196,
  node: 136,
  user: 120,
  category: 112,
  status: 112,
  ip: 164,
  'backend-address': 190,
  timeline: 112,
};

function requestLogNormalizeUAWidth(value) {
  return Math.max(140, Math.min(520, Number(value) || 240));
}

function requestLogGetUAWidth() {
  try {
    return requestLogNormalizeUAWidth(window.localStorage.getItem(requestLogUAWidthStorageKey));
  } catch (_) {
    return 240;
  }
}

function requestLogComputeTableWidth(uaWidth) {
  const width = requestLogNormalizeUAWidth(uaWidth);
  const s = requestLogDisplaySettings;
  let total = requestLogFixedColumnWidths.site;
  if (s.node) total += requestLogFixedColumnWidths.node;
  if (s.user) total += requestLogFixedColumnWidths.user;
  if (s.category) total += requestLogFixedColumnWidths.category;
  if (s.status) total += requestLogFixedColumnWidths.status;
  if (s.client_ip) total += requestLogFixedColumnWidths.ip;
  if (s.ua) total += width;
  if (s.upstream_ua) total += width;
  if (s.backend_address) total += requestLogFixedColumnWidths['backend-address'];
  if (s.timeline) total += requestLogFixedColumnWidths.timeline;
  return total;
}

function requestLogSyncTableWidth(uaWidth) {
  const width = requestLogNormalizeUAWidth(uaWidth === undefined ? requestLogGetUAWidth() : uaWidth);
  const tableWidth = `${requestLogComputeTableWidth(width)}px`;
  if (document.documentElement?.style?.setProperty) {
    document.documentElement.style.setProperty('--request-log-table-width', tableWidth);
  }
  const table = document.querySelector?.('.request-log-table');
  if (table?.style?.setProperty) {
    table.style.setProperty('--request-log-table-width', tableWidth);
  }
  return tableWidth;
}

function requestLogSetUAWidth(value) {
  const width = requestLogNormalizeUAWidth(value);
  const cssWidth = `${width}px`;
  if (document.documentElement?.style?.setProperty) {
    document.documentElement.style.setProperty('--request-log-ua-width', cssWidth);
  }
  const table = document.querySelector?.('.request-log-table');
  if (table?.style?.setProperty) table.style.setProperty('--request-log-ua-width', cssWidth);
  document.querySelectorAll?.('col.request-log-col-ua, col.request-log-col-upstream-ua, th[data-log-field="ua"], th[data-log-field="upstream-ua"]').forEach(node => {
    node.style?.setProperty('width', cssWidth, 'important');
  });
  requestLogSyncTableWidth(width);
  try {
    window.localStorage.setItem(requestLogUAWidthStorageKey, String(width));
  } catch (_) {}
  return width;
}

function requestLogApplyUAWidth() {
  return requestLogSetUAWidth(requestLogGetUAWidth());
}

function requestLogApplyDisplaySettings(settings) {
  requestLogLastDisplaySettings = settings || requestLogLastDisplaySettings;
  requestLogDisplaySettings = {
    node: settings?.log_display_node !== false,
    user: settings?.log_display_user !== false,
    category: settings?.log_display_category !== false,
    status: settings?.log_display_status !== false,
    client_ip: settings?.log_display_client_ip !== false,
    ua: settings?.log_display_ua !== false,
    upstream_ua: settings?.log_display_upstream_ua !== false,
    backend_address: settings?.log_display_backend_address !== false,
    timeline: settings?.log_display_timeline !== false,
  };
  document.querySelectorAll('[data-log-field="node"]').forEach(node => { node.hidden = !requestLogDisplaySettings.node; });
  document.querySelectorAll('[data-log-field="user"]').forEach(node => { node.hidden = !requestLogDisplaySettings.user; });
  document.querySelectorAll('[data-log-field="category"]').forEach(node => { node.hidden = !requestLogDisplaySettings.category; });
  document.querySelectorAll('[data-log-field="status"]').forEach(node => { node.hidden = !requestLogDisplaySettings.status; });
  document.querySelectorAll('[data-log-field="ip"]').forEach(node => { node.hidden = !requestLogDisplaySettings.client_ip; });
  document.querySelectorAll('[data-log-field="ua"]').forEach(node => { node.hidden = !requestLogDisplaySettings.ua; });
  document.querySelectorAll('[data-log-field="upstream-ua"]').forEach(node => { node.hidden = !requestLogDisplaySettings.upstream_ua; });
  document.querySelectorAll('[data-log-field="backend-address"]').forEach(node => { node.hidden = !requestLogDisplaySettings.backend_address; });
  document.querySelectorAll('[data-log-field="timeline"]').forEach(node => { node.hidden = !requestLogDisplaySettings.timeline; });
  requestLogSyncTableWidth();
  requestLogRefreshOpenDetails();
}

function requestLogDisplayPath(entry) {
  const rawPath = String((entry && entry.path) || '/');
  const userName = String((entry && entry.user_name) || '').trim();
  if (!userName || userName === 'hidden' || !requestLogDisplaySettings.user) return rawPath;
  return rawPath.replace(
    /(\/users\/)(?:[0-9a-f]{32}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?=\/|$)/i,
    (_, prefix) => `${prefix}${userName}`,
  );
}

function requestLogDateInputValue(date) {
  return requestLogDateOnlyValue(date);
}

function requestLogRangeMilliseconds(fromValue, toValue) {
  const from = requestLogParseDateOnly(fromValue, false);
  const to = requestLogParseDateOnly(toValue, true);
  return {
    from_ms: Number.isFinite(from) ? from : 0,
    to_ms: Number.isFinite(to) ? to : 0,
  };
}

function requestLogCategoryLabel(category) {
  return ({
    playback: '播放信息',
    playback_sync: '播放状态同步',
    video: '视频流',
    stream: '主视频流',
    manifest: '播放清单',
    segment: '媒体分片',
    image: '图片海报',
    metadata: '媒体元数据',
    subtitle: '字幕',
    asset: '静态资源',
    websocket: 'WebSocket',
    api: '常规 API',
    auth: '用户认证',
  })[category] || '—';
}

function requestLogRelativeTime(timestamp, now) {
  if (!Number(timestamp)) return '—';
  const delta = Math.max(0, (now === undefined ? Date.now() : now) - Number(timestamp || 0));
  const seconds = Math.floor(delta / 1000);
  if (seconds < 60) return '刚刚';
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes} 分钟前`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours} 小时前`;
  const days = Math.floor(hours / 24);
  if (days < 30) return `${days} 天前`;
  return requestLogFormatDate(Number(timestamp || 0));
}

function requestLogStatusClass(status) {
  status = Number(status || 0);
  if (status >= 200 && status < 400) return 'request-log-status-ok';
  if (status >= 400 && status < 500) return 'request-log-status-client';
  return 'request-log-status-server';
}

function requestLogHasDiagnostics(entry) {
  return Number(entry?.diagnostics_version) === 1;
}

function requestLogDiagnosticEnum(value, labels) {
  return Object.prototype.hasOwnProperty.call(labels, value) ? labels[value] : '未报告';
}

function requestLogTerminationLabel(value) {
  return requestLogDiagnosticEnum(value, {
    completed: '已完成', client_canceled: '客户端已取消', client_deadline: '客户端超时',
    upstream_error: '上游处理失败', downstream_error: '正文写入失败',
    proxy_aborted: '传输中断', site_stopping: '站点停止',
    client_country_denied: '地区不在允许范围', client_country_unknown: '无法确认客户端地区',
    watch_banned: '观看已封禁',
  });
}

function requestLogStatusLabel(entry) {
  const status = Number(entry.status_code || 0);
  const actual = Number(entry.response_status_code || 0);
  if (requestLogHasDiagnostics(entry) && status && actual >= 100 && actual <= 599 && actual !== status) {
    if (entry.termination_reason === 'client_canceled') return `${actual}·已取消`;
    if (entry.termination_reason === 'client_deadline') return `${actual}·已超时`;
    return `${actual}·${status}`;
  }
  return String(status || '—');
}

function requestLogDiagnosticMilliseconds(value) {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 && value <= 604800000 ? `${value} ms` : '未报告';
}

function requestLogDiagnosticBytes(value) {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? `${value.toLocaleString('zh-CN')} B` : '未报告';
}

function requestLogDiagnosticCount(value) {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0 ? `${value} 次` : '未报告';
}

function requestLogConnectionLabel(value) {
  return requestLogDiagnosticEnum(value, { new: '新建连接', reused: '复用连接', mixed: '新建与复用均有' });
}

function requestLogProtocolLabel(value) {
  return typeof value === 'string'
    ? requestLogDiagnosticEnum(value, { 'HTTP/1.0': 'HTTP/1.0', 'HTTP/1.1': 'HTTP/1.1', 'HTTP/2.0': 'HTTP/2' })
    : '未报告';
}

function requestLogDiagnosticAuthority(value) {
  return typeof value === 'string' && value.length <= 1024 && /^https?:\/\/[^/?#@\s"'<>\\]+$/i.test(value)
    ? value : '未报告';
}

function requestLogOriginStepStatusTone(status, outcome) {
  if (outcome === 'error' || outcome === 'deadline' || status >= 500) return 'is-error';
  if (outcome === 'canceled' || (status >= 400 && status < 500)) return 'is-warn';
  if (status >= 200 && status < 400) return 'is-ok';
  return 'is-muted';
}

function requestLogIsUnreported(value) {
  return value === '未报告' || value === '—' || value == null || value === '';
}

function requestLogOriginProcessHTML(entry) {
  const settings = requestLogDisplaySettings;
  if (!settings.backend_address && !settings.timeline && !settings.status && !settings.category) return '';
  if (!requestLogHasDiagnostics(entry)) {
    return '<section class="management-log-origin"><div class="log-detail-section-head"><h4>回源过程</h4></div><p class="management-log-origin-empty">未报告（旧 Agent 或历史记录）</p></section>';
  }
  const summaryItems = settings.backend_address ? [
    ['跳转次数', requestLogDiagnosticCount(entry.redirect_count)],
    ['重试次数', requestLogDiagnosticCount(entry.retry_count)],
    ['最后连接', requestLogConnectionLabel(entry.final_connection_state)],
  ] : [];
  const summary = summaryItems.length
    ? `<dl class="management-log-origin-summary">${summaryItems.map(([label, val]) => `<div${requestLogIsUnreported(val) ? ' class="is-unreported"' : ''}><dt>${esc(label)}</dt><dd>${esc(val)}</dd></div>`).join('')}</dl>`
    : '';
  const reported = Array.isArray(entry.upstream_attempts) ? entry.upstream_attempts.filter(attempt => attempt && typeof attempt === 'object' && !Array.isArray(attempt)) : [];
  const attempts = reported.length > 8 ? reported.slice(0, 7).concat(reported.at(-1)) : reported;
  let previousIndex = 0;
  const steps = attempts.map(attempt => {
    const index = typeof attempt.attempt_index === 'number' && Number.isSafeInteger(attempt.attempt_index) && attempt.attempt_index > 0 ? attempt.attempt_index : 0;
    const gap = index && previousIndex && index > previousIndex + 1 ? `<li class="management-log-origin-gap">${settings.backend_address ? `中间 ${esc(index - previousIndex - 1)} 次回源未展开` : '部分回源步骤未展开'}</li>` : '';
    previousIndex = index;
    const role = settings.category ? `<span class="management-log-origin-role">${esc(requestLogDiagnosticEnum(attempt.source_role, { configured: '配置上游', dynamic: '动态回源' }))}</span>` : '';
    const statusNum = typeof attempt.response_status_code === 'number' && Number.isInteger(attempt.response_status_code) && attempt.response_status_code >= 100 && attempt.response_status_code <= 599 ? attempt.response_status_code : 0;
    const status = statusNum ? String(statusNum) : '未报告';
    const outcome = requestLogDiagnosticEnum(attempt.outcome, { response: '已收到响应', error: '回源失败', canceled: '已取消', deadline: '回源超时' });
    const statusTone = requestLogOriginStepStatusTone(statusNum, attempt.outcome);
    const result = settings.status ? `<span class="management-log-origin-result ${statusTone}">响应 ${esc(status)} · ${esc(outcome)}</span>` : '';
    const duration = settings.timeline ? `<span class="management-log-origin-duration">回源耗时 ${esc(requestLogDiagnosticMilliseconds(attempt.duration_ms))}</span>` : '';
    const address = settings.backend_address ? `<div class="management-log-origin-address"><span>${esc(requestLogDiagnosticAuthority(attempt.authority))}</span><small>回源协议 ${esc(requestLogProtocolLabel(attempt.protocol))} · ${esc(requestLogConnectionLabel(attempt.connection_state))}</small></div>` : '';
    const stages = settings.timeline ? [
      ['请求内起点', attempt.started_ms], ['首个响应字节', attempt.first_byte_ms], ['最终响应头', attempt.response_headers_ms],
      ...(settings.backend_address ? [['DNS', attempt.dns_duration_ms], ['TCP', attempt.tcp_duration_ms], ['TLS', attempt.tls_duration_ms]] : []),
    ] : [];
    const stageHTML = stages.length
      ? `<dl class="management-log-origin-stages">${stages.map(([label, value]) => {
        const formatted = requestLogDiagnosticMilliseconds(value);
        return `<div${requestLogIsUnreported(formatted) ? ' class="is-unreported"' : ''}><dt>${esc(label)}</dt><dd>${esc(formatted)}</dd></div>`;
      }).join('')}</dl>`
      : '';
    return `${gap}<li class="management-log-origin-step"${index ? ` value="${esc(index)}"` : ''}><div class="management-log-origin-step-heading"><span class="log-detail-step-badge" aria-hidden="true">${index ? esc(index) : '?'}</span><strong>${index ? `第 ${esc(index)} 次回源` : '回源次序未报告'}</strong>${role}${result}${duration}</div>${address}${stageHTML}</li>`;
  }).join('');
  const note = settings.timeline && attempts.length ? '<p class="management-log-origin-note">起点相对请求接入；首个响应字节与最终响应头相对本次回源。回源耗时截至响应头或失败返回。首个响应字节可能是信息响应，正文写入时间属于代理侧记录。</p>' : '';
  return `<section class="management-log-origin"><div class="log-detail-section-head"><h4>回源过程</h4>${summary}</div>${attempts.length ? `<ol class="management-log-origin-steps">${steps}</ol>` : '<p class="management-log-origin-empty">逐次回源未报告</p>'}${note}</section>`;
}

function requestLogCacheReasonLabel(value) {
  return requestLogDiagnosticEnum(value, {
    disabled: '缓存已关闭', method: '请求方法不适用', rule_no_match: '未匹配规则', range: 'Range 请求',
    dynamic: '动态回源', head_no_fill: 'HEAD 请求不填充', response_status: '响应状态不适用',
    set_cookie: '响应携带 Cookie', no_store: '禁止存储', no_cache: '需要重新验证', private: '私有响应',
    vary: '存在未支持的响应变体', mime: '响应类型不适用', too_large: '超过大小限制', empty_body: '正文为空',
    permission: '缓存权限不足', no_space: '缓存空间不足', readonly: '缓存目录只读', io: '读取或写入失败',
    expired: '缓存已过期', invalid_entry: '缓存记录无效', evicted: '已按容量限制淘汰',
    canceled: '请求已取消', incomplete: '正文未完整读取', length_mismatch: '正文长度不符', generation_changed: '缓存配置已更新',
  });
}

function requestLogDiagnosticFields(entry) {
  const settings = requestLogDisplaySettings;
  if (!requestLogHasDiagnostics(entry)) return [['诊断信息', '未报告（旧 Agent 或历史记录）', settings.status || settings.timeline || settings.category || settings.backend_address, 'legacy']];
  const actual = Number(entry.response_status_code || 0);
  return [
    ['入站协议', requestLogProtocolLabel(entry.client_protocol), settings.category, 'protocol'],
    ['末次回源协议', requestLogProtocolLabel(entry.upstream_protocol), settings.backend_address, 'protocol'],
    ['实际响应状态', actual >= 100 && actual <= 599 ? actual : '未报告', settings.status, 'protocol'],
    ['结束原因', requestLogTerminationLabel(entry.termination_reason), settings.status, 'protocol'],
    ['Range 请求', requestLogDiagnosticEnum(String(entry.range_mode), { 1: '无 Range', 2: '有 Range' }), settings.category, 'protocol'],
    ['响应内容类型', requestLogDiagnosticEnum(entry.response_type, {
      json: 'JSON', manifest: '播放清单', subtitle: '字幕', image: '图片', video: '视频', audio: '音频', font: '字体',
      script: '脚本', style: '样式', html: 'HTML', text: '文本', binary: '二进制', other: '其他',
    }), settings.category, 'protocol'],
    ['请求总耗时', requestLogDiagnosticMilliseconds(entry.duration_ms), settings.timeline, 'timing'],
    ['末次上游首字节', requestLogDiagnosticMilliseconds(entry.upstream_first_byte_ms), settings.timeline, 'timing'],
    ['首个正文写入', requestLogDiagnosticMilliseconds(entry.body_first_byte_ms), settings.timeline, 'timing'],
    ['正文已写入', requestLogDiagnosticBytes(entry.body_bytes_written), settings.timeline, 'timing'],
    ['连接使用', requestLogConnectionLabel(entry.connection_state), settings.backend_address, 'connection'],
    ['DNS 等待累计', requestLogDiagnosticMilliseconds(entry.dns_duration_ms), settings.timeline && settings.backend_address, 'connection'],
    ['TCP 连接累计', requestLogDiagnosticMilliseconds(entry.tcp_duration_ms), settings.timeline && settings.backend_address, 'connection'],
    ['TLS 握手累计', requestLogDiagnosticMilliseconds(entry.tls_duration_ms), settings.timeline && settings.backend_address, 'connection'],
    ['缓存查找', requestLogDiagnosticEnum(entry.cache_lookup, { disabled: '已关闭', bypass: '已绕过', hit: '命中', miss: '未命中', read_error: '读取失败' }), settings.category, 'cache'],
    ['查找原因', requestLogCacheReasonLabel(entry.cache_lookup_reason || entry.cache_reason), settings.category, 'cache'],
    ['缓存写入', requestLogDiagnosticEnum(entry.cache_write, { not_attempted: '未尝试', stored: '已存储', skipped: '已跳过', write_error: '写入失败' }), settings.category, 'cache'],
    ['写入原因', requestLogCacheReasonLabel(entry.cache_write_reason), settings.category, 'cache'],
  ];
}

function requestLogSourceNameLabel(entry) {
  const raw = typeof entry?.source_name === 'string' ? entry.source_name.replace(/[\u0000-\u001f\u007f]+/g, ' ').trim() : '';
  return raw.slice(0, 160);
}

function requestLogDatePresetValues(preset, now = Date.now()) {
  const today = Number(now) || Date.now();
  const dayMS = 24 * 60 * 60 * 1000;
  if (preset === 'today') {
    const value = requestLogDateInputValue(today);
    return { from: value, to: value };
  }
  if (preset === '7d') {
    return { from: requestLogDateInputValue(today - 6 * dayMS), to: requestLogDateInputValue(today) };
  }
  return { from: requestLogDateInputValue(today - dayMS), to: requestLogDateInputValue(today) };
}

function requestLogSyncFilterChrome() {
  document.querySelectorAll('#request-log-date-presets .management-log-preset-btn').forEach(button => {
    const active = button.dataset.preset === requestLogDatePreset;
    button.classList.toggle('is-active', active);
    button.setAttribute?.('aria-pressed', String(active));
  });
  const searchInput = document.getElementById('request-log-search');
  const clearSearch = document.getElementById('request-log-search-clear');
  const query = String(searchInput?.value || '').trim();
  if (clearSearch) clearSearch.hidden = !query;
  const resetBtn = document.getElementById('request-log-reset');
  const hasCustomFilter = Boolean(query) || requestLogCategoryFilter !== 'all' || requestLogStatusFilter !== 'all' || requestLogDatePreset !== '24h';
  if (resetBtn) resetBtn.hidden = !hasCustomFilter;
}

function renderRequestLogs() {
  stopRequestLogRefresh();
  const page = document.getElementById('page-request-logs');
  const renderGeneration = requestLogRenderGeneration;
  requestLogApplyUAWidth();
  requestLogLatestID = 0;
  requestLogLatestCursor = '';
  requestLogLatestCursorAtMS = 0;
  requestLogLatestCursorID = 0;
  requestLogAppliedFilters = '';
  requestLogEntries = new Map();
  const today = Date.now();
  const yesterday = today - 24 * 60 * 60 * 1000;
  requestLogCategoryFilter = 'all';
  requestLogStatusFilter = 'all';
  requestLogDatePreset = '24h';

  page.innerHTML = `
    <div class="console-page management-page management-log-page">
      <header class="console-heading"><div><p class="console-eyebrow">访问与排查</p><h1>请求日志</h1><p class="console-lead">按时间、站点、目标站点和客户端快速定位请求。</p></div><button type="button" class="console-button" id="request-log-refresh"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M20 7v5h-5M4 17v-5h5M6 6a8 8 0 0 1 14 6M4 12a8 8 0 0 0 14 6"/></svg>刷新日志</button></header>
      <section class="console-panel management-log-controls" aria-label="查找日志">
        <div class="management-log-search-row">
          <label class="management-search management-log-search-box"><span class="sr-only">搜索日志</span><svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="11" cy="11" r="7"/><path d="m16 16 5 5"/></svg><input type="search" class="form-input" id="request-log-search" placeholder="搜索站点、目标站点、用户、客户端 IP、UA、路径或状态码" autocomplete="off"><button type="button" class="management-search-clear" id="request-log-search-clear" aria-label="清空搜索" hidden>×</button></label>
          <div class="management-log-date-group" role="group" aria-label="日期范围">
            <label class="management-date-field"><span class="sr-only">开始日期</span><input type="date" class="form-input" id="request-log-from" aria-label="开始日期" value="${requestLogDateInputValue(yesterday)}"></label>
            <span class="management-log-date-sep" aria-hidden="true">至</span>
            <label class="management-date-field"><span class="sr-only">结束日期</span><input type="date" class="form-input" id="request-log-to" aria-label="结束日期" value="${requestLogDateInputValue(today)}"></label>
          </div>
        </div>
        <div class="management-log-quick-bar">
          <div class="management-log-presets" id="request-log-date-presets" role="group" aria-label="快速时间范围">
            <button type="button" class="management-log-preset-btn" data-preset="today" aria-pressed="false">今天</button>
            <button type="button" class="management-log-preset-btn is-active" data-preset="24h" aria-pressed="true">近 24 小时</button>
            <button type="button" class="management-log-preset-btn" data-preset="7d" aria-pressed="false">近 7 天</button>
          </div>
          <button type="button" class="management-log-reset-btn" id="request-log-reset" hidden>重置筛选</button>
        </div>
        <details class="management-log-filters" id="request-log-advanced-filters">
          <summary><span id="request-log-filter-summary">筛选与显示</span><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m6 9 6 6 6-6"/></svg></summary>
          <div class="management-log-filter-content">
            <div class="management-filter-group"><span class="management-field-label">资源类型</span><div class="request-log-pills" id="request-log-category-pills">
              <button type="button" class="request-log-pill active" data-category="all" aria-pressed="true">全部</button>
              <button type="button" class="request-log-pill" data-category="playback" aria-pressed="false">播放信息</button>
              <button type="button" class="request-log-pill" data-category="playback_sync" aria-pressed="false">播放状态同步</button>
              <button type="button" class="request-log-pill" data-category="stream" aria-pressed="false">主视频流</button>
              <button type="button" class="request-log-pill" data-category="manifest" aria-pressed="false">播放清单</button>
              <button type="button" class="request-log-pill" data-category="segment" aria-pressed="false">媒体分片</button>
              <button type="button" class="request-log-pill" data-category="image" aria-pressed="false">图片海报</button>
              <button type="button" class="request-log-pill" data-category="metadata" aria-pressed="false">媒体元数据</button>
              <button type="button" class="request-log-pill" data-category="subtitle" aria-pressed="false">字幕</button>
              <button type="button" class="request-log-pill" data-category="asset" aria-pressed="false">静态资源</button>
              <button type="button" class="request-log-pill" data-category="websocket" aria-pressed="false">WebSocket</button>
              <button type="button" class="request-log-pill" data-category="api" aria-pressed="false">常规 API</button>
              <button type="button" class="request-log-pill" data-category="auth" aria-pressed="false">用户认证</button>
            </div></div>
            <div class="management-filter-group"><span class="management-field-label">响应状态</span><div class="request-log-pills" id="request-log-status-pills">
              <button type="button" class="request-log-pill active" data-status="all" aria-pressed="true">全部状态</button><button type="button" class="request-log-pill" data-status="4xx" aria-pressed="false">只看 4XX</button><button type="button" class="request-log-pill" data-status="5xx" aria-pressed="false">只看 5XX</button>
            </div></div>
            <div class="management-log-storage"><div class="request-log-ua-width-control"><label for="request-log-ua-width">UA 列宽</label><input type="range" id="request-log-ua-width" min="140" max="520" step="10" value="${requestLogGetUAWidth()}"><output id="request-log-ua-width-value">${requestLogGetUAWidth()} px</output></div><div class="management-log-storage-actions"><button type="button" class="console-button" id="request-cache-clear">清除资源缓存</button><button type="button" class="console-button is-danger" id="request-log-clear">清空全部日志</button></div></div>
          </div>
        </details>
      </section>
      <section class="console-panel management-log-results" aria-label="请求日志列表">
        <div class="management-list-meta"><span class="request-log-summary" id="request-log-summary">正在读取日志…</span><span class="console-muted" id="request-log-refresh-state" role="status">每 5 秒更新 · 点击记录查看详情</span></div>
        <div class="request-log-table-scroll">
          <table class="request-log-table">
            <colgroup><col class="request-log-col-site" data-log-field="site"><col class="request-log-col-node" data-log-field="node"><col class="request-log-col-user" data-log-field="user"><col class="request-log-col-category" data-log-field="category"><col class="request-log-col-status" data-log-field="status"><col class="request-log-col-ip" data-log-field="ip"><col class="request-log-col-ua" data-log-field="ua"><col class="request-log-col-upstream-ua" data-log-field="upstream-ua"><col class="request-log-col-backend" data-log-field="backend-address"><col class="request-log-col-time" data-log-field="timeline"></colgroup>
            <thead><tr><th data-log-field="site">站点</th><th data-log-field="node">节点</th><th data-log-field="user">用户</th><th data-log-field="category">资源类别</th><th data-log-field="status">状态</th><th data-log-field="ip">客户端 IP</th><th data-log-field="ua">客户端 UA</th><th data-log-field="upstream-ua">上游 UA</th><th data-log-field="backend-address">后端地址</th><th data-log-field="timeline">时间线</th></tr></thead>
            <tbody id="request-log-body"><tr><td colspan="10" class="request-log-empty">正在加载…</td></tr></tbody>
          </table>
        </div>
      </section>
      <p class="management-footnote">日志不保存查询参数、令牌、Cookie 或正文。清空日志与资源缓存可以分别操作。</p>
    </div>
  `;
  requestLogApplyUAWidth();

  document.querySelectorAll('#request-log-date-presets .management-log-preset-btn').forEach(button => {
    button.onclick = () => {
      const preset = button.dataset.preset || '24h';
      const range = requestLogDatePresetValues(preset);
      requestLogDatePreset = preset;
      const fromInput = document.getElementById('request-log-from');
      const toInput = document.getElementById('request-log-to');
      if (fromInput) fromInput.value = range.from;
      if (toInput) toInput.value = range.to;
      requestLogSyncFilterChrome();
      loadRequestLogs();
    };
  });
  document.querySelectorAll('#request-log-category-pills .request-log-pill').forEach(button => {
    button.onclick = () => {
      requestLogCategoryFilter = button.dataset.category;
      setRequestLogActivePill('request-log-category-pills', button);
      requestLogSyncFilterChrome();
      loadRequestLogs();
    };
  });
  document.querySelectorAll('#request-log-status-pills .request-log-pill').forEach(button => {
    button.onclick = () => {
      requestLogStatusFilter = button.dataset.status;
      setRequestLogActivePill('request-log-status-pills', button);
      requestLogSyncFilterChrome();
      loadRequestLogs();
    };
  });
  const onDateChange = () => {
    requestLogDatePreset = 'custom';
    requestLogSyncFilterChrome();
    loadRequestLogs();
  };
  document.getElementById('request-log-from').onchange = onDateChange;
  document.getElementById('request-log-to').onchange = onDateChange;
  document.getElementById('request-log-search').oninput = () => {
    requestLogSyncFilterChrome();
    if (requestLogSearchTimer) clearTimeout(requestLogSearchTimer);
    requestLogSearchTimer = setTimeout(loadRequestLogs, 300);
  };
  const clearSearchBtn = document.getElementById('request-log-search-clear');
  if (clearSearchBtn) {
    clearSearchBtn.onclick = () => {
      const input = document.getElementById('request-log-search');
      if (input) {
        input.value = '';
        input.focus?.();
      }
      if (requestLogSearchTimer) {
        clearTimeout(requestLogSearchTimer);
        requestLogSearchTimer = null;
      }
      requestLogSyncFilterChrome();
      loadRequestLogs();
    };
  }
  const resetBtn = document.getElementById('request-log-reset');
  if (resetBtn) {
    resetBtn.onclick = () => {
      const range = requestLogDatePresetValues('24h');
      requestLogDatePreset = '24h';
      requestLogCategoryFilter = 'all';
      requestLogStatusFilter = 'all';
      const fromInput = document.getElementById('request-log-from');
      const toInput = document.getElementById('request-log-to');
      const searchInput = document.getElementById('request-log-search');
      if (fromInput) fromInput.value = range.from;
      if (toInput) toInput.value = range.to;
      if (searchInput) searchInput.value = '';
      if (requestLogSearchTimer) {
        clearTimeout(requestLogSearchTimer);
        requestLogSearchTimer = null;
      }
      const allCategory = document.querySelector?.('#request-log-category-pills .request-log-pill[data-category="all"]');
      const allStatus = document.querySelector?.('#request-log-status-pills .request-log-pill[data-status="all"]');
      if (allCategory) setRequestLogActivePill('request-log-category-pills', allCategory);
      if (allStatus) setRequestLogActivePill('request-log-status-pills', allStatus);
      requestLogSyncFilterChrome();
      loadRequestLogs();
    };
  }
  requestLogSyncFilterChrome();
  document.getElementById('request-log-refresh').onclick = () => loadRequestLogs({ showLoading: true });
  document.getElementById('request-log-clear').onclick = clearRequestLogs;
  document.getElementById('request-cache-clear').onclick = clearAssetCache;
  document.getElementById('request-log-body').onclick = event => {
    const button = event.target.closest?.('[data-log-detail-id]');
    const entry = button && requestLogEntries.get(Number(button.dataset.logDetailId));
    if (entry) showRequestLogDetails(entry);
  };
  const uaWidthInput = document.getElementById('request-log-ua-width');
  if (uaWidthInput) {
    const applyUAWidth = () => {
      const width = requestLogSetUAWidth(uaWidthInput.value);
      uaWidthInput.value = String(width);
      const output = document.getElementById('request-log-ua-width-value');
      if (output) output.textContent = `${width} px`;
    };
    uaWidthInput.oninput = applyUAWidth;
    uaWidthInput.onchange = applyUAWidth;
  }
  if (API.getSystemSettings) API.getSystemSettings().then(settings => {
    if (Router.current !== 'request-logs' || requestLogRenderGeneration !== renderGeneration) return;
    if (typeof meridianSetTimezoneOffset === 'function') meridianSetTimezoneOffset(settings?.schedule_timezone_offset);
    requestLogApplyDisplaySettings(settings);
  }).catch(() => {
    if (Router.current !== 'request-logs' || requestLogRenderGeneration !== renderGeneration) return;
    requestLogApplyDisplaySettings(null);
  });
  loadRequestLogs({ showLoading: true });
  if (requestLogRefreshTimer) clearInterval(requestLogRefreshTimer);
  requestLogRefreshTimer = setInterval(() => {
    if (Router.current !== 'request-logs') return;
    if (typeof meridianPollingPaused === 'function' && meridianPollingPaused()) return;
    if (Date.now() < requestLogBackoffUntilMS) return;
    loadRequestLogs({ showLoading: false, incremental: true, background: true });
    if (!requestLogPendingRegionTimer && !requestLogPendingRegionLoading && requestLogCollectPendingRegionIPs().length > 0) {
      void requestLogPollPendingRegions();
    }
  }, 5000);
  if (requestLogVisibilityUnsub) requestLogVisibilityUnsub();
  requestLogVisibilityUnsub = typeof meridianOnPollingResume === 'function'
    ? meridianOnPollingResume(() => {
      if (Router.current !== 'request-logs' || requestLogRenderGeneration !== renderGeneration) return;
      requestLogBackoffUntilMS = 0;
      loadRequestLogs({ showLoading: false, incremental: true, background: true });
      if (requestLogCollectPendingRegionIPs().length > 0) {
        requestLogSchedulePendingRegionPoll(true);
      }
    })
    : null;
}

function stopRequestLogRefresh() {
  const overlay = document.getElementById('modal-overlay');
  const modal = document.getElementById('modal');
  if (overlay?.classList.contains('active') && modal?.classList.contains('management-log-modal')) {
    closeModal({ restoreFocus: false });
  }
  requestLogLoadGeneration += 1;
  requestLogRenderGeneration += 1;
  if (requestLogRefreshTimer) {
    clearInterval(requestLogRefreshTimer);
    requestLogRefreshTimer = null;
  }
  if (requestLogPendingRegionTimer) {
    clearTimeout(requestLogPendingRegionTimer);
    requestLogPendingRegionTimer = null;
  }
  if (requestLogVisibilityUnsub) {
    requestLogVisibilityUnsub();
    requestLogVisibilityUnsub = null;
  }
  if (requestLogSearchTimer) {
    clearTimeout(requestLogSearchTimer);
    requestLogSearchTimer = null;
  }
  requestLogPendingRegionAttempts = 0;
  requestLogPendingRegionLoading = false;
  requestLogConsecutiveFailures = 0;
  requestLogBackoffUntilMS = 0;
  requestLogLoading = false;
  requestLogActiveLoadGeneration = 0;
  requestLogReloadQueued = false;
  requestLogQueuedOptions = null;
  requestLogDetailEntry = null;
}

function requestLogUpdateRefreshState(isError = false) {
  const stateEl = document.getElementById('request-log-refresh-state');
  if (!stateEl) return;
  stateEl.textContent = isError ? '自动刷新异常，稍后重试 · 点击记录查看详情' : '每 5 秒更新 · 点击记录查看详情';
  stateEl.classList?.toggle('is-error', isError);
}

function requestLogCollectPendingRegionIPs() {
  const seen = new Set();
  const ips = [];
  for (const entry of requestLogEntries.values()) {
    if (!entry || entry.client_region !== REQUEST_LOG_PENDING_REGION_LABEL) continue;
    const ip = String(entry.client_ip || '').trim();
    if (!ip || seen.has(ip)) continue;
    seen.add(ip);
    ips.push(ip);
    if (ips.length >= 128) break;
  }
  return ips;
}

function requestLogApplyResolvedRegions(regions) {
  if (!regions || typeof regions !== 'object') return false;
  let updated = false;
  let detailUpdated = false;
  const body = document.getElementById('request-log-body');
  const updatedByID = new Map();
  for (const [id, entry] of requestLogEntries.entries()) {
    if (!entry) continue;
    const ip = String(entry.client_ip || '').trim();
    if (!ip || !Object.prototype.hasOwnProperty.call(regions, ip)) continue;
    const nextRegion = String(regions[ip] || '');
    if (!nextRegion || nextRegion === entry.client_region) continue;
    entry.client_region = nextRegion;
    updatedByID.set(id, nextRegion);
    updated = true;
    if (requestLogDetailEntry && Number(requestLogDetailEntry.id) === Number(id)) {
      requestLogDetailEntry.client_region = nextRegion;
      detailUpdated = true;
    }
  }
  if (updatedByID.size > 0 && body && typeof body.querySelectorAll === 'function') {
    body.querySelectorAll('tr[data-log-id]').forEach(row => {
      const id = Number(row?.dataset?.logId || 0);
      if (!updatedByID.has(id)) return;
      const regionEl = row.querySelector?.('.request-log-region');
      if (regionEl) regionEl.textContent = updatedByID.get(id);
    });
  }
  if (detailUpdated) requestLogRefreshOpenDetails();
  return updated;
}

function requestLogSchedulePendingRegionPoll(resetAttempts = false) {
  if (requestLogPendingRegionTimer) {
    clearTimeout(requestLogPendingRegionTimer);
    requestLogPendingRegionTimer = null;
  }
  if (resetAttempts) requestLogPendingRegionAttempts = 0;
  if (typeof Router === 'undefined' || Router.current !== 'request-logs') return;
  if (typeof API === 'undefined' || typeof API.resolveRequestLogRegions !== 'function') return;
  if (typeof meridianPollingPaused === 'function' && meridianPollingPaused()) return;
  if (requestLogPendingRegionAttempts >= REQUEST_LOG_PENDING_REGION_DELAYS_MS.length) return;
  if (!requestLogCollectPendingRegionIPs().length) return;
  const delay = REQUEST_LOG_PENDING_REGION_DELAYS_MS[requestLogPendingRegionAttempts];
  requestLogPendingRegionTimer = setTimeout(() => {
    requestLogPendingRegionTimer = null;
    void requestLogPollPendingRegions();
  }, delay);
}

async function requestLogPollPendingRegions() {
  if (requestLogPendingRegionLoading) return;
  if (typeof Router === 'undefined' || Router.current !== 'request-logs') return;
  if (typeof API === 'undefined' || typeof API.resolveRequestLogRegions !== 'function') return;
  if (typeof meridianPollingPaused === 'function' && meridianPollingPaused()) return;
  const pendingIPs = requestLogCollectPendingRegionIPs();
  if (!pendingIPs.length) {
    requestLogPendingRegionAttempts = 0;
    return;
  }
  const renderGeneration = requestLogRenderGeneration;
  requestLogPendingRegionLoading = true;
  requestLogPendingRegionAttempts += 1;
  try {
    const response = await API.resolveRequestLogRegions(pendingIPs, { priority: 'low' });
    if (renderGeneration !== requestLogRenderGeneration || Router.current !== 'request-logs') return;
    if (response && response.regions) {
      requestLogApplyResolvedRegions(response.regions);
    }
  } catch (_) {
    // Silent fallback: the next 5s tick or manual refresh will retry.
  } finally {
    if (renderGeneration === requestLogRenderGeneration) {
      requestLogPendingRegionLoading = false;
      if (Router.current === 'request-logs' && requestLogCollectPendingRegionIPs().length > 0) {
        requestLogSchedulePendingRegionPoll(false);
      }
    }
  }
}

function setRequestLogActivePill(containerId, activeButton) {
  document.querySelectorAll(`#${containerId} .request-log-pill`).forEach(button => {
    button.classList.toggle('active', button === activeButton);
    button.setAttribute?.('aria-pressed', String(button === activeButton));
  });
  const summary = document.getElementById('request-log-filter-summary');
  if (summary) {
    const selected = [];
    if (requestLogCategoryFilter !== 'all') selected.push(requestLogCategoryLabel(requestLogCategoryFilter));
    if (requestLogStatusFilter !== 'all') selected.push(requestLogStatusFilter.toUpperCase());
    summary.textContent = selected.length ? `筛选与显示 · ${selected.join(' / ')}` : '筛选与显示';
  }
}

function requestLogSortTimestamp(entry) {
  return Number(entry?.cursor_at_ms || entry?.recorded_at_ms || 0);
}

function requestLogCompareDesc(first, second) {
  const timeDiff = requestLogSortTimestamp(second) - requestLogSortTimestamp(first);
  if (timeDiff !== 0) return timeDiff;
  return Number(second?.id || 0) - Number(first?.id || 0);
}

function requestLogTrackLatestCursor(entry) {
  const entryID = Number(entry?.id || 0);
  if (entryID > 0) requestLogLatestID = Math.max(requestLogLatestID, entryID);
  const cursorAt = Number(entry?.cursor_at_ms || 0);
  if (cursorAt <= 0 || entryID <= 0) return;
  if (cursorAt > requestLogLatestCursorAtMS || (cursorAt === requestLogLatestCursorAtMS && entryID > requestLogLatestCursorID)) {
    requestLogLatestCursorAtMS = cursorAt;
    requestLogLatestCursorID = entryID;
    requestLogLatestCursor = btoa(`${cursorAt}:${entryID}`).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }
}

function requestLogRefreshRelativeTimes(body, now = Date.now()) {
  if (!body || typeof body.querySelectorAll !== 'function') return;
  body.querySelectorAll('tr[data-log-id]').forEach(row => {
    const id = Number(row?.dataset?.logId || 0);
    const entry = id > 0 ? requestLogEntries.get(id) : null;
    const recordedAtMS = Number(entry?.recorded_at_ms || 0);
    const timeEl = row.querySelector?.('time.request-log-time');
    if (timeEl && recordedAtMS > 0) {
      timeEl.textContent = requestLogRelativeTime(recordedAtMS, now);
    }
  });
}

function requestLogNeedsSortedMerge(body, incoming) {
  if (!incoming.length) return false;
  for (let i = 1; i < incoming.length; i += 1) {
    if (requestLogCompareDesc(incoming[i - 1], incoming[i]) > 0) return true;
  }
  const firstRow = body.querySelector?.('tr[data-log-id]');
  if (!firstRow) return false;
  const firstID = Number(firstRow.dataset?.logId || 0);
  const currentTop = firstID > 0 ? requestLogEntries.get(firstID) : null;
  if (!currentTop) return false;
  const oldestIncoming = incoming[incoming.length - 1];
  return requestLogCompareDesc(oldestIncoming, currentTop) >= 0;
}

function requestLogMergeAndRenderIncremental(body, incoming) {
  const merged = new Map(requestLogEntries);
  for (const entry of incoming) {
    const id = Number(entry?.id || 0);
    if (id > 0) merged.set(id, entry);
  }
  const ordered = [...merged.values()].sort(requestLogCompareDesc).slice(0, 500);
  renderRequestLogRows(ordered);
}

async function loadRequestLogs(options = {}) {
  const body = document.getElementById('request-log-body');
  if ((typeof Router !== 'undefined' && Router.current !== 'request-logs') || !body) return;
  if (options.background && typeof meridianPollingPaused === 'function' && meridianPollingPaused()) return;
  if (requestLogLoading) {
    requestLogReloadQueued = true;
    const isIncrementalBackground = options.incremental === true && options.background === true;
    if (!requestLogQueuedOptions) {
      requestLogQueuedOptions = isIncrementalBackground
        ? { showLoading: false, incremental: true, background: true }
        : { showLoading: options.showLoading === true };
    } else if (!isIncrementalBackground) {
      requestLogQueuedOptions = { showLoading: options.showLoading === true || requestLogQueuedOptions.showLoading === true };
    }
    if (options.incremental !== true) requestLogLoadGeneration += 1;
    return;
  }
  requestLogReloadQueued = false;
  requestLogQueuedOptions = null;
  const from = document.getElementById('request-log-from').value;
  const to = document.getElementById('request-log-to').value;
  const range = requestLogRangeMilliseconds(from, to);
  if (!range.from_ms || !range.to_ms || range.from_ms > range.to_ms) {
    Toast.error('请选择有效的日志日期范围');
    return;
  }
  const category = requestLogCategoryFilter;
  const status = requestLogStatusFilter;
  const query = document.getElementById('request-log-search').value.trim();
  const filterKey = JSON.stringify([from, to, category, status, query]);
  const background = options.background === true;
  const incremental = options.incremental === true && requestLogLatestID > 0 && requestLogAppliedFilters === filterKey;
  if (!background) {
    requestLogConsecutiveFailures = 0;
    requestLogBackoffUntilMS = 0;
  }
  if (!incremental) {
    requestLogLatestID = 0;
    requestLogLatestCursor = '';
    requestLogLatestCursorAtMS = 0;
    requestLogLatestCursorID = 0;
  }
  const filtersUnchanged = () => from === document.getElementById('request-log-from')?.value
    && to === document.getElementById('request-log-to')?.value
    && category === requestLogCategoryFilter && status === requestLogStatusFilter
    && query === document.getElementById('request-log-search')?.value.trim();
  const generation = ++requestLogLoadGeneration;
  requestLogActiveLoadGeneration = generation;
  requestLogLoading = true;
  if (options.showLoading === true && !body.querySelector('tr[data-log-id]')) {
    body.innerHTML = '<tr><td colspan="10" class="request-log-empty">正在加载…</td></tr>';
  }
  try {
    const response = await API.getRequestLogs({
      ...range,
      category,
      status,
      q: query,
      // DESC polling must cover the entire retained window before advancing
      // to its newest cursor, including bursts larger than the old 100-row page.
      limit: 500,
      ...(incremental ? (requestLogLatestCursor ? { after_cursor: requestLogLatestCursor, after_id: requestLogLatestID } : { after_id: requestLogLatestID }) : {}),
    }, background ? { priority: 'low' } : undefined);
    if (generation !== requestLogLoadGeneration || Router.current !== 'request-logs' || !response) return;
    if (background && typeof meridianPollingPaused === 'function' && meridianPollingPaused()) return;
    if (!filtersUnchanged()) {
      requestLogReloadQueued = true;
      requestLogQueuedOptions = { showLoading: requestLogQueuedOptions?.showLoading === true };
      return;
    }
    requestLogConsecutiveFailures = 0;
    requestLogBackoffUntilMS = 0;
    requestLogUpdateRefreshState(false);
    const rawIncoming = response.logs || [];
    if (incremental) {
      if (response.has_more === true) {
        // More than 500 rows arrived since the last watermark (or a burst pushed
        // late-finishing streams past the 500-row page). Re-sync with a full
        // top-500 reload instead of advancing the watermark past unseen rows.
        requestLogReloadQueued = true;
        requestLogQueuedOptions = { showLoading: requestLogQueuedOptions?.showLoading === true };
        return;
      }
      const incoming = rawIncoming.filter(entry => {
        const id = Number(entry?.id || 0);
        return !(id > 0 && requestLogEntries.has(id));
      });
      if (incoming.length) {
        if (requestLogNeedsSortedMerge(body, incoming)) {
          requestLogMergeAndRenderIncremental(body, incoming);
        } else {
          body.insertAdjacentHTML('afterbegin', incoming.map(requestLogRowHTML).join(''));
          while (body.querySelectorAll('tr[data-log-id]').length > 500) {
            const last = body.lastElementChild;
            requestLogEntries.delete(Number(last?.dataset?.logId));
            last?.remove();
          }
          requestLogApplyDisplaySettings(requestLogLastDisplaySettings);
        }
      }
      requestLogRefreshRelativeTimes(body);
    } else {
      renderRequestLogRows(rawIncoming);
      requestLogAppliedFilters = filterKey;
    }
    for (const entry of rawIncoming) requestLogTrackLatestCursor(entry);
    if (requestLogCollectPendingRegionIPs().length > 0) {
      requestLogSchedulePendingRegionPoll(!incremental || rawIncoming.length > 0);
    }
    const dropped = Number(response.dropped_logs || 0);
    const visibleCount = body.querySelectorAll('tr[data-log-id]').length;
    document.getElementById('request-log-summary').textContent = dropped > 0
      ? `显示 ${visibleCount} 条，繁忙时已丢弃 ${dropped} 条`
      : `显示 ${visibleCount} 条（最多 500 条）`;
  } catch (error) {
    if (generation !== requestLogLoadGeneration || Router.current !== 'request-logs') return;
    if (!filtersUnchanged()) {
      requestLogReloadQueued = true;
      requestLogQueuedOptions = { showLoading: requestLogQueuedOptions?.showLoading === true };
      return;
    }
    if (!body.querySelector('tr[data-log-id]')) {
      body.innerHTML = '<tr><td colspan="10" class="request-log-empty request-log-error">日志读取失败</td></tr>';
    }
    if (background) {
      requestLogConsecutiveFailures += 1;
      const delay = typeof meridianBackoffDelay === 'function'
        ? meridianBackoffDelay(5000, requestLogConsecutiveFailures, 30000)
        : Math.min(30000, 5000 * Math.pow(2, Math.min(requestLogConsecutiveFailures, 4)));
      requestLogBackoffUntilMS = Date.now() + delay;
      requestLogUpdateRefreshState(true);
    } else {
      Toast.error(error.message);
    }
  } finally {
    if (generation === requestLogActiveLoadGeneration) {
      requestLogLoading = false;
      requestLogActiveLoadGeneration = 0;
      if (requestLogReloadQueued && Router.current === 'request-logs') {
        const nextOptions = requestLogQueuedOptions || { showLoading: false };
        requestLogReloadQueued = false;
        requestLogQueuedOptions = null;
        loadRequestLogs(nextOptions);
      }
    }
  }
}

function renderRequestLogRows(logs) {
  const body = document.getElementById('request-log-body');
  if (!body) return;
  requestLogEntries = new Map();
  if (!logs.length) {
    body.innerHTML = '<tr><td colspan="10" class="request-log-empty">当前条件下暂无日志</td></tr>';
    return;
  }
  body.innerHTML = logs.map(requestLogRowHTML).join('');
  // Column visibility lives on the parsed cells, so a fresh innerHTML drops it
  // while the header stays in its previous state. The incremental path re-applies
  // the settings after inserting and the UA width is re-applied on every render;
  // this full-render path has to match, or a filter, refresh or search makes the
  // operator-hidden columns reappear and the table misalign.
  requestLogApplyDisplaySettings(requestLogLastDisplaySettings);
}

function requestLogRowHTML(entry) {
    if (Number(entry.id) > 0) requestLogEntries.set(Number(entry.id), entry);
    const status = Number(entry.status_code || 0);
    const statusLabel = requestLogStatusLabel(entry);
    const recordedAtMS = Number(entry.recorded_at_ms || 0);
    const exactTime = recordedAtMS ? requestLogFormatDateTime(recordedAtMS) : '未写入时间线';
    const method = String(entry.method || 'GET').toUpperCase();
    const displayPath = requestLogDisplayPath(entry);
    const requestTitle = `${method} ${displayPath}`;
    const sourceName = requestLogSourceNameLabel(entry);
    const showSourceBadge = sourceName && sourceName !== String(entry.site_name || '').trim();
    return `
      <tr data-log-id="${esc(entry.id || '')}" title="${esc(requestTitle)}">
        <td data-log-field="site"><button type="button" class="management-log-open" data-log-detail-id="${esc(entry.id || '')}" aria-label="查看 ${esc(entry.site_name || '站点')}${showSourceBadge ? ` · ${esc(sourceName)}` : ''} 请求详情${requestLogDisplaySettings.status ? ` · ${esc(statusLabel)}` : ''}"><span class="management-log-site-head"><strong>${esc(entry.site_name || '—')}</strong>${showSourceBadge ? `<span class="management-log-source-tag" title="通用反代目标站点">${esc(sourceName)}</span>` : ''}</span></button></td>
        <td data-log-field="node"><span class="request-log-node">${esc(entry.final_node || '—')}</span></td>
        <td data-log-field="user"><span class="request-log-user" title="${esc(entry.user_name || '')}">${esc(entry.user_name || '—')}</span></td>
        <td data-log-field="category"><span class="request-log-category">${esc(requestLogCategoryLabel(entry.resource_category))}</span></td>
        <td data-log-field="status"><span class="request-log-status ${requestLogStatusClass(status)}" title="${esc(statusLabel)}">${esc(statusLabel)}</span></td>
        <td data-log-field="ip"><span class="request-log-ip mono">${esc(entry.client_ip || '—')}</span><small class="request-log-region">${esc(entry.client_region || '')}</small></td>
        <td data-log-field="ua"><span class="request-log-ua">${esc(entry.user_agent || '—')}</span></td>
        <td data-log-field="upstream-ua"><span class="request-log-ua">${esc(entry.upstream_user_agent || '—')}</span></td>
        <td data-log-field="backend-address"><span class="request-log-backend mono">${esc(entry.backend_address || '—')}</span></td>
        <td data-log-field="timeline"><time class="request-log-time"${recordedAtMS ? ` datetime="${new Date(recordedAtMS).toISOString()}"` : ''} title="${esc(exactTime)}">${esc(requestLogRelativeTime(recordedAtMS))}</time></td>
      </tr>
    `;
}

function requestLogDetailHumanBytes(value) {
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) return '未报告';
  if (value < 1024) return `${value} B`;
  if (value < 1024 * 1024) return `${(value / 1024).toFixed(value >= 10240 ? 1 : 2)} KB`;
  if (value < 1024 * 1024 * 1024) return `${(value / (1024 * 1024)).toFixed(2)} MB`;
  return `${(value / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

function requestLogDetailHeroHTML(entry) {
  const settings = requestLogDisplaySettings;
  const method = String(entry.method || 'GET').toUpperCase();
  const displayPath = requestLogDisplayPath(entry);
  const status = Number(entry.status_code || 0);
  const statusLabel = requestLogStatusLabel(entry);
  const time = Number(entry.recorded_at_ms || 0);
  const sourceName = requestLogSourceNameLabel(entry);
  const metaPills = [];
  if (sourceName && sourceName !== String(entry.site_name || '').trim()) {
    metaPills.push(`<span class="log-detail-chip is-source">${esc(sourceName)}</span>`);
  }
  if (settings.node && entry.final_node) {
    metaPills.push(`<span class="log-detail-chip">${esc(entry.final_node)}</span>`);
  }
  if (settings.user && entry.user_name) {
    metaPills.push(`<span class="log-detail-chip is-user"><svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="8" r="4"/><path d="M5 20a7 7 0 0 1 14 0"/></svg>${esc(entry.user_name)}</span>`);
  }
  if (settings.category && entry.resource_category) {
    metaPills.push(`<span class="log-detail-chip">${esc(requestLogCategoryLabel(entry.resource_category))}</span>`);
  }
  const statusBadge = settings.status && status > 0
    ? `<span class="request-log-status ${requestLogStatusClass(status)}">${esc(statusLabel)}</span>`
    : '';
  const timeText = settings.timeline && time > 0
    ? `<time class="log-detail-hero-time">${esc(requestLogFormatDateTime(time))}</time>`
    : '';
  const kpis = [];
  if (requestLogHasDiagnostics(entry)) {
    if (settings.timeline) {
      kpis.push(['总耗时', requestLogDiagnosticMilliseconds(entry.duration_ms), '']);
    }
    if (settings.category || settings.backend_address) {
      const clientProto = settings.category ? requestLogProtocolLabel(entry.client_protocol) : '';
      const upstreamProto = settings.backend_address ? requestLogProtocolLabel(entry.upstream_protocol) : '';
      const protoValue = settings.category && settings.backend_address
        ? `${clientProto} → ${upstreamProto}`
        : (clientProto || upstreamProto);
      kpis.push(['协议链路', protoValue, '']);
    }
    if (settings.timeline) {
      kpis.push(['传输体积', requestLogDetailHumanBytes(entry.body_bytes_written), '']);
    }
    if (settings.status) {
      const reason = requestLogTerminationLabel(entry.termination_reason);
      const tone = entry.termination_reason === 'completed' ? 'is-ok'
        : (entry.termination_reason === 'client_canceled' || entry.termination_reason === 'client_deadline' ? 'is-warn'
          : (entry.termination_reason && reason !== '未报告' ? 'is-error' : ''));
      kpis.push(['结束状态', reason, tone]);
    }
  }
  const kpiHTML = kpis.length
    ? `<div class="log-detail-kpis">${kpis.map(([label, val, tone]) => `<div class="log-detail-kpi${requestLogIsUnreported(val) ? ' is-unreported' : ''}${tone ? ` ${tone}` : ''}"><span>${esc(label)}</span><strong>${esc(val)}</strong></div>`).join('')}</div>`
    : '';
  return `
    <header class="log-detail-hero">
      <div class="log-detail-hero-top">
        <div class="log-detail-hero-identity">
          <strong class="log-detail-site-name">${esc(entry.site_name || '—')}</strong>
          ${metaPills.length ? `<div class="log-detail-chips">${metaPills.join('')}</div>` : ''}
        </div>
        ${(statusBadge || timeText) ? `<div class="log-detail-hero-meta">${statusBadge}${timeText}</div>` : ''}
      </div>
      <div class="log-detail-request-bar">
        <span class="log-detail-method">${esc(method)}</span>
        <code class="log-detail-path">${esc(displayPath)}</code>
        <button type="button" class="log-detail-copy" id="request-log-copy-path" aria-label="复制请求路径" title="复制请求路径"><svg viewBox="0 0 24 24" aria-hidden="true"><rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg><span>复制</span></button>
      </div>
      ${kpiHTML}
    </header>
  `;
}

function requestLogDiagnosticsSectionHTML(entry) {
  const diagnostics = requestLogDiagnosticFields(entry).filter(([, , visible]) => visible !== false);
  if (!diagnostics.length) return '';
  if (!requestLogHasDiagnostics(entry)) {
    return `<section class="management-log-diagnostics"><div class="log-detail-section-head"><h4>请求与缓存</h4></div><p class="management-log-origin-empty">${esc(diagnostics[0][1])}</p></section>`;
  }
  const groupDefs = [
    ['protocol', '协议与状态'],
    ['timing', '耗时与传输'],
    ['connection', '连接与建连'],
    ['cache', '缓存决策'],
  ];
  const groupCards = groupDefs.map(([key, title]) => {
    const items = diagnostics.filter(([, , , group]) => group === key);
    if (!items.length) return '';
    const rows = items.map(([label, value]) => {
      const text = value == null || value === '' ? '—' : value;
      return `<div${requestLogIsUnreported(text) ? ' class="is-unreported"' : ''}><dt>${esc(label)}</dt><dd>${esc(text)}</dd></div>`;
    }).join('');
    return `<div class="log-detail-diag-card"><h5>${esc(title)}</h5><dl class="management-log-detail is-diagnostics">${rows}</dl></div>`;
  }).filter(Boolean).join('');
  const timingNote = requestLogDisplaySettings.timeline
    ? `<p class="management-footnote">请求总耗时、末次上游首字节与首个正文写入从请求接入起计算${requestLogDisplaySettings.backend_address ? '；DNS、TCP、TLS 为整条请求的累计耗时' : ''}。未观测到的阶段显示“未报告”。</p>`
    : '';
  return `<section class="management-log-diagnostics"><div class="log-detail-section-head"><h4>请求与缓存</h4></div><div class="log-detail-diag-grid">${groupCards}</div>${timingNote}</section>`;
}

function requestLogDetailsHTML(entry) {
  const time = Number(entry.recorded_at_ms || 0);
  const sourceName = requestLogSourceNameLabel(entry);
  const fields = [
    ['目标站点', sourceName, Boolean(sourceName), false, false],
    ['节点', entry.final_node, requestLogDisplaySettings.node, false, false],
    ['用户', entry.user_name, requestLogDisplaySettings.user, false, false],
    ['资源类型', requestLogCategoryLabel(entry.resource_category), requestLogDisplaySettings.category, false, false],
    ['日志状态', entry.status_code, requestLogDisplaySettings.status, false, true],
    ['记录时间', time ? requestLogFormatDateTime(time) : '未写入时间线', requestLogDisplaySettings.timeline, false, true],
    ['客户端 IP', `${entry.client_ip || '—'}${entry.client_region ? ` · ${entry.client_region}` : ''}`, requestLogDisplaySettings.client_ip, false, true],
    ['后端地址', entry.backend_address, requestLogDisplaySettings.backend_address, true, true],
    ['客户端 UA', entry.user_agent, requestLogDisplaySettings.ua, true, true],
    ['上游 UA', entry.upstream_user_agent, requestLogDisplaySettings.upstream_ua, true, true],
  ].filter(([, , visible]) => visible !== false);
  const fieldHTML = values => values.map(([label, value, , wide, mono]) => {
    const text = value == null || value === '' ? '—' : value;
    const classes = [];
    if (wide) classes.push('is-wide');
    if (mono) classes.push('is-mono');
    if (requestLogIsUnreported(text)) classes.push('is-unreported');
    return `<div${classes.length ? ` class="${classes.join(' ')}"` : ''}><dt>${esc(label)}</dt><dd>${esc(text)}</dd></div>`;
  }).join('');
  const basicSection = fields.length
    ? `<section class="log-detail-section"><div class="log-detail-section-head"><h4>基本信息与客户端</h4></div><dl class="management-log-detail">${fieldHTML(fields)}</dl></section>`
    : '';
  return `<div class="log-detail-layout">${requestLogDetailHeroHTML(entry)}${basicSection}${requestLogOriginProcessHTML(entry)}${requestLogDiagnosticsSectionHTML(entry)}</div>`;
}

function bindRequestLogDetailActions() {
  const copyButton = document.getElementById('request-log-copy-path');
  if (!copyButton || !requestLogDetailEntry) return;
  copyButton.onclick = async () => {
    const text = `${String(requestLogDetailEntry.method || 'GET').toUpperCase()} ${requestLogDisplayPath(requestLogDetailEntry)}`;
    try {
      if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(text);
        if (typeof Toast !== 'undefined' && Toast.success) Toast.success('已复制请求路径');
        return;
      }
    } catch (_) {}
    if (typeof Toast !== 'undefined' && Toast.error) Toast.error('当前环境不支持一键复制');
  };
}

function requestLogRefreshOpenDetails() {
  if (!requestLogDetailEntry) return;
  const modal = document.getElementById('modal');
  const overlay = document.getElementById('modal-overlay');
  if (!modal?.classList?.contains('management-log-modal') || !overlay?.classList?.contains('active')) return;
  if (typeof Router !== 'undefined' && Router.current !== 'request-logs') return;
  const body = document.getElementById('modal-body');
  if (body) {
    body.innerHTML = requestLogDetailsHTML(requestLogDetailEntry);
    bindRequestLogDetailActions();
  }
}

function showRequestLogDetails(entry) {
  requestLogDetailEntry = entry;
  document.getElementById('modal-title').textContent = '请求详情';
  document.getElementById('modal-body').innerHTML = requestLogDetailsHTML(entry);
  document.getElementById('modal-footer').innerHTML = '<button type="button" class="console-button" id="request-log-detail-close">关闭</button>';
  openModal({ closeOnBackdrop: true, modalClass: 'management-log-modal' });
  document.getElementById('request-log-detail-close').onclick = closeModal;
  bindRequestLogDetailActions();
}

async function clearRequestLogs() {
  if (!confirm('确认清空全部请求日志？该操作不可撤销。')) return;
  try {
    const result = await API.clearRequestLogs();
    if (!result || (typeof Router !== 'undefined' && Router.current !== 'request-logs')) return;
    Toast.success('请求日志已清空');
    requestLogLatestID = 0;
    requestLogLatestCursor = '';
    requestLogLatestCursorAtMS = 0;
    requestLogLatestCursorID = 0;
    loadRequestLogs();
  } catch (error) {
    if (typeof Router !== 'undefined' && Router.current !== 'request-logs') return;
    Toast.error(error.message);
  }
}

async function clearAssetCache() {
  if (!confirm('确认清除所有站点的图片与静态资源缓存？站点配置和请求日志不会受到影响。')) return;
  try {
    const result = await API.clearAssetCache();
    if (!result || (typeof Router !== 'undefined' && Router.current !== 'request-logs')) return;
    if (result?.status === 'pending' && Number(result.nodes_pending || 0) > 0) {
      Toast.success(`主控缓存已清除，${result.nodes_pending} 个节点将在下次配置同步后清除`);
    } else {
      Toast.success('资产缓存已清除');
    }
  } catch (error) {
    if (typeof Router !== 'undefined' && Router.current !== 'request-logs') return;
    Toast.error(error.message);
  }
}
