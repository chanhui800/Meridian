const Router = {
  routes: Object.create(null),
  current: null,
  initialized: false,
  pageMeta: {
    dashboard: ['仪表盘', '反代服务运行概览'],
    sites: ['站点管理', '管理入口、回源与站点策略'],
    nodes: ['节点调度', '管理独立 Agent、流量周期与调度选择'],
    'request-logs': ['日志记录', '检索客户端请求与视频流记录'],
    'watch-history': ['观看历史', '查看各站点最近播放记录与媒体信息'],
    'telegram-report': ['Telegram 日报', '配置请求与流量数据的定时通知'],
    'settings-tls': ['TLS 设置', '管理面板域名、监听端口与证书'],
    'settings-tmdb': ['TMDB 设置', '配置媒体资料与海报补全'],
    'global-settings': ['全局设置', ''],
    'backup-restore': ['备份与恢复', '创建加密备份或恢复 Meridian 数据'],
    account: ['账户', '查看账户信息并修改用户名或密码'],
    diagnostics: ['故障诊断', '检查入口、回源与运行状态'],
  },
  parentRoutes: new Set(['settings-tls', 'settings-tmdb', 'telegram-report', 'diagnostics', 'backup-restore']),

  register(path, handler) {
    this.routes[path] = handler;
  },

  navigate(path) {
    location.hash = path;
  },

  resolve() {
    const hash = location.hash.slice(1) || 'dashboard';
    if (hash === 'traffic') {
      location.hash = 'dashboard';
      return;
    }
    const previous = this.current;

    if (previous === 'dashboard' && hash !== 'dashboard' && typeof stopDashSSE === 'function') {
      stopDashSSE();
    }
    if (previous === 'request-logs' && hash !== 'request-logs' && typeof stopRequestLogRefresh === 'function') {
      stopRequestLogRefresh();
    }
    if (previous === 'watch-history' && hash !== 'watch-history' && typeof stopWatchHistoryRefresh === 'function') {
      stopWatchHistoryRefresh();
    }
    if (previous === 'settings-tmdb' && hash !== 'settings-tmdb' && typeof stopTMDBCacheRefresh === 'function') {
      stopTMDBCacheRefresh();
    }
    if (previous === 'sites' && hash !== 'sites' && typeof stopSitesRefresh === 'function') {
      stopSitesRefresh();
    }
    if (previous === 'nodes' && hash !== 'nodes' && typeof stopNodesRefresh === 'function') {
      stopNodesRefresh();
    }

    if (previous !== hash && typeof invalidateModalIntent === 'function') {
      if (document.getElementById('modal-overlay')?.classList?.contains('active')
          && document.getElementById('modal')?.classList?.contains('node-icon-quick-modal')) {
        closeModal({ restoreFocus: false });
      } else invalidateModalIntent();
    }
    this.current = hash;
    document.body?.classList?.add('console-shell');
    if (previous !== hash) {
      window.scrollTo?.({ top: 0, left: 0, behavior: 'instant' });
    }

    let activeNav = null;
    document.querySelectorAll('.topnav-link').forEach(link => {
      const active = link.dataset.page === hash || (link.dataset.page === 'global-settings' && this.parentRoutes.has(hash));
      link.classList.toggle('active', active);
      if (typeof link.setAttribute === 'function' && typeof link.removeAttribute === 'function') {
        if (active) link.setAttribute('aria-current', 'page');
        else link.removeAttribute('aria-current');
      }
      if (active) activeNav = link;
    });
    const accountButton = document.getElementById('avatar-btn');
    if (accountButton) {
      const active = hash === 'account';
      accountButton.classList.toggle('active', active);
      if (typeof accountButton.setAttribute === 'function' && typeof accountButton.removeAttribute === 'function') {
        if (active) accountButton.setAttribute('aria-current', 'page');
        else accountButton.removeAttribute('aria-current');
      }
    }
    document.querySelectorAll('.mobile-tab').forEach(tab => {
      const active = tab.dataset.page === hash || (tab.dataset.page === 'global-settings' && this.parentRoutes.has(hash));
      tab.classList.toggle('active', active);
      if (typeof tab.setAttribute === 'function' && typeof tab.removeAttribute === 'function') {
        if (active) tab.setAttribute('aria-current', 'page');
        else tab.removeAttribute('aria-current');
      }
    });
    this.syncCapsuleSlider();

    const meta = this.parentRoutes.has(hash) ? this.pageMeta['global-settings'] : (this.pageMeta[hash] || [hash, '']);
    const title = document.getElementById('app-page-title');
    const subtitle = document.getElementById('app-page-subtitle');
    const icon = document.getElementById('app-page-icon');
    if (title) title.textContent = meta[0];
    if (subtitle) {
      subtitle.textContent = meta[1];
      subtitle.hidden = !meta[1];
    }
    document.title = `${meta[0]} — Meridian`;
    if (icon && hash === 'account') {
      icon.innerHTML = '<svg viewBox="0 0 24 24"><circle cx="12" cy="8" r="4"/><path d="M4 21a8 8 0 0 1 16 0"/></svg>';
    } else if (icon && activeNav && typeof activeNav.querySelector === 'function') {
      const svg = activeNav.querySelector('svg');
      if (svg) icon.innerHTML = svg.outerHTML;
    }

    document.querySelectorAll('.page').forEach(page => page.classList.remove('active'));
    const target = document.getElementById('page-' + hash);
    if (target) target.classList.add('active');

    const handler = this.routes[hash];
    if (handler) handler();
  },

  syncCapsuleSlider(instant) {
    if (typeof document === 'undefined' || typeof document.getElementById !== 'function') return;
    const track = document.getElementById('capsule-track');
    const slider = document.getElementById('capsule-slider');
    if (!track || !slider || typeof track.querySelector !== 'function') return;
    const activeTab = track.querySelector('.capsule-tab.active');
    if (!activeTab) {
      track.classList.remove('has-slider');
      slider.classList.remove('is-ready');
      return;
    }
    const trackRect = typeof track.getBoundingClientRect === 'function' ? track.getBoundingClientRect() : null;
    const tabRect = typeof activeTab.getBoundingClientRect === 'function' ? activeTab.getBoundingClientRect() : null;
    if (!trackRect || !tabRect || tabRect.width <= 0) {
      track.classList.remove('has-slider');
      slider.classList.remove('is-ready');
      if (!instant && typeof requestAnimationFrame === 'function') {
        requestAnimationFrame(() => this.syncCapsuleSlider(true));
      }
      return;
    }
    const borderLeft = track.clientLeft || 0;
    const rawLeft = typeof activeTab.offsetLeft === 'number' && activeTab.offsetParent === track
      ? activeTab.offsetLeft
      : (tabRect.left - trackRect.left - borderLeft);
    const left = Math.round(rawLeft);
    const width = Math.round(activeTab.offsetWidth || tabRect.width);
    if (instant) slider.classList.add('no-transition');
    track.classList.add('has-slider');
    slider.style.width = `${width}px`;
    slider.style.transform = `translate3d(${Math.max(0, left)}px, 0, 0)`;
    slider.classList.add('is-ready');
    if (instant && typeof requestAnimationFrame === 'function') {
      requestAnimationFrame(() => slider.classList.remove('no-transition'));
    }
  },

  init() {
    if (this.initialized) return;
    window.addEventListener('hashchange', () => this.resolve());
    if (typeof window.addEventListener === 'function') {
      window.addEventListener('resize', () => this.syncCapsuleSlider(true));
      window.addEventListener('load', () => this.syncCapsuleSlider(true));
    }
    if (typeof document !== 'undefined' && document.fonts && document.fonts.ready && typeof document.fonts.ready.then === 'function') {
      document.fonts.ready.then(() => this.syncCapsuleSlider(true));
    }
    this.initialized = true;
  }
};
