// Global settings pages
let globalSettingsCache = null;
let hostTrafficCache = null;
let hostTrafficSaving = false;
let hostTrafficReadGeneration = 0;
let hostTrafficReadState = 'ready';
let hostTrafficMutation = 0;
let hostTrafficEditRevision = 0;
const hostTrafficDraft = new Map();
let globalSettingsSection = 'system-ui';
let globalSettingsLoadGeneration = 0;
let globalSettingsModificationRevision = 0;
let globalSettingsEditRevision = 0;
let globalSettingsSaving = false;
let tlsSettingsRenderGeneration = 0;
const globalSettingsDrafts = new Map();
let globalSettingsFormBaseline = { section: '', values: {} };
const globalSettingsFormFields = {
  'system-ui': [
    ['traffic_billing_mode', 'traffic-billing-mode-choice', 'choice'],
    ['traffic_reset_day', 'setting-traffic-reset-day', 'number'],
    ['ui_radius', 'setting-ui-radius', 'number'],
    ['probe_timeout_ms', 'setting-probe-timeout', 'number'],
    ['ping_cache_minutes', 'setting-ping-cache', 'number'],
    ['schedule_timezone_offset', 'setting-schedule-timezone', 'number'],
  ],
  access: [
    ['client_access_enabled', 'setting-client-access-enabled', 'checked'],
    ['client_access_allowed_countries', 'setting-client-access-countries', 'text'],
    ['client_access_allow_unknown', 'setting-client-access-unknown', 'checked'],
    ['client_access_lookup_mode', 'setting-client-access-mode', 'text'],
    ['client_access_relay_cidrs', 'setting-client-access-relays', 'text'],
  ],
  logs: [
    ['log_enabled', 'setting-log-enabled', 'checked'],
    ['log_level', 'log-level-choice', 'choice'],
    ['log_retention_days', 'setting-log-retention', 'number'],
    ['log_batch_size', 'setting-log-batch', 'number'],
    ['log_retry_count', 'setting-log-retries', 'number'],
    ['log_retry_backoff_ms', 'setting-log-backoff', 'number'],
    ['log_write_image', 'setting-write-image', 'checked'],
    ['log_write_playback', 'setting-write-playback', 'checked'],
    ['log_write_metadata', 'setting-write-metadata', 'checked'],
    ['log_write_video', 'setting-write-video', 'checked'],
    ['log_write_subtitle', 'setting-write-subtitle', 'checked'],
    ['log_write_asset', 'setting-write-asset', 'checked'],
    ['log_write_websocket', 'setting-write-websocket', 'checked'],
    ['log_write_api', 'setting-write-api', 'checked'],
    ['log_write_auth', 'setting-write-auth', 'checked'],
    ['log_write_node', 'setting-write-node', 'checked'],
    ['log_write_user', 'setting-write-user', 'checked'],
    ['log_write_category', 'setting-write-category', 'checked'],
    ['log_write_status', 'setting-write-status', 'checked'],
    ['log_write_client_ip', 'setting-write-ip', 'checked'],
    ['log_write_ua', 'setting-write-ua', 'checked'],
    ['log_write_upstream_ua', 'setting-write-upstream-ua', 'checked'],
    ['log_write_backend_address', 'setting-write-backend-address', 'checked'],
    ['log_write_timeline', 'setting-write-timeline', 'checked'],
    ['log_display_client_ip', 'setting-display-ip', 'checked'],
    ['log_display_ua', 'setting-display-ua', 'checked'],
    ['log_display_upstream_ua', 'setting-display-upstream-ua', 'checked'],
    ['log_display_backend_address', 'setting-display-backend-address', 'checked'],
    ['log_display_node', 'setting-display-node', 'checked'],
    ['log_display_user', 'setting-display-user', 'checked'],
    ['log_display_category', 'setting-display-category', 'checked'],
    ['log_display_status', 'setting-display-status', 'checked'],
    ['log_display_timeline', 'setting-display-timeline', 'checked'],
  ],
};

function applySystemUISettings(settings) {
  if (!settings) return;
  if (typeof meridianSetTimezoneOffset === 'function') meridianSetTimezoneOffset(settings.schedule_timezone_offset);
  const radius = Math.max(0, Math.min(24, Number(settings.ui_radius || 0)));
  document.documentElement.style.setProperty('--ui-radius', `${radius}px`);
}

async function loadAppliedSystemSettings() {
  const generation = ++globalSettingsLoadGeneration;
  const revision = globalSettingsModificationRevision;
  try {
    const settings = await API.getSystemSettings();
    if (settings && generation === globalSettingsLoadGeneration && revision === globalSettingsModificationRevision) {
      globalSettingsCache = settings;
      applySystemUISettings(settings);
    }
  } catch (_) {}
}

function globalSettingsNav(active) {
  const current = id => active === id ? ' aria-current="page"' : '';
  const button = (id, label) => `<button type="button" class="settings-nav-item ${active === id ? 'active' : ''}" data-settings-section="${id}"${current(id)}>${label}</button>`;
  return `<nav class="settings-section-nav settings-category-nav" aria-label="设置分类">
    ${button('system-ui', '基础设置')}${button('logs', '日志')}${button('access', '访问控制')}
    <a href="#settings-tmdb" class="settings-nav-item ${active === 'tmdb' ? 'active' : ''}"${current('tmdb')}>媒体资料</a>
    <a href="#settings-tls" class="settings-nav-item ${active === 'tls' ? 'active' : ''}"${current('tls')}>TLS 与域名</a>
    <a href="#telegram-report" class="settings-nav-item ${active === 'telegram' ? 'active' : ''}"${current('telegram')}>通知</a>
    <a href="#diagnostics" class="settings-nav-item ${active === 'diagnostics' ? 'active' : ''}"${current('diagnostics')}>诊断</a>
    <a href="#backup-restore" class="settings-nav-item ${active === 'backup' ? 'active' : ''}"${current('backup')}>备份与恢复</a>
    ${button('update', '更新')}
  </nav>`;
}

function settingsPageFrame(active, title, description, content) {
  return `<div class="console-page settings-console"><header class="console-heading"><div><p class="console-eyebrow">面板管理</p><h1>${esc(title)}</h1><p class="console-lead">${esc(description)}</p></div></header>${globalSettingsNav(active)}<div class="settings-content">${content}</div></div>`;
}

function renderUpdateForm() {
  return `<section class="console-panel settings-panel settings-update-panel">
    <header><h2>检查更新</h2><span class="console-status is-online">版本信息</span></header>
    <p class="settings-panel-help">查看当前安装版本与最新正式版。有新版时，systemd 二进制安装和已挂载 Docker socket 的容器部署可在此一键在线更新。</p>
    <div class="update-status-box" id="update-status" role="status">正在检查更新…</div>
    <div class="settings-save-bar">
      <button class="console-button" type="button" id="update-check">检查更新</button>
      <button class="console-button is-primary" type="button" id="update-apply" hidden>更新到最新版</button>
    </div>
  </section>
  <section class="console-panel settings-panel update-notes-panel" aria-labelledby="update-notes-heading">
    <header><h2 id="update-notes-heading">更新日志</h2><span class="console-status" id="update-notes-version">最新正式版</span></header>
    <div class="update-release-notes" id="update-notes" aria-busy="true"><p class="settings-panel-help">正在获取更新日志…</p></div>
  </section>`;
}

// Render a small, text-only subset of release Markdown. Raw HTML, images and
// links stay inert; release content never becomes executable markup.
function renderUpdateNotes(notes) {
  const text = typeof notes === 'string' ? notes.trim() : '';
  if (!text) return '<p class="settings-panel-help">此版本暂无更新日志。</p>';
  const inline = value => esc(value).replace(/`([^`]+)`/g, '<code>$1</code>').replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
  let inList = false;
  const lines = [];
  for (const line of text.split(/\r?\n/)) {
    const item = line.match(/^\s*[-*]\s+(.+)$/);
    if (item) {
      if (!inList) { lines.push('<ul>'); inList = true; }
      lines.push(`<li>${inline(item[1])}</li>`);
      continue;
    }
    if (inList) { lines.push('</ul>'); inList = false; }
    const heading = line.match(/^#{1,6}\s+(.+)$/);
    if (heading) lines.push(`<h3>${inline(heading[1])}</h3>`);
    else if (line.trim()) lines.push(`<p>${inline(line)}</p>`);
  }
  if (inList) lines.push('</ul>');
  return lines.join('');
}

function renderUpdateStatus(status) {
  if (!status || !status.latest_version) {
    return '<p class="settings-panel-help">无法获取最新版本信息，请稍后重试。</p>';
  }
  const current = status.current_version || '未知';
  const latest = status.latest_version;
  if (!status.update_available) {
    return `<p class="settings-panel-help">当前已是最新版本（${esc(current)}）。</p>`;
  }
  let action = '';
  if (status.update_supported) {
    action = '';
  } else if (status.manual_command) {
    action = `<p class="settings-panel-help">此部署方式无法在面板内自动更新，请在宿主机执行：</p><pre class="update-command">${esc(status.manual_command)}</pre>`;
  }
  return `<p class="settings-panel-help">发现新版本 <strong>${esc(latest)}</strong>（当前 ${esc(current)}）。</p>${action}`;
}

function bindUpdateForm(root) {
  const statusBox = root.querySelector('#update-status');
  const checkButton = root.querySelector('#update-check');
  const applyButton = root.querySelector('#update-apply');
  const notesBox = root.querySelector('#update-notes');
  const notesVersion = root.querySelector('#update-notes-version');
  let latestStatus = null;
  let checking = false;
  let updating = false;
  const isCurrent = () => statusBox && statusBox.isConnected && Router.current === 'global-settings';

  const waitForVersion = target => new Promise((resolve, reject) => {
    let finished = false;
    let pollTimer;
    const finish = error => {
      if (finished) return;
      finished = true;
      clearTimeout(pollTimer);
      clearTimeout(deadlineTimer);
      if (error) reject(error);
      else resolve();
    };
    const deadlineTimer = setTimeout(() => finish(new Error('等待更新完成超时，请检查服务状态后重新检查更新。')), 12 * 60 * 1000);
    const poll = async () => {
      if (!isCurrent()) { finish(); return; }
      try {
        const status = await API.systemUpdate();
        if (finished) return;
        if (!status) {
          finished = true;
          clearTimeout(pollTimer);
          clearTimeout(deadlineTimer);
          return;
        }
        if (!isCurrent()) { finish(); return; }
        if (status && status.current_version === target) {
          latestStatus = status;
          finish();
          return;
        }
      } catch (_) {
        // The old process may still answer, or the service may be restarting.
      }
      if (!finished) pollTimer = setTimeout(poll, 2000);
    };
    poll();
  });

  const paint = () => {
    if (!statusBox) return;
    statusBox.innerHTML = renderUpdateStatus(latestStatus);
    if (notesBox) {
      notesBox.innerHTML = renderUpdateNotes(latestStatus && latestStatus.release_notes);
      notesBox.setAttribute('aria-busy', 'false');
    }
    if (notesVersion) notesVersion.textContent = (latestStatus && latestStatus.latest_version) || '最新正式版';
    if (applyButton) {
      applyButton.hidden = !(latestStatus && latestStatus.update_available && latestStatus.update_supported);
    }
  };

  const check = async (options = {}) => {
    if (checking || updating) return;
    const forceRefresh = !!(options && options.refresh === true);
    checking = true;
    if (checkButton) checkButton.disabled = true;
    if (applyButton) applyButton.disabled = true;
    if (statusBox) statusBox.innerHTML = forceRefresh ? '正在强制检查最新版本…' : '正在检查更新…';
    if (notesBox) {
      notesBox.setAttribute('aria-busy', 'true');
      notesBox.innerHTML = '<p class="settings-panel-help">正在获取更新日志…</p>';
    }
    if (notesVersion) notesVersion.textContent = '最新正式版';
    try {
      const status = await API.systemUpdate(forceRefresh ? { refresh: true } : undefined);
      if (!status || !isCurrent()) return;
      latestStatus = status;
      paint();
    } catch (error) {
      if (isCurrent()) {
        statusBox.innerHTML = `<p class="settings-panel-help">检查更新失败：${esc(error.message)}</p>`;
        if (applyButton) applyButton.hidden = true;
        if (notesBox) {
          notesBox.setAttribute('aria-busy', 'false');
          notesBox.innerHTML = '<p class="settings-panel-help">更新日志暂时无法获取，请点击“检查更新”重试。</p>';
        }
      }
    } finally {
      checking = false;
      if (checkButton) checkButton.disabled = false;
      if (applyButton) applyButton.disabled = false;
    }
  };

  if (checkButton) checkButton.onclick = () => check({ refresh: true });
  if (applyButton) {
    applyButton.onclick = async () => {
      const target = latestStatus && latestStatus.latest_version;
      if (checking || updating || !isCurrent() || !target || !latestStatus.update_available || !latestStatus.update_supported) return;
      if (!window.confirm(`确定更新到 ${target}？更新完成后服务会自动重启。`)) return;
      updating = true;
      if (checkButton) checkButton.disabled = true;
      applyButton.disabled = true;
      applyButton.textContent = '正在更新…';
      statusBox.innerHTML = '正在提交更新…';
      try {
        const result = await API.applySystemUpdate();
        if (!result || !isCurrent()) return;
        const acceptedTarget = result.target_version || target;
        statusBox.innerHTML = `正在更新到 ${esc(acceptedTarget)}，等待服务就绪…`;
        await waitForVersion(acceptedTarget);
        if (!isCurrent()) return;
        Toast.success(`已更新到 ${acceptedTarget}，正在刷新…`);
        window.location.reload();
      } catch (error) {
        if (isCurrent()) {
          statusBox.innerHTML = `<p class="settings-panel-help">更新未完成：${esc(error.message)}</p>`;
          Toast.error(error.message);
        }
      } finally {
        updating = false;
        if (checkButton) checkButton.disabled = false;
        applyButton.disabled = false;
        applyButton.textContent = '更新到最新版';
      }
    };
  }

  check();
}

function backupPasswordField(id, label) {
  return `<label class="settings-field"><span>${label}</span><div><input class="form-input" id="${id}" type="password" minlength="12" maxlength="128" autocomplete="new-password" placeholder="至少 12 个字符"></div></label>`;
}

function renderBackupRestore() {
  const page = document.getElementById('page-backup-restore');
  if (!page) return;
  page.innerHTML = settingsPageFrame('backup', '备份与恢复', '下载加密备份，或校验已有文件恢复面板数据。', `<div class="backup-restore-content settings-backup-grid">
    <section class="console-panel settings-panel"><header><h2>创建备份</h2><span class="console-status is-online">密码加密</span></header>
      <p class="settings-panel-help">备份包含站点、账户、流量与请求日志、全局设置及 Telegram 配置；不包含缓存、.env 或部署密钥文件。</p>
      <div class="settings-grid">${backupPasswordField('backup-password', '备份密码')}${backupPasswordField('backup-password-confirm', '确认备份密码')}</div>
      ${settingsCheck('backup-include-tls', '包含 TLS 设置与证书', false, '默认不包含。勾选后才会备份面板域名、监听端口、TLS 开关、证书与 ACME 账户；未勾选时，恢复会保留目标服务器现有 TLS 配置。')}
      <div class="backup-warning">备份中含管理员账户、站点地址及加密凭据，必须妥善保存密码和备份文件。忘记密码后无法恢复。</div>
      <div class="settings-save-bar"><button class="console-button is-primary" type="button" id="backup-download">下载加密备份</button></div>
    </section>
    <section class="console-panel settings-panel backup-restore-danger"><header><h2>从备份恢复</h2><span class="console-status is-warning">恢复后重启</span></header>
      <p class="settings-panel-help">恢复会替换当前数据库并使用备份中的管理员账户；只有备份明确包含 TLS 时才会替换 TLS 数据，否则保留当前服务器的 TLS 设置与证书。文件通过解密、结构检查和 SQLite 完整性检查后，Meridian 才会重启应用。</p>
      <div class="settings-grid">
        <label class="settings-field"><span>Meridian 备份文件</span><div><input class="form-input backup-file-input" id="restore-file" type="file" accept=".mrbak,application/octet-stream"></div></label>
        ${backupPasswordField('restore-password', '备份密码')}
      </div>
      <label class="settings-field backup-confirm-field"><span>确认操作</span><div><input class="form-input" id="restore-confirm" type="text" autocomplete="off" placeholder="请输入：恢复"></div><small>输入“恢复”后才能提交。开始恢复前建议先下载一份当前数据备份。</small></label>
      <div class="backup-warning danger">恢复后当前登录会失效；请使用备份中的管理员用户名和密码重新登录。</div>
      <div class="settings-save-bar"><button class="console-button is-danger" type="button" id="backup-restore-submit">校验并恢复</button></div>
    </section>
  </div>`);
  bindGlobalSettingsNav(page);
  document.getElementById('backup-download').onclick = downloadMeridianBackup;
  document.getElementById('backup-restore-submit').onclick = restoreMeridianBackup;
}

function backupFilename(disposition) {
  const match = String(disposition || '').match(/filename="?([^";]+)"?/i);
  return match ? match[1] : `meridian-backup-${new Date().toISOString().slice(0, 10)}.mrbak`;
}

async function downloadMeridianBackup() {
  const password = document.getElementById('backup-password').value;
  const confirmation = document.getElementById('backup-password-confirm').value;
  if (password.length < 12) return Toast.error('备份密码至少需要 12 个字符');
  if (password !== confirmation) return Toast.error('两次输入的备份密码不一致');
  const button = document.getElementById('backup-download');
  button.disabled = true;
  button.textContent = '正在创建备份…';
  try {
    const result = await API.exportBackup(password, document.getElementById('backup-include-tls').checked);
    if (!result) return;
    const url = URL.createObjectURL(result.blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = backupFilename(result.disposition);
    document.body.appendChild(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    Toast.success('加密备份已创建，请妥善保存');
  } catch (error) {
    Toast.error(error.message);
  } finally {
    if (button.isConnected) {
      button.disabled = false;
      button.textContent = '下载加密备份';
    }
  }
}

async function restoreMeridianBackup() {
  const fileInput = document.getElementById('restore-file');
  const password = document.getElementById('restore-password').value;
  const confirmation = document.getElementById('restore-confirm').value.trim();
  if (!fileInput.files || !fileInput.files[0]) return Toast.error('请选择 Meridian 备份文件');
  if (password.length < 12) return Toast.error('请输入正确的备份密码');
  if (confirmation !== '恢复') return Toast.error('请输入“恢复”确认操作');
  const button = document.getElementById('backup-restore-submit');
  button.disabled = true;
  button.textContent = '正在校验备份…';
  try {
    const result = await API.restoreBackup(fileInput.files[0], password, confirmation);
    if (!result) return;
    Toast.success(result.message || '恢复已开始，Meridian 正在重启');
    button.textContent = '正在重启…';
    setTimeout(() => window.location.reload(), 5000);
  } catch (error) {
    Toast.error(error.message);
    button.disabled = false;
    button.textContent = '校验并恢复';
  }
}

function settingsNumber(id, label, value, min, max, unit, help) {
  return `<label class="settings-field"><span>${label}</span><div><input class="form-input" id="${id}" type="number" min="${min}" max="${max}" value="${value}"><em>${unit}</em></div>${help ? `<small>${help}</small>` : ''}</label>`;
}

function trafficResetDaySelect(value) {
  const selected = Number(value);
  const options = ['<option value="0">不重置（累计流量）</option>'];
  for (let day = 1; day <= 31; day++) options.push(`<option value="${day}" ${selected === day ? 'selected' : ''}>每月 ${day} 日</option>`);
  if (selected === 0) options[0] = '<option value="0" selected>不重置（累计流量）</option>';
  return `<label class="settings-field"><span>流量周期</span><div><select class="form-select settings-reset-select" id="setting-traffic-reset-day">${options.join('')}</select></div><small>默认每月 1 日；选择不重置后，额度和流量统计使用全部累计值。</small></label>`;
}

function settingsCheck(id, label, checked, help) {
  return `<label class="settings-check"><input id="${id}" type="checkbox" ${checked ? 'checked' : ''}><span class="settings-check-copy"><strong>${label}</strong>${help ? `<small>${help}</small>` : ''}</span></label>`;
}

function settingsRange(id, label, value, min, max, step, unit, help) {
  return `<label class="settings-range"><span>${label}</span><div><input id="${id}" type="range" min="${min}" max="${max}" step="${step}" value="${value}"><output id="${id}-value">${value} ${unit}</output></div>${help ? `<small>${help}</small>` : ''}</label>`;
}

function renderGlobalSettings() {
  const page = document.getElementById('page-global-settings');
  if (!page) return;
  page.innerHTML = settingsPageFrame(globalSettingsSection, '全局设置', '调整统计口径、面板偏好和日志记录方式。', '<div class="console-panel settings-loading">正在读取设置…</div>');
  bindGlobalSettingsNav(page);
  if (typeof API.getHostTraffic === 'function') hostTrafficReadState = 'loading';
  if (globalSettingsCache) paintGlobalSettings(page);
  loadGlobalSettings(page);
}

function bindGlobalSettingsNav(root = document) {
  root.querySelectorAll('[data-settings-section]').forEach(button => {
    button.onclick = () => {
      captureGlobalSettingsDraft();
      globalSettingsSection = button.dataset.settingsSection;
      if (Router.current !== 'global-settings') Router.navigate('global-settings');
      else paintGlobalSettings(document.getElementById('page-global-settings'));
    };
  });
}

async function loadHostTrafficSettings(page) {
  if (typeof API.getHostTraffic !== 'function') return;
  const generation = ++hostTrafficReadGeneration;
  const revision = hostTrafficMutation;
  const host = await API.getHostTraffic().catch(() => null);
  if (generation !== hostTrafficReadGeneration || Router.current !== 'global-settings') return;
  if (!hostTrafficSaving && revision === hostTrafficMutation) {
    if (host?.cycle_started_at_ms != null && hostTrafficCache?.cycle_started_at_ms != null
      && host.cycle_started_at_ms !== hostTrafficCache.cycle_started_at_ms) {
      // An edit to a previous period's usage cannot be rebased onto a new bill.
      const offset = hostTrafficDraft.delete('host-traffic-offset');
      const calibration = hostTrafficDraft.delete('host-traffic-calibrate');
      if (offset || calibration) Toast.error('账期已更新，请重新核对本期已用量和偏移。其他修改已保留。');
    }
    if (host) hostTrafficCache = host;
    hostTrafficReadState = host ? 'ready' : 'error';
  } else if (hostTrafficReadState === 'loading') {
    hostTrafficReadState = 'ready';
  }
  // The host panel has its own read generation. Saving unrelated preferences
  // cannot cancel this read. Reapply drafts over the fresh server snapshot.
  if (globalSettingsSection === 'system-ui' && globalSettingsCache) {
    const panel = page.querySelector('#host-traffic-section');
    if (!panel) paintGlobalSettings(page);
    else {
      const focused = document.activeElement;
      const restoreID = focused?.closest?.('#host-traffic-section') ? focused.id : '';
      panel.outerHTML = renderHostTrafficPanel(hostTrafficCache);
      bindHostTrafficPanel(page);
      if (restoreID) document.getElementById(restoreID)?.focus?.({ preventScroll: true });
    }
  }
}

async function loadGlobalSettings(page = document.getElementById('page-global-settings')) {
  const generation = ++globalSettingsLoadGeneration;
  const revision = globalSettingsModificationRevision;
  const editRevision = globalSettingsEditRevision;
  const hostEditRevision = hostTrafficEditRevision;
  try {
    const [settings] = await Promise.all([API.getSystemSettings(), loadHostTrafficSettings(page)]);
    if (generation !== globalSettingsLoadGeneration || revision !== globalSettingsModificationRevision || Router.current !== 'global-settings' || !settings || !page) return;
    captureGlobalSettingsDraft();
    globalSettingsCache = settings;
    applySystemUISettings(globalSettingsCache);
    if (editRevision === globalSettingsEditRevision && hostEditRevision === hostTrafficEditRevision) paintGlobalSettings(page);
  } catch (error) {
    if (generation !== globalSettingsLoadGeneration || revision !== globalSettingsModificationRevision || Router.current !== 'global-settings' || !page) return;
    if (globalSettingsCache || (globalSettingsSection === 'update' && page.querySelector('#update-status'))) return;
    const content = page.querySelector('.settings-content');
    if (content) content.innerHTML = `<section class="console-panel settings-panel"><p class="settings-load-error" role="alert">读取设置失败：${esc(error.message)}</p><button type="button" class="console-button" id="settings-retry">重新读取</button></section>`;
    const retry = page.querySelector('#settings-retry');
    if (retry) retry.onclick = () => loadGlobalSettings(page);
  }
}

function paintGlobalSettings(page = document.getElementById('page-global-settings')) {
  if (!page) return;
  if (globalSettingsSection === 'update') {
    const updateNav = page.querySelector('.settings-section-nav');
    if (updateNav) updateNav.outerHTML = globalSettingsNav('update');
    bindGlobalSettingsNav(page);
    const updateContent = page.querySelector('.settings-content');
    if (updateContent && !updateContent.querySelector('#update-status')) {
      updateContent.innerHTML = renderUpdateForm();
      bindUpdateForm(updateContent);
    }
    return;
  }
  if (!globalSettingsCache) return;
  const nav = page.querySelector('.settings-section-nav');
  if (nav) nav.outerHTML = globalSettingsNav(globalSettingsSection);
  bindGlobalSettingsNav(page);
  const content = page.querySelector('.settings-content');
  if (!content) return;
  const focusedID = document.activeElement?.id;
  content.innerHTML = globalSettingsSection === 'logs'
    ? renderLogSettingsForm(globalSettingsCache)
    : globalSettingsSection === 'access' ? renderClientAccessForm(globalSettingsCache)
    : renderSystemUIForm(globalSettingsCache);
  globalSettingsFormBaseline = { section: globalSettingsSection, values: globalSettingsFormValues(globalSettingsSection, true) };
  const draft = globalSettingsDrafts.get(globalSettingsSection) || {};
  for (const [key, id, type] of globalSettingsFormFields[globalSettingsSection] || []) {
    if (!Object.hasOwn(draft, key)) continue;
    const control = document.getElementById(id);
    if (!control) continue;
    if (type === 'choice') {
      control.querySelectorAll('button').forEach(button => {
        const selected = button.dataset.settingChoice === draft[key];
        button.classList.toggle('active', selected);
        button.setAttribute('aria-pressed', String(selected));
      });
    } else if (type === 'checked') control.checked = draft[key];
    else control.value = draft[key];
  }
  const saveButton = page.querySelector('#settings-save');
  if (saveButton) { saveButton.disabled = globalSettingsSaving; saveButton.onclick = saveGlobalSettings; }
  bindHostTrafficPanel(page);
  const rememberEdit = () => { globalSettingsEditRevision += 1; captureGlobalSettingsDraft(); };
  page.querySelectorAll('.settings-content input, .settings-content select, .settings-content textarea').forEach(input => {
    if (input.closest('#host-traffic-section')) return;
    input.addEventListener('input', rememberEdit);
    input.addEventListener('change', rememberEdit);
  });
  page.querySelectorAll('[data-setting-choice]').forEach(button => {
    if (button.closest('#host-traffic-section')) return;
    button.onclick = () => {
      const group = button.closest('.settings-choice');
      group.querySelectorAll('button').forEach(item => {
        item.classList.toggle('active', item === button);
        item.setAttribute('aria-pressed', String(item === button));
      });
      rememberEdit();
    };
  });
  if (focusedID && Router.current === 'global-settings') document.getElementById(focusedID)?.focus?.({ preventScroll: true });
}

function renderHostTrafficPanel(h) {
  if (hostTrafficReadState === 'error') {
    return `<section class="console-panel settings-panel host-traffic-panel" id="host-traffic-section"><header><h2>主控本机物理网卡</h2></header>
      <p role="alert">未能同步网卡设置。请重新读取后再保存。</p><button type="button" class="console-button" id="host-traffic-retry">重新读取</button></section>`;
  }
  if (!h) return '';
  const used = Math.max(0, Number(h.traffic_used || 0));
  const quota = Math.max(0, Number(h.traffic_quota || 0));
  const ratio = quota > 0 ? Math.min(100, Math.max(0, used / quota * 100)) : 0;
  const meridianBytes = Math.max(0, Number(h.meridian_traffic_bytes || 0));
  const otherBytes = Math.max(0, Number(h.other_traffic_bytes || 0));
  const meridianPct = Math.max(0, Math.min(100, Number(h.meridian_share_percent || 0)));
  const otherPct = used > 0 ? Math.max(0, 100 - meridianPct) : 0;
  const barMeridian = quota > 0 ? (meridianPct * (ratio / 100)) : (used > 0 ? meridianPct : 0);
  const barOther = quota > 0 ? (otherPct * (ratio / 100)) : 0;
  const fmtBytes = typeof nodeBytes === 'function' ? nodeBytes : v => `${(Number(v || 0) / 1073741824).toFixed(2)} GiB`;
  const fmtRate = typeof formatRate === 'function' ? formatRate : v => `${fmtBytes(v)}/s`;
  const scopeLabel = h.network_scope === 'container' ? '容器' : (h.network_scope === 'host' ? '宿主机' : '自动');
  const selectedIfaces = Array.isArray(h.billing_interfaces) ? h.billing_interfaces.filter(Boolean) : [];
  const availableIfaces = Array.isArray(h.available_interfaces) ? h.available_interfaces : [];
  const draftIfaces = Array.from(hostTrafficDraft).filter(([key, edit]) => key.startsWith('iface:') && edit.value).map(([key]) => key.slice(6));
  const ifaceCandidates = Array.from(new Set([...availableIfaces.map(i => i.name).filter(Boolean), ...selectedIfaces, ...draftIfaces])).sort();
  const ifaceChips = ifaceCandidates.length
    ? ifaceCandidates.map(name => `<label class="nic-iface-chip"><input type="checkbox" name="host-billing-iface" value="${esc(name)}"${selectedIfaces.includes(name) ? ' checked' : ''}><span class="console-mono">${esc(name)}</span></label>`).join('')
    : '<span class="console-muted">未检测到可选网卡，可在下方手动填写。</span>';
  const modeOptions = [
    ['outbound', '单向出站 (TX)'],
    ['bidirectional', '双向 (RX+TX)'],
    ['inbound', '单向入站 (RX)'],
    ['max', '取大 max(RX,TX)'],
  ];
  const mode = String(h.billing_mode || 'bidirectional');
  const paused = h.interface_name === 'unavailable';
  const liveText = paused ? '计费暂停' : h.rate_valid ? `↓ ${fmtRate(h.current_download_bps || 0)} · ↑ ${fmtRate(h.current_upload_bps || 0)}` : '等待采样';

  return `<section class="console-panel settings-panel host-traffic-panel" id="host-traffic-section" aria-labelledby="host-traffic-heading">
    <header><div class="host-traffic-title-group"><button type="button" class="host-traffic-icon-btn" id="host-traffic-icon-btn" title="点击更换主控图标" aria-label="更换主控本机图标">${h.icon_url ? `<img class="console-nic-node-icon" src="${esc(h.icon_url)}" alt="${esc(h.icon_name || '主控本机')}" loading="lazy" decoding="async" referrerpolicy="no-referrer">` : '<svg class="console-nic-host-placeholder" viewBox="0 0 24 24" aria-hidden="true"><rect x="4" y="3" width="16" height="7" rx="2"/><rect x="4" y="14" width="16" height="7" rx="2"/><path d="M8 6.5h.01M8 17.5h.01M12 6.5h4M12 17.5h4"/></svg>'}</button><h2 id="host-traffic-heading">主控本机物理网卡</h2></div><span>${esc(scopeLabel)} · ${paused ? '网卡不可用' : esc(h.interface_name || '自动')}</span></header>
    <div class="host-traffic-kpis">
      <div class="host-traffic-kpi">
        <span class="host-traffic-kpi-label">本周期用量</span>
        <div class="host-traffic-kpi-value"><strong>${fmtBytes(used)}</strong><small>${quota > 0 ? `/ ${fmtBytes(quota)} · ${ratio.toFixed(0)}%` : '/ 不限'}</small></div>
        <div class="console-nic-split-track" role="meter" aria-label="Meridian 占比 ${meridianPct.toFixed(1)}%，其他业务占比 ${otherPct.toFixed(1)}%" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(quota > 0 ? ratio : meridianPct)}">
          <i class="is-meridian" style="width:${barMeridian.toFixed(2)}%"></i>
          ${barOther > 0 ? `<i class="is-other" style="width:${barOther.toFixed(2)}%"></i>` : ''}
        </div>
      </div>
      <div class="host-traffic-kpi">
        <span class="host-traffic-kpi-label">流量构成</span>
        <div class="host-traffic-kpi-split">
          <span><i class="is-meridian"></i>Meridian <b>${fmtBytes(meridianBytes)}</b></span>
          <span><i class="is-other"></i>其他 <b>${fmtBytes(otherBytes)}</b></span>
        </div>
      </div>
      <div class="host-traffic-kpi">
        <span class="host-traffic-kpi-label">实时速率</span>
        <div class="host-traffic-kpi-rate console-mono">${esc(liveText)}</div>
        <small class="host-traffic-kpi-sub console-mono">RX ${fmtBytes(h.period_rx_bytes || 0)} · TX ${fmtBytes(h.period_tx_bytes || 0)}</small>
      </div>
    </div>
    <div class="settings-grid">
      <label class="settings-field" for="host-traffic-billing-mode"><span>计费方式</span><div><select class="form-input" id="host-traffic-billing-mode">${modeOptions.map(([v, label]) => `<option value="${v}"${mode === v ? ' selected' : ''}>${label}</option>`).join('')}</select></div><small>与 VPS 商家计费口径保持一致。</small></label>
      <label class="settings-field" for="host-traffic-quota"><span>月度流量上限（GiB）</span><div><input class="form-input" id="host-traffic-quota" type="number" min="0" step="any" value="${quota / 1073741824}"></div><small>0 为不限，超阈值自动发送通知预警。</small></label>
      <label class="settings-field" for="host-traffic-reset-day"><span>账单重置日</span><div><input class="form-input" id="host-traffic-reset-day" type="number" required min="0" max="31" value="${Number(h.reset_day == null ? 1 : h.reset_day)}"></div><small>0 为不自动重置。更改重置日会清零本期收发和代理累计。</small></label>
      <label class="settings-field" for="host-traffic-calibrate"><span>已用量校准（GiB）</span><div><input class="form-input" id="host-traffic-calibrate" type="number" min="0" step="any" placeholder="留空不改（当前 ${(used / 1073741824).toFixed(2)}）"></div><small>按商家用量反算偏移。十进制 GB ÷ 1.073741824 = GiB。</small></label>
    </div>
    <details class="settings-disclosure host-traffic-advanced"${selectedIfaces.length ? ' open' : ''}>
      <summary><strong>计费网卡与偏移校正</strong><span>${selectedIfaces.length ? `已选 ${esc(selectedIfaces.join(', '))}` : '自动识别物理网卡'}</span></summary>
      <div class="settings-grid">
        <label class="settings-field" for="host-traffic-iface-mode"><span>计费网卡</span><div><select class="form-input" id="host-traffic-iface-mode"><option value="auto"${selectedIfaces.length ? '' : ' selected'}>自动识别</option><option value="manual"${selectedIfaces.length ? ' selected' : ''}>手动指定</option></select></div><small>自动排除 TUN / WARP / Docker 虚拟口。</small></label>
        <label class="settings-field" for="host-traffic-offset"><span>手动偏移（GiB）</span><div><input class="form-input" id="host-traffic-offset" type="number" step="any" value="${Number(h.traffic_manual_offset_bytes || 0) / 1073741824}"></div><small>可正负；未填校准值时保留此偏移。</small></label>
      </div>
      <div id="host-traffic-iface-manual" class="host-traffic-iface-box" ${selectedIfaces.length ? '' : 'hidden'}>
        <div class="nic-iface-chips">${ifaceChips}</div>
        <label class="settings-field" for="host-traffic-iface-custom"><span>补充网卡名（可选）</span><div><input class="form-input console-mono" id="host-traffic-iface-custom" maxlength="128" autocomplete="off" spellcheck="false" placeholder="逗号分隔，如 eth0,ens5"></div></label>
      </div>
    </details>
    <div class="settings-save-bar">
      <span class="console-muted" id="host-traffic-status" role="status" aria-live="polite">${paused ? '网卡不可用，计费暂停。请检查计费网卡。' : '独立保存 · 实时采样不影响代理连接'}</span>
      <button type="button" class="console-button is-primary" id="host-traffic-save"${hostTrafficSaving || hostTrafficReadState !== 'ready' ? ' disabled' : ''}>${hostTrafficSaving ? '保存中…' : hostTrafficReadState === 'loading' ? '同步中…' : '保存网卡设置'}</button>
    </div>
  </section>`;
}

function bindHostTrafficPanel(page) {
  const section = page?.querySelector('#host-traffic-section');
  if (!section) return;
  const retry = section.querySelector('#host-traffic-retry');
  if (hostTrafficReadState === 'error' && retry) {
    retry.onclick = () => {
      retry.disabled = true;
      hostTrafficReadState = 'loading';
      return loadHostTrafficSettings(page);
    };
    return;
  }
  if (typeof bindNodeIconImageFallbacks === 'function') bindNodeIconImageFallbacks(section);
  // Billing is saved independently from system preferences. Reapply only keys
  // the operator edited; untouched controls can follow fresh server state.
  section.querySelectorAll('input, select').forEach(control => {
    const iface = control.name === 'host-billing-iface';
    if (!iface && !control.id?.startsWith('host-traffic-')) return;
    const key = iface ? `iface:${control.value}` : control.id;
    const field = iface ? 'checked' : 'value';
    const initial = control[field];
    if (hostTrafficDraft.has(key)) control[field] = hostTrafficDraft.get(key).value;
    const remember = () => {
      hostTrafficEditRevision++;
      if (!hostTrafficSaving && control[field] === initial) hostTrafficDraft.delete(key);
      else hostTrafficDraft.set(key, { value: control[field], revision: hostTrafficEditRevision });
    };
    control.addEventListener('input', remember);
    control.addEventListener('change', remember);
  });
  const iconBtn = section.querySelector('#host-traffic-icon-btn');
  if (iconBtn) {
    iconBtn.disabled = hostTrafficReadState !== 'ready';
    iconBtn.onclick = () => {
      if (typeof openProviderIconQuickModal !== 'function') return;
      openProviderIconQuickModal({
        title: '更换主控本机图标',
        iconName: hostTrafficCache?.icon_name || '',
        iconURL: hostTrafficCache?.icon_url || '',
        intentOwner: 'global-settings',
        onSave: async (nextName, nextURL, intent) => {
          hostTrafficMutation++;
          const updated = await API.updateHostTrafficIcon(nextName, nextURL);
          hostTrafficMutation++;
          if (!updated || !isModalIntentCurrent(intent)) return false;
          hostTrafficCache = { ...hostTrafficCache, icon_name: updated.icon_name, icon_url: updated.icon_url };
          Toast.success(updated.icon_url ? '主控图标已更新' : '已恢复默认主控图标');
          if (Router.current === 'global-settings') paintGlobalSettings(document.getElementById('page-global-settings'));
          return true;
        },
      });
    };
  }
  const modeSelect = section.querySelector('#host-traffic-iface-mode');
  const manualBox = section.querySelector('#host-traffic-iface-manual');
  if (modeSelect && manualBox) {
    manualBox.hidden = modeSelect.value !== 'manual';
    const advanced = section.querySelector('.host-traffic-advanced');
    if (advanced && (!manualBox.hidden || hostTrafficDraft.has('host-traffic-offset'))) advanced.open = true;
    modeSelect.onchange = () => {
      manualBox.hidden = modeSelect.value !== 'manual';
    };
  }
  const saveBtn = section.querySelector('#host-traffic-save');
  if (saveBtn) {
    saveBtn.onclick = async () => {
      if (hostTrafficSaving || hostTrafficReadState !== 'ready' || saveBtn.isConnected === false || typeof API.saveHostTraffic !== 'function') return;
      let billingIfaces = [];
      if (modeSelect?.value === 'manual') {
        const checked = Array.from(section.querySelectorAll('input[name="host-billing-iface"]:checked')).map(el => el.value.trim()).filter(Boolean);
        const custom = String(section.querySelector('#host-traffic-iface-custom')?.value || '').split(',').map(v => v.trim()).filter(Boolean);
        billingIfaces = Array.from(new Set([...checked, ...custom]));
      }
      const resetDay = section.querySelector('#host-traffic-reset-day');
      const resetDayVal = Number(resetDay.value);
      const quotaGiB = Number(section.querySelector('#host-traffic-quota')?.value || 0);
      const offsetGiB = Number(section.querySelector('#host-traffic-offset')?.value || 0);
      if (!resetDay.value.trim() || !Number.isInteger(resetDayVal) || resetDayVal < 0 || resetDayVal > 31) {
        Toast.error('账单重置日必须为 0～31 之间的整数');
        resetDay.focus?.();
        return;
      }
      if (!Number.isFinite(quotaGiB) || quotaGiB < 0) {
        Toast.error('月度流量上限必须为非负数字');
        return;
      }
      if (!Number.isFinite(offsetGiB)) {
        Toast.error('偏移校正必须为有效数字');
        return;
      }
      const payload = {
        billing_mode: section.querySelector('#host-traffic-billing-mode')?.value || 'bidirectional',
        reset_day: resetDayVal,
        traffic_quota: hostTrafficDraft.has('host-traffic-quota') ? Math.round(quotaGiB * 1073741824) : Number(hostTrafficCache.traffic_quota || 0),
        traffic_manual_offset_bytes: hostTrafficDraft.has('host-traffic-offset') ? Math.round(offsetGiB * 1073741824) : Number(hostTrafficCache.traffic_manual_offset_bytes || 0),
        billing_interfaces: billingIfaces,
      };
      if (hostTrafficCache.cycle_started_at_ms != null) {
        payload.expected_cycle_start_ms = hostTrafficCache.cycle_started_at_ms;
      }
      const calRaw = String(section.querySelector('#host-traffic-calibrate')?.value || '').trim();
      if (calRaw !== '') {
        const calGiB = Number(calRaw);
        if (!Number.isFinite(calGiB) || calGiB < 0) {
          Toast.error('校准已用量必须是非负数字');
          return;
        }
        payload.calibrated_used_bytes = Math.round(calGiB * 1073741824);
      }
      const submittedRevision = hostTrafficEditRevision;
      const mutation = ++hostTrafficMutation;
      hostTrafficSaving = true;
      saveBtn.disabled = true;
      saveBtn.textContent = '保存中…';
      try {
        const updated = await API.saveHostTraffic(payload);
        if (updated) {
          const preserveIcon = mutation !== hostTrafficMutation;
          hostTrafficMutation++;
          hostTrafficCache = preserveIcon
            ? { ...updated, icon_name: hostTrafficCache?.icon_name, icon_url: hostTrafficCache?.icon_url }
            : updated;
          for (const [key, edit] of hostTrafficDraft) {
            if (edit.revision <= submittedRevision) hostTrafficDraft.delete(key);
          }
          Toast.success('主控本机网卡设置已保存');
          if (Router.current === 'global-settings') paintGlobalSettings(document.getElementById('page-global-settings'));
        }
      } catch (error) {
        Toast.error('保存失败：' + (error?.message || '请求异常'));
      } finally {
        hostTrafficSaving = false;
        const activeBtn = document.getElementById('host-traffic-save');
        if (activeBtn && hostTrafficReadState === 'ready') { activeBtn.disabled = false; activeBtn.textContent = '保存网卡设置'; }
      }
    };
  }
}

function renderSystemUIForm(s) {
  return `<section class="console-panel settings-panel"><header><h2>流量统计</h2><span>全局统计与站点额度</span></header>
    <div class="settings-grid"><div class="settings-field"><span>计费方向</span><div class="settings-choice" id="traffic-billing-mode-choice" role="group" aria-label="流量计费方向"><button type="button" data-setting-choice="outbound" aria-pressed="${s.traffic_billing_mode === 'outbound'}" class="${s.traffic_billing_mode === 'outbound' ? 'active' : ''}">单向（仅下载）</button><button type="button" data-setting-choice="bidirectional" aria-pressed="${s.traffic_billing_mode !== 'outbound'}" class="${s.traffic_billing_mode !== 'outbound' ? 'active' : ''}">双向（下载 + 上传）</button></div><small>单向仅计 VPS 出站；双向累计收发载荷，反代 1 GB 视频约计 2 GB。</small></div>
    ${trafficResetDaySelect(s.traffic_reset_day == null ? 1 : s.traffic_reset_day)}</div>
    <details class="settings-help"><summary>计费与周期说明</summary><p>流量周期可按每月指定日期重置，也可累计不重置。设置为 29、30 或 31 日时，短月自动使用该月最后一天。此处计费统计用于单站点额度与排行；整机 VPS 物理网卡账单请在下方配置。</p></details>
  </section>${renderHostTrafficPanel(hostTrafficCache)}
  <section class="console-panel settings-panel"><header><h2>面板偏好</h2><span>仅调整显示与后台任务</span></header>
    <div class="settings-grid">${settingsNumber('setting-ui-radius', '圆角弧度', s.ui_radius, 0, 24, 'px', '保存后应用到管理面板，不影响代理业务。')}
    ${settingsNumber('setting-schedule-timezone', 'UTC 时区偏移', s.schedule_timezone_offset, -720, 840, '分钟', '480 分钟为北京时间 UTC+8。')}</div>
    <details class="settings-disclosure"><summary><strong>健康探测参数</strong><span>超时与短期缓存</span></summary><div class="settings-grid">${settingsNumber('setting-probe-timeout', 'GET 超时时间', s.probe_timeout_ms, 1000, 180000, 'ms', '限制健康探测等待时间。')}${settingsNumber('setting-ping-cache', 'Ping 缓存时间', s.ping_cache_minutes, 0, 1440, '分钟', '设置为 0 可关闭短期复用。')}</div></details>
  </section>${settingsSaveBar()}`;
}

function clientAccessRelayDisplay(value) {
  return String(value || '').split(/([,\r\n])/).map(entry => {
    const address = entry.trim();
    let host = address;
    if (/^(?:\d{1,3}\.){3}\d{1,3}\/32$/.test(address)) host = address.slice(0, -3);
    else if (/^[0-9a-f:]+\/128$/i.test(address) && address.includes(':')) host = address.slice(0, -4);
    return host === address ? entry : entry.replace(address, host);
  }).join('');
}

function renderClientAccessForm(s) {
  return `<section class="console-panel settings-panel"><header><h2>站点地区限制</h2><span>默认关闭 · 按请求判断</span></header>
    <p class="settings-panel-help">启用后，主控和支持此功能的 Agent 在站点请求入口检查客户端所属国家或地区。面板登录、Agent 心跳与经过认证的探活沿用各自的认证规则。</p>
    <div class="settings-access-fields">
    ${settingsCheck('setting-client-access-enabled', '启用站点地区限制', s.client_access_enabled === true, '只影响启用后发起的新请求；已经建立的播放连接不会因此被主动中断。')}
    <div class="settings-access-grid">
    <label class="settings-field" for="setting-client-access-countries"><span>允许的国家或地区代码</span><div><input class="form-input" id="setting-client-access-countries" type="text" maxlength="768" value="${esc(s.client_access_allowed_countries || 'CN')}" autocomplete="off" spellcheck="false" aria-describedby="client-access-countries-help"></div><small id="client-access-countries-help">使用两位代码，以英文逗号分隔。例如 CN 仅允许中国大陆；HK、MO、TW 需单独填写。</small></label>
    <label class="settings-field" for="setting-client-access-mode"><span>首次地区查询</span><div><select class="form-input" id="setting-client-access-mode" aria-describedby="client-access-mode-help"><option value="strict"${s.client_access_lookup_mode !== 'availability' ? ' selected' : ''}>严格模式：等待查询结果</option><option value="availability"${s.client_access_lookup_mode === 'availability' ? ' selected' : ''}>可用性优先：后台查询</option></select></div><small id="client-access-mode-help">严格模式首次最多等待 2 秒；后台模式首次按“允许未知地区”处理。已有结果直接使用，临时查询失败最多保留成功结果 7 天。</small></label>
    </div>
    ${settingsCheck('setting-client-access-unknown', '允许未知地区', s.client_access_allow_unknown === true, '默认拒绝。开启后，查询失败、超时或无法识别来源的请求也会放行，限制会随之放宽。')}
    <label class="settings-field" for="setting-client-access-relays"><span>中转来源放行</span><div><textarea class="form-input" id="setting-client-access-relays" rows="3" maxlength="4096" autocomplete="off" spellcheck="false" aria-describedby="client-access-relays-help">${esc(clientAccessRelayDisplay(s.client_access_relay_cidrs))}</textarea></div><small id="client-access-relays-help">可选，填写 Agent 实际看到的中转来源。单个 IP 直接填写，如 192.0.2.10、2001:db8::10；网段使用 CIDR，如 10.0.0.0/8、2001:db8:1234::/64。多个以逗号或换行分隔，最多 32 项。仅跳过这些来源的地区检查，不会恢复真实客户端 IP；网段内所有来源均放行。默认留空。</small></label>
    </div>
  </section>
  <section class="console-panel settings-panel"><header><h2>启用前确认</h2><span>真实来源与节点能力</span></header>
    <p class="settings-panel-help">地区结果会缓存并提前刷新；成功记录在重启后仍可使用。启用前请先将承载站点的 Agent 升级至支持版本，并确认节点已经应用配置。</p>
    <p class="settings-panel-help">内网转发必须保留客户端源地址，或由可信反代提供规范化的真实 IP。SNAT 或 TCP 中转一旦丢失来源，后端无法还原用户所在地区；TLS 透传也不能补写 HTTP 头。应在能看到真实来源的入口执行限制。</p>
  </section>
  ${settingsSaveBar('保存后立即通知在线 Agent 拉取；离线节点恢复后自动同步')}`;
}

function renderLogSettingsForm(s) {
  const categories = [
    ['playback', '播放信息与状态同步', s.log_write_playback !== false, '播放地址、会话进度与状态同步。'],
    ['video', '视频与媒体流', s.log_write_video !== false, '主视频、音频、HLS/DASH 清单和媒体分片。'],
    ['image', '图片海报', s.log_write_image === true, '封面、图标与图片资源。'],
    ['metadata', '媒体元数据', s.log_write_metadata === true, '影片、剧集、用户与媒体资料。'],
    ['api', '常规 API', s.log_write_api !== false, '其他普通 API 与状态查询。'],
    ['auth', '用户认证', s.log_write_auth !== false, '登录、认证与 QuickConnect。'],
    ['subtitle', '字幕', s.log_write_subtitle !== false, 'SRT、ASS、VTT 等字幕资源。'],
    ['asset', '静态资源', s.log_write_asset !== false, '脚本、样式、字体与 Web Manifest。'],
    ['websocket', 'WebSocket', s.log_write_websocket !== false, '实时连接请求。'],
  ];
  const fields = [
    ['node', '节点', s.log_write_node, s.log_display_node],
    ['user', '用户', s.log_write_user, s.log_display_user],
    ['category', '资源类别', s.log_write_category, s.log_display_category],
    ['status', 'HTTP 状态', s.log_write_status, s.log_display_status],
    ['ip', '客户端 IP', s.log_write_client_ip, s.log_display_client_ip],
    ['ua', '客户端 UA', s.log_write_ua, s.log_display_ua],
    ['upstream-ua', '上游 UA', s.log_write_upstream_ua, s.log_display_upstream_ua],
    ['backend-address', '后端地址（仅 authority）', s.log_write_backend_address, s.log_display_backend_address],
    ['timeline', '请求时间线', s.log_write_timeline, s.log_display_timeline],
  ];
  return `<section class="console-panel settings-panel"><header><h2>记录策略</h2><span>写入与查询统一控制</span></header>
    ${settingsCheck('setting-log-enabled', '开启日志写入与日志页显示', s.log_enabled)}
    <div class="settings-group"><span class="settings-label">日志级别</span><div class="settings-choice" id="log-level-choice" role="group" aria-label="日志级别"><button type="button" data-setting-choice="info" aria-pressed="${s.log_level === 'info'}" class="${s.log_level === 'info' ? 'active' : ''}">INFO</button><button type="button" data-setting-choice="error" aria-pressed="${s.log_level === 'error'}" class="${s.log_level === 'error' ? 'active' : ''}">ERROR</button></div></div>
    <details class="settings-disclosure"><summary><strong>保存周期与写入队列</strong><span>落盘、重试与资源占用</span></summary><div class="settings-grid">
      ${settingsNumber('setting-log-retention', '日志保存', s.log_retention_days, 1, 365, '天')}${settingsNumber('setting-log-batch', '单批写入大小', s.log_batch_size, 1, 100, '条')}
      ${settingsNumber('setting-log-retries', '写入重试次数', s.log_retry_count, 0, 10, '次')}${settingsNumber('setting-log-backoff', '重试退避', s.log_retry_backoff_ms, 0, 5000, 'ms')}
    </div></details>
  </section>
  <details class="console-panel settings-panel settings-disclosure"><summary><strong>请求资源类别</strong><span>按需记录播放、媒体和 API 请求</span></summary><p class="settings-panel-help">图片海报和媒体元数据默认不写入；启用后仅影响后续请求。</p><div class="settings-grid">${categories.map(([key, label, enabled, help]) => settingsCheck('setting-write-' + key, label, enabled, help)).join('')}</div></details>
  <div class="settings-two-column"><details class="console-panel settings-panel settings-disclosure"><summary><strong>写入字段</strong><span>仅影响后续新日志</span></summary><p class="settings-panel-help">取消后不会写入该字段；旧日志保持原样。</p><div class="settings-check-list">${fields.map(([key, label, write]) => settingsCheck('setting-write-' + key, label, write !== false)).join('')}</div></details>
  <details class="console-panel settings-panel settings-disclosure"><summary><strong>展示字段</strong><span>仅影响日志页列</span></summary><p class="settings-panel-help">隐藏显示列不会删除已写入的数据。</p><div class="settings-check-list">${fields.map(([key, label, , display]) => settingsCheck('setting-display-' + key, label, display !== false)).join('')}</div></details></div>
  ${settingsSaveBar()}`;
}
function settingsSaveBar(hint = '保存后应用到当前面板') { return `<div class="settings-save-bar"><span class="console-muted">${esc(hint)}</span><button class="console-button is-primary" type="button" id="settings-save">保存设置</button></div>`; }

function activeSettingChoice(id, fallback) {
  const active = document.querySelector(`#${id} button.active`);
  return active ? active.dataset.settingChoice : fallback;
}

function numericSetting(id, fallback) {
  const input = document.getElementById(id);
  return input ? Number(input.value) : fallback;
}

function checkedSetting(id, fallback) {
  const input = document.getElementById(id);
  return input ? input.checked : fallback;
}

function globalSettingsFormValues(section = globalSettingsSection, rawNumbers = false) {
  const values = {};
  for (const [key, id, type] of globalSettingsFormFields[section] || []) {
    const control = document.getElementById(id);
    if (!control) continue;
    values[key] = type === 'choice' ? activeSettingChoice(id, globalSettingsCache?.[key])
      : type === 'checked' ? control.checked : type === 'text' || rawNumbers ? control.value : Number(control.value);
  }
  return values;
}

function captureGlobalSettingsDraft() {
  if (!globalSettingsCache || Router.current !== 'global-settings' || globalSettingsFormBaseline.section !== globalSettingsSection) return;
  const values = globalSettingsFormValues(globalSettingsSection, true);
  const draft = {};
  for (const [key, value] of Object.entries(values)) {
    if (value !== globalSettingsFormBaseline.values[key]) draft[key] = value;
  }
  if (Object.keys(draft).length) globalSettingsDrafts.set(globalSettingsSection, draft);
  else globalSettingsDrafts.delete(globalSettingsSection);
}

async function saveGlobalSettings() {
  if (globalSettingsSaving || !globalSettingsCache) return;
  captureGlobalSettingsDraft();
  const section = globalSettingsSection;
  const submittedValues = globalSettingsFormValues(section, true);
  const s = globalSettingsFormValues();
  const button = document.getElementById('settings-save');
  if (!button) return;
  globalSettingsSaving = true;
  globalSettingsLoadGeneration += 1;
  globalSettingsModificationRevision += 1;
  button.disabled = true;
  try {
    const settings = await API.saveSystemSettings(s);
    globalSettingsModificationRevision += 1;
    if (!settings) return;
    captureGlobalSettingsDraft();
    const draft = { ...(globalSettingsDrafts.get(section) || {}) };
    for (const key of Object.keys(draft)) if (draft[key] === submittedValues[key]) delete draft[key];
    if (Object.keys(draft).length) globalSettingsDrafts.set(section, draft);
    else globalSettingsDrafts.delete(section);
    globalSettingsCache = settings;
    applySystemUISettings(globalSettingsCache);
    Toast.success(section === 'access' ? '地区策略已保存，已通知在线 Agent 拉取' : '全局设置已保存');
    if (Router.current === 'global-settings') paintGlobalSettings(document.getElementById('page-global-settings'));
  } catch (error) {
    Toast.error('保存失败：' + error.message);
  } finally {
    globalSettingsSaving = false;
    const activeButton = document.getElementById('settings-save');
    if (activeButton) activeButton.disabled = false;
    if (button.isConnected) button.disabled = false;
  }
}

function formatPanelAddressPreview(panelDomain, listenPort) {
  const domain = String(panelDomain || '').trim().replace(/^\*\./, '');
  if (!domain) return '—';
  const port = Number(listenPort) || 9090;
  return `https://${domain}${port === 443 ? '' : `:${port}`}`;
}

async function renderTLSSettings() {
  const page = document.getElementById('page-settings-tls');
  if (!page) return;
  const generation = ++tlsSettingsRenderGeneration;
  page.innerHTML = settingsPageFrame('tls', 'TLS 与域名', '管理面板地址、HTTPS 证书与自动续签。', '<div class="console-panel settings-loading">正在读取 TLS 配置…</div>');
  bindGlobalSettingsNav(page);
  try {
    let status = await API.panelCertificate();
    if (!status) return;
    if (generation !== tlsSettingsRenderGeneration || Router.current !== 'settings-tls' || !page.isConnected) return;
    const initialListenPort = status.listen_port || status.active_listen_port || 9090;
    page.innerHTML = settingsPageFrame('tls', 'TLS 与域名', '管理面板地址、HTTPS 证书与自动续签。', `
      <section class="console-panel settings-panel tls-overview"><header><h2>证书状态</h2><span class="console-status ${status.configured ? 'is-online' : ''}">${status.configured ? '已配置' : '未配置'}</span></header><div class="global-settings-status" id="p-panel-certificate-status">${renderPanelCertificateStatus(status)}</div></section>
      <section class="console-panel settings-panel"><header><h2>访问地址</h2><span>先保存，再申请证书</span></header><div class="settings-grid">
        <label class="settings-field"><span>面板访问域名</span><div><input type="text" class="form-input" id="p-panel-domain" maxlength="255" value="${esc(status.panel_domain || '')}" placeholder="panel.example.com" autocomplete="off" autocapitalize="none" spellcheck="false"></div><small>填写面板完整域名。</small></label>
        <label class="settings-field"><span>节点泛域名</span><div><input type="text" class="form-input" id="p-wildcard-domain" maxlength="255" value="${esc(status.wildcard_domain || (status.route_domain ? `*.${status.route_domain}` : ''))}" placeholder="*.example.com" autocomplete="off" autocapitalize="none" spellcheck="false"></div><small>证书覆盖节点泛域名及面板精确域名。</small></label>
        <label class="settings-field"><span>面板监听端口</span><div><input type="number" class="form-input" id="p-panel-listen-port" min="1" max="65535" step="1" value="${esc(String(initialListenPort))}"></div><small>修改后需重启；Docker host 网络与防火墙须放行端口。</small></label>
        <div class="settings-field"><span>启用后的面板地址</span><div class="tls-address-preview console-mono" id="p-panel-address-preview">${esc(formatPanelAddressPreview(status.panel_domain || '', initialListenPort))}</div></div>
      </div><div class="settings-save-bar"><button class="console-button" type="button" id="p-cert-save">保存设置</button></div></section>
      <section class="console-panel settings-panel"><header><h2>申请证书</h2><span>${status.acme_staging ? 'ACME 测试环境' : 'Cloudflare DNS-01'}</span></header><div class="settings-grid">
        <label class="settings-field"><span>ACME 邮箱</span><div><input type="email" class="form-input" id="p-acme-email" autocomplete="email" maxlength="254" value="${esc(status.acme_email || '')}" placeholder="admin@example.com"></div></label>
        <label class="settings-field"><span>DNS 服务商</span><div><select class="form-select" id="p-acme-provider"><option value="cloudflare">Cloudflare DNS</option></select></div></label>
        <label class="settings-field settings-field-wide"><span>DNS API Token</span><div><input type="text" class="form-input mono" id="p-acme-token" autocomplete="off" maxlength="512" value="${esc(status.dns_api_token || '')}" placeholder="Cloudflare DNS API Token"></div><small>登录管理员可查看 Token；服务器加密保存并用于自动续签。</small></label>
      </div><details class="settings-disclosure"><summary><strong>测试环境与证书说明</strong><span>正式证书不会在测试中被替换</span></summary><div class="settings-disclosure-body"><label class="settings-check"><input type="checkbox" id="p-acme-staging" ${status.acme_staging ? 'checked' : ''}><span>ACME 测试环境</span></label><p class="settings-panel-help">测试环境只验证 ACME 和 DNS-01，不会替换当前正式证书，也不会启用自动续签。申请前请将节点泛域名解析到本机。</p></div></details>
      <div class="settings-save-bar tls-settings-actions">
        ${status.restart_required && ((status.configured && (status.certificate_matches_configured_domain ?? status.certificate_current) && status.certificate_valid) || (!status.configured && status.listen_port !== status.active_listen_port)) ? `<button class="console-button is-danger" type="button" id="p-cert-restart">${status.configured ? '启用 HTTPS 并重启' : '重启应用'}</button>` : ''}
        <button class="console-button is-primary" type="button" id="p-cert-issue" ${status.available === false || status.issuing || !status.settings_configured ? 'disabled' : ''}>申请证书</button>
      </div></section>`);    bindGlobalSettingsNav(page);
    let formRevision = 0;
    const get = id => document.getElementById(`p-${id}`);
    const refreshPreview = () => {
      get('panel-address-preview').textContent = formatPanelAddressPreview(get('panel-domain').value, get('panel-listen-port').value);
    };
    ['panel-domain', 'wildcard-domain', 'panel-listen-port', 'acme-email', 'acme-token', 'acme-staging'].forEach(id => {
      const field = get(id);
      field.addEventListener('input', () => { formRevision++; });
      field.addEventListener('change', () => { formRevision++; });
      if (['panel-domain', 'wildcard-domain', 'panel-listen-port'].includes(id)) field.addEventListener('input', refreshPreview);
    });
    const restartButton = get('cert-restart');
    if (restartButton) restartButton.onclick = async () => {
      if (!window.confirm('重启会短暂中断面板和所有站点连接，确定现在重启吗？')) return;
      restartButton.disabled = true;
      restartButton.textContent = '正在重启…';
      try {
        const result = await API.restartSystem();
        if (!result || generation !== tlsSettingsRenderGeneration || Router.current !== 'settings-tls') return;
        Toast.success('重启请求已发送，正在等待 HTTPS 服务恢复');
        await waitForPanelRestart(result.redirect_url);
      } catch (error) {
        if (generation !== tlsSettingsRenderGeneration || Router.current !== 'settings-tls') return;
        Toast.error(error.message);
      } finally {
        if (generation === tlsSettingsRenderGeneration && Router.current === 'settings-tls' && restartButton.isConnected) {
          restartButton.disabled = false;
          restartButton.textContent = status.configured ? '启用 HTTPS 并重启' : '重启应用';
        }
      }
    };
    const settingsPayload = () => ({
      panel_domain: get('panel-domain').value.trim(),
      wildcard_domain: get('wildcard-domain').value.trim(),
      listen_port: Number(get('panel-listen-port').value),
    });
    get('cert-save').onclick = async () => {
      const button = get('cert-save');
      const payload = settingsPayload();
      if (!payload.panel_domain || !payload.wildcard_domain || !Number.isInteger(payload.listen_port) || payload.listen_port < 1 || payload.listen_port > 65535) {
        Toast.error('请填写面板域名、节点泛域名和有效监听端口');
        return;
      }
      button.disabled = true;
      button.textContent = '保存中…';
      const submittedRevision = formRevision;
      try {
        const savedStatus = await API.savePanelSettings(payload);
        if (!savedStatus || generation !== tlsSettingsRenderGeneration || Router.current !== 'settings-tls') return;
        status = savedStatus && typeof savedStatus === 'object' && savedStatus.panel_domain
          && savedStatus.wildcard_domain && Number.isInteger(savedStatus.listen_port)
          ? savedStatus : { ...status, ...payload, ...(savedStatus && typeof savedStatus === 'object' ? savedStatus : {}) };
        Toast.success('面板设置已保存；证书会覆盖面板域名和节点站点泛域名');
        if (formRevision === submittedRevision) {
          await renderTLSSettings();
        } else {
          const issueButton = get('cert-issue');
          if (issueButton && status.settings_configured && status.available !== false && !status.issuing) {
            issueButton.disabled = false;
          }
        }
      } catch (error) {
        if (generation !== tlsSettingsRenderGeneration || Router.current !== 'settings-tls') return;
        Toast.error(error.message);
      } finally {
        if (generation === tlsSettingsRenderGeneration && Router.current === 'settings-tls' && page.isConnected && button.isConnected) {
          button.disabled = false;
          button.textContent = '保存设置';
        }
      }
    };
    get('cert-issue').onclick = async () => {
      const button = get('cert-issue');
      const tokenInput = get('acme-token');
      const settingsPayloadValue = settingsPayload();
      const savedWildcard = String(status.wildcard_domain || '').toLowerCase().replace(/^\*\./, '');
      const formWildcard = settingsPayloadValue.wildcard_domain.toLowerCase().replace(/^\*\./, '');
      if (settingsPayloadValue.panel_domain.toLowerCase().replace(/\.$/, '') !== String(status.panel_domain || '').toLowerCase().replace(/\.$/, '') || formWildcard !== savedWildcard || settingsPayloadValue.listen_port !== Number(status.listen_port)) {
        Toast.error('请先点击“保存设置”，再申请证书');
        return;
      }
      const payload = {
        email: get('acme-email').value.trim(),
        dns_provider: get('acme-provider').value,
        dns_api_token: tokenInput.value.trim(),
        staging: get('acme-staging').checked,
      };
      if (!payload.email || !payload.dns_api_token) {
        Toast.error('请填写 ACME 邮箱和 DNS API Token');
        return;
      }
      button.disabled = true;
      button.textContent = '申请中…';
      const submittedRevision = formRevision;
      try {
        const updated = await API.requestPanelCertificate(payload);
        if (!updated || generation !== tlsSettingsRenderGeneration || Router.current !== 'settings-tls') return;
        Toast.success(updated.staging_tested ? 'ACME 测试成功；正式证书未替换' : (updated.certificate_reused ? '证书与当前面板域名一致，继续使用现有证书' : (updated.restart_required ? '证书已签发，请点击重启按钮' : '证书已签发并热加载')));
        if (formRevision === submittedRevision) await renderTLSSettings();
      } catch (error) {
        if (generation !== tlsSettingsRenderGeneration || Router.current !== 'settings-tls') return;
        Toast.error(error.message);
      } finally {
        if (generation === tlsSettingsRenderGeneration && Router.current === 'settings-tls' && page.isConnected && button.isConnected) {
          button.disabled = false;
          button.textContent = '申请证书';
        }
      }
    };
  } catch (error) {
    if (generation !== tlsSettingsRenderGeneration || Router.current !== 'settings-tls' || !page.isConnected) return;
    page.innerHTML = settingsPageFrame('tls', 'TLS 与域名', '管理面板地址、HTTPS 证书与自动续签。', `<section class="console-panel settings-panel"><p class="settings-load-error" role="alert">读取 TLS 状态失败：${esc(error.message)}</p><button class="console-button" type="button" id="tls-settings-retry">重新读取</button></section>`);
    bindGlobalSettingsNav(page);
    const retry = page.querySelector('#tls-settings-retry');
    if (retry) retry.onclick = renderTLSSettings;
  }
}
