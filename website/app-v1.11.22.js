'use strict';

(function initThemeEarly() {
  try {
    var root = document && document.documentElement;
    if (!root || !window || !window.localStorage) return;
    var saved = window.localStorage.getItem('meridian-site-theme');
    if (saved === 'light' || saved === 'dark') {
      root.setAttribute('data-theme', saved);
    }
  } catch (_) {
    // Ignore storage restriction errors.
  }
})();

document.addEventListener('DOMContentLoaded', function () {
  var themeToggle = document.getElementById('themeToggle');
  if (themeToggle && document.documentElement) {
    var root = document.documentElement;
    var prefersDark = function () {
      try {
        return Boolean(window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches);
      } catch (_) {
        return false;
      }
    };
    var currentTheme = function () {
      var explicit = root.getAttribute('data-theme');
      if (explicit === 'dark' || explicit === 'light') return explicit;
      return prefersDark() ? 'dark' : 'light';
    };
    var syncThemeButton = function () {
      var dark = currentTheme() === 'dark';
      themeToggle.setAttribute('aria-pressed', dark ? 'true' : 'false');
      themeToggle.setAttribute('aria-label', dark ? '切换为浅色主题' : '切换为深色主题');
      themeToggle.title = dark ? '切换为浅色主题' : '切换为深色主题';
    };
    syncThemeButton();
    themeToggle.addEventListener('click', function () {
      var next = currentTheme() === 'dark' ? 'light' : 'dark';
      root.setAttribute('data-theme', next);
      try {
        if (window.localStorage) window.localStorage.setItem('meridian-site-theme', next);
      } catch (_) {
        // Ignore storage errors.
      }
      syncThemeButton();
    });
  }

  var copyBtn = document.getElementById('copyBtn');
  var installCode = document.getElementById('installCode');
  var copyFeedback = document.getElementById('copyFeedback');
  var copyResetTimer;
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
        try {
          installCode.focus({ preventScroll: true });
          var range = document.createRange();
          range.selectNodeContents(installCode);
          var selection = window.getSelection();
          if (selection) {
            selection.removeAllRanges();
            selection.addRange(range);
          }
        } catch (_) {
          // Keep the manual-copy instructions visible if selection is blocked.
        }
      } finally {
        copyBtn.disabled = false;
      }
    });
  }

  var lightbox = document.getElementById('lightbox');
  var lightboxImg = document.getElementById('lightboxImg');
  var closeBtn = document.getElementById('lightboxClose');
  var lastFocused = null;

  document.querySelectorAll('.shot').forEach(function (shot) {
    shot.addEventListener('click', function () {
      lastFocused = shot;
      lightboxImg.src = shot.getAttribute('data-full');
      lightboxImg.alt = shot.querySelector('img').alt;
      lightbox.hidden = false;
      document.body.style.overflow = 'hidden';
      if (closeBtn && typeof closeBtn.focus === 'function') {
        closeBtn.focus();
      }
    });
  });

  function closeLightbox() {
    if (!lightbox || lightbox.hidden) return;
    lightbox.hidden = true;
    document.body.style.overflow = '';
    if (lastFocused && typeof lastFocused.focus === 'function') {
      lastFocused.focus();
      lastFocused = null;
    }
  }
  if (closeBtn) {
    closeBtn.addEventListener('click', closeLightbox);
    lightbox.addEventListener('click', function (e) {
      if (e.target === lightbox) closeLightbox();
    });
    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape') closeLightbox();
    });
  }
});
