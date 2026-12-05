let modalIntentGeneration = 0;
let modalCurrentIntent = null;

function beginModalIntent(owner) {
  const intent = {
    generation: ++modalIntentGeneration,
    owner: owner || '',
    route: typeof Router === 'undefined' ? null : Router.current,
  };
  modalCurrentIntent = intent;
  return intent;
}

function isModalIntentCurrent(intent) {
  return !!intent && intent === modalCurrentIntent && intent.generation === modalIntentGeneration
    && (typeof Router === 'undefined' || Router.current === intent.route);
}

function invalidateModalIntent(owner) {
  if (owner && modalCurrentIntent?.owner !== owner) return false;
  modalCurrentIntent = null;
  modalIntentGeneration += 1;
  return true;
}

(function() {
  'use strict';

  const loginEl = document.getElementById('page-login');
  const shellEl = document.getElementById('app-shell');
  const loginFooterEl = document.getElementById('login-footer');
  const loginButtonEl = document.getElementById('btn-login');
  const setupTokenGroupEl = document.getElementById('setup-token-group');
  const setupTokenInputEl = document.getElementById('inp-setup-token');
  const sidebarToggleEl = document.getElementById('sidebar-toggle');
  const sidebarDrawerCloseEl = document.getElementById('sidebar-drawer-close');
  const sidebarStorageKey = 'meridian-sidebar-expanded';
  let sidebarPinned = false;
  let dashboardRefreshTimer = null;
  let appBootstrapped = false;
  let modalBackdropClosable = false;
  let modalPreviousFocus = null;
  let authStatus = {
    needs_setup: false,
    mode: 'single_admin',
    jwt_secret_ephemeral: false,
    setup_token_required: false,
  };

  function storedSidebarExpanded() {
    try {
      return !window.localStorage || window.localStorage.getItem(sidebarStorageKey) !== 'false';
    } catch (_) {
      return true;
    }
  }

  function setSidebarExpanded(expanded, persist) {
    expanded = !!expanded;
    shellEl.classList.toggle('sidebar-expanded', expanded);
    if (persist && !isMobileSidebar()) {
      sidebarPinned = expanded;
      try {
        if (window.localStorage) window.localStorage.setItem(sidebarStorageKey, String(expanded));
      } catch (_) {}
    }
    updateSidebarToggleState();
  }

  sidebarPinned = storedSidebarExpanded();
  setSidebarExpanded(!isMobileSidebar() && sidebarPinned, false);
  if (sidebarToggleEl) {
    sidebarToggleEl.addEventListener('click', function() {
      if (isMobileSidebar()) {
        setSidebarExpanded(!shellEl.classList.contains('sidebar-expanded'), false);
        return;
      }
      sidebarPinned = !sidebarPinned;
      setSidebarExpanded(sidebarPinned, true);
    });
  }
  if (sidebarDrawerCloseEl) sidebarDrawerCloseEl.addEventListener('click', () => setSidebarExpanded(false, true));

  window.addEventListener('resize', function() {
    if (isMobileSidebar()) {
      setSidebarExpanded(false, false);
      return;
    }
    setSidebarExpanded(sidebarPinned, false);
  });

  const dismissMobileDrawer = () => {
    if (window.matchMedia && window.matchMedia('(max-width: 768px)').matches && shellEl.classList.contains('sidebar-expanded')) {
      setSidebarExpanded(false, true);
    }
  };
  if (typeof document.querySelector === 'function') {
    document.querySelector('.main')?.addEventListener('click', dismissMobileDrawer);
    document.querySelector('.app-header')?.addEventListener('click', event => {
      if (!event.target.closest('#sidebar-toggle')) dismissMobileDrawer();
    });
  }

  document.querySelectorAll('.sidebar a[href^="#"]').forEach(link => {
    link.addEventListener('click', function() {
      if (window.matchMedia && window.matchMedia('(max-width: 768px)').matches) {
        setSidebarExpanded(false, true);
      }
    });
  });

  window.openModal = function(options) {
    const intent = options?.intent || beginModalIntent();
    if (!isModalIntentCurrent(intent)) return;
    modalBackdropClosable = !!(options && options.closeOnBackdrop);
    modalPreviousFocus = document.activeElement;
    const overlay = document.getElementById('modal-overlay');
    const modal = document.getElementById('modal');
    modal.className = 'modal';
    if (options && options.modalClass) modal.classList.add(options.modalClass);
    overlay.scrollTop = 0;
    document.getElementById('modal-body').scrollTop = 0;
    overlay.classList.add('active');
    overlay.setAttribute('aria-hidden', 'false');
    document.body.classList.add('modal-open');
    const focusForm = () => {
      if (!isModalIntentCurrent(intent) || !overlay.classList.contains('active') || typeof modal.querySelectorAll !== 'function') return;
      const fields = Array.from(modal.querySelectorAll('input, select, textarea, button, a[href], [tabindex]'))
        .filter(element => !element.disabled && element.tabIndex >= 0 && element.getClientRects().length > 0);
      const preferred = fields.find(element => element.matches('input:not([type="hidden"]), select, textarea')) || fields[0];
      preferred?.focus();
    };
    if (typeof requestAnimationFrame === 'function') requestAnimationFrame(focusForm);
    else focusForm();
  };

  window.closeModal = function(options) {
    if (options?.intent && !isModalIntentCurrent(options.intent)) return;
    invalidateModalIntent();
    modalBackdropClosable = false;
    const overlay = document.getElementById('modal-overlay');
    overlay.classList.remove('active');
    overlay.setAttribute('aria-hidden', 'true');
    document.body.classList.remove('modal-open');
    if (options?.restoreFocus !== false && modalPreviousFocus && modalPreviousFocus.isConnected) {
      modalPreviousFocus.focus({ preventScroll: true });
    } else if (overlay.contains(document.activeElement)) {
      document.activeElement?.blur();
    }
    modalPreviousFocus = null;
  };

  document.getElementById('modal-overlay').addEventListener('click', function(e) {
    if (e.target === this && modalBackdropClosable) closeModal();
  });

  document.getElementById('modal-close').addEventListener('click', closeModal);
  document.getElementById('modal')?.addEventListener('keydown', event => {
    if (event.key !== 'Tab' || !document.getElementById('modal-overlay').classList.contains('active')) return;
    const modal = document.getElementById('modal');
    const fields = Array.from(modal.querySelectorAll('button, a[href], input, select, textarea, [tabindex]'))
      .filter(element => !element.disabled && element.tabIndex >= 0 && element.getClientRects().length > 0);
    const first = fields[0], last = fields.at(-1);
    if (!first) return;
    if (!modal.contains(document.activeElement) || event.shiftKey && document.activeElement === first || !event.shiftKey && document.activeElement === last) {
      event.preventDefault();
      (event.shiftKey ? last : first).focus();
    }
  });

  document.addEventListener('keydown', function(e) {
    if (e.key === 'Escape' && document.getElementById('modal-overlay').classList.contains('active')) closeModal();
    else if (e.key === 'Escape' && isMobileSidebar() && shellEl.classList.contains('sidebar-expanded')) {
      setSidebarExpanded(false, false);
      sidebarToggleEl?.focus();
    }
  });

  async function checkAuth() {
    try {
      const res = await API.checkSetup();
      authStatus = Object.assign({}, authStatus, res || {});
      if (res.needs_setup) {
        showSetupMode();
        return;
      }
      if (res.authenticated) {
        API.setSession(res);
        enterApp();
        return;
      }
    } catch (e) {
      // Server not available, just show login
    }

    showLoginMode();
  }

  function renderLoginFooter(isSetup) {
    const lines = [];
    if (authStatus.mode === 'single_admin') {
      lines.push(isSetup
        ? '当前为单管理员模式，请创建唯一的管理员账号。'
        : '当前为单管理员模式。');
    } else {
      lines.push(isSetup
        ? '首次使用，请创建管理员账号。'
        : '请输入管理员账户信息登录。');
    }

    if (authStatus.jwt_secret_ephemeral) {
      lines.push('<span class="login-note warn">当前未固定 JWT_SECRET，服务重启后需要重新登录。</span>');
    }

    return lines.join('');
  }

  function showSetupMode() {
    loginButtonEl.textContent = '注册';
    loginButtonEl.disabled = false;
    loginFooterEl.innerHTML = renderLoginFooter(true);
    loginEl._isSetup = true;
    setupTokenGroupEl.hidden = !authStatus.setup_token_required;
    setupTokenInputEl.required = !!authStatus.setup_token_required;
    document.body.classList.remove('auth-checking');
  }

  function showLoginMode() {
    loginButtonEl.textContent = '登录';
    loginButtonEl.disabled = false;
    loginFooterEl.innerHTML = renderLoginFooter(false);
    loginEl._isSetup = false;
    setupTokenGroupEl.hidden = true;
    setupTokenInputEl.required = false;
    document.body.classList.remove('auth-checking');
  }

  function startDashboardRefresh() {
    if (dashboardRefreshTimer) clearInterval(dashboardRefreshTimer);
    dashboardRefreshTimer = null;
    if (typeof startDashboardRefreshTimers === 'function') startDashboardRefreshTimers();
  }

  function stopDashboardRefresh() {
    if (dashboardRefreshTimer) clearInterval(dashboardRefreshTimer);
    dashboardRefreshTimer = null;
    if (typeof stopDashboardRefreshTimers === 'function') stopDashboardRefreshTimers();
  }

  function teardownAppRuntime() {
    stopDashboardRefresh();
    if (typeof stopDashSSE === 'function') stopDashSSE();
    if (typeof stopSitesRefresh === 'function') stopSitesRefresh();
    if (typeof stopRequestLogRefresh === 'function') stopRequestLogRefresh();
    if (typeof stopWatchHistoryRefresh === 'function') stopWatchHistoryRefresh();
    if (typeof stopTMDBCacheRefresh === 'function') stopTMDBCacheRefresh();
    if (typeof stopNodesRefresh === 'function') stopNodesRefresh();
    // Keep cleanup compatible with cached clients that still have the retired
    // traffic page script loaded; the page is no longer registered or linked.
    if (typeof stopTrafficRefresh === 'function') stopTrafficRefresh();
  }

  function isMobileSidebar() {
    return !!(window.matchMedia && window.matchMedia('(max-width: 768px)').matches);
  }

  function updateSidebarToggleState() {
    if (!sidebarToggleEl) return;
    const expanded = shellEl.classList.contains('sidebar-expanded');
    const mobile = isMobileSidebar();
    const label = mobile
      ? (expanded ? '关闭导航栏' : '打开导航栏')
      : (expanded ? '收起侧边栏' : '展开侧边栏');
    sidebarToggleEl.setAttribute('aria-expanded', String(expanded));
    sidebarToggleEl.setAttribute('aria-pressed', String(mobile ? expanded : sidebarPinned));
    sidebarToggleEl.setAttribute('aria-label', label);
    sidebarToggleEl.title = label;
    sidebarToggleEl.classList.toggle('is-expanded', expanded);
    sidebarToggleEl.classList.toggle('is-pinned', !mobile && sidebarPinned);
  }

  function loginErrorMessage(error) {
    const message = String(error && error.message || '登录失败');
    if (message.includes('too many login attempts') || message.includes('登录尝试次数过多')) {
      return '登录尝试次数过多，请稍后重试';
    }
    if (message === 'invalid username or password' || message === '用户名或密码错误') {
      return '用户名或密码错误';
    }
    return message;
  }

  document.getElementById('loginForm').addEventListener('submit', async function(e) {
    e.preventDefault();
    const username = document.getElementById('inp-username').value.trim();
    const password = document.getElementById('inp-password').value;
    const setupToken = setupTokenInputEl.value.trim();

    if (!username || !password) {
      Toast.error('请填写用户名和密码');
      return;
    }

    if (loginEl._isSetup && password.length < 12) {
      Toast.error('管理员密码至少需要 12 位');
      return;
    }

    if (loginEl._isSetup && authStatus.setup_token_required && !setupToken) {
      Toast.error('请填写安装时显示或部署环境中设置的初始化令牌');
      return;
    }

    loginButtonEl.disabled = true;
    loginButtonEl.textContent = '处理中...';

    try {
      let res;
      if (loginEl._isSetup) {
        res = await API.setup(username, password, setupToken);
        Toast.success('管理员创建成功');
      } else {
        res = await API.login(username, password);
        Toast.success('欢迎回来, ' + res.username + '!');
      }
      API.setSession(res);
      document.getElementById('inp-password').value = '';
      setupTokenInputEl.value = '';
      enterApp();
    } catch (err) {
      Toast.error(loginErrorMessage(err));
      loginButtonEl.disabled = false;
      loginButtonEl.textContent = loginEl._isSetup ? '注册' : '登录';
    }
  });

  function enterApp() {
    loginEl.classList.add('hidden');
    shellEl.classList.add('active');

    const avatar = document.getElementById('avatar-initial');
    if (avatar) avatar.textContent = (API.username || 'A')[0].toUpperCase();
    const sidebarAvatar = document.getElementById('sidebar-avatar-initial');
    if (sidebarAvatar) sidebarAvatar.textContent = (API.username || 'A')[0].toUpperCase();
    const username = document.getElementById('sidebar-username');
    if (username) username.textContent = API.username || '管理员';
    const topbarUsername = document.getElementById('topbar-username');
    if (topbarUsername) topbarUsername.textContent = API.username || '管理员';
    API.ingressCapabilities().then(capabilities => {
      if (!capabilities || !capabilities.app_version) return;
      ['sidebar-version', 'sidebar-footer-version', 'topbar-version'].forEach(id => {
        const version = document.getElementById(id);
        if (version) version.textContent = capabilities.app_version;
      });
    }).catch(() => {});

    if (!appBootstrapped) {
      Router.register('dashboard', renderDashboard);
      Router.register('sites', renderSites);
      Router.register('nodes', renderNodes);
      Router.register('request-logs', renderRequestLogs);
      Router.register('watch-history', renderWatchHistory);
      Router.register('telegram-report', renderTelegramReport);
      Router.register('settings-tls', renderTLSSettings);
      Router.register('settings-tmdb', renderTMDBSettings);
      Router.register('global-settings', renderGlobalSettings);
      Router.register('backup-restore', renderBackupRestore);
      Router.register('account', renderAccount);
      if (typeof renderDiag === 'function') {
        Router.register('diagnostics', renderDiag);
      } else {
        console.error('renderDiag is not defined; diagnostics page script failed to load');
        Router.register('diagnostics', function() {
          var page = document.getElementById('page-diagnostics');
          if (page) {
            page.innerHTML = '<div class="diag-card diag-card-wide"><div class="diag-empty">诊断页面脚本加载失败，请强制刷新浏览器缓存后重试。</div></div>';
          }
        });
      }
      Router.init();
      loadAppliedSystemSettings();
      appBootstrapped = true;
    }

    Router.resolve();
    if (typeof requestAnimationFrame === 'function' && typeof Router.syncCapsuleSlider === 'function') {
      requestAnimationFrame(() => Router.syncCapsuleSlider(true));
    }
    startDashboardRefresh();
    document.body.classList.remove('auth-checking');
  }

  async function logoutApp() {
    if (!confirm('确认退出登录？')) return;

    teardownAppRuntime();
    await API.logout();
    loginEl.classList.remove('hidden');
    shellEl.classList.remove('active');
    showLoginMode();
    document.getElementById('inp-password').value = '';
    Toast.info('已退出登录');
  }

  window.logoutMeridian = logoutApp;
  document.getElementById('avatar-btn').addEventListener('click', function() {
    if (window.matchMedia && window.matchMedia('(max-width: 768px)').matches) {
      setSidebarExpanded(false, true);
    }
  });

  function initCursorSpotlight() {
    if (
      typeof window === 'undefined'
      || typeof document === 'undefined'
      || typeof document.createElement !== 'function'
      || !document.body
      || typeof document.body.appendChild !== 'function'
      || typeof requestAnimationFrame !== 'function'
    ) {
      return;
    }

    const reducedMotion = typeof window.matchMedia === 'function'
      ? window.matchMedia('(prefers-reduced-motion: reduce)')
      : null;

    const existing = typeof document.getElementById === 'function'
      ? document.getElementById('cursor-spotlight')
      : null;
    const layer = existing && existing.parentNode ? existing : document.createElement('div');
    if (!existing || !existing.parentNode) {
      layer.id = 'cursor-spotlight';
      layer.className = 'cursor-spotlight';
      layer.setAttribute('aria-hidden', 'true');
      const halo = document.createElement('div');
      halo.className = 'cursor-spotlight-halo';
      const core = document.createElement('div');
      core.className = 'cursor-spotlight-core';
      layer.appendChild(halo);
      layer.appendChild(core);
      if (document.body.firstChild && typeof document.body.insertBefore === 'function') {
        document.body.insertBefore(layer, document.body.firstChild);
      } else {
        document.body.appendChild(layer);
      }
    }

    const existingSheen = typeof document.getElementById === 'function'
      ? document.getElementById('cursor-spotlight-sheen')
      : null;
    const sheenLayer = existingSheen && existingSheen.parentNode ? existingSheen : document.createElement('div');
    if (!existingSheen || !existingSheen.parentNode) {
      sheenLayer.id = 'cursor-spotlight-sheen';
      sheenLayer.className = 'cursor-spotlight-sheen';
      sheenLayer.setAttribute('aria-hidden', 'true');
      const sheenOrb = document.createElement('div');
      sheenOrb.className = 'cursor-spotlight-sheen-orb';
      sheenLayer.appendChild(sheenOrb);
      document.body.appendChild(sheenLayer);
    }

    const haloEl = typeof layer.querySelector === 'function'
      ? layer.querySelector('.cursor-spotlight-halo')
      : null;
    const coreEl = typeof layer.querySelector === 'function'
      ? layer.querySelector('.cursor-spotlight-core')
      : null;
    const sheenOrbEl = typeof sheenLayer.querySelector === 'function'
      ? sheenLayer.querySelector('.cursor-spotlight-sheen-orb')
      : null;
    if (!haloEl || !coreEl || !sheenOrbEl) return;

    let targetX = 0;
    let targetY = 0;
    let haloX = 0;
    let haloY = 0;
    let coreX = 0;
    let coreY = 0;
    let initialized = false;
    let visible = false;
    let rafId = 0;

    function isDisabled() {
      return !!(reducedMotion && reducedMotion.matches);
    }

    function applyTransforms() {
      haloEl.style.transform = `translate3d(${haloX.toFixed(1)}px, ${haloY.toFixed(1)}px, 0) translate3d(-50%, -50%, 0)`;
      const coreTransform = `translate3d(${coreX.toFixed(1)}px, ${coreY.toFixed(1)}px, 0) translate3d(-50%, -50%, 0)`;
      coreEl.style.transform = coreTransform;
      sheenOrbEl.style.transform = coreTransform;
    }

    function stopAnimation() {
      if (rafId && typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(rafId);
      }
      rafId = 0;
    }

    function hideSpotlight() {
      visible = false;
      layer.classList.remove('is-visible', 'is-pressed');
      sheenLayer.classList.remove('is-visible', 'is-pressed');
    }

    function step() {
      rafId = 0;
      if (isDisabled()) {
        hideSpotlight();
        return;
      }

      haloX += (targetX - haloX) * 0.14;
      haloY += (targetY - haloY) * 0.14;
      coreX += (targetX - coreX) * 0.24;
      coreY += (targetY - coreY) * 0.24;

      const haloDone = Math.abs(targetX - haloX) < 0.35 && Math.abs(targetY - haloY) < 0.35;
      const coreDone = Math.abs(targetX - coreX) < 0.25 && Math.abs(targetY - coreY) < 0.25;
      if (haloDone) {
        haloX = targetX;
        haloY = targetY;
      }
      if (coreDone) {
        coreX = targetX;
        coreY = targetY;
      }

      applyTransforms();

      if (!haloDone || !coreDone) {
        rafId = requestAnimationFrame(step);
      }
    }

    function schedule() {
      if (!rafId) rafId = requestAnimationFrame(step);
    }

    function handlePointerMove(event) {
      if (isDisabled()) return;
      if (event && event.pointerType === 'touch') return;
      if (typeof event?.clientX !== 'number' || typeof event?.clientY !== 'number') return;

      targetX = event.clientX;
      targetY = event.clientY;

      if (!initialized) {
        initialized = true;
        haloX = targetX;
        haloY = targetY;
        coreX = targetX;
        coreY = targetY;
        applyTransforms();
      }

      if (!visible) {
        visible = true;
        layer.classList.add('is-visible');
        sheenLayer.classList.add('is-visible');
      }
      schedule();
    }

    function handlePointerDown(event) {
      if (isDisabled() || (event && event.pointerType === 'touch')) return;
      layer.classList.add('is-pressed');
      sheenLayer.classList.add('is-pressed');
    }

    function handlePointerUp() {
      layer.classList.remove('is-pressed');
      sheenLayer.classList.remove('is-pressed');
    }

    function handlePointerOut(event) {
      if (!event || !event.relatedTarget) {
        hideSpotlight();
      }
    }

    function handleVisibilityChange() {
      if (document.hidden) {
        stopAnimation();
        hideSpotlight();
      }
    }

    function handleMediaChange() {
      if (isDisabled()) {
        stopAnimation();
        hideSpotlight();
      }
    }

    if (typeof window.addEventListener === 'function') {
      window.addEventListener('pointermove', handlePointerMove, { passive: true });
      window.addEventListener('pointerdown', handlePointerDown, { passive: true });
      window.addEventListener('pointerup', handlePointerUp, { passive: true });
      window.addEventListener('pointercancel', handlePointerUp, { passive: true });
      window.addEventListener('mouseout', handlePointerOut, { passive: true });
      window.addEventListener('blur', hideSpotlight, { passive: true });
    }
    if (typeof document.addEventListener === 'function') {
      document.addEventListener('visibilitychange', handleVisibilityChange);
    }
    if (reducedMotion) {
      if (typeof reducedMotion.addEventListener === 'function') reducedMotion.addEventListener('change', handleMediaChange);
      else if (typeof reducedMotion.addListener === 'function') reducedMotion.addListener(handleMediaChange);
    }
  }

  initCursorSpotlight();

  checkAuth();
})();
