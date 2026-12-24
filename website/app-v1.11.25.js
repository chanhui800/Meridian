'use strict';

(function initThemeEarly() {
  try {
    var root = document && document.documentElement;
    if (!root || !window || !window.localStorage) return;
    var saved = window.localStorage.getItem('meridian-site-theme');
    var meta = typeof document.querySelector === 'function'
      ? document.querySelector('meta[name="color-scheme"]')
      : null;
    if (saved === 'light' || saved === 'dark') {
      root.setAttribute('data-theme', saved);
      if (meta) meta.content = saved;
    }
  } catch (_) {
    // Ignore storage restriction errors.
  }
})();

document.addEventListener('DOMContentLoaded', function () {
  var STORAGE_KEY = 'meridian-site-theme';
  var root = document.documentElement;
  var schemeMeta = typeof document.querySelector === 'function'
    ? document.querySelector('meta[name="color-scheme"]')
    : null;

  /* ------------------------------------------------------------------------
     1. Dark / Light Theme Toggle (two-state with system-default revert)
     ------------------------------------------------------------------------ */
  var themeToggle = document.getElementById('themeToggle');
  if (themeToggle && root) {
    var prefersDark = function () {
      try {
        return Boolean(window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches);
      } catch (_) {
        return false;
      }
    };

    var currentTheme = function () {
      var explicit = typeof root.getAttribute === 'function' ? root.getAttribute('data-theme') : null;
      if (explicit === 'dark' || explicit === 'light') return explicit;
      return prefersDark() ? 'dark' : 'light';
    };

    var applySchemeState = function (override) {
      if (override === 'light' || override === 'dark') {
        root.setAttribute('data-theme', override);
        if (schemeMeta) schemeMeta.content = override;
      } else {
        if (typeof root.removeAttribute === 'function') root.removeAttribute('data-theme');
        if (schemeMeta) schemeMeta.content = 'light dark';
      }
    };

    var syncThemeButton = function () {
      var dark = currentTheme() === 'dark';
      themeToggle.setAttribute('aria-pressed', dark ? 'true' : 'false');
      themeToggle.setAttribute('aria-label', dark ? '切换为浅色主题' : '切换为深色主题');
      themeToggle.title = dark ? '切换为浅色主题' : '切换为深色主题';
    };

    syncThemeButton();

    themeToggle.addEventListener('click', function () {
      var target = currentTheme() === 'dark' ? 'light' : 'dark';
      var system = prefersDark() ? 'dark' : 'light';
      if (target === system) {
        applySchemeState(null);
        try {
          if (window.localStorage) window.localStorage.removeItem(STORAGE_KEY);
        } catch (_) {}
      } else {
        applySchemeState(target);
        try {
          if (window.localStorage) window.localStorage.setItem(STORAGE_KEY, target);
        } catch (_) {}
      }
      syncThemeButton();
    });

    if (typeof window.addEventListener === 'function') {
      window.addEventListener('storage', function (event) {
        if (event && event.key === STORAGE_KEY) {
          applySchemeState(event.newValue);
          syncThemeButton();
        }
      });
    }
  }

  /* ------------------------------------------------------------------------
     2. Primary Docker Compose Copy Button (preserves unit-test contract)
     ------------------------------------------------------------------------ */
  var copyBtn = document.getElementById('copyBtn');
  var installCode = document.getElementById('installCode');
  var copyFeedback = document.getElementById('copyFeedback');
  var copyResetTimer;

  function selectCodeNode(node) {
    try {
      if (typeof node.focus === 'function') node.focus({ preventScroll: true });
      if (typeof document.createRange === 'function' && window && typeof window.getSelection === 'function') {
        var range = document.createRange();
        range.selectNodeContents(node);
        var selection = window.getSelection();
        if (selection) {
          selection.removeAllRanges();
          selection.addRange(range);
        }
      }
    } catch (_) {
      // Keep manual-copy instructions visible if selection is blocked.
    }
  }

  if (copyBtn && installCode) {
    copyBtn.addEventListener('click', async function () {
      if (copyBtn.disabled) return;
      clearTimeout(copyResetTimer);
      copyBtn.disabled = true;
      copyBtn.textContent = '正在复制…';
      if (copyFeedback) copyFeedback.hidden = true;
      try {
        if (!navigator.clipboard || !navigator.clipboard.writeText) throw new Error('Clipboard unavailable');
        await navigator.clipboard.writeText(installCode.textContent);
        copyBtn.textContent = '已复制';
        copyResetTimer = setTimeout(function () { copyBtn.textContent = '复制'; }, 1600);
      } catch (_) {
        copyBtn.textContent = '手动复制';
        if (copyFeedback) {
          copyFeedback.textContent = '无法自动复制，请选中下方安装配置并手动复制。';
          copyFeedback.hidden = false;
        }
        selectCodeNode(installCode);
      } finally {
        copyBtn.disabled = false;
      }
    });
  }

  /* Secondary Wiki code snippet copy buttons */
  document.querySelectorAll('[data-copy-target]').forEach(function (btn) {
    var timer;
    btn.addEventListener('click', async function () {
      var targetId = btn.getAttribute('data-copy-target');
      var targetEl = targetId ? document.getElementById(targetId) : null;
      if (!targetEl || btn.disabled) return;
      clearTimeout(timer);
      btn.disabled = true;
      try {
        if (!navigator.clipboard || !navigator.clipboard.writeText) throw new Error('Clipboard unavailable');
        await navigator.clipboard.writeText(targetEl.textContent);
        btn.textContent = '已复制';
        timer = setTimeout(function () { btn.textContent = '复制'; }, 1600);
      } catch (_) {
        btn.textContent = '请手动复制';
        selectCodeNode(targetEl);
        timer = setTimeout(function () { btn.textContent = '复制'; }, 2400);
      } finally {
        btn.disabled = false;
      }
    });
  });

  /* ------------------------------------------------------------------------
     3. Lightbox Preview (<dialog closedby="any"> + fallback)
     ------------------------------------------------------------------------ */
  var lightbox = document.getElementById('lightbox');
  var lightboxImg = document.getElementById('lightboxImg');
  var lightboxCaption = document.getElementById('lightboxCaption');
  var closeBtn = document.getElementById('lightboxClose');
  var lastFocused = null;
  var hasNativeDialog = Boolean(lightbox && typeof lightbox.showModal === 'function');

  function openLightbox(shot) {
    if (!lightbox || !lightboxImg) return;
    lastFocused = shot;
    var img = typeof shot.querySelector === 'function' ? shot.querySelector('img') : null;
    lightboxImg.src = shot.getAttribute('data-full') || (img ? img.src : '');
    lightboxImg.alt = img ? img.alt : '界面示例图';
    if (lightboxCaption) {
      lightboxCaption.textContent = shot.getAttribute('data-caption') || lightboxImg.alt || '界面示例预览';
    }
    if (hasNativeDialog) {
      if (!lightbox.open) lightbox.showModal();
    } else {
      lightbox.hidden = false;
      if (document.body && document.body.style) document.body.style.overflow = 'hidden';
      if (closeBtn && typeof closeBtn.focus === 'function') closeBtn.focus();
    }
  }

  function closeLightbox() {
    if (!lightbox) return;
    if (hasNativeDialog) {
      if (lightbox.open) lightbox.close();
      return;
    }
    if (lightbox.hidden) return;
    lightbox.hidden = true;
    if (document.body && document.body.style) document.body.style.overflow = '';
    if (lastFocused && typeof lastFocused.focus === 'function') {
      lastFocused.focus();
      lastFocused = null;
    }
  }

  document.querySelectorAll('.shot').forEach(function (shot) {
    shot.addEventListener('click', function () {
      openLightbox(shot);
    });
  });

  if (closeBtn) {
    closeBtn.addEventListener('click', closeLightbox);
  }
  if (lightbox && !hasNativeDialog) {
    lightbox.addEventListener('click', function (e) {
      if (e.target === lightbox) closeLightbox();
    });
    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape') closeLightbox();
    });
  }

  /* Light-dismiss fallback for browsers without <dialog closedby="any"> */
  if (typeof HTMLDialogElement !== 'undefined' && !('closedBy' in HTMLDialogElement.prototype)) {
    var isOutsideDialog = function (e, dialog) {
      var r = dialog.getBoundingClientRect();
      return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
    };
    document.querySelectorAll('dialog[closedby="any"]').forEach(function (dialog) {
      var pressedOutside = false;
      dialog.addEventListener('pointerdown', function (e) {
        pressedOutside = isOutsideDialog(e, dialog);
      });
      dialog.addEventListener('pointerup', function (e) {
        if (pressedOutside && isOutsideDialog(e, dialog) && dialog.open) {
          dialog.close();
        }
      });
    });
  }

  /* ------------------------------------------------------------------------
     4. Mobile Navigation Drawer (Native Modal Dialog)
     ------------------------------------------------------------------------ */
  var mobileMenuBtn = document.getElementById('mobileMenuBtn');
  var mobileDrawer = document.getElementById('mobileDrawer');
  var mobileDrawerClose = document.getElementById('mobileDrawerClose');
  var mobileDrawerBody = document.getElementById('mobileDrawerBody');
  var sidebarNav = document.getElementById('sidebarNav');
  var drawerPopulated = false;

  function openMobileDrawer() {
    if (!mobileDrawer || typeof mobileDrawer.showModal !== 'function') return;
    if (!drawerPopulated && mobileDrawerBody && sidebarNav && typeof sidebarNav.cloneNode === 'function') {
      var clone = sidebarNav.cloneNode(true);
      clone.removeAttribute('id');
      clone.querySelectorAll('a').forEach(function (link) {
        link.addEventListener('click', function () {
          if (mobileDrawer.open) mobileDrawer.close();
        });
      });
      mobileDrawerBody.appendChild(clone);
      drawerPopulated = true;
    }
    if (!mobileDrawer.open) {
      mobileDrawer.showModal();
      if (mobileMenuBtn) mobileMenuBtn.setAttribute('aria-expanded', 'true');
    }
  }

  if (mobileMenuBtn && mobileDrawer) {
    mobileMenuBtn.addEventListener('click', openMobileDrawer);
    if (mobileDrawerClose) {
      mobileDrawerClose.addEventListener('click', function () {
        if (mobileDrawer.open) mobileDrawer.close();
      });
    }
    mobileDrawer.addEventListener('close', function () {
      mobileMenuBtn.setAttribute('aria-expanded', 'false');
    });
  }

  /* ------------------------------------------------------------------------
     5. Sidebar Search Filter + "/" Keyboard Shortcut
     ------------------------------------------------------------------------ */
  var searchInput = document.getElementById('wikiSearchInput');
  var searchClear = document.getElementById('wikiSearchClear');
  var searchTrigger = document.getElementById('searchTrigger');
  var sidebarEmpty = document.getElementById('sidebarEmpty');

  function filterSidebar(query) {
    if (!sidebarNav) return;
    var q = String(query || '').trim().toLowerCase();
    if (searchClear) searchClear.hidden = q.length === 0;
    var groups = sidebarNav.querySelectorAll('.nav-group');
    var visibleCount = 0;

    groups.forEach(function (group) {
      var items = group.querySelectorAll('li');
      var groupVisible = 0;
      items.forEach(function (item) {
        var link = item.querySelector('a');
        if (!link) return;
        var haystack = ((link.textContent || '') + ' ' + (link.getAttribute('data-keywords') || '')).toLowerCase();
        var match = !q || haystack.indexOf(q) !== -1;
        item.hidden = !match;
        if (match) {
          groupVisible += 1;
          visibleCount += 1;
        }
      });
      group.hidden = groupVisible === 0;
    });

    if (sidebarEmpty) sidebarEmpty.hidden = visibleCount > 0;
  }

  if (searchInput) {
    searchInput.addEventListener('input', function () {
      filterSidebar(searchInput.value);
    });
    searchInput.addEventListener('keydown', function (event) {
      if (event.key === 'Escape') {
        searchInput.value = '';
        filterSidebar('');
        searchInput.blur();
      } else if (event.key === 'Enter' && !event.isComposing) {
        var firstVisible = sidebarNav && typeof sidebarNav.querySelector === 'function'
          ? sidebarNav.querySelector('li:not([hidden]) a')
          : null;
        if (firstVisible && typeof firstVisible.click === 'function') {
          firstVisible.click();
        }
      }
    });
  }

  if (searchClear && searchInput) {
    searchClear.addEventListener('click', function () {
      searchInput.value = '';
      filterSidebar('');
      searchInput.focus();
    });
  }

  if (searchTrigger) {
    searchTrigger.addEventListener('click', function () {
      var isMobile = window.matchMedia && window.matchMedia('(max-width: 980px)').matches;
      if (isMobile) {
        openMobileDrawer();
      } else if (searchInput) {
        searchInput.focus();
        if (typeof searchInput.select === 'function') searchInput.select();
      }
    });
  }

  document.addEventListener('keydown', function (event) {
    if (!event || event.key !== '/' || event.ctrlKey || event.metaKey || event.altKey) return;
    var active = document.activeElement;
    var tag = active && active.tagName ? active.tagName.toUpperCase() : '';
    if (tag === 'INPUT' || tag === 'TEXTAREA' || (active && active.isContentEditable)) return;
    if (searchInput) {
      event.preventDefault();
      var isMobile = window.matchMedia && window.matchMedia('(max-width: 980px)').matches;
      if (isMobile) openMobileDrawer();
      else searchInput.focus();
    }
  });

  /* ------------------------------------------------------------------------
     6. Floating Capsule Slider + Scrollspy + Reading Progress
     ------------------------------------------------------------------------ */
  var capsuleTrack = document.getElementById('capsuleTrack');
  var capsuleSlider = document.getElementById('capsuleSlider');
  var capsuleLinks = capsuleTrack && typeof capsuleTrack.querySelectorAll === 'function'
    ? Array.prototype.slice.call(capsuleTrack.querySelectorAll('a[href^="#"]'))
    : [];
  var railLinks = document.getElementById('railLinks');
  var progressFill = document.getElementById('readProgressFill');
  var progressText = document.getElementById('readProgressText');

  var sectionToCapsuleMap = {
    'overview': '#overview',
    'dashboard-guide': '#overview',
    'install': '#install',
    'sites-guide': '#sites-guide',
    'http2-guide': '#sites-guide',
    'icon-packs': '#sites-guide',
    'generic-proxy': '#generic-proxy',
    'node-scheduling': '#agent',
    'agent': '#agent',
    'logs-guide': '#settings-guide',
    'watch-history-guide': '#settings-guide',
    'settings-guide': '#settings-guide',
    'env-reference': '#env-reference',
    'upgrade-guide': '#env-reference',
    'faq': '#env-reference',
    'screenshots': '#env-reference',
  };

  function moveCapsuleSlider(activeLink) {
    if (!capsuleTrack || !capsuleSlider || !activeLink) return;
    if (activeLink.offsetWidth <= 0) return;
    capsuleTrack.classList.add('has-slider');
    capsuleSlider.style.width = activeLink.offsetWidth + 'px';
    capsuleSlider.style.transform = 'translate3d(' + activeLink.offsetLeft + 'px, 0, 0)';
    capsuleSlider.classList.add('is-ready');
  }

  function setActiveSection(sectionId) {
    if (!sectionId) return;
    var targetHref = '#' + sectionId;
    var capsuleHref = sectionToCapsuleMap[sectionId] || '#overview';
    var activeCapsule = null;

    capsuleLinks.forEach(function (link) {
      var active = link.getAttribute('href') === capsuleHref;
      link.classList.toggle('is-active', active);
      link.setAttribute('aria-current', active ? 'true' : 'false');
      if (active) activeCapsule = link;
    });

    if (activeCapsule) moveCapsuleSlider(activeCapsule);

    [sidebarNav, railLinks].forEach(function (container) {
      if (!container || typeof container.querySelectorAll !== 'function') return;
      container.querySelectorAll('a[href^="#"]').forEach(function (link) {
        var active = link.getAttribute('href') === targetHref;
        link.classList.toggle('target-current', active);
        link.setAttribute('aria-current', active ? 'true' : 'false');
      });
    });
  }

  var sections = Array.prototype.slice.call(document.querySelectorAll('.wiki-section[id]'));
  if (sections.length) {
    setActiveSection(sections[0].id);

    if (typeof IntersectionObserver === 'function') {
      var observer = new IntersectionObserver(function (entries) {
        var visible = entries
          .filter(function (entry) { return entry.isIntersecting; })
          .sort(function (a, b) { return b.intersectionRatio - a.intersectionRatio; });
        if (visible.length && visible[0].target && visible[0].target.id) {
          setActiveSection(visible[0].target.id);
        }
      }, {
        rootMargin: '-18% 0px -62% 0px',
        threshold: [0, 0.25, 0.5],
      });
      sections.forEach(function (section) { observer.observe(section); });
    }

    if (typeof window.addEventListener === 'function') {
      window.addEventListener('resize', function () {
        var activeLink = capsuleLinks.find(function (l) { return l.classList.contains('is-active'); }) || capsuleLinks[0];
        if (activeLink) moveCapsuleSlider(activeLink);
      }, { passive: true });
    }
  }

  function updateReadingProgress() {
    if (!progressFill || !progressText || !root) return;
    var scrollable = (root.scrollHeight || 0) - (window.innerHeight || 0);
    var scrolled = window.scrollY || 0;
    var pct = scrollable > 0 ? Math.min(100, Math.max(0, Math.round((scrolled / scrollable) * 100))) : 0;
    progressFill.style.width = pct + '%';
    progressText.textContent = pct + '%';
  }

  if (typeof window.addEventListener === 'function') {
    window.addEventListener('scroll', updateReadingProgress, { passive: true });
    updateReadingProgress();
  }

  /* ------------------------------------------------------------------------
     7. Subtle Mouse-Following Aurora Spotlight (matching panel tuning)
     ------------------------------------------------------------------------ */
  var spotlight = document.getElementById('cursorSpotlight');
  if (
    spotlight
    && typeof spotlight.querySelector === 'function'
    && typeof requestAnimationFrame === 'function'
    && typeof window.addEventListener === 'function'
  ) {
    var haloEl = spotlight.querySelector('.cursor-spotlight-halo');
    var coreEl = spotlight.querySelector('.cursor-spotlight-core');
    var reducedMotion = typeof window.matchMedia === 'function'
      ? window.matchMedia('(prefers-reduced-motion: reduce)')
      : null;

    if (haloEl && coreEl) {
      var targetX = 0;
      var targetY = 0;
      var haloX = 0;
      var haloY = 0;
      var coreX = 0;
      var coreY = 0;
      var initialized = false;
      var visible = false;
      var rafId = 0;

      var isMotionReduced = function () {
        return Boolean(reducedMotion && reducedMotion.matches);
      };

      var applySpot = function () {
        haloEl.style.transform = 'translate3d(' + haloX.toFixed(1) + 'px, ' + haloY.toFixed(1) + 'px, 0) translate3d(-50%, -50%, 0)';
        coreEl.style.transform = 'translate3d(' + coreX.toFixed(1) + 'px, ' + coreY.toFixed(1) + 'px, 0) translate3d(-50%, -50%, 0)';
      };

      var hideSpot = function () {
        visible = false;
        spotlight.classList.remove('is-visible');
      };

      var stepSpot = function () {
        rafId = 0;
        if (isMotionReduced()) {
          hideSpot();
          return;
        }
        haloX += (targetX - haloX) * 0.14;
        haloY += (targetY - haloY) * 0.14;
        coreX += (targetX - coreX) * 0.24;
        coreY += (targetY - coreY) * 0.24;

        var haloDone = Math.abs(targetX - haloX) < 0.35 && Math.abs(targetY - haloY) < 0.35;
        var coreDone = Math.abs(targetX - coreX) < 0.25 && Math.abs(targetY - coreY) < 0.25;
        if (haloDone) { haloX = targetX; haloY = targetY; }
        if (coreDone) { coreX = targetX; coreY = targetY; }

        applySpot();
        if (!haloDone || !coreDone) rafId = requestAnimationFrame(stepSpot);
      };

      window.addEventListener('pointermove', function (event) {
        if (isMotionReduced() || !event || event.pointerType === 'touch') return;
        if (typeof event.clientX !== 'number' || typeof event.clientY !== 'number') return;
        targetX = event.clientX;
        targetY = event.clientY;
        if (!initialized) {
          initialized = true;
          haloX = targetX;
          haloY = targetY;
          coreX = targetX;
          coreY = targetY;
          applySpot();
        }
        if (!visible) {
          visible = true;
          spotlight.classList.add('is-visible');
        }
        if (!rafId) rafId = requestAnimationFrame(stepSpot);
      }, { passive: true });

      window.addEventListener('mouseout', function (event) {
        if (!event || !event.relatedTarget) hideSpot();
      }, { passive: true });
      window.addEventListener('blur', hideSpot, { passive: true });
    }
  }
});
