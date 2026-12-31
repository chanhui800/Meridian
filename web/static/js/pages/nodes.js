let nodesRefreshTimer = null;
let nodesRefreshFailures = 0;
let nodesBackoffUntilMS = 0;
let nodesRenderedSignature = '';
let nodesVisibilityUnsub = null;
let nodesSnapshot = { nodes: [], scheduler: { mode: 'auto', manual_node_id: 0, active_node_id: 0 } };
let siteSchedulesSnapshot = { sites: [] };
let nodesActiveTab = 'fleet';
let nodesPageGeneration = 0;
let nodesLoadPromise = null;
let nodesMutationVersion = 0;
let nodeSchedulerDraft = null;
let nodeSchedulerSaving = false;
let nodeDetailOpen = new Set();
let nodeActionPending = new Set();
let siteScheduleOpen = new Set();
let siteScheduleSaving = new Set();
// Keep edits in the current page alive while the five-second status refresh
// replaces the server snapshot. Drafts are cleared after a successful save or
// when the page is recreated.
let siteScheduleDrafts = new Map();
let nodeProviderLogoCatalog = null;
let nodeProviderLogoCatalogPromise = null;
const siteScheduleReactionDelay = 280;
const siteScheduleReactionTimers = new Map();
const siteScheduleConfigPendingWarningMS = 90 * 1000;
const siteScheduleConfigPendingMessage = 'Agent has not applied the site configuration';

function stopNodesRefresh() {
  nodesPageGeneration++;
  nodesLoadPromise = null;
  if (nodesRefreshTimer) clearInterval(nodesRefreshTimer);
  nodesRefreshTimer = null;
  if (nodesVisibilityUnsub) {
    nodesVisibilityUnsub();
    nodesVisibilityUnsub = null;
  }
  nodesRefreshFailures = 0;
  nodesBackoffUntilMS = 0;
  nodesRenderedSignature = '';
  nodeActionPending = new Set();
  siteScheduleReactionTimers.forEach(timer => clearTimeout(timer));
  siteScheduleReactionTimers.clear();
  if (typeof invalidateModalIntent === 'function' && invalidateModalIntent('nodes')) {
    const overlay = document.getElementById('modal-overlay');
    const modal = document.getElementById('modal');
    if (overlay?.classList.contains('active') && modal?.classList.contains('fleet-modal')) closeModal({ restoreFocus: false });
  }
}

function nodeBytes(value) {
  const bytes = Math.max(0, Number(value) || 0);
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let index = 0;
  let current = bytes;
  while (current >= 1024 && index < units.length - 1) { current /= 1024; index++; }
  return `${current.toFixed(index ? 2 : 0)} ${units[index]}`;
}

function nodeStatusLabel(node) {
  return { online: '在线', offline: '离线', pending: '待安装' }[node.status] || node.status;
}

function nodeAvailability(node) {
  if (node.enabled === false) return { label: '已停用', kind: 'muted' };
  if (node.depleted) return { label: '额度耗尽', kind: 'warning' };
  if (node.status === 'offline') return { label: '离线', kind: 'error' };
  if (node.status === 'pending') return { label: '待安装', kind: 'muted' };
  if (node.agent_apply_error || node.agent_listener_error) return { label: '需处理', kind: 'warning' };
  return { label: nodeStatusLabel(node) || '未上报', kind: node.status === 'online' ? 'online' : 'muted' };
}

function nodeAddressLabel(node) {
  const mode = String(node?.dns_publish || 'auto').trim().toLowerCase();
  if (mode === 'v6') return reportedNodeAddress(node, 'v6') || '等待地址上报';
  if (mode === 'v4') return reportedNodeAddress(node, 'v4') || '等待地址上报';
  return reportedNodeAddress(node, 'v4') || reportedNodeAddress(node, 'v6') || '等待地址上报';
}

function isPublicNodeAddress(value, family) {
  const address = String(value || '').trim();
  if (family === 'v4') {
    const octets = address.split('.');
    if (octets.length !== 4 || octets.some(part => !/^\d{1,3}$/.test(part) || Number(part) > 255)) return false;
    const [first, second] = octets.map(Number);
    return first !== 0 && first !== 10 && first !== 127 && first < 224 &&
      !(first === 169 && second === 254) &&
      !(first === 172 && second >= 16 && second <= 31) &&
      !(first === 192 && second === 168) &&
      !(first === 100 && second >= 64 && second <= 127);
  }
  if (family !== 'v6' || !address.includes(':') || address.includes('%')) return false;
  let normalized;
  try {
    const hostname = new URL(`http://[${address}]/`).hostname.toLowerCase();
    normalized = hostname.startsWith('[') && hostname.endsWith(']') ? hostname.slice(1, -1) : address.toLowerCase();
  } catch {
    return false;
  }
  if (normalized.startsWith('::') || normalized.startsWith('ff')) return false;
  const first = Number.parseInt(normalized.split(':')[0], 16);
  if (!Number.isFinite(first)) return false;
  return (first & 0xfe00) !== 0xfc00 && (first & 0xffc0) !== 0xfe80;
}

function reportedNodeAddress(node, family) {
  const field = family === 'v4' ? 'address_v4' : 'address_v6';
  const configured = String(node?.[field] || '').trim();
  if (isPublicNodeAddress(configured, family)) return configured;
  const reports = Array.isArray(node?.net_addresses) ? node.net_addresses : [];
  const reported = reports.find(value => String(value?.family || '').toLowerCase() === family && isPublicNodeAddress(value?.address, family));
  if (reported) return String(reported.address).trim();
  const legacy = String(node?.address || '').trim();
  if (isPublicNodeAddress(legacy, family)) return legacy;
  return '';
}

function renderNodesOverview() {
  const nodes = nodesSnapshot.nodes || [];
  const active = nodes.find(node => Number(node.id) === Number(nodesSnapshot.scheduler?.active_node_id));
  const setText = (id, value) => {
    const element = document.getElementById(id);
    if (element) element.textContent = value;
  };
  setText('nodes-current-exit', active?.name || '主控入口');
  setText('nodes-current-exit-note', active ? `${nodeAddressLabel(active)} · HTTPS :${active.port}` : '暂无生效节点');
  setText('nodes-online-summary', `${nodes.filter(node => node.status === 'online').length} / ${nodes.length}`);
  setText('nodes-routes-summary', `${(siteSchedulesSnapshot.sites || []).filter(site => site.enabled === true).length}`);
  setText('nodes-fleet-count', nodes.length);
  setText('nodes-route-count', (siteSchedulesSnapshot.sites || []).length);
}

function captureNodesFocus() {
  const element = document.activeElement;
  if (!element || typeof element.closest !== 'function') return null;
  const route = element.closest('.node-site-row');
  const node = element.closest('.fleet-row');
  if (!route && !node) {
    if (element.name === 'node-mode' || element.name === 'manual-node') return { inputName: element.name, inputValue: element.value };
    return null;
  }
  return {
    siteID: route?.dataset.siteId,
    nodeID: node?.dataset.nodeId,
    field: element.dataset?.field,
    action: element.dataset?.action,
  };
}

function restoreNodesFocus(identity) {
  if (!identity || typeof document.querySelector !== 'function') return;
  if (identity.inputName) {
    const input = document.querySelector(`input[name="${identity.inputName}"][value="${identity.inputValue === 'manual' || identity.inputValue === 'auto' ? identity.inputValue : Number(identity.inputValue)}"]`);
    if (input && typeof input.focus === 'function') input.focus({ preventScroll: true });
    return;
  }
  const owner = identity.siteID
    ? document.querySelector(`.node-site-row[data-site-id="${Number(identity.siteID)}"]`)
    : document.querySelector(`.fleet-row[data-node-id="${Number(identity.nodeID)}"]`);
  const element = identity.field
    ? owner?.querySelector(`[data-field="${identity.field}"]`)
    : owner?.querySelector(`[data-action="${identity.action}"]`);
  if (element && !element.disabled && typeof element.focus === 'function') element.focus({ preventScroll: true });
}

function siteRouteCleanupPending(site) {
  if (!site) return false;
  const inactive = site.site_enabled === false || site.enabled !== true;
  return inactive && (String(site.dns_status || 'disabled') !== 'disabled'
    || Number(site.applied_node_id || 0) > 0
    || Number(site.desired_node_id || 0) > 0);
}

function siteScheduleFeedback(site, now = Date.now()) {
  const enabled = site?.enabled === true;
  const lastError = String(site?.last_error || '').trim();
  const pendingSince = Number(site?.config_pending_since_ms || 0);
  if (siteRouteCleanupPending(site)) {
    if (lastError) return { kind: 'error', className: 'is-error', text: `节点路由或 DNS 清理失败：${lastError}` };
    return { kind: 'pending', className: 'is-pending', text: '正在撤销节点路由并清理 DNS' };
  }
  if (site?.site_enabled === false) return { kind: 'disabled', className: '', text: '站点已停用，调度设置已保留' };
  if (!enabled) return { kind: 'disabled', className: '', text: '未启用节点调度，继续使用主控入口' };

  // The scheduler uses this readiness error while an Agent is still fetching
  // the first snapshot. It is expected progress, not a failed operation.
  const waitingForConfig = lastError === siteScheduleConfigPendingMessage || pendingSince > 0 && !lastError;
  if (waitingForConfig) {
    const overdue = pendingSince > 0 && Math.max(0, now - pendingSince) >= siteScheduleConfigPendingWarningMS;
    return overdue
      ? { kind: 'warning', className: 'is-warning', text: 'Agent 长时间未应用配置' }
      : { kind: 'pending', className: 'is-pending', text: '等待 Agent 应用站点配置' };
  }
  if (lastError) {
    const applyPrefix = 'Agent configuration apply failed:';
    if (lastError.startsWith(applyPrefix)) {
      return { kind: 'error', className: 'is-error', text: `Agent 应用配置失败：${lastError.slice(applyPrefix.length).trim()}` };
    }
    return { kind: 'error', className: 'is-error', text: `调度异常：${lastError}` };
  }
  return { kind: 'ready', className: '', text: 'DNS 只会在 Agent 配置与入口健康检查通过后生效' };
}

function nodeBillingModeLabel(mode) {
  switch (String(mode || '').toLowerCase()) {
    case 'bidirectional': return '双向（上下行 RX+TX）';
    case 'inbound': return '单向入站（下行 RX）';
    case 'max': return '取较大方向 max(RX,TX)';
    default: return '单向出站（上行 TX）';
  }
}

function nodeBillingInterfaceLabel(node) {
  const manual = Array.isArray(node?.billing_interfaces) ? node.billing_interfaces.filter(Boolean) : [];
  if (node?.interface_name === 'unavailable') return `网卡不可用，计费暂停${manual.length ? '：' + manual.join(' + ') : ''}`;
  if (manual.length) {
    const measured = node.interface_name && node.interface_name !== manual.join('+') ? ` · 实际采集：${node.interface_name}` : '';
    return `指定网卡：${manual.join(' + ')}${measured}`;
  }
  return node?.interface_name ? `自动网卡：${node.interface_name}` : '等待识别网卡';
}

function renderNodeCards() {
  const container = document.getElementById('node-list');
  if (!container) return;
  const nodes = nodesSnapshot.nodes || [];
  if (!nodes.length) {
    container.innerHTML = '<div class="console-empty fleet-empty"><h3>还没有边缘节点</h3><p>添加第一台节点，为站点准备独立的访问出口。</p><button class="console-button" type="button" data-action="create">添加节点</button></div>';
    return;
  }
  container.innerHTML = '<div class="fleet-list-heading" aria-hidden="true"><span>节点</span><span>状态</span><span>流量用量</span><span></span></div>' + nodes.map(node => {
    const id = Number(node.id);
    const uninstallPending = node.uninstall_pending === true;
    const deletionPending = node.deletion_pending === true;
    const state = uninstallPending ? { label: '等待 Agent 卸载', kind: 'warning' } : (deletionPending ? { label: '等待删除清理', kind: 'warning' } : nodeAvailability(node));
    const quota = Number(node.traffic_quota || 0);
    const ratio = quota > 0 ? Math.min(100, Math.max(0, Number(node.traffic_used || 0) / quota * 100)) : 0;
    const reset = node.reset_day === 0 ? '不自动重置（上限为累计值）' : `每月 ${node.reset_day} 日重置`;
    const applyError = String(node.agent_apply_error || '').trim();
    const listenerError = String(node.agent_listener_error || '').trim();
    const configState = applyError ? `应用失败：${applyError}` : (listenerError ? `监听异常：${listenerError}` : (node.desired_config_hash && node.desired_config_hash === node.applied_config_hash ? '配置已应用' : '等待 Agent 应用站点配置'));
    const open = nodeDetailOpen.has(id);
    const pending = nodeActionPending.has(id);
    const disabledAttr = pending ? ' disabled' : '';
    const meridianBytes = Math.max(0, Number(node.meridian_traffic_bytes || 0));
    const otherBytes = Math.max(0, Number(node.other_traffic_bytes || 0));
    const meridianPct = Math.max(0, Math.min(100, Number(node.meridian_share_percent || 0)));
    const usedBytes = Math.max(0, Number(node.traffic_used || 0));
    const otherPct = usedBytes > 0 ? Math.max(0, 100 - meridianPct) : 0;
    const barMeridian = quota > 0 ? (meridianPct * (ratio / 100)) : (usedBytes > 0 ? meridianPct : 0);
    const barOther = quota > 0 ? (otherPct * (ratio / 100)) : 0;
    const billingPaused = node.interface_name === 'unavailable';
    const nicSpeedText = billingPaused ? '计费暂停' : node.nic_rate_valid && node.status === 'online'
      ? `↓ ${typeof formatRate === 'function' ? formatRate(node.current_download_bps || 0) : nodeBytes(node.current_download_bps || 0) + '/s'} · ↑ ${typeof formatRate === 'function' ? formatRate(node.current_upload_bps || 0) : nodeBytes(node.current_upload_bps || 0) + '/s'}`
      : '';
    return `<article class="fleet-row ${node.active ? 'is-active' : ''}" data-node-id="${id}">
      <div class="fleet-row-summary">
        <div class="fleet-identity"><button type="button" class="fleet-symbol fleet-symbol-button" data-action="icon" data-id="${id}" title="点击更换节点图标" aria-label="更换 ${esc(node.name)} 的图标">${node.icon_url ? `<img class="fleet-symbol-img" src="${esc(node.icon_url)}" alt="${esc(node.icon_name || node.name)}" loading="lazy" decoding="async" referrerpolicy="no-referrer">` : '<svg viewBox="0 0 24 24" aria-hidden="true"><rect x="4" y="3" width="16" height="7" rx="2"/><rect x="4" y="14" width="16" height="7" rx="2"/><path d="M8 6.5h.01M8 17.5h.01M12 6.5h4M12 17.5h4"/></svg>'}</button><div><h3>${esc(node.name)}${node.active ? '<span class="fleet-active-label">当前出口</span>' : ''}</h3><p class="console-mono">${esc(nodeAddressLabel(node))}${nicSpeedText ? ` · ${esc(nicSpeedText)}` : ''}</p></div></div>
        <span class="console-status is-${state.kind}">${esc(state.label)}</span>
        <div class="fleet-usage"><div><strong>${nodeBytes(node.traffic_used)}</strong><span>${quota > 0 ? ` / ${nodeBytes(quota)}` : ' / 不限'}</span></div>${quota > 0 ? `<div class="fleet-usage-track ${node.depleted ? 'is-depleted' : ''}" role="meter" aria-label="${esc(node.name)}流量额度" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(ratio)}"><i style="width:${ratio.toFixed(2)}%"></i></div>` : '<small>未设上限</small>'}</div>
        <button type="button" class="console-button fleet-detail-button" data-action="details" data-id="${id}" aria-expanded="${open}" aria-controls="node-detail-${id}">详情<span aria-hidden="true">${open ? '−' : '+'}</span></button>
      </div>
      <div class="fleet-row-details" id="node-detail-${id}" ${open ? '' : 'hidden'}>
        ${node.depleted ? '<p class="fleet-warning">已超出流量上限，不再参与调度。提高上限、清除上限或改回每月重置日即可恢复。</p>' : ''}
        <div class="fleet-nic-attribution">
          <div class="fleet-nic-attribution-head">
            <span class="console-nic-breakdown">
              <span><i class="is-meridian"></i>Meridian ${nodeBytes(meridianBytes)}</span>
              <span><i class="is-other"></i>其他 ${nodeBytes(otherBytes)}</span>
            </span>
            <span class="console-mono fleet-nic-rxtx">RX ${nodeBytes(node.period_rx_bytes || 0)} · TX ${nodeBytes(node.period_tx_bytes || 0)}</span>
          </div>
          <div class="console-nic-split-track" role="img" aria-label="Meridian 占比 ${meridianPct.toFixed(1)}%，其他业务占比 ${otherPct.toFixed(1)}%">
            <i class="is-meridian" style="width:${barMeridian.toFixed(2)}%"></i>
            ${barOther > 0 ? `<i class="is-other" style="width:${barOther.toFixed(2)}%"></i>` : ''}
          </div>
        </div>
        <dl class="fleet-detail-grid"><div><dt>IPv4 / IPv6</dt><dd class="console-mono">${esc(node.address_v4 || '—')}<br>${esc(node.address_v6 || '—')}</dd></div><div><dt>入口与版本</dt><dd>HTTPS :${Number(node.port)}<small class="node-agent-version">Agent ${esc(node.agent_version || '未上报')}</small></dd></div><div><dt>流量周期</dt><dd>${esc(reset)}<small>${esc(nodeBillingModeLabel(node.billing_mode))} · 优先级 ${Number(node.priority || 0)}</small></dd></div><div><dt>最近心跳与网卡</dt><dd>${node.last_seen_at_ms ? esc(meridianFormatDateTime(node.last_seen_at_ms)) : '等待 Agent 上报'}<small>${esc(nodeBillingInterfaceLabel(node))}${nicSpeedText && !billingPaused ? ` · ${esc(nicSpeedText)}` : ''}</small></dd></div></dl>
        ${['enrollment', 'report'].includes(node.address_source) || ['enrollment', 'report'].includes(node.address_v6_source) ? '<p class="fleet-warning">地址由 Agent 自动发现，请核对后再用于 DNS 发布。</p>' : ''}
        ${uninstallPending ? '<p class="fleet-warning">主控已停止为此节点调度并清理 DNS，正在等待 Agent 回传卸载完成。节点离线时会保留此状态；若主机已无法恢复，可强制移除面板记录，Agent 上的文件需手动清理。</p>' : (deletionPending ? '<p class="fleet-warning">主控已将此节点移出调度，站点或 DNS 清理尚未完成。可以重试完整删除流程，或先重试清理再强制移除面板记录。</p>' : '')}
        <p class="fleet-config-state ${applyError || listenerError ? 'is-error' : ''}">${esc(configState)}</p>
        <div class="fleet-row-actions">${uninstallPending ? `<button type="button" class="console-button is-danger" data-action="force-delete" data-id="${id}"${disabledAttr}>强制移除面板记录</button>` : (deletionPending ? `<button type="button" class="console-button" data-action="delete" data-id="${id}"${disabledAttr}>重试清理并卸载</button><button type="button" class="console-button is-danger" data-action="force-delete" data-id="${id}"${disabledAttr}>清理后强制移除</button>` : `<button type="button" class="console-button" data-action="edit" data-id="${id}"${disabledAttr}>编辑节点</button><button type="button" class="console-button" data-action="enroll" data-id="${id}"${disabledAttr}>重新生成脚本</button><button type="button" class="console-button is-danger" data-action="delete" data-id="${id}"${disabledAttr}>删除节点并卸载 Agent</button>`)}</div>
      </div>
    </article>`;
  }).join('');
  bindNodeIconImageFallbacks(container);
}

function renderScheduler() {
  const scheduler = nodesSnapshot.scheduler || {};
  const view = nodeSchedulerDraft || scheduler;
  const auto = document.getElementById('node-mode-auto');
  const manual = document.getElementById('node-mode-manual');
  if (!auto || !manual) return;
  auto.checked = view.mode !== 'manual';
  manual.checked = view.mode === 'manual';
  auto.disabled = nodeSchedulerSaving;
  manual.disabled = nodeSchedulerSaving;
  const choices = document.getElementById('node-manual-choices');
  choices.innerHTML = (nodesSnapshot.nodes || []).length ? nodesSnapshot.nodes.map(node => `<label class="fleet-node-choice"><input type="radio" name="manual-node" value="${Number(node.id)}" ${Number(view.manual_node_id) === Number(node.id) ? 'checked' : ''} ${nodeSchedulerSaving ? 'disabled' : ''}><span>${esc(node.name)}</span><small>${esc(nodeAvailability(node).label)}</small></label>`).join('') : '<span class="console-muted">请先添加节点</span>';
  choices.hidden = !manual.checked;
  const save = document.getElementById('node-save-scheduler');
  if (save) {
    save.disabled = nodeSchedulerSaving || !nodeSchedulerDraft;
    save.textContent = nodeSchedulerSaving ? '保存中…' : '保存策略';
  }
  const note = document.getElementById('node-scheduler-state');
  if (note) note.textContent = nodeSchedulerDraft ? '策略有未保存的修改' : (scheduler.mode === 'manual' ? '固定使用选定节点' : '按健康状态、额度与优先级自动选择');
}

function captureNodeSchedulerDraft() {
  const manual = document.getElementById('node-mode-manual');
  if (!manual) return;
  const saved = nodesSnapshot.scheduler || {};
  const selected = typeof document.querySelector === 'function' ? document.querySelector('input[name="manual-node"]:checked') : null;
  let manualNodeID = 0;
  if (manual.checked) {
    manualNodeID = selected ? Number(selected.value || 0) : Number((nodeSchedulerDraft && nodeSchedulerDraft.manual_node_id) || saved.manual_node_id || 0);
  }
  const draft = { mode: manual.checked ? 'manual' : 'auto', manual_node_id: manualNodeID };
  nodeSchedulerDraft = draft.mode === (saved.mode || 'auto') && draft.manual_node_id === Number(saved.manual_node_id || 0) ? null : draft;
}

function nodesSnapshotRenderSignature(snapshot, siteSchedules) {
  const sites = Array.isArray(siteSchedules && siteSchedules.sites) ? siteSchedules.sites : [];
  const hasPendingTimer = sites.some(site => Number(site && site.config_pending_since_ms || 0) > 0 && !String(site && site.last_error || '').trim());
  return JSON.stringify([
    snapshot,
    siteSchedules,
    hasPendingTimer ? Math.floor(Date.now() / 15000) : 0,
    nodeSchedulerDraft,
    nodeSchedulerSaving,
    [...nodeActionPending.values()],
    [...siteScheduleDrafts.entries()],
    [...siteScheduleSaving.values()],
  ]);
}

function nodesEditorActive() {
  return nodesActiveTab === 'routes' ? siteScheduleOpen.size > 0 : Boolean(nodeSchedulerDraft || nodeSchedulerSaving);
}

function nodesPollingPaused() {
  return nodesEditorActive() || (typeof meridianPollingPaused === 'function' && meridianPollingPaused());
}

async function loadNodes(force = false, options = {}) {
  const background = options && options.background === true;
  if (background && nodesPollingPaused()) return;
  if (!background) {
    nodesRefreshFailures = 0;
    nodesBackoffUntilMS = 0;
  }
  if (nodesLoadPromise) {
    await nodesLoadPromise;
    if (force && Router.current === 'nodes') return loadNodes();
    return;
  }
  captureSiteScheduleDrafts();
  const generation = nodesPageGeneration;
  const mutation = nodesMutationVersion;
  const fetchOpts = background ? { priority: 'low' } : undefined;
  const load = (async () => {
   try {
    const [snapshot, siteSchedules] = await Promise.all([API.getNodes(fetchOpts), API.getSiteNodeSchedules(fetchOpts)]);
    if (!snapshot || !siteSchedules || Router.current !== 'nodes' || generation !== nodesPageGeneration || mutation !== nodesMutationVersion) return;
    if (background && nodesPollingPaused()) return;
    nodesRefreshFailures = 0;
    nodesBackoffUntilMS = 0;
    nodesSnapshot = snapshot;
    siteSchedulesSnapshot = siteSchedules;
    const signature = nodesSnapshotRenderSignature(snapshot, siteSchedules);
    if (!background || signature !== nodesRenderedSignature) {
      const focus = captureNodesFocus();
      renderScheduler();
      renderNodeCards();
      renderSiteSchedules();
      renderNodesOverview();
      restoreNodesFocus(focus);
      nodesRenderedSignature = signature;
    }
    const state = document.getElementById('nodes-load-state');
    if (state) { state.textContent = '每 5 秒更新'; state.classList.remove('is-error'); }
  } catch (error) {
    if (Router.current === 'nodes' && generation === nodesPageGeneration) {
      if (background) {
        nodesRefreshFailures += 1;
        const delay = typeof meridianBackoffDelay === 'function'
          ? meridianBackoffDelay(5000, nodesRefreshFailures, 30000)
          : Math.min(30000, 5000 * Math.pow(2, Math.min(nodesRefreshFailures, 4)));
        nodesBackoffUntilMS = Date.now() + delay;
      }
      const state = document.getElementById('nodes-load-state');
      if (state) { state.textContent = background ? '自动刷新异常，稍后重试' : (error.message || '更新失败，请重试'); state.classList.add('is-error'); }
    }
   }
  })();
  nodesLoadPromise = load;
  try { return await load; }
  finally {
    if (nodesLoadPromise === load) nodesLoadPromise = null;
  }
}

function focusFleetModal(preferredID) {
  const modal = document.getElementById('modal');
  if (!modal) return;
  const focusable = () => Array.from(modal.querySelectorAll('button, a[href], input, select, textarea, [tabindex]'))
    .filter(element => !element.disabled && element.tabIndex >= 0 && element.getClientRects().length > 0 && getComputedStyle(element).visibility !== 'hidden');
  // Assign rather than accumulating listeners as the form becomes an install
  // dialog. Other page dialogs retain their own keyboard behavior.
  modal.onkeydown = event => {
    if (event.key !== 'Tab' || !modal.classList.contains('fleet-modal')) return;
    const elements = focusable();
    const first = elements[0];
    const last = elements[elements.length - 1];
    if (!first) {
      event.preventDefault();
      modal.tabIndex = -1;
      modal.focus();
    } else if (!modal.contains(document.activeElement) || event.shiftKey && document.activeElement === first || !event.shiftKey && document.activeElement === last) {
      event.preventDefault();
      (event.shiftKey ? last : first).focus();
    }
  };
  const preferred = document.getElementById(preferredID);
  const target = preferred && modal.contains(preferred) ? preferred : focusable()[0];
  if (target) target.focus({ preventScroll: true });
}

function showNodeInstallCommand(command, intent) {
  const modalIntent = intent || beginModalIntent('nodes');
  if (!isModalIntentCurrent(modalIntent)) return;
  if (!command) {
    Toast.error('安装命令生成失败，请重新注册节点');
    return;
  }
  document.getElementById('modal-title').textContent = 'Agent 一键安装';
  document.getElementById('modal-body').innerHTML = '<p class="node-script-note">在 Linux amd64 或 arm64 节点上，以 root 用户执行下面这条命令。</p><label class="node-install-command-label" for="node-install-command">一键安装命令</label><textarea class="node-script" id="node-install-command" readonly spellcheck="false"></textarea><p class="node-script-note">命令包含一次性注册令牌，有效期 24 小时。</p>';
  document.getElementById('node-install-command').value = command;
  document.getElementById('modal-footer').innerHTML = '<button type="button" class="console-button" id="node-copy-command">复制一键命令</button><button type="button" class="console-button is-primary" id="node-close-script">完成</button>';
  openModal({ closeOnBackdrop: false, modalClass: 'fleet-modal', intent: modalIntent });
  focusFleetModal('node-install-command');
  const copy = async (value, message) => {
    try { await navigator.clipboard.writeText(value); Toast.success(message); }
    catch (_) { Toast.error('复制失败，请从文本框手动复制'); }
  };
  document.getElementById('node-copy-command').onclick = () => copy(command, '一键命令已复制');
  document.getElementById('node-close-script').onclick = closeModal;
}

function nodeIconControls() {
  return '<div class="node-icon-field"><div class="node-icon-preview" id="node-icon-preview"></div><div class="node-icon-meta"><strong id="node-icon-label">默认服务器图标</strong><div class="node-icon-actions"><button type="button" class="console-button" id="node-icon-choose">选择图标</button><button type="button" class="console-button" id="node-icon-upload">上传图标</button><button type="button" class="console-button" id="node-icon-clear" hidden>清除</button><input id="node-icon-file" type="file" accept="image/png,image/jpeg,image/webp" hidden></div></div></div><div class="node-icon-picker" id="node-icon-picker" hidden><input class="form-input" id="node-icon-search" placeholder="搜索 422 家服务商（名称或域名）..."><div class="node-icon-grid" id="node-icon-grid"></div><div class="node-icon-custom"><input class="form-input" id="node-icon-custom-url" type="url" placeholder="自定义 HTTPS 地址"><button type="button" class="console-button" id="node-icon-apply-url">应用</button></div></div>';
}

function loadNodeProviderLogos() {
  if (nodeProviderLogoCatalog) return Promise.resolve(nodeProviderLogoCatalog);
  if (!nodeProviderLogoCatalogPromise) {
    nodeProviderLogoCatalogPromise = API.searchProviderLogos().then(result => {
      if (!Array.isArray(result?.providers)) throw new Error('图标目录不可用');
      nodeProviderLogoCatalog = result.providers;
      return nodeProviderLogoCatalog;
    }).finally(() => { nodeProviderLogoCatalogPromise = null; });
  }
  return nodeProviderLogoCatalogPromise;
}

function bindProviderLogoGrid(grid, search, intent, selectedURL, choose) {
  const current = () => grid.isConnected !== false && isModalIntentCurrent(intent);
  const draw = () => {
    if (!current() || !nodeProviderLogoCatalog) return;
    const q = search.value.trim().toLowerCase();
    const items = nodeProviderLogoCatalog.filter(item =>
      item.name.toLowerCase().includes(q) || (item.domain || '').toLowerCase().includes(q));
    if (!items.length) {
      grid.innerHTML = '<span class="console-muted" role="status">未找到匹配的服务商图标</span>';
      return;
    }
    const active = selectedURL();
    grid.innerHTML = items.map(item => {
      const selected = !!active && item.url === active;
      return `<button type="button" class="node-icon-option${selected ? ' is-selected' : ''}" aria-pressed="${selected}" data-url="${esc(item.url)}" data-name="${esc(item.name)}"><img src="${esc(item.url)}" alt="" loading="lazy"><span>${esc(item.name)}</span></button>`;
    }).join('');
    grid.querySelectorAll('button').forEach(btn => {
      btn.addEventListener('click', () => choose(btn.dataset.name || '', btn.dataset.url || ''));
    });
  };
  const load = async () => {
    grid.innerHTML = '<span class="console-muted" role="status">正在加载服务商图标…</span>';
    try {
      await loadNodeProviderLogos();
    } catch {
      if (!current()) return;
      grid.innerHTML = '<span class="console-muted" role="status">图标目录加载失败</span><button type="button" class="console-button">重新加载</button>';
      grid.querySelector?.('button')?.addEventListener('click', load);
      return;
    }
    draw();
  };
  search.addEventListener('input', draw);
  return load;
}

function bindNodeIconControls(node, modalIntent) {
  const state = { name: String(node?.icon_name || ''), url: String(node?.icon_url || ''), uploading: false };
  const preview = document.getElementById('node-icon-preview');
  const label = document.getElementById('node-icon-label');
  const clear = document.getElementById('node-icon-clear');
  const picker = document.getElementById('node-icon-picker');
  const grid = document.getElementById('node-icon-grid');
  const syncSelected = () => {
    if (!grid || typeof grid.querySelectorAll !== 'function') return;
    grid.querySelectorAll('.node-icon-option').forEach(button => {
      const selected = !!state.url && button.dataset.url === state.url;
      button.classList.toggle('is-selected', selected);
      button.setAttribute('aria-pressed', String(selected));
    });
  };
  const select = (name, url) => {
    if (!isModalIntentCurrent(modalIntent)) return;
    state.name = name;
    state.url = url;
    preview.innerHTML = url ? `<img src="${esc(url)}" alt="" referrerpolicy="no-referrer">` : defaultNodeServerIconMarkup();
    label.textContent = name || (url ? '自定义图标' : '默认服务器图标');
    clear.hidden = !url;
    const image = preview.querySelector?.('img');
    image?.addEventListener('error', () => {
      if (image.isConnected) preview.innerHTML = defaultNodeServerIconMarkup();
    });
    syncSelected();
  };
  const load = bindProviderLogoGrid(grid, document.getElementById('node-icon-search'), modalIntent, () => state.url, select);
  document.getElementById('node-icon-choose').addEventListener('click', () => {
    picker.hidden = !picker.hidden;
    if (!picker.hidden) void load();
  });
  document.getElementById('node-icon-apply-url').addEventListener('click', () => {
    const value = document.getElementById('node-icon-custom-url').value.trim();
    if (value) select('', value);
  });
  clear.addEventListener('click', () => select('', ''));
  const fileInput = document.getElementById('node-icon-file');
  const upload = document.getElementById('node-icon-upload');
  upload.addEventListener('click', () => fileInput.click());
  fileInput.addEventListener('change', async () => {
    const file = fileInput.files?.[0];
    if (!file || state.uploading) return;
    state.uploading = upload.disabled = true;
    upload.textContent = '上传中…';
    const previous = state.url;
    try {
      const result = await API.uploadNodeIcon(file);
      if (result?.url && previous === state.url) select(result.name || '', result.url);
    } catch (error) {
      if (isModalIntentCurrent(modalIntent)) Toast.error(error.message || '上传失败');
    } finally {
      fileInput.value = '';
      state.uploading = upload.disabled = false;
      upload.textContent = '上传图标';
    }
  });
  select(state.name, state.url);
  return state;
}

function openProviderIconQuickModal({ title, iconName, iconURL, intentOwner = 'nodes', onSave }) {
  const modalIntent = beginModalIntent(intentOwner);
  let saving = false;
  const currentURL = String(iconURL || '');
  const currentName = String(iconName || '');

  document.getElementById('modal-title').textContent = title || '更换图标';
  document.getElementById('modal-body').innerHTML = `<div class="node-icon-quick-body">
    <div class="node-icon-field node-icon-quick-head">
      <div class="node-icon-preview" id="node-quick-icon-preview"></div>
      <div class="node-icon-meta">
        <strong id="node-quick-icon-label">默认服务器图标</strong>
        <div class="node-icon-actions">
          <button type="button" class="console-button" id="node-quick-icon-upload">上传本地图标</button>
          <button type="button" class="console-button" id="node-quick-icon-clear" ${currentURL ? '' : 'hidden'}>恢复默认</button>
          <input id="node-quick-icon-file" type="file" accept="image/png,image/jpeg,image/webp" hidden>
        </div>
      </div>
    </div>
    <div class="node-icon-picker node-icon-quick-picker">
      <input class="form-input" id="node-quick-icon-search" placeholder="搜索 422 家服务商（名称或域名，点击即生效）..." autocomplete="off">
      <div class="node-icon-grid node-icon-quick-grid" id="node-quick-icon-grid"><span class="console-muted">正在加载服务商图标…</span></div>
      <div class="node-icon-custom">
        <input class="form-input" id="node-quick-icon-custom-url" type="url" placeholder="或粘贴自定义 HTTPS 图标地址" value="${currentURL.startsWith('https://') ? esc(currentURL) : ''}">
        <button type="button" class="console-button is-primary" id="node-quick-icon-apply-url">应用</button>
      </div>
    </div>
  </div>`;
  document.getElementById('modal-footer').innerHTML = '<button type="button" class="console-button" id="node-quick-icon-close">关闭</button>';
  openModal({ closeOnBackdrop: true, modalClass: 'node-icon-quick-modal', intent: modalIntent });

  const preview = document.getElementById('node-quick-icon-preview');
  const label = document.getElementById('node-quick-icon-label');
  const clearBtn = document.getElementById('node-quick-icon-clear');
  const grid = document.getElementById('node-quick-icon-grid');
  const searchInput = document.getElementById('node-quick-icon-search');
  const fileInput = document.getElementById('node-quick-icon-file');

  const renderPreview = () => {
    preview.innerHTML = currentURL ? `<img src="${esc(currentURL)}" alt="" referrerpolicy="no-referrer">` : defaultNodeServerIconMarkup();
    label.textContent = currentName || (currentURL ? '自定义图标' : '默认服务器图标');
    clearBtn.hidden = !currentURL;
    const img = preview.querySelector?.('img');
    img?.addEventListener('error', () => { preview.innerHTML = defaultNodeServerIconMarkup(); });
  };

  const upload = document.getElementById('node-quick-icon-upload');
  const applyIcon = async (nextName, nextURL, file) => {
    if (saving || typeof onSave !== 'function' || !isModalIntentCurrent(modalIntent)) return;
    saving = true;
    upload.disabled = true;
    label.textContent = file ? '正在上传图标…' : '正在保存图标…';
    try {
      if (file) {
        const uploaded = await API.uploadNodeIcon(file);
        if (!uploaded?.url || !isModalIntentCurrent(modalIntent)) return;
        nextName = uploaded.name || '';
        nextURL = uploaded.url;
        label.textContent = '正在保存图标…';
      }
      const ok = await onSave(nextName, nextURL, modalIntent);
      if (ok !== false && isModalIntentCurrent(modalIntent)) closeModal({ intent: modalIntent });
    } catch (error) {
      if (isModalIntentCurrent(modalIntent)) Toast.error(error?.message || '更新图标失败');
    } finally {
      saving = false;
      if (isModalIntentCurrent(modalIntent)) {
        upload.disabled = false;
        renderPreview();
      }
    }
  };

  renderPreview();
  document.getElementById('node-quick-icon-close').onclick = () => closeModal({ intent: modalIntent });
  clearBtn.addEventListener('click', () => applyIcon('', ''));
  upload.addEventListener('click', () => fileInput.click());
  fileInput.addEventListener('change', async () => {
    const file = fileInput.files?.[0];
    if (!file || saving) return;
    fileInput.value = '';
    await applyIcon('', '', file);
  });
  document.getElementById('node-quick-icon-apply-url').addEventListener('click', () => {
    const value = document.getElementById('node-quick-icon-custom-url').value.trim();
    if (!value) return Toast.error('请输入 HTTPS 图标地址');
    applyIcon('', value);
  });
  const load = bindProviderLogoGrid(grid, searchInput, modalIntent, () => currentURL, applyIcon);
  void load();
  focusFleetModal('node-quick-icon-search');
}

function openNodeIconModal(node) {
  if (!node) return;
  const nodeID = Number(node.id);
  openProviderIconQuickModal({
    title: `更换节点图标 · ${node.name || ''}`,
    iconName: node.icon_name || '',
    iconURL: node.icon_url || '',
    intentOwner: 'nodes',
    onSave: async (nextName, nextURL, intent) => {
      const generation = nodesPageGeneration;
      nodesMutationVersion++;
      const updated = await API.updateNodeIcon(nodeID, nextName, nextURL);
      if (!updated) return false;
      nodesMutationVersion++;
      if (generation !== nodesPageGeneration || !isModalIntentCurrent(intent)) return false;
      const list = nodesSnapshot.nodes || [];
      const idx = list.findIndex(item => Number(item.id) === nodeID);
      if (idx >= 0) list[idx] = { ...list[idx], icon_name: updated.icon_name || '', icon_url: updated.icon_url || '' };
      renderNodeCards();
      Toast.success(updated.icon_url ? '节点图标已更新' : '已恢复默认节点图标');
      return true;
    },
  });
}

function defaultNodeServerIconMarkup() { return '<svg viewBox="0 0 24 24" aria-hidden="true"><rect x="4" y="3" width="16" height="7" rx="2"></rect><rect x="4" y="14" width="16" height="7" rx="2"></rect><path d="M8 6.5h.01M8 17.5h.01M12 6.5h4M12 17.5h4"></path></svg>'; }
function bindNodeIconImageFallbacks(root = document) {
  if (!root || typeof root.querySelectorAll !== 'function') return;
  root.querySelectorAll('.fleet-symbol-img,.console-nic-node-icon').forEach(image => {
    image.addEventListener('error', () => {
      // A dashboard image can share its parent with the name and NIC status.
      if (image.parentElement) image.outerHTML = defaultNodeServerIconMarkup();
    });
  });
}

function openNodeForm(node) {
  const modalIntent = beginModalIntent('nodes');
  const editing = !!node;
  const calibrationPaused = node?.status === 'offline' && Number(node.enrolled_at_ms) > 0 && Number(node.last_seen_at_ms) > 0;
  const calibrationHint = calibrationPaused ? '节点已离线，请等待 Agent 恢复上报后再校准已用量。' : '商家使用十进制 GB 时，请先除以 1.073741824，换算成 GiB。';
  const quotaBytes = Number(node?.traffic_quota || 0);
  const offsetBytes = Number(node?.traffic_manual_offset_bytes || 0);
  const initialCycleStart = node?.cycle_started_at_ms;
  const initialQuota = String(quotaBytes / 1073741824);
  const initialOffset = String(offsetBytes / 1073741824);
  const initialDNSPublish = node ? (node.dns_publish || 'auto') : 'auto';
  const initialAddressV4 = reportedNodeAddress(node, 'v4');
  const initialAddressV6 = reportedNodeAddress(node, 'v6');
  const initialBillingIfaces = Array.isArray(node?.billing_interfaces) ? node.billing_interfaces.filter(Boolean) : [];
  const reportedIfaces = Array.isArray(node?.network_interfaces) ? node.network_interfaces : [];
  const ifaceCandidates = Array.from(new Set([...reportedIfaces.map(i => i.name).filter(Boolean), ...initialBillingIfaces])).sort();
  const ifaceChecksHTML = ifaceCandidates.length
    ? `<div class="nic-iface-chips" id="node-billing-iface-list">${ifaceCandidates.map(name => {
      const checked = initialBillingIfaces.includes(name) ? ' checked' : '';
      return `<label class="nic-iface-chip"><input type="checkbox" name="node-billing-iface" value="${esc(name)}"${checked}><span class="console-mono">${esc(name)}</span></label>`;
    }).join('')}</div>`
    : '<div class="form-help">节点上线后自动列出可选物理网卡，也可在下方手动填写。</div>';
  document.getElementById('modal-title').textContent = editing ? '编辑节点' : '创建节点';
  document.getElementById('modal-body').innerHTML = `<form id="node-form" class="fleet-form">
    <fieldset><legend>节点信息</legend><div class="fleet-form-grid"><label>节点名称<input class="form-input" id="node-name" maxlength="64" required value="${esc(node ? node.name : '')}"></label><label>端口<input class="form-input" id="node-port" type="number" min="1" max="65535" value="${node && node.port ? node.port : (location.port || 443)}"></label></div>
    <div class="fleet-form-grid"><label>IPv4 地址<input class="form-input" id="node-address-v4" value="${esc(initialAddressV4)}" placeholder="Agent 上报后自动填写"></label><label>IPv6 地址<input class="form-input" id="node-address-v6" value="${esc(initialAddressV6)}" placeholder="Agent 上报后自动填写"></label></div>
    <label>DNS 发布<select class="form-input" id="node-dns-publish"><option value="auto">自动（发布可用地址族）</option><option value="v4">仅 IPv4</option><option value="v6">仅 IPv6</option></select></label>
    <div class="form-help" id="node-dns-preview" role="status" aria-live="polite"></div>
    ${nodeIconControls()}
    <div class="form-help">Agent 仅提供 TLS/HTTPS，所有调度站点共用此端口并按域名区分。</div>
    ${editing ? '<label class="fleet-form-check"><input id="node-enabled" type="checkbox" checked> 启用节点</label>' : '<label>控制器地址<input class="form-input" id="node-controller" type="url" required></label>'}
    </fieldset>
    <fieldset><legend>流量额度与网卡</legend><div class="fleet-form-grid"><label>流量上限（GiB，0 不限）<input class="form-input" id="node-quota" type="number" min="0" step="any" value="${initialQuota}"></label><label>计费方式<select class="form-input" id="node-billing"><option value="outbound">单向出站 (TX)</option><option value="bidirectional">双向 (RX+TX)</option><option value="inbound">单向入站 (RX)</option><option value="max">取大 max(RX,TX)</option></select></label></div>
    <div class="fleet-nic-selector"><label>计费网卡<select class="form-input" id="node-billing-iface-mode"><option value="auto">自动识别物理网卡</option><option value="manual">手动指定网卡</option></select></label>
    <div id="node-billing-iface-manual" class="fleet-nic-manual-box" ${initialBillingIfaces.length ? '' : 'hidden'}>${ifaceChecksHTML}<label>补充网卡名（可选）<input class="form-input console-mono" id="node-billing-iface-custom" maxlength="128" autocomplete="off" spellcheck="false" placeholder="逗号分隔，如 eth0,eth1" value=""></label></div></div></fieldset>
    <details><summary>重置周期与账单校准</summary><div>
      <div class="fleet-form-grid"><label>重置日（0 不重置）<input class="form-input" id="node-reset" type="number" required min="0" max="31" value="${node?.reset_day ?? 1}"></label><label>节点优先级<input class="form-input" id="node-priority" type="number" min="0" max="1000" value="${node ? node.priority : 100}"></label></div>
      <div class="form-help">更改重置日会清零本期收发和代理累计。切换计费网卡不中断连接。</div>
      <div class="fleet-form-grid"><label>已用量校准（GiB）<input class="form-input" id="node-calibrate-used" type="number" min="0" step="any" aria-describedby="node-calibration-hint" placeholder="当前 ${(Number(node?.traffic_used || 0) / 1073741824).toFixed(2)}"${calibrationPaused ? ' disabled' : ''}></label>${editing ? `<label>手动偏移（GiB）<input class="form-input" id="node-offset" type="number" step="any" value="${initialOffset}"></label>` : ''}</div>
      <div id="node-calibration-hint" class="form-help">${calibrationHint}</div>
      <label>兼容地址<input class="form-input" id="node-address" maxlength="255" value="${esc(node ? node.address : '')}" placeholder="可留空"></label>
      <div class="form-help">Agent 仅补全空白地址，不覆盖手动填写值。</div>
    </div></details>
  </form>`;
  document.getElementById('node-billing').value = node ? node.billing_mode : 'outbound';
  document.getElementById('node-dns-publish').value = initialDNSPublish;
  const ifaceModeSelect = document.getElementById('node-billing-iface-mode');
  const ifaceManualBox = document.getElementById('node-billing-iface-manual');
  if (ifaceModeSelect) {
    ifaceModeSelect.value = initialBillingIfaces.length ? 'manual' : 'auto';
    ifaceModeSelect.onchange = () => {
      if (ifaceManualBox) ifaceManualBox.hidden = ifaceModeSelect.value !== 'manual';
    };
  }
  const refreshDNSPreview = () => {
    const v4 = document.getElementById('node-address-v4').value.trim();
    const v6 = document.getElementById('node-address-v6').value.trim();
    const mode = document.getElementById('node-dns-publish').value;
    const records = [];
    if (v4 && mode !== 'v6') records.push(`A → ${v4}`);
    if (v6 && mode !== 'v4') records.push(`AAAA → ${v6}`);
    const preview = document.getElementById('node-dns-preview');
    if (records.length) preview.textContent = `将发布：${records.join('；')}`;
    else if (mode === 'v4') preview.textContent = '已选择仅 IPv4；保存后等待 Agent 上报 IPv4 地址，再发布 A 记录并启用 IPv4 监听。';
    else if (mode === 'v6') preview.textContent = '已选择仅 IPv6；保存后等待 Agent 上报 IPv6 地址，再发布 AAAA 记录并启用 IPv6 监听。';
    else preview.textContent = '等待 Agent 上报地址；上报前暂不启用监听，上报后按可用地址族发布。';
    preview.classList.toggle('is-error', false);
    return true;
  };
  const touchedAddresses = { v4: false, v6: false, legacy: false };
  const initialLegacyAddress = String(node ? (node.address || '') : '').trim();
  const v4Input = document.getElementById('node-address-v4');
  const v6Input = document.getElementById('node-address-v6');
  const legacyAddressInput = document.getElementById('node-address');
  v4Input.addEventListener('input', () => { touchedAddresses.v4 = true; refreshDNSPreview(); });
  v6Input.addEventListener('input', () => { touchedAddresses.v6 = true; refreshDNSPreview(); });
  if (legacyAddressInput) legacyAddressInput.addEventListener('input', () => { touchedAddresses.legacy = true; });
  const dnsPublish = document.getElementById('node-dns-publish');
  const fillReportedAddresses = () => {
    const mode = dnsPublish.value;
    if (mode !== 'v6' && !touchedAddresses.v4) {
      if (!v4Input.value.trim()) v4Input.value = reportedNodeAddress(node, 'v4');
    }
    if (mode !== 'v4' && !touchedAddresses.v6) {
      if (!v6Input.value.trim()) v6Input.value = reportedNodeAddress(node, 'v6');
    }
  };
  const updateDNSPublish = () => {
    fillReportedAddresses();
    refreshDNSPreview();
  };
  dnsPublish.addEventListener('input', updateDNSPublish);
  dnsPublish.addEventListener('change', updateDNSPublish);
  refreshDNSPreview();
  if (editing) document.getElementById('node-enabled').checked = node.enabled;
  else document.getElementById('node-controller').value = location.origin;
  document.getElementById('modal-footer').innerHTML = '<button type="button" class="console-button" id="node-form-cancel">取消</button><button type="submit" form="node-form" class="console-button is-primary" id="node-form-save">保存节点</button>';
  openModal({ closeOnBackdrop: false, modalClass: 'fleet-modal', intent: modalIntent });
  const iconSelection = bindNodeIconControls(node, modalIntent);
  focusFleetModal('node-name');
  document.getElementById('node-form-cancel').onclick = closeModal;
  let saving = false;
  document.getElementById('node-form').onsubmit = async event => {
    event.preventDefault();
    if (saving || iconSelection.uploading) return;
    refreshDNSPreview();
    const nextV4 = v4Input.value.trim();
    const nextV6 = v6Input.value.trim();
    let nextLegacy = legacyAddressInput ? legacyAddressInput.value.trim() : '';
    if (!touchedAddresses.legacy && nextLegacy) {
      if (initialAddressV4 && nextLegacy === initialAddressV4 && nextV4 !== initialAddressV4) {
        nextLegacy = nextV4;
      } else if (initialAddressV6 && nextLegacy === initialAddressV6 && nextV6 !== initialAddressV6) {
        nextLegacy = nextV6;
      } else if (initialLegacyAddress && nextLegacy === initialLegacyAddress && !nextV4 && !nextV6 && (touchedAddresses.v4 || touchedAddresses.v6)) {
        nextLegacy = '';
      }
    }
    let selectedBillingIfaces = [];
    if (document.getElementById('node-billing-iface-mode')?.value === 'manual') {
      const checked = Array.from(document.querySelectorAll('input[name="node-billing-iface"]:checked')).map(el => el.value.trim()).filter(Boolean);
      const customRaw = String(document.getElementById('node-billing-iface-custom')?.value || '').split(',').map(v => v.trim()).filter(Boolean);
      selectedBillingIfaces = Array.from(new Set([...checked, ...customRaw]));
    }
    const resetInput = document.getElementById('node-reset');
    const resetDay = Number(resetInput.value);
    if (!resetInput.value.trim() || !Number.isInteger(resetDay) || resetDay < 0 || resetDay > 31) {
      Toast.error('账单重置日必须为 0～31 之间的整数');
      resetInput.focus?.();
      return;
    }
    const quotaValue = document.getElementById('node-quota').value;
    const offsetValue = document.getElementById('node-offset')?.value;
    const quotaGiB = Number(quotaValue || 0);
    const offsetGiB = Number(offsetValue || 0);
    if (!Number.isFinite(quotaGiB) || quotaGiB < 0) {
      Toast.error('流量上限必须为非负数字');
      return;
    }
    if (!Number.isFinite(offsetGiB)) {
      Toast.error('手动偏移必须为有效数字');
      return;
    }
    const payload = {
      name: document.getElementById('node-name').value.trim(),
      address: nextLegacy,
      icon_name: iconSelection.name,
      icon_url: iconSelection.url,
      address_v4: nextV4,
      address_v6: nextV6,
      dns_publish: document.getElementById('node-dns-publish').value,
      port: Number(document.getElementById('node-port').value),
      traffic_quota: quotaValue === initialQuota ? quotaBytes : Math.round(quotaGiB * 1073741824),
      reset_day: resetDay,
      billing_mode: document.getElementById('node-billing').value,
      billing_interfaces: selectedBillingIfaces,
      priority: Number(document.getElementById('node-priority').value),
      traffic_manual_offset_bytes: offsetValue === initialOffset ? offsetBytes : Math.round(offsetGiB * 1073741824),
    };
    const calibrateInput = document.getElementById('node-calibrate-used');
    if (calibrateInput && String(calibrateInput.value || '').trim() !== '') {
      if (calibrationPaused) {
        Toast.error(calibrationHint);
        return;
      }
      const calGiB = Number(calibrateInput.value);
      if (!Number.isFinite(calGiB) || calGiB < 0) {
        Toast.error('校准已用量必须为非负数字');
        return;
      }
      payload.calibrated_used_bytes = Math.round(calGiB * 1073741824);
    }
    const generation = nodesPageGeneration;
    const button = document.getElementById('node-form-save');
    saving = true;
    nodesMutationVersion++;
    button.disabled = true;
    button.textContent = '保存中…';
    try {
      if (editing) {
        if (initialCycleStart != null) payload.expected_cycle_start_ms = initialCycleStart;
        payload.enabled = document.getElementById('node-enabled').checked;
        const result = await API.updateNode(node.id, payload);
        if (!result) return;
        nodesMutationVersion++;
        if (generation !== nodesPageGeneration || Router.current !== 'nodes') return;
        if (isModalIntentCurrent(modalIntent)) {
          closeModal({ intent: modalIntent });
          Toast.success('节点已更新');
        }
      } else {
        payload.controller_url = document.getElementById('node-controller').value.trim();
        const result = await API.createNode(payload);
        if (!result) return;
        nodesMutationVersion++;
        if (generation !== nodesPageGeneration || Router.current !== 'nodes') return;
        showNodeInstallCommand(result.install_command, modalIntent);
      }
      await loadNodes(true);
    } catch (error) { if (isModalIntentCurrent(modalIntent)) Toast.error(error.message || '保存失败'); }
    finally { saving = false; if (button.isConnected) { button.disabled = false; button.textContent = '保存节点'; } }
  };
}

async function handleNodeAction(event) {
  const button = event.target.closest('button[data-action]');
  if (!button) return;
  if (button.dataset.action === 'create') return openNodeForm(null);
  const node = nodesSnapshot.nodes.find(item => Number(item.id) === Number(button.dataset.id));
  if (!node) return;
  const id = Number(node.id);
  if (button.dataset.action === 'details') {
    if (nodeDetailOpen.has(id)) nodeDetailOpen.delete(id);
    else nodeDetailOpen.add(id);
    const details = document.getElementById(`node-detail-${id}`);
    if (details) details.hidden = !nodeDetailOpen.has(id);
    button.setAttribute('aria-expanded', String(nodeDetailOpen.has(id)));
    button.innerHTML = `详情<span aria-hidden="true">${nodeDetailOpen.has(id) ? '−' : '+'}</span>`;
    return;
  }
  if (nodeActionPending.has(id)) return;
  if (button.dataset.action === 'icon') return openNodeIconModal(node);
  if (button.dataset.action === 'edit') return openNodeForm(node);
  if (button.dataset.action === 'delete') {
    if (!confirm(`确认删除节点“${node.name}”并自动卸载 Agent？主控会先清理该节点的 DNS，再让 Linux systemd/OpenRC Agent 停服并删除自身文件。离线节点会保留为待卸载状态；不会修改 Nginx、Caddy、Xray 或其他业务。`)) return;
    const generation = nodesPageGeneration;
    const pendingSet = nodeActionPending;
    pendingSet.add(id);
    nodesMutationVersion++;
    button.disabled = true;
    try {
      const result = await API.deleteNode(node.id);
      if (!result) return;
      nodesMutationVersion++;
      if (generation !== nodesPageGeneration || Router.current !== 'nodes') return;
      if (result.uninstall_pending) {
        Toast.info(result.agent_online ? '卸载指令已发送，等待 Agent 完成并确认' : '节点离线，卸载请求已保存；Agent 恢复连接后会自动处理');
      } else {
        nodeDetailOpen.delete(Number(node.id));
        Toast.success('节点已删除');
      }
      await loadNodes(true);
    } catch (error) {
      if (generation === nodesPageGeneration && Router.current === 'nodes') Toast.error(error.message);
    } finally {
      pendingSet.delete(id);
      if (generation === nodesPageGeneration && Router.current === 'nodes') {
        if (button.isConnected !== false) button.disabled = false;
        renderNodeCards();
      }
    }
    return;
  }
  if (button.dataset.action === 'force-delete') {
    const message = node.uninstall_pending === true
      ? `“${node.name}”仍在等待 Agent 卸载。强制移除只删除主控中的节点记录，无法卸载离线主机上的 Agent。确认继续？`
      : `“${node.name}”的站点与 DNS 清理尚未完成。强制移除会先重试清理，成功后删除主控记录，但不会下发 Agent 自卸载命令。确认继续？`;
    if (!confirm(message)) return;
    const generation = nodesPageGeneration;
    const pendingSet = nodeActionPending;
    pendingSet.add(id);
    nodesMutationVersion++;
    button.disabled = true;
    try {
      const result = await API.forceDeleteNode(node.id);
      if (!result) return;
      nodesMutationVersion++;
      if (generation !== nodesPageGeneration || Router.current !== 'nodes') return;
      nodeDetailOpen.delete(Number(node.id));
      Toast.success('节点记录已强制移除；离线主机上的 Agent 仍需手动卸载');
      await loadNodes(true);
    } catch (error) {
      if (generation === nodesPageGeneration && Router.current === 'nodes') Toast.error(error.message);
    } finally {
      pendingSet.delete(id);
      if (generation === nodesPageGeneration && Router.current === 'nodes') {
        if (button.isConnected !== false) button.disabled = false;
        renderNodeCards();
      }
    }
    return;
  }
  if (button.dataset.action === 'enroll') {
    if (!confirm('这会生成新的注册脚本；当前 Agent 会继续运行，直到新 Agent 注册成功。确认继续？')) return;
    const generation = nodesPageGeneration;
    const pendingSet = nodeActionPending;
    const modalIntent = beginModalIntent('nodes');
    pendingSet.add(id);
    nodesMutationVersion++;
    button.disabled = true;
    try {
      const result = await API.refreshNodeEnrollment(node.id, location.origin);
      if (!result) return;
      nodesMutationVersion++;
      if (generation !== nodesPageGeneration || Router.current !== 'nodes') return;
      showNodeInstallCommand(result.install_command, modalIntent); await loadNodes(true);
    } catch (error) {
      if (generation === nodesPageGeneration && Router.current === 'nodes' && isModalIntentCurrent(modalIntent)) Toast.error(error.message);
    } finally {
      pendingSet.delete(id);
      if (generation === nodesPageGeneration && Router.current === 'nodes') {
        if (button.isConnected !== false) button.disabled = false;
        renderNodeCards();
      }
    }
  }
}

function nodeName(id) {
  const node = nodesSnapshot.nodes.find(item => Number(item.id) === Number(id));
  return node ? node.name : '—';
}

function captureSiteScheduleDrafts() {
  const rows = document.querySelectorAll('#node-site-list .node-site-row');
  rows.forEach(row => {
    const siteID = Number(row.dataset.siteId);
    if (!Number.isFinite(siteID) || siteID <= 0) return;
    const enabled = row.querySelector('[data-field="enabled"]')?.checked === true;
    const mode = row.querySelector('[data-field="mode"]')?.value || 'global';
    const fixedNodeID = Number(row.querySelector('[data-field="fixed-node"]')?.value || 0);
    const server = (siteSchedulesSnapshot.sites || []).find(site => Number(site.site_id) === siteID);
    if (!server || (enabled === (server.enabled === true) && mode === (server.mode || 'global') && fixedNodeID === Number(server.fixed_node_id || 0))) {
      siteScheduleDrafts.delete(siteID);
      return;
    }
    siteScheduleDrafts.set(siteID, { enabled, mode, fixed_node_id: fixedNodeID });
  });
}

function siteScheduleBadgeState(site, dirty) {
  const savedEnabled = site?.enabled === true;
  const feedback = siteScheduleFeedback(site);
  const cleanupPending = siteRouteCleanupPending(site);
  const compactStatus = dirty ? '待保存' : (cleanupPending
    ? (feedback.kind === 'error' ? '清理失败' : '撤销中')
    : ({ pending: '配置应用中', warning: '等待时间较长', error: '调度异常', ready: '已启用', disabled: site?.site_enabled === false ? '站点已停用' : '主控模式' }[feedback.kind] || '—'));
  const tone = dirty || feedback.kind === 'pending' || feedback.kind === 'warning'
    ? 'warning'
    : feedback.kind === 'error'
      ? 'error'
      : (feedback.kind === 'disabled' || !savedEnabled ? 'muted' : 'online');
  const stateLabel = dirty
    ? `${savedEnabled ? '调度已启用' : '使用主控入口'} · 待保存`
    : (feedback.kind === 'pending' || feedback.kind === 'warning' || feedback.kind === 'error'
      ? feedback.text
      : (site?.site_enabled === false ? '站点已停用' : (savedEnabled ? '调度已启用' : '使用主控入口')));
  return { feedback, cleanupPending, compactStatus, tone, stateLabel };
}

function renderSiteSchedules() {
  const container = document.getElementById('node-site-list');
  if (!container) return;
  const sites = siteSchedulesSnapshot.sites || [];
  if (!sites.length) { container.innerHTML = '<div class="console-empty fleet-empty"><h3>还没有站点路由</h3><p>先添加站点，再为需要的站点选择访问出口。</p><a class="console-button" href="#sites">管理站点</a></div>'; return; }
  container.innerHTML = '<div class="route-list-heading" aria-hidden="true"><span>站点</span><span>访问出口</span><span>调度策略</span><span>状态</span><span></span></div>' + sites.map(site => {
    const id = Number(site.site_id);
    const draft = siteScheduleDrafts.get(id);
    const view = draft ? { ...site, ...draft } : site;
    const formEnabled = view.enabled === true;
    const savedEnabled = site.enabled === true;
    const dirty = !!draft;
    const { feedback, cleanupPending, compactStatus, tone, stateLabel } = siteScheduleBadgeState(site, dirty);
    const nodeOptions = (nodesSnapshot.nodes || []).map(node => `<option value="${Number(node.id)}" ${Number(view.fixed_node_id) === Number(node.id) ? 'selected' : ''}>${esc(node.name)}</option>`).join('');
    const error = `<small class="${feedback.className}">${esc(feedback.text)}</small>`;
    const dirtyNote = dirty ? '<small class="node-site-dirty">当前修改尚未保存，保存后才会生效</small>' : '';
    const open = siteScheduleOpen.has(id);
    const saving = siteScheduleSaving.has(id);
    const appliedNodeName = esc(site.applied_node_name || nodeName(site.applied_node_id));
    const routeDestination = cleanupPending
      ? `正在撤销 · ${appliedNodeName}`
      : savedEnabled ? (site.site_enabled === false ? '站点已停用' : appliedNodeName) : '主控入口';
    const routePolicy = cleanupPending ? '清理中' : savedEnabled ? (site.mode === 'fixed' ? '固定节点' : '跟随全局') : '—';
    const routeEditorStatus = cleanupPending
      ? `原节点 ${appliedNodeName} · 正在撤销路由 · DNS ${esc(site.dns_status || 'waiting')}`
      : savedEnabled && site.site_enabled === false
        ? '站点已停用 · 节点调度偏好已保留'
        : savedEnabled
          ? `期望 ${esc(site.desired_node_name || nodeName(site.desired_node_id))} · 生效 ${appliedNodeName}${site.applied_node_port ? ` :${esc(site.applied_node_port)}` : ''} · DNS ${esc(site.dns_status || 'disabled')}`
          : site.site_enabled === false ? '站点已停用 · 节点调度未启用' : '主控模式 · 节点调度未启用';
    const siteAvatarHTML = typeof renderSiteIcon === 'function'
      ? renderSiteIcon({ name: site.site_name, icon_name: site.site_icon_name, icon_url: site.site_icon_url }, 'route-site-icon')
      : `<span class="site-icon route-site-icon" aria-hidden="true"><span class="site-icon-fallback">${esc(Array.from(String(site.site_name || '').trim())[0] || '?')}</span></span>`;
    return `<article class="node-site-row route-row" data-site-id="${id}">
      <div class="route-summary"><div class="route-identity">${siteAvatarHTML}<div class="route-identity-text"><strong>${esc(site.site_name)}</strong><span class="console-mono">${esc(site.public_host || '未配置域名')}</span></div></div><div class="route-destination"><strong>${routeDestination}</strong>${!cleanupPending && savedEnabled && site.site_enabled !== false && Number(site.desired_node_id) !== Number(site.applied_node_id) ? `<small>正在切换至 ${esc(site.desired_node_name || nodeName(site.desired_node_id))}</small>` : ''}</div><span class="route-policy">${routePolicy}</span><span class="console-status route-state is-${tone}" data-role="site-state" aria-label="${esc(stateLabel)}">${compactStatus}</span><button type="button" class="console-button route-edit-button" data-action="edit-site" aria-expanded="${open}" aria-controls="site-editor-${id}">${open ? '收起' : '调整'}</button></div>
      <div class="route-editor" id="site-editor-${id}" ${open ? '' : 'hidden'}>
        <div class="route-editor-heading"><strong>调整 ${esc(site.site_name)} 的访问出口</strong><span class="console-muted">保存后生效</span></div>
        <div class="route-editor-fields">
          <label class="route-enable"><input type="checkbox" data-field="enabled" ${formEnabled ? 'checked' : ''} ${saving ? 'disabled' : ''}> 启用节点调度</label>
          <label class="route-field">调度方式<select class="form-input" data-field="mode" ${formEnabled && !saving ? '' : 'disabled'}><option value="global" ${view.mode !== 'fixed' ? 'selected' : ''}>跟随全局调度</option><option value="fixed" ${view.mode === 'fixed' ? 'selected' : ''}>固定节点</option></select></label>
          <label class="route-field">固定节点<select class="form-input" data-field="fixed-node" ${formEnabled && view.mode === 'fixed' && !saving ? '' : 'disabled'}><option value="">选择节点</option>${nodeOptions}</select></label>
        </div>
        <div class="node-site-status"><span>${routeEditorStatus}</span>${savedEnabled && site.agent_last_request_at_ms ? `<small>最近请求 ${esc(meridianFormatDateTime(site.agent_last_request_at_ms))} · ${Number(site.agent_request_count || 0)} 次 · HTTP ${Number(site.agent_last_status || 0)}</small>` : ''}${error}${dirtyNote}</div>
        <div class="route-editor-actions"><button type="button" class="console-button" data-action="cancel-site" ${saving ? 'disabled' : ''}>取消修改</button><button type="button" class="console-button is-primary" data-action="save-site" ${saving ? 'disabled' : ''}>${saving ? '保存中…' : '保存站点设置'}</button></div>
      </div>
    </article>`;
  }).join('');
  if (typeof bindSiteIconFallbacks === 'function') bindSiteIconFallbacks(container);
}

function refreshSiteScheduleRowState(row) {
  const siteID = Number(row?.dataset?.siteId);
  if (!Number.isFinite(siteID) || siteID <= 0) return;
  const server = (siteSchedulesSnapshot.sites || []).find(site => Number(site.site_id) === siteID);
  if (!server) return;
  const draft = siteScheduleDrafts.get(siteID);
  const dirty = !!draft;
  const state = row.querySelector('[data-role="site-state"]');
  if (state) {
    const { compactStatus, tone, stateLabel } = siteScheduleBadgeState(server, dirty);
    state.className = `console-status route-state is-${tone}`;
    state.textContent = compactStatus;
    state.setAttribute('aria-label', stateLabel);
  }
  const status = row.querySelector('.node-site-status');
  if (!status) return;
  const dirtyNote = status.querySelector('.node-site-dirty');
  if (dirty && !dirtyNote) {
    status.insertAdjacentHTML('beforeend', '<small class="node-site-dirty">当前修改尚未保存，保存后才会生效</small>');
  } else if (!dirty && dirtyNote) {
    dirtyNote.remove();
  }
}

function syncSiteScheduleRow(row) {
  const enabled = row.querySelector('[data-field="enabled"]')?.checked === true;
  const mode = row.querySelector('[data-field="mode"]');
  const fixedNode = row.querySelector('[data-field="fixed-node"]');
  if (mode) mode.disabled = !enabled;
  if (fixedNode) fixedNode.disabled = !enabled || mode?.value !== 'fixed';
  captureSiteScheduleDrafts();
  refreshSiteScheduleRowState(row);
}

// Keep checkbox/select state changes just behind the pointer event. The small
// debounce prevents a fast five-second refresh or double tap from making the
// controls jump while the unsaved draft is being captured.
function queueSiteScheduleRowSync(row) {
  const siteID = Number(row?.dataset?.siteId);
  if (!Number.isFinite(siteID) || siteID <= 0) return;
  const previous = siteScheduleReactionTimers.get(siteID);
  if (previous) clearTimeout(previous);
  // Capture the edit before deferring dependent-control reactions: an in-flight
  // status response can arrive inside this debounce window.
  captureSiteScheduleDrafts();
  row.classList.add('is-schedule-pending');
  const timer = setTimeout(() => {
    siteScheduleReactionTimers.delete(siteID);
    row.classList.remove('is-schedule-pending');
    syncSiteScheduleRow(row);
  }, siteScheduleReactionDelay);
  siteScheduleReactionTimers.set(siteID, timer);
}

async function handleSiteScheduleAction(event) {
  const row = event.target.closest('.node-site-row');
  if (!row) return;
  if (event.target.matches('[data-field="enabled"]')) {
    queueSiteScheduleRowSync(row);
    return;
  }
  if (event.target.matches('[data-field="mode"]')) {
    queueSiteScheduleRowSync(row);
    return;
  }
  if (event.target.matches('[data-field="fixed-node"]')) {
    captureSiteScheduleDrafts();
    refreshSiteScheduleRowState(row);
    return;
  }
  const action = event.target.closest('button[data-action]');
  const id = Number(row.dataset.siteId);
  if (siteScheduleSaving.has(id)) return;
  if (action?.dataset.action === 'edit-site') {
    captureSiteScheduleDrafts();
    if (siteScheduleOpen.has(id)) siteScheduleOpen.delete(id); else siteScheduleOpen.add(id);
    const editor = document.getElementById(`site-editor-${id}`);
    if (editor) editor.hidden = !siteScheduleOpen.has(id);
    action.setAttribute('aria-expanded', String(siteScheduleOpen.has(id)));
    action.textContent = siteScheduleOpen.has(id) ? '收起' : '调整';
    return;
  }
  if (action?.dataset.action === 'cancel-site') {
    const reaction = siteScheduleReactionTimers.get(id);
    if (reaction) clearTimeout(reaction);
    siteScheduleReactionTimers.delete(id);
    siteScheduleDrafts.delete(id);
    siteScheduleOpen.delete(id);
    renderSiteSchedules();
    return;
  }
  const button = event.target.closest('[data-action="save-site"]');
  if (!button) return;
  if (siteScheduleSaving.has(id)) return;
  const enabled = row.querySelector('[data-field="enabled"]').checked;
  const mode = row.querySelector('[data-field="mode"]').value;
  const fixedNodeID = Number(row.querySelector('[data-field="fixed-node"]').value || 0);
  if (enabled && mode === 'fixed' && !fixedNodeID) return Toast.error('请选择固定节点');
  if (enabled && !confirm('启用后，健康检查通过时 Meridian 会为该站点创建或更新精确 DNS 记录。确认继续？')) return;
  captureSiteScheduleDrafts();
  button.disabled = true;
  const reaction = siteScheduleReactionTimers.get(id);
  if (reaction) clearTimeout(reaction);
  siteScheduleReactionTimers.delete(id);
  siteScheduleSaving.add(id);
  const savingSites = siteScheduleSaving;
  nodesMutationVersion++;
  row.querySelectorAll('[data-field]').forEach(field => { field.disabled = true; });
  const generation = nodesPageGeneration;
  try {
    const savedResult = await API.saveSiteNodeSchedule(id, { enabled, mode, fixed_node_id: fixedNodeID });
    if (!savedResult) return;
    nodesMutationVersion++;
    if (generation !== nodesPageGeneration || Router.current !== 'nodes') return;
    siteScheduleDrafts.delete(id);
    siteScheduleOpen.delete(id);
    Toast.success('站点调度已保存');
    // Do not re-capture the now-saved controls against an old server snapshot.
    const saved = (siteSchedulesSnapshot.sites || []).find(site => Number(site.site_id) === id);
    if (saved) Object.assign(saved, { enabled, mode, fixed_node_id: fixedNodeID });
    await loadNodes(true);
  } catch (error) {
    if (generation === nodesPageGeneration && Router.current === 'nodes') Toast.error(error.message || '站点调度保存失败');
  }
  finally {
    savingSites.delete(id);
    button.disabled = false;
    if (generation === nodesPageGeneration && Router.current === 'nodes') {
      const focus = captureNodesFocus();
      renderSiteSchedules();
      restoreNodesFocus(focus);
    }
  }
}

function selectNodesTab(tab, moveFocus = false) {
  nodesActiveTab = tab === 'routes' ? 'routes' : 'fleet';
  ['fleet', 'routes'].forEach(key => {
    const button = document.getElementById(`nodes-tab-${key}`);
    const panel = document.getElementById(`nodes-panel-${key}`);
    const selected = key === nodesActiveTab;
    if (button) { button.setAttribute('aria-selected', String(selected)); button.tabIndex = selected ? 0 : -1; }
    if (panel) panel.hidden = !selected;
  });
  if (moveFocus) document.getElementById(`nodes-tab-${nodesActiveTab}`)?.focus();
}

function renderNodes() {
  stopNodesRefresh();
  siteScheduleDrafts = new Map();
  siteScheduleOpen = new Set();
  siteScheduleSaving = new Set();
  nodeDetailOpen = new Set();
  nodeActionPending = new Set();
  nodeSchedulerDraft = null;
  nodeSchedulerSaving = false;
  nodesActiveTab = 'fleet';
  const page = document.getElementById('page-nodes');
  page.innerHTML = `<div class="console-page fleet-console">
    <header class="console-heading"><div><p class="console-eyebrow">流量出口</p><h1>节点调度</h1><p class="console-lead">管理边缘节点，为每个站点选择合适的访问出口。</p></div><button type="button" class="console-button is-primary" id="node-add"><span aria-hidden="true">＋</span>添加节点</button></header>
    <section class="fleet-overview" aria-label="调度概览">
      <div class="fleet-kpi-card">
        <div class="fleet-kpi-top"><span class="fleet-kpi-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M2 12h20M12 3a15.3 15.3 0 0 1 4 9 15.3 15.3 0 0 1-4 9 15.3 15.3 0 0 1-4-9 15.3 15.3 0 0 1 4-9Z"/></svg></span><span class="fleet-kpi-badge">主出口</span></div>
        <span>全局出口</span>
        <strong id="nodes-current-exit">—</strong>
        <small class="console-mono" id="nodes-current-exit-note">正在读取…</small>
      </div>
      <div class="fleet-kpi-card">
        <div class="fleet-kpi-top"><span class="fleet-kpi-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><polyline points="3 12 7 12 10 5 14 19 17 12 21 12"/></svg></span><span class="fleet-kpi-badge">健康</span></div>
        <span>在线节点</span>
        <strong id="nodes-online-summary">—</strong>
        <small>实时 Agent 心跳</small>
      </div>
      <div class="fleet-kpi-card">
        <div class="fleet-kpi-top"><span class="fleet-kpi-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><circle cx="5" cy="12" r="2"/><circle cx="19" cy="6" r="2"/><circle cx="19" cy="18" r="2"/><path d="M7 12h5M14 11l3.3-3.5M14 13l3.3 3.5"/></svg></span><span class="fleet-kpi-badge">路由</span></div>
        <span>启用调度的站点</span>
        <strong id="nodes-routes-summary">—</strong>
        <small>其余站点使用主控入口</small>
      </div>
    </section>
    <section class="fleet-policy-shell console-panel" aria-labelledby="fleet-policy-title"><div class="fleet-policy-line"><div><h2 id="fleet-policy-title">全局策略</h2><p id="node-scheduler-state">按健康状态、额度与优先级自动选择</p></div><fieldset class="fleet-policy-options"><legend class="sr-only">选择全局调度策略</legend><label><input type="radio" name="node-mode" id="node-mode-auto" value="auto" checked><span>自动择优</span></label><label><input type="radio" name="node-mode" id="node-mode-manual" value="manual"><span>固定节点</span></label></fieldset><button type="button" class="console-button" id="node-save-scheduler" disabled>保存策略</button></div><div id="node-manual-choices" class="fleet-node-choices" hidden></div></section>
    <section class="console-panel fleet-management"><div class="fleet-management-heading"><div class="fleet-tabs" role="tablist" aria-label="节点与站点管理"><button type="button" id="nodes-tab-fleet" role="tab" aria-controls="nodes-panel-fleet" aria-selected="true" tabindex="0">边缘节点<span id="nodes-fleet-count">0</span></button><button type="button" id="nodes-tab-routes" role="tab" aria-controls="nodes-panel-routes" aria-selected="false" tabindex="-1">站点路由<span id="nodes-route-count">0</span></button></div><span class="fleet-update-state" id="nodes-load-state" role="status">正在读取…</span><button type="button" class="console-button fleet-refresh" id="nodes-refresh" aria-label="刷新节点和站点路由"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M20 7v5h-5M4 17v-5h5M6.2 6.2A8 8 0 0 1 19.7 12M4.3 12A8 8 0 0 0 17.8 17.8"/></svg></button></div>
      <div id="nodes-panel-fleet" role="tabpanel" aria-labelledby="nodes-tab-fleet"><div id="node-list" class="fleet-list"><div class="console-empty">正在读取节点…</div></div></div>
      <div id="nodes-panel-routes" role="tabpanel" aria-labelledby="nodes-tab-routes" hidden><p class="route-intro">逐个设置站点出口；未启用的站点继续使用主控。</p><div id="node-site-list" class="route-list"><div class="console-empty">正在读取站点…</div></div></div>
    </section>
    <details class="fleet-switch-note"><summary>关于出口切换</summary><p>DNS 仅在 Agent 应用配置并通过域名证书与入口健康检查后切换；已有连接不会被强制迁移。现有站点默认不参与调度。</p></details>
  </div>`;
  document.getElementById('node-add').onclick = () => openNodeForm(null);
  document.getElementById('node-list').onclick = handleNodeAction;
  document.getElementById('node-site-list').onclick = handleSiteScheduleAction;
  document.getElementById('node-site-list').onchange = handleSiteScheduleAction;
  document.getElementById('node-site-list').oninput = handleSiteScheduleAction;
  document.getElementById('nodes-refresh').onclick = () => loadNodes();
  ['fleet', 'routes'].forEach(tab => {
    const button = document.getElementById(`nodes-tab-${tab}`);
    button.onclick = () => selectNodesTab(tab);
    button.onkeydown = event => {
      if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
      event.preventDefault();
      selectNodesTab(event.key === 'Home' ? 'fleet' : event.key === 'End' ? 'routes' : nodesActiveTab === 'fleet' ? 'routes' : 'fleet', true);
    };
  });
  document.querySelectorAll('input[name="node-mode"]').forEach(input => input.onchange = () => {
    captureNodeSchedulerDraft();
    const focus = captureNodesFocus();
    renderScheduler();
    restoreNodesFocus(focus);
  });
  document.getElementById('node-manual-choices').onchange = () => {
    captureNodeSchedulerDraft();
    const focus = captureNodesFocus();
    renderScheduler();
    restoreNodesFocus(focus);
  };
  document.getElementById('node-save-scheduler').onclick = async () => {
    if (nodeSchedulerSaving) return;
    const mode = document.getElementById('node-mode-manual').checked ? 'manual' : 'auto';
    const selected = document.querySelector('input[name="manual-node"]:checked');
    if (mode === 'manual' && !selected) return Toast.error('请选择一个节点');
    const generation = nodesPageGeneration;
    nodeSchedulerSaving = true;
    nodesMutationVersion++;
    renderScheduler();
    try {
      const snapshot = await API.saveNodeScheduler({ mode, manual_node_id: mode === 'manual' && selected ? Number(selected.value) : 0 });
      if (!snapshot) return;
      nodesMutationVersion++;
      if (Router.current !== 'nodes' || generation !== nodesPageGeneration) return;
      nodesSnapshot = snapshot;
      nodeSchedulerDraft = null;
      renderNodeCards();
      renderNodesOverview();
      Toast.success('调度设置已保存');
    } catch (error) {
      if (generation === nodesPageGeneration && Router.current === 'nodes') Toast.error(error.message || '调度设置保存失败');
    }
    finally {
      if (generation === nodesPageGeneration && Router.current === 'nodes') {
        nodeSchedulerSaving = false;
        renderScheduler();
      }
    }
  };
  loadNodes();
  nodesRefreshTimer = setInterval(() => {
    if (Router.current !== 'nodes') return;
    if (nodesPollingPaused() || Date.now() < nodesBackoffUntilMS) return;
    void loadNodes(false, { background: true });
  }, 5000);
  if (nodesVisibilityUnsub) nodesVisibilityUnsub();
  nodesVisibilityUnsub = typeof meridianOnPollingResume === 'function'
    ? meridianOnPollingResume(() => {
      if (Router.current !== 'nodes') return;
      nodesBackoffUntilMS = 0;
      void loadNodes(false, { background: true });
    }, { editing: nodesEditorActive })
    : null;
}
