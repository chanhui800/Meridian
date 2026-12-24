// Viewing history page
const WATCH_HISTORY_PAGE_SIZE = 24;
const WATCH_HISTORY_REFRESH_INTERVAL_MS = 5000;
const WATCH_HISTORY_AUX_REFRESH_MS = 60000;
const WATCH_HISTORY_TICKS_PER_SECOND = 10000000;
let watchHistoryLoadGeneration = 0;
let watchHistoryRefreshTimer = 0;
let watchHistoryConsecutiveFailures = 0;
let watchHistorySitesFetchedAtMS = 0;
let watchHistoryTMDBFetchedAtMS = 0;
let watchHistoryVisibilityUnsub = null;
let watchHistoryKeydownHandler = null;
let watchHistoryDetailItemID = '';
let watchHistoryDetailSource = 'history';
let watchHistoryDetailMarkup = '';
let watchHistoryDetailPreviousFocus = null;
let watchHistoryImagePreviousFocus = null;
let watchHistoryImageFocusContext = null;
let watchHistoryImageViewerState = { items: [], index: 0 };
let watchHistorySitesCache = [];
let watchHistoryRenderedItemsSignature = '';
let watchHistoryRenderedLiveSignature = '';
let watchHistoryRenderedStatsSignature = '';
let watchHistoryRenderedBansSignature = '';
let watchHistorySearchDebounceTimer = 0;
let watchHistoryBanModalPreviousFocus = null;
let watchHistoryState = {
  activeTab: 'history',
  siteId: 'all',
  mediaType: 'all',
  range: 'all',
  query: '',
  selectedUser: '',
  statsPeriod: 'all',
  stats: null,
  statsLoadError: '',
  bans: [],
  banCandidates: { users: [], backend_hosts: [] },
  bansLoadError: '',
  banModalOpen: false,
  banModalTarget: null,
  items: [],
  liveItems: [],
  nextCursor: '',
  hasMore: false,
  loading: false,
  tmdbConfigured: null,
  tmdbInvalid: false,
  sitesLoadError: '',
  tmdbLoadError: '',
  liveLoadError: '',
};

function watchHistoryTypeLabel(value) {
  const type = String(value || '').trim().toLowerCase();
  return ({
    movie: '电影',
    episode: '剧集',
    series: '剧集',
    video: '视频',
    audio: '音频',
    musicvideo: '音乐视频',
    trailer: '预告片',
  })[type] || '其他';
}

function watchHistoryRangeStart(range, now = Date.now()) {
  const value = String(range || 'all');
  if (value === 'today') {
    if (typeof meridianDateOnlyValue === 'function' && typeof meridianParseDateOnly === 'function') {
      return meridianParseDateOnly(meridianDateOnlyValue(now), false);
    }
    const date = new Date(now);
    date.setHours(0, 0, 0, 0);
    return date.getTime();
  }
  if (value === '7d') return now - (7 * 24 * 60 * 60 * 1000);
  if (value === '30d') return now - (30 * 24 * 60 * 60 * 1000);
  return 0;
}

function watchHistoryProgress(item) {
  const explicit = Number(item && item.progress_percent);
  if (Number.isFinite(explicit)) return Math.max(0, Math.min(100, explicit));
  const position = Number(item && item.position_ticks);
  const runtime = Number(item && item.runtime_ticks);
  if (!Number.isFinite(position) || !Number.isFinite(runtime) || runtime <= 0) return 0;
  return Math.max(0, Math.min(100, (position / runtime) * 100));
}

function watchHistoryDurationLabel(ticks) {
  const value = Number(ticks);
  if (!Number.isFinite(value) || value < 0) return '';
  const totalSeconds = Math.floor(value / WATCH_HISTORY_TICKS_PER_SECOND);
  const hours = Math.floor(totalSeconds / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  if (hours > 0) return `${hours}:${String(minutes).padStart(2, '0')}:${String(seconds).padStart(2, '0')}`;
  return `${String(minutes).padStart(2, '0')}:${String(seconds).padStart(2, '0')}`;
}

function watchHistoryTimeProgress(item) {
  const runtime = Number(item && item.runtime_ticks);
  const position = Number(item && item.position_ticks);
  if (!Number.isFinite(runtime) || runtime <= 0 || !Number.isFinite(position)) return '';
  const boundedPosition = Math.max(0, Math.min(position, runtime));
  const watched = watchHistoryDurationLabel(boundedPosition);
  const total = watchHistoryDurationLabel(runtime);
  return watched && total ? `${watched} / ${total}` : '';
}

function watchHistoryElapsedLabel(item) {
  const runtime = Number(item && item.runtime_ticks);
  const position = Number(item && item.position_ticks);
  if (!Number.isFinite(runtime) || runtime <= 0 || !Number.isFinite(position)) return '';
  return watchHistoryDurationLabel(Math.max(0, Math.min(position, runtime)));
}

function watchHistoryPosterURL(item) {
  if (!item || (item.poster_available !== true && !item.poster_path)) return '';
  const mediaItemID = Number(item.media_item_id);
  if (!Number.isSafeInteger(mediaItemID) || mediaItemID <= 0) return '';
  if (typeof API !== 'undefined' && typeof API.watchHistoryPosterURL === 'function') {
    return API.watchHistoryPosterURL(mediaItemID);
  }
  return '/api/watch-history/posters/' + mediaItemID;
}

function watchHistoryBackdropURL(item) {
  if (!item || !String(item.backdrop_path || '').trim()) return '';
  const mediaItemID = Number(item.media_item_id);
  if (!Number.isSafeInteger(mediaItemID) || mediaItemID <= 0) return '';
  if (typeof API !== 'undefined' && typeof API.watchHistoryBackdropURL === 'function') {
    return API.watchHistoryBackdropURL(mediaItemID);
  }
  return '/api/watch-history/backdrops/' + mediaItemID;
}

function watchHistoryCastURL(item, index) {
  const mediaItemID = Number(item && item.media_item_id);
  const position = Number(index);
  if (!Number.isSafeInteger(mediaItemID) || mediaItemID <= 0 || !Number.isSafeInteger(position) || position < 0 || position >= 20) return '';
  if (typeof API !== 'undefined' && typeof API.watchHistoryCastURL === 'function') {
    return API.watchHistoryCastURL(mediaItemID, position);
  }
  return `/api/watch-history/cast/${mediaItemID}/${position}`;
}

function watchHistoryBackgroundURLs(item) {
  if (!item) return [];
  const urls = [];
  const backdrop = watchHistoryBackdropURL(item);
  if (backdrop) urls.push(backdrop);
  const stills = watchHistoryStillURLs(item);
  if (stills.length) urls.push(stills[0]);
  const poster = watchHistoryPosterURL(item);
  if (poster) urls.push(poster);
  return [...new Set(urls)];
}

function watchHistoryCardImageURL(item) {
  return watchHistoryPosterURL(item) || watchHistoryBackdropURL(item) || watchHistoryStillURLs(item)[0] || '';
}

function watchHistoryDetailImageURLs(item) {
  return [...new Set([watchHistoryPosterURL(item), ...watchHistoryBackgroundURLs(item)].filter(Boolean))];
}

// Live playback keeps horizontal artwork; saved records and details prefer
// the portrait poster.
function watchHistoryLiveCardImageURLs(item) {
  return watchHistoryBackgroundURLs(item);
}

function watchHistoryStillURLs(item) {
  if (!item) return [];
  const mediaItemID = Number(item.media_item_id);
  if (!Number.isSafeInteger(mediaItemID) || mediaItemID <= 0 || !Array.isArray(item.stills)) return [];
  return item.stills.slice(0, 12).map((path, index) => {
    if (!String(path || '').trim()) return '';
    if (typeof API !== 'undefined' && typeof API.watchHistoryStillURL === 'function') {
      return API.watchHistoryStillURL(mediaItemID, index);
    }
    return '/api/watch-history/stills/' + mediaItemID + '/' + index;
  }).filter(Boolean);
}

function watchHistoryFormatTime(value) {
  const timestamp = Number(value);
  if (!Number.isFinite(timestamp) || timestamp <= 0 || timestamp > 8640000000000000) return '时间未知';
  if (typeof meridianFormatDateTime === 'function') return meridianFormatDateTime(timestamp);
  return new Date(timestamp).toLocaleString('zh-CN', { hour12: false });
}

function watchHistoryEpisodeLabel(item) {
  if (String((item && item.media_type) || '').trim().toLowerCase() !== 'episode') return '';
  const series = String((item && item.series_name) || '').trim();
  const season = Number(item && item.season_number);
  const episode = Number(item && item.episode_number);
  const index = Number.isInteger(season) && season >= 0 && Number.isInteger(episode) && episode > 0
    ? `S${String(season).padStart(2, '0')}E${String(episode).padStart(2, '0')}`
    : '';
  return [series, index].filter(Boolean).join(' · ');
}

function watchHistoryIdentityLabel(item) {
  const user = String((item && item.user_name) || '').trim();
  const client = String((item && item.client_name) || '').trim();
  return [user, client].filter(Boolean).join(' · ');
}

function watchHistorySourceNameLabel(item) {
  const sourceKey = item && item.source_key;
  if (typeof sourceKey !== 'string' || !/^[a-f0-9]{64}$/i.test(sourceKey)) return '';
  const name = typeof item.source_name === 'string' ? item.source_name.replace(/[\u0000-\u001f\u007f]+/g, ' ').trim() : '';
  return name.slice(0, 160);
}

function watchHistorySourceAddressLabel(item) {
  const sourceKey = item && item.source_key;
  if (typeof sourceKey !== 'string' || !/^[a-f0-9]{64}$/i.test(sourceKey)) return '';
  const pending = '来源地址待更新';
  const address = typeof item.source_address === 'string' ? item.source_address.trim() : '';
  if (!/^https?:\/\/[^/?#\\\s]+(?:[/?#]|$)/i.test(address)) return pending;
  try {
    const target = new URL(address);
    const port = Number(target.port || (target.protocol === 'https:' ? 443 : 80));
    if (!target.hostname || !Number.isInteger(port) || port < 1 || port > 65535) return pending;
    return `${target.protocol}//${target.hostname}:${port}`;
  } catch (_) {
    return pending;
  }
}

function watchHistoryStopTimestamp(value) {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0 && value <= 8640000000000000 ? value : 0;
}

function watchHistoryClientStopInfo(item) {
  const requestedAt = watchHistoryStopTimestamp(item && item.client_stop_requested_at_ms);
  const stoppedAt = watchHistoryStopTimestamp(item && item.stopped_at_ms);
  const outcome = item && item.client_stop_outcome;
  if (outcome === 'confirmed' && stoppedAt) return { state: 'confirmed', label: '源站已确认', requestedAt, stoppedAt };
  if (requestedAt && (outcome === 'pending' || outcome === 'unconfirmed')) {
    return { state: outcome, label: '客户端已发起停止，源站未确认', requestedAt, stoppedAt: 0 };
  }
  if (requestedAt && outcome === 'denied') return { state: 'denied', label: '源站拒绝停止', requestedAt, stoppedAt: 0 };
  return { state: 'unknown', label: '未报告', requestedAt, stoppedAt };
}

function watchHistoryItemIsActive(item) {
  const stop = watchHistoryClientStopInfo(item);
  return !!item && !stop.stoppedAt && stop.state !== 'pending' && stop.state !== 'unconfirmed';
}

function watchHistoryClientStopDetailsHTML(item) {
  const stop = watchHistoryClientStopInfo(item);
  const timestamp = (label, value) => `<div><dt>${esc(label)}</dt><dd>${esc(watchHistoryFormatTime(value))}</dd></div>`;
  return `<div><dt>停止确认</dt><dd>${esc(stop.label)}</dd></div>${stop.requestedAt ? timestamp('客户端停止请求', stop.requestedAt) : ''}${stop.stoppedAt ? timestamp(stop.state === 'confirmed' ? '源站确认停止' : '记录停止时间', stop.stoppedAt) : ''}`;
}

function watchHistoryBackendHostLabel(item) {
  const explicit = String((item && item.backend_host) || '').trim().toLowerCase();
  if (explicit && !/[\s/?#\\:@<>'"`]/.test(explicit)) return explicit;
  const addr = String((item && item.source_address) || '').trim();
  if (addr && /^https?:\/\/[^/?#\\\s]+(?:[/?#]|$)/i.test(addr)) {
    try {
      const target = new URL(addr);
      const port = Number(target.port || (target.protocol === 'https:' ? 443 : 80));
      if (!target.hostname || !Number.isInteger(port) || port < 1 || port > 65535) return '';
      return target.hostname.toLowerCase();
    } catch (_) {
      return '';
    }
  }
  return '';
}

function watchHistoryFormatWatchedDuration(seconds) {
  const total = Math.max(0, Math.floor(Number(seconds) || 0));
  if (total < 60) return total > 0 ? `${total} 秒` : '0 分钟';
  const hours = Math.floor(total / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  if (hours > 0) return minutes > 0 ? `${hours} 小时 ${minutes} 分` : `${hours} 小时`;
  return `${minutes} 分钟`;
}

function watchHistoryCardHTML(item, index, context = {}) {
  const title = String((item && (item.title || item.name)) || '').trim() || '未知媒体';
  const mediaType = String((item && (item.media_type || item.item_type)) || '').toLowerCase();
  const episodeLabel = watchHistoryEpisodeLabel(item);
  const year = Number(item && (item.production_year || item.year));
  const secondary = episodeLabel || (Number.isInteger(year) && year > 1800 ? String(year) : '');
  const siteName = String((item && item.site_name) || '').trim() || '未知站点';
  const sourceName = watchHistorySourceNameLabel(item);
  const sourceAddress = watchHistorySourceAddressLabel(item);
  const backendHost = watchHistoryBackendHostLabel(item);
  const sourceDisplayLabel = sourceName ? '目标站点' : '服务器地址';
  const sourceDisplayValue = sourceName || sourceAddress;
  const watchedAt = Number(item && (item.started_at_ms || item.last_watched_at_ms || item.last_seen_at_ms));
  const timeText = watchHistoryFormatTime(watchedAt);
  const isoTime = Number.isFinite(watchedAt) && watchedAt > 0 && watchedAt <= 8640000000000000 ? new Date(watchedAt).toISOString() : '';
  const progress = watchHistoryProgress(item);
  const progressRounded = Math.round(progress);
  const elapsedLabel = watchHistoryElapsedLabel(item);
  const playCount = Number(item && item.play_count);
  const source = context && context.source === 'live' ? 'live' : 'history';
  const live = context && context.live === true && watchHistoryItemIsActive(item);
  const clientStop = watchHistoryClientStopInfo(item);
  const imageURLs = live ? watchHistoryLiveCardImageURLs(item) : [watchHistoryCardImageURL(item)].filter(Boolean);
  const posterURL = imageURLs[0] || '';
  const imageFallbacks = imageURLs.slice(1);
  const pending = watchHistoryState.tmdbConfigured === true && String(item && (item.match_status || item.metadata_status) || '').toLowerCase() === 'pending';
  const safeIndex = Number.isSafeInteger(Number(index)) ? Number(index) : 0;
  const titleID = `watch-history-title-${source}-${safeIndex}`;
  const identity = watchHistoryIdentityLabel(item);
  const userName = String((item && item.user_name) || '').trim();
  const isBanned = !!(item && item.is_banned === true);
  const canBanLive = !!(live && userName && backendHost && !isBanned);

  return `<article class="watch-history-card history-record${live ? ' is-live' : ''}${isBanned ? ' is-banned' : ''}" role="button" tabindex="0" data-history-index="${safeIndex}" data-history-source="${source}" aria-labelledby="${titleID}" aria-haspopup="dialog">
    <div class="watch-history-poster">
      ${posterURL ? `<img src="${posterURL}"${imageFallbacks.length ? ` data-watch-history-card-fallbacks="${esc(JSON.stringify(imageFallbacks))}"` : ''} alt="" loading="lazy" decoding="async">` : ''}
      <span class="watch-history-poster-fallback" aria-hidden="true">
        <svg viewBox="0 0 24 24"><rect x="3" y="4" width="18" height="16" rx="2"/><path d="m8 10 3 2-3 2z"/><path d="M15 8h3M15 12h3M15 16h3"/></svg>
      </span>
    </div>
    <div class="watch-history-card-body">
      <div class="watch-history-card-heading">
        <h3 id="${titleID}">${esc(title)}</h3>
        ${live ? '<span class="watch-history-live-badge"><i></i>正在观看</span>' : (pending ? '<span class="watch-history-pending">补全中</span>' : '')}
        ${isBanned ? '<span class="watch-history-banned-badge">已封禁</span>' : ''}
      </div>
      ${secondary ? `<p class="watch-history-secondary">${esc(secondary)}</p>` : ''}
      <p class="watch-history-site">${esc(siteName)}</p>
      ${sourceDisplayValue ? `<p class="watch-history-source-address"><span class="watch-history-source-address-label">${sourceDisplayLabel}</span><span class="watch-history-source-address-value">${esc(sourceDisplayValue)}</span></p>` : ''}
      ${identity ? `<p class="watch-history-identity">${esc(identity)}</p>` : ''}
      ${clientStop.state !== 'unknown' ? `<p class="watch-history-stop-note${clientStop.state === 'confirmed' ? ' is-confirmed' : ''}" data-client-stop-outcome="${esc(clientStop.state)}">${esc(clientStop.label)}</p>` : ''}
      ${progress > 0 ? `<div class="history-progress-line"><div class="watch-history-progress" role="progressbar" aria-label="观看进度 ${progressRounded}%" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${progressRounded}"><span style="width:${progress}%"></span></div><span>${progressRounded}%</span>${elapsedLabel ? `<span class="watch-history-progress-time">${esc(elapsedLabel)}</span>` : ''}</div>` : ''}
    </div>
    <div class="history-record-meta"><span class="watch-history-type">${esc(watchHistoryTypeLabel(mediaType))}</span><time class="watch-history-time" ${isoTime ? `datetime="${isoTime}"` : ''}>${live ? `同步于 ${esc(timeText)}` : esc(timeText)}</time>${Number.isInteger(playCount) && playCount > 1 ? `<span class="history-play-count">播放 ${playCount} 次</span>` : ''}${canBanLive ? `<button class="watch-history-card-ban" type="button" data-ban-session-index="${safeIndex}" aria-label="封禁 ${esc(userName)} 在 ${esc(backendHost)} 的观看">封禁观看</button>` : ''}</div>
    <button class="watch-history-card-delete history-delete-button" type="button" aria-label="删除${esc(title)}"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4 7h16M9 7V4h6v3M6 7l1 13h10l1-13M10 11v5M14 11v5"/></svg></button>
  </article>`;
}

function watchHistoryCast(item) {
  const cast = Array.isArray(item && item.cast) ? item.cast : [];
  return cast.map(member => ({
    name: String((member && member.name) || '').trim(),
    character: String((member && member.character) || '').trim(),
    profilePath: String((member && member.profile_path) || '').trim(),
  })).filter(member => member.name).slice(0, 20);
}

function watchHistoryCastInitial(name) {
  const value = String(name || '').trim();
  return value ? value.slice(0, 1).toUpperCase() : '？';
}

function watchHistoryDateLabel(value) {
  const text = String(value || '').trim();
  if (!/^\d{4}-\d{2}-\d{2}$/.test(text)) return '';
  return text.replace(/^(\d{4})-(\d{2})-(\d{2})$/, '$1 年 $2 月 $3 日');
}

function watchHistoryGenres(item) {
  return Array.isArray(item && item.genres)
    ? item.genres.map(value => String(value || '').trim()).filter(Boolean).slice(0, 8)
    : [];
}

function watchHistoryEpisodeInfo(item, mediaType) {
  const isTV = mediaType === 'episode' || mediaType === 'series' || String(item && item.tmdb_type || '').toLowerCase() === 'tv';
  if (!isTV) return '';
  const parts = [];
  const seasons = Number(item && item.season_count);
  const episodes = Number(item && item.episode_count);
  if (Number.isInteger(seasons) && seasons > 0) parts.push(`${seasons} 季`);
  if (Number.isInteger(episodes) && episodes > 0) parts.push(`${episodes} 集`);
  const season = Number(item && item.season_number);
  const episode = Number(item && item.episode_number);
  if (Number.isInteger(season) && season >= 0 && Number.isInteger(episode) && episode > 0) {
    parts.push(`本次 S${String(season).padStart(2, '0')}E${String(episode).padStart(2, '0')}`);
  }
  return parts.join(' · ');
}

function watchHistoryUpdateInfo(item, mediaType) {
  const isTV = mediaType === 'episode' || mediaType === 'series' || String(item && item.tmdb_type || '').toLowerCase() === 'tv';
  if (!isTV) return '';
  const parts = [];
  const rawStatus = String(item && item.status || '').trim();
  const status = ({
    'Returning Series': '连载中',
    'In Production': '制作中',
    'Planned': '已计划',
    'Ended': '已完结',
    'Canceled': '已取消',
    'Pilot': '试播',
  })[rawStatus] || rawStatus;
  if (status) parts.push(status);
  const lastAir = watchHistoryDateLabel(item && item.last_air_date);
  if (lastAir) parts.push(`最近更新 ${lastAir}`);
  const nextAir = watchHistoryDateLabel(item && item.next_air_date);
  const nextSeason = Number(item && item.next_season_number);
  const nextEpisode = Number(item && item.next_episode_number);
  if (nextAir) {
    let next = `下一集 ${nextAir}`;
    if (Number.isInteger(nextSeason) && nextSeason >= 0 && Number.isInteger(nextEpisode) && nextEpisode > 0) {
      next = `下一集 S${String(nextSeason).padStart(2, '0')}E${String(nextEpisode).padStart(2, '0')} · ${nextAir}`;
    }
    parts.push(next);
  }
  return parts.join(' · ');
}

function watchHistoryEmptyTMDBMessage(item, kind) {
  if (watchHistoryState.tmdbInvalid) return `暂无${kind}，TMDB Token 无效，请检查全局设置。`;
  if (watchHistoryState.tmdbConfigured === false) return `暂无${kind}，尚未启用 TMDB 资料补全。`;
  const status = String((item && (item.match_status || item.metadata_status)) || '').trim().toLowerCase();
  if (!status || status === 'pending') return `暂无${kind}，等待 TMDB 资料补全。`;
  if (status === 'no_confident_match' || status === 'insufficient_metadata' || status === 'unsupported_media_type' || status === 'client_error') {
    return `暂无${kind}，暂未匹配到 TMDB 资料。`;
  }
  return `TMDB 暂无${kind}。`;
}

function watchHistoryDetailsHTML(item) {
  const title = String((item && (item.title || item.name)) || '').trim() || '未知媒体';
  const mediaType = String((item && (item.media_type || item.item_type)) || '').toLowerCase();
  const episode = watchHistoryEpisodeLabel(item);
  const year = Number(item && (item.production_year || item.year));
  const secondary = episode || (Number.isInteger(year) && year > 1800 ? String(year) : '');
  const siteName = String((item && item.site_name) || '').trim() || '未知站点';
  const sourceName = watchHistorySourceNameLabel(item);
  const sourceAddress = watchHistorySourceAddressLabel(item);
  const sourceDisplayLabel = sourceName ? '目标站点' : '服务器地址';
  const sourceDisplayValue = sourceName || sourceAddress;
  const overview = String((item && item.overview) || '').trim();
  const progress = Math.round(watchHistoryProgress(item));
  const timeProgress = watchHistoryTimeProgress(item);
  const playMethod = String((item && item.play_method) || '').trim();
  const posterURL = watchHistoryPosterURL(item);
  const backgroundURLs = watchHistoryDetailImageURLs(item);
  const artworkAlt = posterURL ? '海报' : '背景剧照';
  const genres = watchHistoryGenres(item);
  const releaseDate = watchHistoryDateLabel(item && item.release_date) || (year > 1800 ? String(year) : '');
  const rating = Number(item && item.vote_average);
  const ratingText = Number.isFinite(rating) && rating > 0 ? `${Math.min(10, Math.max(0, rating)).toFixed(1)} / 10` : '';
  const episodeInfo = watchHistoryEpisodeInfo(item, mediaType);
  const updateInfo = watchHistoryUpdateInfo(item, mediaType);
  const viewerName = String((item && item.user_name) || '').trim();
  const clientName = String((item && item.client_name) || '').trim();
  const stillURLs = watchHistoryStillURLs(item);
  const cast = watchHistoryCast(item);
  const castHTML = cast.length
    ? `<ul class="watch-history-detail-cast">${cast.map((member, index) => `<li><div class="watch-history-cast-avatar"><span class="watch-history-cast-avatar-fallback" aria-hidden="true">${esc(watchHistoryCastInitial(member.name))}</span>${member.profilePath ? `<img src="${esc(watchHistoryCastURL(item, index))}" alt="" loading="lazy" decoding="async">` : ''}</div><div class="watch-history-cast-copy"><strong>${esc(member.name)}</strong>${member.character ? `<span>${esc(member.character)}</span>` : ''}</div></li>`).join('')}</ul>`
    : `<p class="watch-history-detail-muted">${esc(watchHistoryEmptyTMDBMessage(item, '演员资料'))}</p>`;
  const stillsHTML = stillURLs.length
    ? `<div class="watch-history-detail-stills">${stillURLs.map((url, index) => `<button type="button" class="watch-history-detail-still" data-watch-history-image="${esc(url)}" data-watch-history-image-alt="剧照 ${index + 1}" aria-label="放大查看剧照 ${index + 1}"><img src="${esc(url)}" alt="剧照 ${index + 1}" loading="lazy" decoding="async"></button>`).join('')}</div>`
    : posterURL
      ? `<div class="watch-history-detail-stills watch-history-detail-stills-fallback"><button type="button" class="watch-history-detail-still" data-watch-history-image="${esc(posterURL)}" data-watch-history-image-alt="海报" aria-label="放大查看海报"><img src="${esc(posterURL)}" alt="海报" loading="lazy" decoding="async"></button></div>`
      : `<p class="watch-history-detail-muted">${esc(watchHistoryEmptyTMDBMessage(item, '剧照或海报'))}</p>`;
  return `<div class="watch-history-detail-shell history-detail-shell${backgroundURLs.length ? ' has-art' : ''}" data-watch-history-detail-item-id="${esc(String(item && item.id || ''))}" data-watch-history-detail-media-id="${esc(String(item && item.media_item_id || ''))}">
    ${backgroundURLs.length ? `<div class="watch-history-detail-background history-detail-art${posterURL ? ' is-poster' : ''}" data-watch-history-image="${esc(backgroundURLs[0])}" data-watch-history-image-alt="${artworkAlt}" role="button" tabindex="0" aria-label="放大查看${artworkAlt}"><img src="${esc(backgroundURLs[0])}" data-watch-history-background-fallbacks="${esc(JSON.stringify(backgroundURLs.slice(1)))}" alt=""><span>查看大图</span></div>` : ''}
    <div class="watch-history-detail-layout">
      <div class="watch-history-detail-main">
      <div class="watch-history-detail-heading"><span class="watch-history-type">${esc(watchHistoryTypeLabel(mediaType))}</span><h2 id="watch-history-detail-title">${esc(title)}</h2></div>
      ${secondary ? `<p class="watch-history-detail-secondary">${esc(secondary)}</p>` : ''}
      <dl class="watch-history-detail-meta"><div><dt>站点</dt><dd>${esc(siteName)}</dd></div><div><dt>观看时间</dt><dd>${esc(watchHistoryFormatTime(item && (item.started_at_ms || item.last_seen_at_ms)))}</dd></div>${sourceDisplayValue ? `<div class="watch-history-detail-source-address"><dt>${sourceDisplayLabel}</dt><dd>${esc(sourceDisplayValue)}</dd></div>` : ''}${viewerName ? `<div><dt>观看用户</dt><dd>${esc(viewerName)}</dd></div>` : ''}${clientName ? `<div><dt>播放客户端</dt><dd>${esc(clientName)}</dd></div>` : ''}${watchHistoryClientStopDetailsHTML(item)}${releaseDate ? `<div><dt>上映时间</dt><dd>${esc(releaseDate)}</dd></div>` : ''}${genres.length ? `<div><dt>影片类型</dt><dd>${esc(genres.join(' · '))}</dd></div>` : ''}${ratingText ? `<div><dt>评分</dt><dd class="watch-history-detail-rating">★ ${esc(ratingText)}</dd></div>` : ''}${episodeInfo ? `<div><dt>集数信息</dt><dd>${esc(episodeInfo)}</dd></div>` : ''}<div><dt>观看进度</dt><dd>${timeProgress ? `${esc(timeProgress)} · ` : ''}${progress}%</dd></div>${playMethod ? `<div><dt>播放方式</dt><dd>${esc(playMethod)}</dd></div>` : ''}</dl>
      ${updateInfo ? `<section class="watch-history-detail-section watch-history-detail-update"><h3>更新信息</h3><p>${esc(updateInfo)}</p></section>` : ''}
      <section class="watch-history-detail-section"><h3>简介</h3><p>${overview ? esc(overview) : esc(watchHistoryEmptyTMDBMessage(item, '简介'))}</p></section>
      <section class="watch-history-detail-section"><h3>演员表</h3>${castHTML}</section>
      <section class="watch-history-detail-section"><h3>剧照</h3>${stillsHTML}</section>
      </div>
    </div>
  </div>`;
}

function watchHistoryItemsForSource(source) {
  return source === 'live' ? watchHistoryState.liveItems : watchHistoryState.items;
}

function watchHistoryOpenDetails(index, source = 'history') {
  const modal = document.getElementById('watch-history-detail-modal');
  const content = document.getElementById('watch-history-detail-content');
  const normalizedSource = source === 'live' ? 'live' : 'history';
  const item = watchHistoryItemsForSource(normalizedSource)[Number(index)];
  if (!modal || !content || !item) return;
  watchHistoryDetailPreviousFocus = document.activeElement;
  watchHistoryCloseImageViewer();
  watchHistoryDetailItemID = String(item && item.id || '');
  watchHistoryDetailSource = normalizedSource;
  watchHistoryDetailMarkup = watchHistoryDetailsHTML(item);
  content.innerHTML = watchHistoryDetailMarkup;
  watchHistoryBindDetailImages(content);
  modal.hidden = false;
  document.body.classList.add('watch-history-dialog-open');
  if (normalizedSource === 'live') scheduleWatchHistoryRefresh();
  const close = modal.querySelector('button[data-watch-history-close]') || modal.querySelector('[role="dialog"]');
  if (close) close.focus();
}

function watchHistoryCloseDetails() {
  const modal = document.getElementById('watch-history-detail-modal');
  if (!modal) return;
  const wasOpen = !modal.hidden;
  watchHistoryCloseImageViewer();
  modal.hidden = true;
  document.body.classList.remove('watch-history-dialog-open');
  watchHistoryDetailItemID = '';
  watchHistoryDetailSource = 'history';
  watchHistoryDetailMarkup = '';
  if (wasOpen && typeof Router !== 'undefined' && Router.current === 'watch-history' && watchHistoryDetailPreviousFocus?.isConnected) {
    watchHistoryDetailPreviousFocus.focus({ preventScroll: true });
  }
  watchHistoryDetailPreviousFocus = null;
}

function watchHistoryEnsureImageViewer() {
  let modal = document.getElementById('watch-history-image-modal');
  if (!modal) {
    document.body.insertAdjacentHTML('beforeend', `<div class="watch-history-image-modal" id="watch-history-image-modal" hidden>
      <div class="watch-history-image-backdrop" data-watch-history-image-close></div>
      <div class="watch-history-image-dialog" role="dialog" aria-modal="true" aria-labelledby="watch-history-image-viewer-title" tabindex="-1">
        <button type="button" class="watch-history-image-close" data-watch-history-image-close aria-label="关闭图片预览">×</button><h2 id="watch-history-image-viewer-title" class="sr-only">图片预览</h2>
        <div class="watch-history-image-stage">
          <button type="button" class="watch-history-image-nav watch-history-image-prev" id="watch-history-image-prev" aria-label="上一张剧照" hidden><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m14 6-6 6 6 6"/></svg></button>
          <img id="watch-history-image-viewer-image" alt="" decoding="async">
          <button type="button" class="watch-history-image-nav watch-history-image-next" id="watch-history-image-next" aria-label="下一张剧照" hidden><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m10 6 6 6-6 6"/></svg></button>
          <span class="watch-history-image-counter" id="watch-history-image-counter" role="status" aria-live="polite" aria-atomic="true" hidden></span>
        </div>
      </div>
    </div>`);
    modal = document.getElementById('watch-history-image-modal');
  }
  if (!modal) return null;
  if (modal.parentElement !== document.body) document.body.appendChild(modal);
  if (!modal.watchHistoryImageBound) {
    modal.querySelectorAll('[data-watch-history-image-close]').forEach(control => {
      control.addEventListener('click', watchHistoryCloseImageViewer);
    });
    [['watch-history-image-prev', -1], ['watch-history-image-next', 1]].forEach(([id, step]) => {
      document.getElementById(id)?.addEventListener('click', event => {
        event.preventDefault();
        event.stopPropagation();
        watchHistoryStepImageViewer(step);
      });
    });
    modal.addEventListener('keydown', event => {
      if (event.key === 'Escape') {
        event.preventDefault();
        event.stopPropagation();
        watchHistoryCloseImageViewer();
      } else if (event.key === 'Tab') {
        event.stopPropagation();
        watchHistoryTrapDialogFocus(event);
      } else if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') {
        event.preventDefault();
        event.stopPropagation();
        watchHistoryStepImageViewer(event.key === 'ArrowLeft' ? -1 : 1);
      }
    });
    modal.watchHistoryImageBound = true;
  }
  return modal;
}

function watchHistoryImageFocusSnapshot(trigger, root) {
  const scope = root || trigger?.closest?.('#watch-history-detail-content, #modal-body');
  if (!scope) return null;
  const shell = trigger?.closest?.('.watch-history-detail-shell') || scope.querySelector?.('.watch-history-detail-shell');
  return {
    root: scope,
    itemID: shell?.getAttribute?.('data-watch-history-detail-item-id'),
    mediaID: shell?.getAttribute?.('data-watch-history-detail-media-id'),
    src: trigger?.getAttribute?.('data-watch-history-image'),
    alt: trigger?.getAttribute?.('data-watch-history-image-alt'),
    close: scope.closest?.('[role="dialog"], .modal')?.querySelector?.('[data-watch-history-close], .modal-close'),
  };
}

function watchHistoryRenderImageViewer() {
  const { items, index } = watchHistoryImageViewerState;
  const image = document.getElementById('watch-history-image-viewer-image');
  const current = items[index];
  if (image && current) {
    image.src = current.src;
    image.alt = current.alt;
  }
  const multiple = items.length > 1;
  document.getElementById('watch-history-image-modal')?.querySelector?.('.watch-history-image-stage')?.classList?.toggle?.('has-gallery', multiple);
  ['watch-history-image-prev', 'watch-history-image-next', 'watch-history-image-counter'].forEach(id => {
    const control = document.getElementById(id);
    if (control) control.hidden = !multiple;
  });
  const counter = document.getElementById('watch-history-image-counter');
  if (counter) counter.textContent = multiple ? `${index + 1} / ${items.length}` : '';
}

function watchHistoryStepImageViewer(step) {
  const modal = document.getElementById('watch-history-image-modal');
  const delta = Number(step);
  const count = watchHistoryImageViewerState.items.length;
  if (!modal || modal.hidden || count < 2 || (delta !== -1 && delta !== 1)) return false;
  watchHistoryImageViewerState.index = (watchHistoryImageViewerState.index + delta + count) % count;
  watchHistoryRenderImageViewer();
  return true;
}

function watchHistoryOpenImageViewer(source, alt, gallery = []) {
  const selected = { src: String(source || '').trim(), alt: String(alt || '放大图片') };
  if (!selected.src) return;
  const modal = watchHistoryEnsureImageViewer();
  const image = document.getElementById('watch-history-image-viewer-image');
  if (!modal || !image) return;
  const items = Array.isArray(gallery) ? gallery.slice(0, 12).map(item => ({
    src: String(item && item.src || '').trim(),
    alt: String(item && item.alt || '放大图片'),
  })).filter(item => item.src) : [];
  let index = items.findIndex(item => item.src === selected.src && item.alt === selected.alt);
  if (index < 0) index = items.findIndex(item => item.src === selected.src);
  watchHistoryImageViewerState = index < 0 ? { items: [selected], index: 0 } : { items, index };
  watchHistoryImagePreviousFocus = document.activeElement;
  watchHistoryImageFocusContext = watchHistoryImageFocusSnapshot(watchHistoryImagePreviousFocus);
  watchHistoryRenderImageViewer();
  modal.hidden = false;
  document.body.classList.add('watch-history-image-open');
  const close = modal.querySelector('button[data-watch-history-image-close]') || modal.querySelector('[role="dialog"]');
  if (close) close.focus();
}

function watchHistoryCloseImageViewer(options = {}) {
  const modal = document.getElementById('watch-history-image-modal');
  watchHistoryImageViewerState = { items: [], index: 0 };
  watchHistoryRenderImageViewer();
  if (!modal || modal.hidden) {
    watchHistoryImagePreviousFocus = null;
    watchHistoryImageFocusContext = null;
    return false;
  }
  modal.hidden = true;
  document.body.classList.remove('watch-history-image-open');
  const image = document.getElementById('watch-history-image-viewer-image');
  if (image) {
    image.removeAttribute('src');
    image.alt = '';
  }
  if (options.restoreFocus !== false) {
    let target = watchHistoryImagePreviousFocus?.isConnected && !watchHistoryImagePreviousFocus.hidden && watchHistoryImagePreviousFocus.offsetParent !== null ? watchHistoryImagePreviousFocus : null;
    const context = watchHistoryImageFocusContext;
    if (!target && context?.root?.isConnected !== false) {
      const shell = context?.root?.querySelector?.('.watch-history-detail-shell');
      const sameRecord = context && (!context.itemID && !context.mediaID ||
        shell?.getAttribute?.('data-watch-history-detail-item-id') === context.itemID &&
        shell?.getAttribute?.('data-watch-history-detail-media-id') === context.mediaID);
      if (sameRecord) {
        target = Array.from(context.root.querySelectorAll?.('[data-watch-history-image]') || []).find(control =>
          !control.hidden && control.offsetParent !== null && control.getAttribute('data-watch-history-image') === context.src && control.getAttribute('data-watch-history-image-alt') === context.alt);
      }
    }
    if (!target && context?.close?.isConnected !== false && !context?.close?.hidden && context?.close?.offsetParent !== null) target = context?.close;
    target?.focus?.({ preventScroll: true });
  }
  watchHistoryImagePreviousFocus = null;
  watchHistoryImageFocusContext = null;
  return true;
}

function watchHistoryTrapDialogFocus(event) {
  if (event.key !== 'Tab') return;
  const banModal = document.getElementById('watch-history-ban-modal');
  const imageModal = document.getElementById('watch-history-image-modal');
  const detailModal = document.getElementById('watch-history-detail-modal');
  const modal = banModal && !banModal.hidden ? banModal
    : imageModal && !imageModal.hidden ? imageModal
      : detailModal && !detailModal.hidden ? detailModal
        : null;
  const dialog = modal?.querySelector('[role="dialog"]');
  if (!dialog) return;
  const controls = Array.from(dialog.querySelectorAll('button:not([disabled]):not([tabindex="-1"]), a[href], input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), [tabindex="0"]'))
    .filter(element => !element.hidden && element.offsetParent !== null);
  const first = controls[0], last = controls.at(-1);
  if (!first) { event.preventDefault(); dialog.focus(); return; }
  const outside = !dialog.contains(document.activeElement);
  if (event.shiftKey && (document.activeElement === first || outside)) {
    event.preventDefault(); last.focus();
  } else if (!event.shiftKey && (document.activeElement === last || outside)) {
    event.preventDefault(); first.focus();
  }
}

function watchHistoryRefreshOpenDetails() {
  const modal = document.getElementById('watch-history-detail-modal');
  const content = document.getElementById('watch-history-detail-content');
  if (!modal || modal.hidden || !content || !watchHistoryDetailItemID) return;
  let item = watchHistoryItemsForSource(watchHistoryDetailSource).find(candidate => String(candidate && candidate.id || '') === watchHistoryDetailItemID);
  if (!item && watchHistoryDetailSource === 'live') {
    item = watchHistoryState.items.find(candidate => String(candidate && candidate.id || '') === watchHistoryDetailItemID);
    if (item) watchHistoryDetailSource = 'history';
  }
  if (!item) {
    watchHistoryCloseImageViewer();
    watchHistoryCloseDetails();
    return;
  }
  const markup = watchHistoryDetailsHTML(item);
  if (markup === watchHistoryDetailMarkup) return;
  watchHistoryDetailMarkup = markup;
  watchHistoryReplaceDetailContent(content, markup);
}

function watchHistoryReplaceDetailContent(content, markup) {
  const focused = document.activeElement;
  const focusedImage = content.contains?.(focused) ? focused?.getAttribute?.('data-watch-history-image') : '';
  const focusedAlt = focusedImage ? focused.getAttribute('data-watch-history-image-alt') : '';
  const scrollTop = content.scrollTop;
  content.innerHTML = markup;
  watchHistoryBindDetailImages(content);
  if (typeof scrollTop === 'number') content.scrollTop = scrollTop;
  if (focusedImage) {
    const replacement = Array.from(content.querySelectorAll('[data-watch-history-image]')).find(control => control.getAttribute('data-watch-history-image') === focusedImage && control.getAttribute('data-watch-history-image-alt') === focusedAlt);
    const fallback = content.closest?.('[role="dialog"], .modal')?.querySelector('[data-watch-history-close], .modal-close');
    (replacement || fallback)?.focus({ preventScroll: true });
  }
}

function watchHistoryBindDetailImages(root) {
  if (!root) return;
  root.querySelectorAll('[data-watch-history-background-fallbacks]').forEach(image => {
    image.addEventListener('error', () => {
      let fallbacks = [];
      try { fallbacks = JSON.parse(image.getAttribute('data-watch-history-background-fallbacks') || '[]'); } catch (_) { fallbacks = []; }
      const next = String(fallbacks.shift() || '');
      if (next) {
        image.setAttribute('data-watch-history-background-fallbacks', JSON.stringify(fallbacks));
        image.src = next;
        const trigger = image.closest('[data-watch-history-image]');
        if (trigger) {
          trigger.setAttribute('data-watch-history-image', next);
          trigger.setAttribute('data-watch-history-image-alt', '背景剧照');
          trigger.setAttribute('aria-label', '放大查看背景剧照');
          trigger.classList.remove('is-poster');
        }
      } else {
        image.remove();
      }
    });
  });
  root.querySelectorAll('[data-watch-history-image]').forEach(trigger => {
    const open = event => {
      event?.stopPropagation?.();
      const list = trigger.closest?.('.watch-history-detail-stills:not(.watch-history-detail-stills-fallback)');
      const gallery = list && root.contains?.(list) !== false
        ? Array.from(list.querySelectorAll('[data-watch-history-image]')).filter(control => !control.hidden).slice(0, 12).map(control => ({
          src: control.getAttribute('data-watch-history-image'), alt: control.getAttribute('data-watch-history-image-alt'),
        })) : [];
      watchHistoryOpenImageViewer(trigger.getAttribute('data-watch-history-image'), trigger.getAttribute('data-watch-history-image-alt'), gallery);
      if (watchHistoryImageViewerState.items.length) {
        watchHistoryImagePreviousFocus = trigger;
        watchHistoryImageFocusContext = watchHistoryImageFocusSnapshot(trigger, root);
      }
    };
    trigger.addEventListener('click', open);
    trigger.addEventListener('keydown', event => {
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        open(event);
      }
    });
  });
  root.querySelectorAll('.watch-history-detail-cast img, .watch-history-detail-stills img').forEach(image => {
    image.addEventListener('error', () => {
      const button = image.closest('.watch-history-detail-still');
      if (button) button.hidden = true;
      else image.hidden = true;
    }, { once: true });
  });
}

let watchHistoryLongPressTimer = 0;
let watchHistoryLongPressTriggered = false;

function watchHistoryShowDeleteAction(card) {
  if (!card) return;
  document.querySelectorAll('.watch-history-card.is-long-pressed').forEach(other => {
    if (other !== card) {
      other.classList.remove('is-long-pressed');
      const button = other.querySelector('.watch-history-card-delete');
      if (button) button.hidden = false;
    }
  });
  card.classList.add('is-long-pressed');
  const button = card.querySelector('.watch-history-card-delete');
  if (button) button.hidden = false;
  watchHistoryLongPressTriggered = true;
}

const watchHistoryDeletingIDs = new Set();

async function watchHistoryDeleteItem(item, triggerButton) {
  const historyID = Number(item && item.id);
  if (!Number.isSafeInteger(historyID) || historyID <= 0) return;
  if (watchHistoryDeletingIDs.has(historyID)) return;
  watchHistoryDeletingIDs.add(historyID);
  if (triggerButton) triggerButton.disabled = true;
  try {
    const result = typeof API !== 'undefined' && typeof API.deleteWatchHistory === 'function' ? await API.deleteWatchHistory(historyID) : null;
    if (!result || (typeof Router !== 'undefined' && Router.current !== 'watch-history')) return;
    watchHistoryLoadGeneration += 1;
    watchHistoryState.loading = false;
    watchHistoryState.items = watchHistoryState.items.filter(candidate => Number(candidate && candidate.id) !== historyID);
    watchHistoryState.liveItems = watchHistoryState.liveItems.filter(candidate => Number(candidate && candidate.id) !== historyID);
    if (watchHistoryDetailItemID === String(historyID)) watchHistoryCloseDetails();
    watchHistoryRenderLive();
    watchHistoryRenderItems();
    scheduleWatchHistoryRefresh();
    Toast.success('观看记录已删除');
  } catch (error) {
    if (typeof Router !== 'undefined' && Router.current !== 'watch-history') return;
    Toast.error(error.message || '删除观看记录失败');
  } finally {
    watchHistoryDeletingIDs.delete(historyID);
    if (triggerButton && triggerButton.isConnected !== false) triggerButton.disabled = false;
  }
}

function watchHistoryStartLongPress(card) {
  window.clearTimeout(watchHistoryLongPressTimer);
  watchHistoryLongPressTriggered = false;
  watchHistoryLongPressTimer = window.setTimeout(() => {
    watchHistoryLongPressTimer = 0;
    watchHistoryShowDeleteAction(card);
  }, 680);
}

function watchHistoryCancelLongPress() {
  if (watchHistoryLongPressTimer) window.clearTimeout(watchHistoryLongPressTimer);
  watchHistoryLongPressTimer = 0;
}

function watchHistoryBindCards(grid) {
  grid = grid || document.getElementById('watch-history-grid');
  if (!grid) return;
  watchHistoryBindCardImages(grid);
  grid.querySelectorAll('.watch-history-card[data-history-index]').forEach(card => {
    const open = () => watchHistoryOpenDetails(card.dataset.historyIndex, card.dataset.historySource);
    const deleteButton = card.querySelector('.watch-history-card-delete');
    card.addEventListener('pointerdown', () => watchHistoryStartLongPress(card), { passive: true });
    card.addEventListener('pointerup', watchHistoryCancelLongPress, { passive: true });
    card.addEventListener('pointercancel', watchHistoryCancelLongPress, { passive: true });
    card.addEventListener('pointerleave', watchHistoryCancelLongPress, { passive: true });
    card.addEventListener('contextmenu', event => {
      event.preventDefault();
      watchHistoryCancelLongPress();
      watchHistoryShowDeleteAction(card);
    });
    if (deleteButton) {
      deleteButton.addEventListener('pointerdown', event => event.stopPropagation(), { passive: true });
      deleteButton.addEventListener('click', event => {
        event.preventDefault();
        event.stopPropagation();
        const index = Number(card.dataset.historyIndex);
        // Resolve the collection from the card's own source, exactly like the
        // details opener above. A 正在观看 card carries an index into liveItems,
        // so indexing watchHistoryState.items here deleted an unrelated history
        // row (or silently did nothing when the index was out of range).
        const item = watchHistoryItemsForSource(card.dataset.historySource)[index];
        if (!item || !confirm(`确认删除“${String(item.title || item.name || '未知媒体')}”的这条观看记录？`)) return;
        deleteButton.disabled = true;
        Promise.resolve(watchHistoryDeleteItem(item)).finally(() => {
          if (deleteButton.isConnected !== false) deleteButton.disabled = false;
        });
      });
    }
    const banButton = card.querySelector('.watch-history-card-ban');
    if (banButton && banButton !== deleteButton) {
      banButton.addEventListener('pointerdown', event => event.stopPropagation(), { passive: true });
      banButton.addEventListener('click', event => {
        event.preventDefault();
        event.stopPropagation();
        const index = Number(card.dataset.historyIndex);
        const item = watchHistoryItemsForSource(card.dataset.historySource)[index];
        if (!item) return;
        watchHistoryOpenBanModal({
          sessionId: Number(item.id) || 0,
          userName: String(item.user_name || '').trim(),
          backendHost: watchHistoryBackendHostLabel(item),
          deviceId: String(item.device_id || '').trim(),
          deviceName: String(item.device_name || item.client_name || '').trim(),
          tokenStored: item.token_stored === true,
          title: String(item.title || item.name || '').trim(),
        });
      });
    }
    card.addEventListener('click', event => {
      if (event.target?.closest?.('.watch-history-card-ban')) return;
      if (watchHistoryLongPressTriggered) {
        watchHistoryLongPressTriggered = false;
        event.preventDefault();
        return;
      }
      if (card.classList.contains('is-long-pressed')) {
        card.classList.remove('is-long-pressed');
        if (deleteButton) deleteButton.hidden = false;
        event.preventDefault();
        return;
      }
      open();
    });
    card.addEventListener('keydown', event => {
      if (event.target?.closest?.('.watch-history-card-delete, .watch-history-card-ban')) return;
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        open();
      }
    });
  });
}

function watchHistoryBindCardImages(root) {
  if (!root) return;
  root.querySelectorAll('.watch-history-poster img').forEach(image => {
    const markLoaded = () => image.closest('.watch-history-poster')?.classList.add('has-image');
    image.addEventListener('load', markLoaded, { once: true });
    image.addEventListener('error', () => {
      let fallbacks = [];
      try { fallbacks = JSON.parse(image.getAttribute('data-watch-history-card-fallbacks') || '[]'); } catch (_) { fallbacks = []; }
      const next = String(fallbacks.shift() || '');
      if (next) {
        image.setAttribute('data-watch-history-card-fallbacks', JSON.stringify(fallbacks));
        image.src = next;
        return;
      }
      image.remove();
    });
    if (image.complete && image.naturalWidth > 0) markLoaded();
  });
}

function watchHistoryNormalizeSites(value) {
  const sites = Array.isArray(value) ? value : (Array.isArray(value && value.sites) ? value.sites : []);
  const watchHistoryEnabled = value => value === true || value === 1 || (typeof value === 'string' && ['1', 'true', 'on', 'yes'].includes(value.trim().toLowerCase()));
  return sites.map(site => ({
    id: String(site && site.id !== undefined ? site.id : ''),
    name: String((site && site.name) || '').trim() || '未命名站点',
    // Older panel/API responses exposed SQLite booleans as 0/1. Accept both
    // representations so an enabled site is not incorrectly labelled off.
    enabled: watchHistoryEnabled(site && site.watch_history_enabled),
  })).filter(site => site.id);
}

function watchHistoryNormalizeItems(response) {
  if (Array.isArray(response && response.items)) return response.items;
  if (Array.isArray(response && response.sessions)) return response.sessions;
  if (Array.isArray(response && response.history)) return response.history;
  return [];
}

function watchHistoryItemMergeKey(item, index = 0) {
  const siteID = String((item && item.site_id) || '');
  const mediaType = String((item && item.media_type) || '').trim().toLowerCase();
  if (mediaType === 'episode') {
    const sourceKey = String((item && item.source_key) || '');
    const seriesName = String((item && item.series_name) || '').trim().toLowerCase();
    if (seriesName) return `series-name:${siteID}:${sourceKey}:${seriesName}`;
    const tmdbType = String((item && item.tmdb_type) || '').trim().toLowerCase();
    const tmdbID = Number(item && item.tmdb_id);
    if (tmdbType === 'tv' && Number.isSafeInteger(tmdbID) && tmdbID > 0) {
      return `series-tmdb:${siteID}:${sourceKey}:${tmdbID}`;
    }
  }
  const id = String((item && item.id) || '');
  return id ? `history:${id}` : `row:${index}`;
}

function watchHistoryMergeBackgroundPage(currentItems, incomingItems) {
  const current = Array.isArray(currentItems) ? currentItems : [];
  const incoming = Array.isArray(incomingItems) ? incomingItems : [];
  if (current.length <= WATCH_HISTORY_PAGE_SIZE) return incoming;
  const incomingKeys = new Set(incoming.map((item, index) => watchHistoryItemMergeKey(item, index)));
  return incoming.concat(current.filter((item, index) => !incomingKeys.has(watchHistoryItemMergeKey(item, index))));
}

function watchHistoryAuxiliaryError(error, fallback) {
  const message = String((error && error.message) || '').trim();
  return (message || fallback).slice(0, 200);
}

function watchHistoryTMDBAvailability(settings) {
  const enabled = settings && settings.enabled === true;
  const configured = settings && settings.configured === true;
  const invalid = !!(enabled && configured && String(settings.credential_state || '').trim().toLowerCase() === 'invalid');
  return {
    available: !!(enabled && configured && !invalid),
    invalid,
  };
}

function watchHistorySiteOptionsHTML() {
  const options = watchHistorySitesCache.map(site => `<option value="${esc(site.id)}" ${watchHistoryState.siteId === site.id ? 'selected' : ''}>${esc(site.name)}${site.enabled ? '' : '（未开启）'}</option>`);
  return `<option value="all" ${watchHistoryState.siteId === 'all' ? 'selected' : ''}>全部站点</option>${options.join('')}`;
}

function watchHistoryEmptyMessage() {
  const selected = watchHistorySitesCache.find(site => site.id === watchHistoryState.siteId);
  if (selected && !selected.enabled) return '该站点已关闭后续观看历史记录，当前没有已保存记录。';
  if (watchHistorySitesCache.length > 0 && !watchHistorySitesCache.some(site => site.enabled)) {
    return '尚未开启观看历史。请在站点编辑的高级设置中开启后再播放媒体。';
  }
  return '当前筛选条件下暂无观看记录。';
}

function watchHistoryRenderSiteOptions() {
  const select = document.getElementById('watch-history-site');
  if (!select) return;
  select.innerHTML = watchHistorySiteOptionsHTML();
  select.value = watchHistoryState.siteId;
}

function watchHistoryRenderNotice() {
  const notice = document.getElementById('watch-history-notice');
  if (!notice) return;
  const messages = [];
  if (watchHistoryState.sitesLoadError) {
    messages.push(`站点列表读取失败，筛选选项可能不完整：${watchHistoryState.sitesLoadError}`);
  } else {
    const selected = watchHistorySitesCache.find(site => site.id === watchHistoryState.siteId);
    if (selected && !selected.enabled) messages.push('该站点已关闭后续记录，已经保存的历史仍可查看。');
    else if (watchHistorySitesCache.length > 0 && !watchHistorySitesCache.some(site => site.enabled)) messages.push('请先在站点高级设置中开启观看历史记录。');
  }
  if (watchHistoryState.tmdbLoadError) {
    messages.push(`TMDB 设置读取失败，暂时无法确认资料补全状态：${watchHistoryState.tmdbLoadError}`);
  } else if (watchHistoryState.tmdbInvalid) {
    messages.push('TMDB Token 无效，请前往全局设置中的 TMDB 设置更换 Token 并重新测试。');
  } else if (watchHistoryState.tmdbConfigured === false) {
    messages.push('尚未启用 TMDB 资料补全；本地历史仍会正常记录，但不会自动补全海报和影片资料。');
  }
  notice.textContent = messages.join(' ');
  notice.hidden = messages.length === 0;
}

function watchHistoryItemsRenderSignature(items, context = '') {
  const source = Array.isArray(items) ? items : [];
  return JSON.stringify([context, source.map(item => [
    item && item.id, item && item.site_id, item && item.source_key, item && item.source_address, item && item.source_name,
    item && item.backend_host, item && item.is_banned,
    item && item.media_item_id, item && item.upstream_item_id,
    item && item.media_type, item && item.title, item && item.series_name,
    item && item.started_at_ms, item && item.last_seen_at_ms, item && item.position_ticks, item && item.runtime_ticks,
    item && item.completed, item && item.poster_available, item && item.poster_path, item && item.backdrop_path, item && item.stills,
    item && item.match_status, item && item.user_name, item && item.client_name,
    item && item.stopped_at_ms, item && item.client_stop_requested_at_ms, item && item.client_stop_outcome,
  ])]);
}

function watchHistoryCollectBanCandidates() {
  const userMap = new Map();
  const hostMap = new Map();
  const ensureHost = (rawHost, siteName = '') => {
    const host = watchHistoryBackendHostLabel({ backend_host: rawHost, source_address: rawHost });
    if (!host) return '';
    if (!hostMap.has(host)) hostMap.set(host, new Set());
    const label = String(siteName || '').trim();
    if (label) hostMap.get(host).add(label);
    return host;
  };
  const ensureUser = (rawUser, rawHost = '', siteName = '', active = false) => {
    const host = rawHost ? ensureHost(rawHost, siteName) : '';
    const display = String(rawUser || '').trim();
    const norm = display.toLowerCase();
    if (!norm || display === '未识别账号') return;
    if (!userMap.has(norm)) {
      userMap.set(norm, { user_name: display, hosts: new Set(), active: false });
    }
    const entry = userMap.get(norm);
    if (active) entry.active = true;
    if (host) entry.hosts.add(host);
  };

  const serverCand = watchHistoryState.banCandidates || {};
  (Array.isArray(serverCand.backend_hosts) ? serverCand.backend_hosts : []).forEach(h => {
    if (!h || !h.host) return;
    const names = Array.isArray(h.site_names) ? h.site_names : [];
    if (names.length) names.forEach(n => ensureHost(h.host, n));
    else ensureHost(h.host);
  });
  (Array.isArray(serverCand.users) ? serverCand.users : []).forEach(u => {
    if (!u || !u.user_name) return;
    const hosts = Array.isArray(u.backend_hosts) ? u.backend_hosts : [];
    if (hosts.length) hosts.forEach(h => ensureUser(u.user_name, h));
    else ensureUser(u.user_name);
  });
  (Array.isArray(watchHistorySitesCache) ? watchHistorySitesCache : []).forEach(site => {
    if (site && site.target_url) ensureHost(site.target_url, site.name);
  });
  (Array.isArray(watchHistoryState.liveItems) ? watchHistoryState.liveItems : []).forEach(item => {
    if (!item) return;
    const host = watchHistoryBackendHostLabel(item);
    ensureUser(item.user_name, host, item.source_name || item.site_name, true);
  });
  (Array.isArray(watchHistoryState.stats && watchHistoryState.stats.users) ? watchHistoryState.stats.users : []).forEach(u => {
    if (!u || u.can_ban === false) return;
    const hosts = Array.isArray(u.backend_hosts) ? u.backend_hosts : [];
    if (hosts.length) hosts.forEach(h => ensureUser(u.user_name, h, '', Number(u.active_count) > 0));
    else ensureUser(u.user_name, '', '', Number(u.active_count) > 0);
  });
  (Array.isArray(watchHistoryState.items) ? watchHistoryState.items : []).forEach(item => {
    if (!item) return;
    const host = watchHistoryBackendHostLabel(item);
    ensureUser(item.user_name, host, item.source_name || item.site_name, false);
  });
  (Array.isArray(watchHistoryState.bans) ? watchHistoryState.bans : []).forEach(b => {
    if (!b) return;
    ensureUser(b.user_name, b.backend_host, b.site_name, false);
  });

  const users = Array.from(userMap.values()).map(u => ({
    user_name: u.user_name,
    backend_hosts: Array.from(u.hosts).sort(),
    active: u.active,
  }));
  const backend_hosts = Array.from(hostMap.entries())
    .map(([host, names]) => ({ host, site_names: Array.from(names).sort() }))
    .sort((a, b) => a.host.localeCompare(b.host));
  return { users, backend_hosts };
}

function watchHistoryIsBannedPair(userName, backendHost) {
  const uNorm = String(userName || '').trim().toLowerCase();
  const hNorm = String(backendHost || '').trim().toLowerCase();
  if (!uNorm || !hNorm) return false;
  return (Array.isArray(watchHistoryState.bans) ? watchHistoryState.bans : []).some(b =>
    String(b && b.user_name || '').trim().toLowerCase() === uNorm &&
    String(b && b.backend_host || '').trim().toLowerCase() === hNorm,
  );
}

function watchHistoryCloseBanCombos(exceptKind = '') {
  ['user', 'host'].forEach(kind => {
    if (kind === exceptKind) return;
    const menu = document.getElementById(kind === 'user' ? 'watch-ban-username-menu' : 'watch-ban-host-menu');
    const input = document.getElementById(kind === 'user' ? 'watch-ban-username' : 'watch-ban-host');
    if (menu) menu.hidden = true;
    if (input && typeof input.setAttribute === 'function') input.setAttribute('aria-expanded', 'false');
  });
}

function watchHistoryHasOpenBanCombo() {
  const userMenu = document.getElementById('watch-ban-username-menu');
  const hostMenu = document.getElementById('watch-ban-host-menu');
  return Boolean((userMenu && !userMenu.hidden) || (hostMenu && !hostMenu.hidden));
}

function watchHistoryOpenBanCombo(kind, showAll = false) {
  const input = document.getElementById(kind === 'user' ? 'watch-ban-username' : 'watch-ban-host');
  const menu = document.getElementById(kind === 'user' ? 'watch-ban-username-menu' : 'watch-ban-host-menu');
  if (!input || !menu || input.readOnly) return;
  watchHistoryCloseBanCombos(kind);
  watchHistoryRefreshBanModalPickers({ filterKind: showAll ? '' : kind });
  menu.hidden = false;
  if (typeof input.setAttribute === 'function') input.setAttribute('aria-expanded', 'true');
}

function watchHistoryPickBanUser(picked) {
  const userInput = document.getElementById('watch-ban-username');
  const hostInput = document.getElementById('watch-ban-host');
  if (!userInput) return;
  userInput.value = picked;
  const { users } = watchHistoryCollectBanCandidates();
  const matched = users.find(u => u.user_name.toLowerCase() === picked.toLowerCase());
  if (matched && hostInput && !hostInput.readOnly) {
    const curH = String(hostInput.value || '').trim().toLowerCase();
    if (!matched.backend_hosts.includes(curH)) {
      const unbanned = matched.backend_hosts.filter(h => !watchHistoryIsBannedPair(picked, h));
      hostInput.value = unbanned[0] || matched.backend_hosts[0] || '';
    }
  }
  watchHistoryCloseBanCombos();
  watchHistoryRefreshBanModalPickers();
}

function watchHistoryPickBanHost(picked) {
  const hostInput = document.getElementById('watch-ban-host');
  if (!hostInput) return;
  hostInput.value = picked;
  watchHistoryCloseBanCombos();
  watchHistoryRefreshBanModalPickers();
}

function watchHistoryRefreshBanModalPickers(options = {}) {
  const userInput = document.getElementById('watch-ban-username');
  const hostInput = document.getElementById('watch-ban-host');
  const userMenu = document.getElementById('watch-ban-username-menu');
  const hostMenu = document.getElementById('watch-ban-host-menu');
  const userToggle = document.getElementById('watch-ban-username-toggle');
  const hostToggle = document.getElementById('watch-ban-host-toggle');
  const metaBox = document.getElementById('watch-ban-linked-meta');
  if (!userInput || !hostInput) return;

  const { users, backend_hosts: allHosts } = watchHistoryCollectBanCandidates();
  const currentUser = String(userInput.value || '').trim();
  const currentUserNorm = currentUser.toLowerCase();
  const currentHost = String(hostInput.value || '').trim().toLowerCase();
  const matchedUser = users.find(u => u.user_name.toLowerCase() === currentUserNorm) || null;
  const userHosts = matchedUser ? matchedUser.backend_hosts : [];
  const hostLabelMap = new Map(allHosts.map(h => [h.host, h.site_names.join(' / ')]));
  const lockedUser = userInput.readOnly === true;
  const lockedHost = hostInput.readOnly === true;
  const filterKind = String(options && options.filterKind || '');

  if (userToggle) userToggle.hidden = lockedUser;
  if (hostToggle) hostToggle.hidden = lockedHost;

  if (userMenu) {
    const userFilter = filterKind === 'user' ? currentUserNorm : '';
    const filteredUsers = userFilter && !matchedUser
      ? users.filter(u => u.user_name.toLowerCase().includes(userFilter))
      : users;
    if (filteredUsers.length === 0) {
      userMenu.innerHTML = `<div class="watch-ban-combo-empty">${users.length === 0 ? '暂无观看记录，可直接输入用户名' : '无匹配账号，可直接输入自定义用户名'}</div>`;
    } else {
      userMenu.innerHTML = filteredUsers.map(u => {
        const selected = u.user_name.toLowerCase() === currentUserNorm;
        const meta = [u.active ? '在看' : '', u.backend_hosts.length ? `${u.backend_hosts.length} 个后端` : ''].filter(Boolean).join(' · ');
        return `<button type="button" role="option" aria-selected="${selected ? 'true' : 'false'}" class="watch-ban-combo-option${selected ? ' is-selected' : ''}" data-combo-user="${esc(u.user_name)}">
          <span class="watch-ban-combo-label">${u.active ? '<i class="watch-ban-dot is-live" aria-hidden="true"></i>' : ''}${esc(u.user_name)}</span>
          ${meta ? `<span class="watch-ban-combo-meta">${esc(meta)}</span>` : ''}
        </button>`;
      }).join('');
      userMenu.querySelectorAll('[data-combo-user]').forEach(btn => {
        btn.addEventListener('mousedown', event => {
          event.preventDefault();
          watchHistoryPickBanUser(String(btn.dataset.comboUser || '').trim());
        });
      });
    }
  }

  if (hostMenu) {
    const hostFilter = filterKind === 'host' ? currentHost : '';
    const exactHostMatch = allHosts.some(h => h.host === currentHost);
    const matchesHost = h => {
      if (!hostFilter || exactHostMatch) return true;
      const alias = (hostLabelMap.get(h) || '').toLowerCase();
      return h.includes(hostFilter) || alias.includes(hostFilter);
    };
    const renderHostOption = h => {
      const selected = h === currentHost;
      const alias = hostLabelMap.get(h);
      const banned = watchHistoryIsBannedPair(currentUser, h);
      const meta = [alias, banned ? '已封禁' : ''].filter(Boolean).join(' · ');
      return `<button type="button" role="option" aria-selected="${selected ? 'true' : 'false'}" class="watch-ban-combo-option${selected ? ' is-selected' : ''}${banned ? ' is-banned' : ''}" data-combo-host="${esc(h)}">
        <span class="watch-ban-combo-label">${esc(h)}</span>
        ${meta ? `<span class="watch-ban-combo-meta">${esc(meta)}</span>` : ''}
      </button>`;
    };
    const userHostSet = new Set(userHosts);
    const primaryHosts = userHosts.filter(matchesHost);
    const otherHosts = allHosts.map(h => h.host).filter(h => !userHostSet.has(h) && matchesHost(h));
    const chunks = [];
    if (primaryHosts.length > 0) {
      chunks.push(`<div class="watch-ban-combo-group">该账号关联后端</div>${primaryHosts.map(renderHostOption).join('')}`);
    }
    if (otherHosts.length > 0) {
      if (primaryHosts.length > 0) chunks.push('<div class="watch-ban-combo-group">全部站点后端</div>');
      chunks.push(otherHosts.map(renderHostOption).join(''));
    }
    if (chunks.length === 0) {
      hostMenu.innerHTML = `<div class="watch-ban-combo-empty">${allHosts.length === 0 ? '暂无已配置后端，可直接输入域名' : '无匹配后端，可直接输入自定义域名'}</div>`;
    } else {
      hostMenu.innerHTML = chunks.join('');
      hostMenu.querySelectorAll('[data-combo-host]').forEach(btn => {
        btn.addEventListener('mousedown', event => {
          event.preventDefault();
          watchHistoryPickBanHost(String(btn.dataset.comboHost || '').trim());
        });
      });
    }
  }

  if (metaBox) {
    const target = watchHistoryState.banModalTarget || {};
    const hints = [];
    if (watchHistoryIsBannedPair(currentUser, currentHost)) {
      hints.push('该“用户名 + 后端域名”已在封禁列表中，再次提交将更新备注并补充最新关联设备/Token。');
    } else {
      if (target.deviceName || target.deviceId) {
        hints.push(`将关联阻断设备：${target.deviceName || target.deviceId}`);
      }
      if (target.tokenStored) {
        hints.push('已捕获会话 Token 摘要（服务端哈希比对，不展示原文）');
      }
      hints.push('规则将同步至主控与全部在线边缘 Agent，按“用户名 + 后端域名”及关联设备/Token 即时阻断。');
    }
    metaBox.textContent = hints.join(' · ');
    metaBox.classList.toggle('is-warning', watchHistoryIsBannedPair(currentUser, currentHost));
  }
}

function watchHistoryOpenBanModal(target = {}) {
  const modal = document.getElementById('watch-history-ban-modal');
  const userInput = document.getElementById('watch-ban-username');
  const hostInput = document.getElementById('watch-ban-host');
  const reasonInput = document.getElementById('watch-ban-reason');
  const cancelBtn = document.getElementById('watch-ban-cancel');
  if (!modal || !userInput || !hostInput) return;
  watchHistoryBanModalPreviousFocus = document.activeElement;
  watchHistoryState.banModalOpen = true;
  watchHistoryState.banModalTarget = {
    sessionId: Number(target.sessionId) || 0,
    deviceId: String(target.deviceId || '').trim(),
    deviceName: String(target.deviceName || '').trim(),
    tokenStored: target.tokenStored === true,
  };
  userInput.value = String(target.userName || '').trim();
  hostInput.value = String(target.backendHost || '').trim();
  if (reasonInput) reasonInput.value = '';
  const fromSession = Number(target.sessionId) > 0;
  userInput.readOnly = fromSession && !!userInput.value;
  hostInput.readOnly = fromSession && !!hostInput.value;
  watchHistoryCloseBanCombos();
  watchHistoryRefreshBanModalPickers();
  modal.hidden = false;
  if (typeof document !== 'undefined' && document.body && document.body.classList) {
    document.body.classList.add('watch-history-modal-open');
  }
  const focusTarget = (fromSession && cancelBtn) ? cancelBtn : (userInput.value ? (hostInput.value ? reasonInput || cancelBtn : hostInput) : userInput);
  if (focusTarget && typeof focusTarget.focus === 'function') focusTarget.focus();
}

function watchHistoryCloseBanModal() {
  const modal = document.getElementById('watch-history-ban-modal');
  if (!modal || modal.hidden) return false;
  watchHistoryCloseBanCombos();
  modal.hidden = true;
  watchHistoryState.banModalOpen = false;
  watchHistoryState.banModalTarget = null;
  if (typeof document !== 'undefined' && document.body && document.body.classList) {
    document.body.classList.remove('watch-history-modal-open');
  }
  if (watchHistoryBanModalPreviousFocus && typeof watchHistoryBanModalPreviousFocus.focus === 'function') {
    watchHistoryBanModalPreviousFocus.focus();
  }
  watchHistoryBanModalPreviousFocus = null;
  return true;
}

async function watchHistorySubmitBanForm(event) {
  if (event && typeof event.preventDefault === 'function') event.preventDefault();
  const userInput = document.getElementById('watch-ban-username');
  const hostInput = document.getElementById('watch-ban-host');
  const reasonInput = document.getElementById('watch-ban-reason');
  const submitBtn = document.getElementById('watch-ban-submit');
  const userName = String((userInput && userInput.value) || '').trim();
  const backendHost = String((hostInput && hostInput.value) || '').trim();
  const reason = String((reasonInput && reasonInput.value) || '').trim();
  if (!userName) {
    Toast.error('请输入要封禁的用户名');
    if (userInput && typeof userInput.focus === 'function') userInput.focus();
    return;
  }
  if (!backendHost) {
    Toast.error('请输入目标后端域名');
    if (hostInput && typeof hostInput.focus === 'function') hostInput.focus();
    return;
  }
  if (submitBtn) submitBtn.disabled = true;
  try {
    const target = watchHistoryState.banModalTarget || {};
    const result = await API.createWatchBan({
      session_id: Number(target.sessionId) || 0,
      user_name: userName,
      backend_host: backendHost,
      device_id: String(target.deviceId || '').trim(),
      reason,
    });
    if (!result) return;
    if (Router.current !== 'watch-history') return;
    watchHistoryCloseBanModal();
    Toast.success(`已封禁 ${userName} @ ${backendHost}`);
    await loadWatchHistory(true);
  } catch (error) {
    if (Router.current === 'watch-history') {
      Toast.error((error && error.message) || '创建观看封禁失败');
    }
  } finally {
    if (submitBtn && submitBtn.isConnected) submitBtn.disabled = false;
  }
}

const watchHistoryUnbanningIDs = new Set();

async function watchHistoryUnban(ban, triggerButton) {
  const banID = Number(ban && ban.id);
  if (!Number.isSafeInteger(banID) || banID <= 0) return;
  if (watchHistoryUnbanningIDs.has(banID)) return;
  if (!confirm(`确认解除“${String(ban.user_name || '')} @ ${String(ban.backend_host || '')}”的观看封禁？`)) return;
  watchHistoryUnbanningIDs.add(banID);
  if (triggerButton) triggerButton.disabled = true;
  try {
    const result = await API.deleteWatchBan(banID);
    if (!result) return;
    if (Router.current !== 'watch-history') return;
    Toast.success(`已解除 ${ban.user_name} @ ${ban.backend_host} 封禁`);
    await loadWatchHistory(true);
  } catch (error) {
    if (Router.current === 'watch-history') {
      Toast.error((error && error.message) || '解除观看封禁失败');
    }
  } finally {
    watchHistoryUnbanningIDs.delete(banID);
    if (triggerButton && triggerButton.isConnected !== false) triggerButton.disabled = false;
  }
}

function watchHistoryRenderBans() {
  const section = document.getElementById('watch-history-bans-section');
  const countBadge = document.getElementById('watch-history-bans-count');
  const body = document.getElementById('watch-history-bans-body');
  if (!section || !body) return;
  const bans = Array.isArray(watchHistoryState.bans) ? watchHistoryState.bans : [];
  if (countBadge) countBadge.textContent = String(bans.length);
  const tabBansBadge = document.getElementById('watch-history-tab-bans-badge');
  if (tabBansBadge) {
    tabBansBadge.textContent = String(bans.length);
    tabBansBadge.hidden = bans.length === 0;
  }
  const signature = JSON.stringify([watchHistoryState.bansLoadError, bans]);
  if (signature === watchHistoryRenderedBansSignature) return;
  watchHistoryRenderedBansSignature = signature;

  if (watchHistoryState.bansLoadError) {
    body.innerHTML = `<div class="watch-history-empty"><span>观看封禁读取失败：${esc(watchHistoryState.bansLoadError)}</span></div>`;
    return;
  }
  if (bans.length === 0) {
    body.innerHTML = '<div class="watch-history-empty watch-history-compact-empty"><span>暂无生效中的观看封禁。可在“正在观看”卡片、账号统计卡片或点击右上角“+ 添加封禁”按“用户名 + 后端域名”维度阻断播放。</span></div>';
    return;
  }
  body.innerHTML = `<div class="history-bans-grid" role="list" aria-label="观看封禁列表">
    ${bans.map((ban, idx) => {
      const devCount = Number(ban.linked_device_count) || 0;
      const tokCount = Number(ban.linked_token_count) || 0;
      const uidCount = Number(ban.linked_user_id_count) || 0;
      const linkedChips = [
        `<span class="history-stat-chip">${devCount} 设备</span>`,
        `<span class="history-stat-chip">${tokCount} Token</span>`,
        uidCount > 0 ? `<span class="history-stat-chip">${uidCount} UID</span>` : '',
      ].filter(Boolean).join('');
      const note = [ban.reason, ban.site_name].filter(Boolean).join(' · ') || '手动封禁';
      return `<article class="history-ban-card" role="listitem">
        <div class="history-ban-card-main">
          <div class="history-ban-card-head">
            <span class="history-user-avatar is-danger" aria-hidden="true">${esc(watchHistoryCastInitial(ban.user_name))}</span>
            <div class="history-ban-card-identity">
              <div class="history-ban-card-title">
                <strong>${esc(ban.user_name)}</strong>
                <code class="history-host-code">${esc(ban.backend_host)}</code>
              </div>
              <p class="history-ban-card-note">${esc(note)} · 更新于 ${esc(watchHistoryFormatTime(ban.updated_at_ms || ban.created_at_ms))}</p>
            </div>
          </div>
          <div class="history-ban-card-foot">
            <div class="history-chip-list">${linkedChips}</div>
            <button type="button" class="console-button history-inline-action" data-unban-index="${idx}">解封</button>
          </div>
        </div>
      </article>`;
    }).join('')}
  </div>`;
  body.querySelectorAll('[data-unban-index]').forEach(btn => {
    btn.addEventListener('click', () => {
      const ban = bans[Number(btn.dataset.unbanIndex)];
      if (ban) watchHistoryUnban(ban, btn);
    });
  });
}

function watchHistoryRenderStats() {
  const section = document.getElementById('watch-history-stats-section');
  const summaryEl = document.getElementById('watch-history-stats-summary');
  const bodyEl = document.getElementById('watch-history-stats-body');
  if (!section || !bodyEl) return;

  section.querySelectorAll('[data-stats-period]').forEach(tab => {
    const active = tab.dataset.statsPeriod === watchHistoryState.statsPeriod;
    tab.setAttribute('aria-selected', active ? 'true' : 'false');
    tab.classList.toggle('is-active', active);
  });

  const stats = watchHistoryState.stats;
  const users = Array.isArray(stats && stats.users) ? stats.users : [];
  const summary = (stats && stats.summary) || { total_users: 0, total_plays: 0, total_watched_seconds: 0, active_sessions: 0, active_bans: (watchHistoryState.bans || []).length };
  const tabStatsBadge = document.getElementById('watch-history-tab-stats-badge');
  if (tabStatsBadge) {
    const uCount = Number(summary.total_users) || 0;
    tabStatsBadge.textContent = String(uCount);
    tabStatsBadge.hidden = uCount === 0;
  }
  const signature = JSON.stringify([watchHistoryState.statsPeriod, watchHistoryState.selectedUser, watchHistoryState.statsLoadError, summary, users]);
  if (signature === watchHistoryRenderedStatsSignature) return;
  watchHistoryRenderedStatsSignature = signature;

  if (summaryEl) {
    summaryEl.innerHTML = `
      <div class="history-kpi-pill is-indigo">
        <span class="history-kpi-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2"/><circle cx="9" cy="7" r="4"/><path d="M22 21v-2a4 4 0 0 0-3-3.87"/><path d="M16 3.13a4 4 0 0 1 0 7.75"/></svg></span>
        <div class="history-kpi-copy"><span>统计账号</span><strong>${esc(String(summary.total_users || 0))}</strong></div>
      </div>
      <div class="history-kpi-pill is-blue">
        <span class="history-kpi-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><polygon points="6 4 20 12 6 20 6 4"/></svg></span>
        <div class="history-kpi-copy"><span>播放次数</span><strong>${esc(String(summary.total_plays || 0))}</strong></div>
      </div>
      <div class="history-kpi-pill is-teal">
        <span class="history-kpi-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/></svg></span>
        <div class="history-kpi-copy"><span>累计时长</span><strong>${esc(watchHistoryFormatWatchedDuration(summary.total_watched_seconds))}</strong></div>
      </div>
      <div class="history-kpi-pill is-rose">
        <span class="history-kpi-icon" aria-hidden="true"><svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="m5.64 5.64 12.72 12.72"/></svg></span>
        <div class="history-kpi-copy"><span>生效封禁</span><strong>${esc(String(summary.active_bans || 0))}</strong></div>
      </div>
    `;
  }

  if (watchHistoryState.statsLoadError) {
    bodyEl.innerHTML = `<div class="watch-history-empty"><span>用户统计读取失败：${esc(watchHistoryState.statsLoadError)}</span></div>`;
    return;
  }
  if (users.length === 0) {
    bodyEl.innerHTML = '<div class="watch-history-empty watch-history-compact-empty"><span>当前周期与搜索条件下暂无账号播放统计。</span></div>';
    return;
  }

  const maxWatched = Math.max(1, ...users.map(u => Math.max(0, Number(u && u.watched_seconds) || 0)));
  const maxPlays = Math.max(1, ...users.map(u => Math.max(0, Number(u && u.play_count) || 0)));

  bodyEl.innerHTML = `<div class="history-stats-grid" role="list" aria-label="账号观看统计列表">
    ${users.map((user, idx) => {
      const hosts = Array.isArray(user.backend_hosts) ? user.backend_hosts : [];
      const bannedSet = new Set(Array.isArray(user.banned_hosts) ? user.banned_hosts : []);
      const selected = watchHistoryState.selectedUser && watchHistoryState.selectedUser.toLowerCase() === String(user.user_name || '').toLowerCase();
      const hostChips = hosts.length
        ? hosts.map(h => `<span class="history-stat-chip${bannedSet.has(h) ? ' is-banned' : ''}">${esc(h)}${bannedSet.has(h) ? ' · 已封' : ''}</span>`).join('')
        : '<span class="history-muted-cell">—</span>';
      const canBanHost = hosts.find(h => !bannedSet.has(h)) || hosts[0] || '';
      const watchedSec = Math.max(0, Number(user.watched_seconds) || 0);
      const plays = Math.max(0, Number(user.play_count) || 0);
      const sharePct = watchedSec > 0
        ? Math.max(8, Math.min(100, Math.round((watchedSec / maxWatched) * 100)))
        : Math.max(8, Math.min(100, Math.round((plays / maxPlays) * 100)));
      const mediaCount = Number(user.unique_media_count != null ? user.unique_media_count : user.unique_media) || 0;
      const rankNum = idx + 1;
      return `<article class="history-account-card${selected ? ' is-selected-card' : ''}${bannedSet.size > 0 ? ' has-ban' : ''}" role="listitem">
        <div class="history-account-head">
          <div class="history-account-identity">
            <span class="history-user-avatar${bannedSet.size > 0 ? ' is-danger' : ''}" aria-hidden="true">
              ${esc(watchHistoryCastInitial(user.user_name))}
              <b class="history-rank-dot">#${rankNum}</b>
            </span>
            <div class="history-account-name-block">
              <div class="history-user-copy">
                <strong class="history-account-name">${esc(user.user_name)}</strong>
                ${user.active_count > 0 ? `<span class="watch-history-live-badge"><i></i>在看 ${user.active_count}</span>` : ''}
                ${bannedSet.size > 0 ? '<span class="watch-history-banned-badge">已封禁</span>' : ''}
              </div>
              <time class="history-account-seen">最近观看 ${esc(watchHistoryFormatTime(user.last_seen_at_ms))}</time>
            </div>
          </div>
          <div class="history-row-actions">
            ${user.can_ban !== false ? `<button type="button" class="console-button history-inline-action${selected ? ' is-active' : ''}" data-filter-user-index="${idx}">${selected ? '取消筛选' : '查看记录'}</button>` : ''}
            ${user.can_ban !== false && canBanHost ? `<button type="button" class="watch-history-card-ban history-inline-action" data-ban-user-index="${idx}" data-ban-host="${esc(canBanHost)}">封禁</button>` : ''}
          </div>
        </div>
        <div class="history-account-metrics" aria-label="账号统计指标">
          <div class="history-metric-cell"><span>播放次数</span><strong>${esc(String(plays))}</strong></div>
          <div class="history-metric-cell"><span>影片数</span><strong>${esc(String(mediaCount))}</strong></div>
          <div class="history-metric-cell"><span>累计时长</span><strong>${esc(watchHistoryFormatWatchedDuration(watchedSec))}</strong></div>
          <div class="history-metric-cell"><span>设备数</span><strong>${esc(String(user.device_count || 0))}</strong></div>
        </div>
        <div class="history-account-bar" aria-hidden="true"><span style="width:${sharePct}%"></span></div>
        <div class="history-account-hosts">
          <span class="history-account-hosts-label">后端域名</span>
          <div class="history-chip-list">${hostChips}</div>
        </div>
      </article>`;
    }).join('')}
  </div>`;

  bodyEl.querySelectorAll('[data-filter-user-index]').forEach(btn => {
    btn.addEventListener('click', () => {
      const user = users[Number(btn.dataset.filterUserIndex)];
      if (!user) return;
      const next = watchHistoryState.selectedUser && watchHistoryState.selectedUser.toLowerCase() === String(user.user_name || '').toLowerCase()
        ? ''
        : String(user.user_name || '').trim();
      watchHistoryState.selectedUser = next;
      watchHistoryRenderActiveUserChip();
      if (next) watchHistorySetTab('history');
      loadWatchHistory(true);
    });
  });
  bodyEl.querySelectorAll('[data-ban-user-index]').forEach(btn => {
    btn.addEventListener('click', () => {
      const user = users[Number(btn.dataset.banUserIndex)];
      if (!user) return;
      watchHistoryOpenBanModal({
        userName: String(user.user_name || '').trim(),
        backendHost: String(btn.dataset.banHost || '').trim(),
      });
    });
  });
}

function watchHistoryRenderActiveUserChip() {
  const row = document.getElementById('watch-history-active-filter-row');
  const chip = document.getElementById('watch-history-active-user-chip');
  if (!chip) return;
  const user = String(watchHistoryState.selectedUser || '').trim();
  if (!user) {
    chip.hidden = true;
    chip.innerHTML = '';
    if (row) row.hidden = true;
    return;
  }
  if (row) row.hidden = false;
  chip.hidden = false;
  chip.innerHTML = `<span>已筛选账号：<strong>${esc(user)}</strong></span><button type="button" class="history-chip-clear" id="watch-history-clear-user" aria-label="清除账号筛选">×</button>`;
  const clearBtn = document.getElementById('watch-history-clear-user');
  if (clearBtn) {
    clearBtn.onclick = () => {
      watchHistoryState.selectedUser = '';
      watchHistoryRenderActiveUserChip();
      loadWatchHistory(true);
    };
  }
}

function watchHistoryRenderLive() {
  const section = document.getElementById('watch-history-live-section');
  const grid = document.getElementById('watch-history-live-grid');
  const count = document.getElementById('watch-history-live-count');
  const description = document.getElementById('watch-history-live-description');
  if (!section || !grid || !count || !description) return;
  const items = Array.isArray(watchHistoryState.liveItems) ? watchHistoryState.liveItems.filter(watchHistoryItemIsActive) : [];
  watchHistoryState.liveItems = items;
  count.textContent = String(items.length);
  const tabLiveBadge = document.getElementById('watch-history-tab-live-badge');
  if (tabLiveBadge) {
    tabLiveBadge.textContent = `${items.length} 在看`;
    tabLiveBadge.hidden = items.length === 0;
  }
  if (watchHistoryState.liveLoadError) {
    section.hidden = false;
    description.textContent = `正在观看读取失败：${watchHistoryState.liveLoadError}`;
    const signature = `error:${watchHistoryState.liveLoadError}`;
    if (signature !== watchHistoryRenderedLiveSignature) grid.innerHTML = '';
    watchHistoryRenderedLiveSignature = signature;
    return;
  }
  section.hidden = items.length === 0;
  description.textContent = items.length === 1 ? '有 1 个播放会话正在同步。' : `有 ${items.length} 个播放会话正在同步。`;
  const signature = watchHistoryItemsRenderSignature(items, 'live');
  if (signature === watchHistoryRenderedLiveSignature) return;
  grid.innerHTML = items.map((item, index) => watchHistoryCardHTML(item, index, { source: 'live', live: true })).join('');
  watchHistoryRenderedLiveSignature = signature;
  watchHistoryBindCards(grid);
}

function watchHistoryRenderItems(errorMessage, options = {}) {
  const grid = document.getElementById('watch-history-grid');
  const status = document.getElementById('watch-history-status');
  const more = document.getElementById('watch-history-more');
  if (!grid || !status || !more) return;
  // A timer refresh must stay visually silent. In particular, replacing an
  // empty state with skeleton cards every five seconds is perceived as a page
  // flash even when the response has not changed.
  const showLoading = watchHistoryState.loading && options.background !== true;
  grid.setAttribute('aria-busy', String(showLoading));

  let signature = '';
  let html = '';
  let bindCards = false;
  if (errorMessage && watchHistoryState.items.length === 0) {
    signature = `error:${errorMessage}`;
    html = `<div class="watch-history-empty watch-history-error"><strong>观看历史读取失败</strong><span>${esc(errorMessage)}</span><button type="button" class="btn-ghost" id="watch-history-retry">重新加载</button></div>`;
  } else if (showLoading && watchHistoryState.items.length === 0) {
    signature = 'loading';
    html = Array.from({ length: 8 }, () => '<div class="watch-history-card watch-history-skeleton" aria-hidden="true"><div class="watch-history-poster"></div><div class="watch-history-card-body"><span></span><span></span><span></span></div></div>').join('');
  } else if (watchHistoryState.items.length === 0) {
    signature = `empty:${watchHistoryEmptyMessage()}`;
    html = `<div class="watch-history-empty"><strong>暂无观看历史</strong><span>${esc(watchHistoryEmptyMessage())}</span></div>`;
  } else {
    signature = watchHistoryItemsRenderSignature(watchHistoryState.items, `history:${watchHistoryState.tmdbConfigured}:${watchHistoryState.tmdbInvalid}`);
    html = watchHistoryState.items.map((item, index) => watchHistoryCardHTML(item, index)).join('');
    bindCards = true;
  }
  if (signature !== watchHistoryRenderedItemsSignature) {
    grid.innerHTML = html;
    watchHistoryRenderedItemsSignature = signature;
    if (errorMessage && watchHistoryState.items.length === 0) {
      const retry = document.getElementById('watch-history-retry');
      if (retry) retry.onclick = () => loadWatchHistory(true);
    } else if (bindCards) {
      watchHistoryBindCards(grid);
    }
  }

  more.hidden = !watchHistoryState.hasMore || watchHistoryState.items.length === 0;
  more.disabled = showLoading;
  more.textContent = showLoading && watchHistoryState.items.length > 0 ? '正在加载…' : '加载更多';
  status.textContent = errorMessage
    ? `读取失败：${errorMessage}`
    : (showLoading ? '正在读取观看历史…' : `当前显示 ${watchHistoryState.items.length} 条记录`);
  watchHistoryRenderNotice();
  watchHistoryRefreshOpenDetails();
}

function watchHistoryFilters(reset = false) {
  const filters = { limit: WATCH_HISTORY_PAGE_SIZE };
  if (watchHistoryState.siteId !== 'all') filters.site_id = watchHistoryState.siteId;
  if (watchHistoryState.mediaType !== 'all') filters.media_type = watchHistoryState.mediaType;
  if (watchHistoryState.selectedUser) filters.user_name = watchHistoryState.selectedUser;
  const fromMS = watchHistoryRangeStart(watchHistoryState.range);
  if (fromMS > 0) filters.from_ms = Math.trunc(fromMS);
  if (!reset && watchHistoryState.nextCursor) filters.cursor = watchHistoryState.nextCursor;
  return filters;
}

function watchHistoryLiveFilters() {
  const filters = {};
  if (watchHistoryState.siteId !== 'all') filters.site_id = watchHistoryState.siteId;
  if (watchHistoryState.mediaType !== 'all') filters.media_type = watchHistoryState.mediaType;
  if (watchHistoryState.selectedUser) filters.user_name = watchHistoryState.selectedUser;
  return filters;
}

function watchHistoryStatsFilters() {
  const filters = { period: watchHistoryState.statsPeriod || 'all' };
  if (watchHistoryState.siteId !== 'all') filters.site_id = watchHistoryState.siteId;
  if (watchHistoryState.query) filters.q = watchHistoryState.query;
  return filters;
}

function scheduleWatchHistoryRefresh() {
  if (watchHistoryRefreshTimer && typeof clearTimeout === 'function') clearTimeout(watchHistoryRefreshTimer);
  watchHistoryRefreshTimer = 0;
  if (typeof setTimeout !== 'function') return;
  if (typeof Router === 'undefined' || Router.current !== 'watch-history') return;
  if (typeof meridianIsPageHidden === 'function' && meridianIsPageHidden()) return;
  const delay = typeof meridianBackoffDelay === 'function'
    ? meridianBackoffDelay(WATCH_HISTORY_REFRESH_INTERVAL_MS, watchHistoryConsecutiveFailures, 30000)
    : WATCH_HISTORY_REFRESH_INTERVAL_MS;
  watchHistoryRefreshTimer = setTimeout(() => {
    watchHistoryRefreshTimer = 0;
    if (typeof Router === 'undefined' || Router.current !== 'watch-history') return;
    if (typeof meridianIsPageHidden === 'function' && meridianIsPageHidden()) return;
    if (typeof meridianPollingPaused === 'function' && meridianPollingPaused()) {
      if (watchHistoryDetailItemID && watchHistoryDetailSource === 'live') void pollWatchHistoryLiveDetail();
      return;
    }
    if (watchHistoryState.loading) {
      scheduleWatchHistoryRefresh();
      return;
    }
    loadWatchHistory(true, { background: true });
  }, delay);
}

async function pollWatchHistoryLiveDetail() {
  const id = watchHistoryDetailItemID;
  const generation = watchHistoryLoadGeneration;
  const current = () => generation === watchHistoryLoadGeneration && Router.current === 'watch-history'
    && watchHistoryDetailItemID === id && watchHistoryDetailSource === 'live';
  const find = response => watchHistoryNormalizeItems(response).find(item => String(item.id) === id);
  const opts = { priority: 'low' };
  try {
    const live = await API.getActiveWatchHistory(watchHistoryLiveFilters(), opts);
    if (!live || !current()) return;
    let item = find(live);
    if (!item) {
      const history = await API.getWatchHistory(watchHistoryFilters(true), opts);
      if (!history || !current()) return;
      item = find(history);
      if (!item) return;
      watchHistoryDetailSource = 'history';
    }
    const content = document.getElementById('watch-history-detail-content');
    const markup = watchHistoryDetailsHTML(item);
    if (content && markup !== watchHistoryDetailMarkup) {
      watchHistoryDetailMarkup = markup;
      watchHistoryReplaceDetailContent(content, markup);
    }
  } catch (_) {
    // Keep the last detail snapshot and retry without replacing the list.
  } finally {
    if (current()) scheduleWatchHistoryRefresh();
  }
}

async function loadWatchHistory(reset, options = {}) {
  if (typeof Router !== 'undefined' && Router.current !== 'watch-history') return;
  const page = document.getElementById('page-watch-history');
  if (!page) return;
  const background = options && options.background === true;
  const paused = () => background && typeof meridianPollingPaused === 'function' && meridianPollingPaused();
  if (paused()) return;
  if (!background) watchHistoryConsecutiveFailures = 0;
	const preserveLoadedPages = !!(background && reset && watchHistoryState.items.length > WATCH_HISTORY_PAGE_SIZE);
	const previousItems = preserveLoadedPages ? watchHistoryState.items.slice() : [];
	const previousCursor = preserveLoadedPages ? watchHistoryState.nextCursor : '';
	const previousHasMore = preserveLoadedPages ? watchHistoryState.hasMore : false;
  if (background && watchHistoryState.loading) {
    scheduleWatchHistoryRefresh();
    return;
  }
  const generation = ++watchHistoryLoadGeneration;
  if (reset && !background) {
    watchHistoryState.items = [];
    watchHistoryState.liveItems = [];
    watchHistoryState.nextCursor = '';
    watchHistoryState.hasMore = false;
  } else if (reset) {
    // Keep visible cards and pagination during a timer refresh. The request is
    // still forced to the first page; loaded later pages are merged back after
    // the response so an open detail card never disappears just because the
    // timer ticked.
  }
  watchHistoryState.loading = true;
  watchHistoryRenderItems(undefined, { background });

  try {
    const nowMS = Date.now();
    const fetchOpts = background ? { priority: 'low' } : undefined;
    const auxSitesFresh = background && watchHistorySitesCache.length > 0 && !watchHistoryState.sitesLoadError && (nowMS - watchHistorySitesFetchedAtMS) < WATCH_HISTORY_AUX_REFRESH_MS;
    const auxTMDBFresh = background && watchHistoryState.tmdbConfigured !== null && !watchHistoryState.tmdbLoadError && (nowMS - watchHistoryTMDBFetchedAtMS) < WATCH_HISTORY_AUX_REFRESH_MS;
    const siteRequest = (reset || watchHistorySitesCache.length === 0) && !auxSitesFresh
      ? API.listSites(fetchOpts)
        .then(value => ({ sites: watchHistoryNormalizeSites(value), error: '', fetched: true }))
        .catch(error => ({ sites: watchHistorySitesCache, error: watchHistoryAuxiliaryError(error, '请求失败'), fetched: false }))
      : Promise.resolve({ sites: watchHistorySitesCache, error: watchHistoryState.sitesLoadError, fetched: false });
    const tmdbRequest = (reset || watchHistoryState.tmdbConfigured === null) && !auxTMDBFresh
      ? API.getTMDBSettings(fetchOpts)
        .then(settings => ({ ...watchHistoryTMDBAvailability(settings), error: '', fetched: true }))
        .catch(error => ({
          available: watchHistoryState.tmdbConfigured,
          invalid: watchHistoryState.tmdbInvalid,
          error: watchHistoryAuxiliaryError(error, '请求失败'),
          fetched: false,
        }))
      : Promise.resolve({
        available: watchHistoryState.tmdbConfigured,
        invalid: watchHistoryState.tmdbInvalid,
        error: watchHistoryState.tmdbLoadError,
        fetched: false,
      });
    const liveRequest = API.getActiveWatchHistory(watchHistoryLiveFilters(), fetchOpts)
      .then(response => ({ response, error: '' }))
      .catch(error => ({ response: null, error: watchHistoryAuxiliaryError(error, '请求失败') }));
    const statsRequest = typeof API.getWatchHistoryStats === 'function'
      ? API.getWatchHistoryStats(watchHistoryStatsFilters(), fetchOpts)
        .then(response => ({ response, error: '' }))
        .catch(error => ({ response: null, error: watchHistoryAuxiliaryError(error, '请求失败') }))
      : Promise.resolve({ response: null, error: '' });
    const bansRequest = typeof API.listWatchBans === 'function'
      ? API.listWatchBans(fetchOpts)
        .then(response => ({
          items: Array.isArray(response && response.items) ? response.items : [],
          candidates: response && response.candidates ? response.candidates : watchHistoryState.banCandidates,
          error: '',
        }))
        .catch(error => ({ items: watchHistoryState.bans, candidates: watchHistoryState.banCandidates, error: watchHistoryAuxiliaryError(error, '请求失败') }))
      : Promise.resolve({ items: watchHistoryState.bans, candidates: watchHistoryState.banCandidates, error: '' });
    const [siteResult, response, tmdbResult, liveResult, statsResult, bansResult] = await Promise.all([
      siteRequest,
      API.getWatchHistory(watchHistoryFilters(reset), fetchOpts),
      tmdbRequest,
      liveRequest,
      statsRequest,
      bansRequest,
    ]);
    if (generation !== watchHistoryLoadGeneration || Router.current !== 'watch-history' || !page.isConnected || !response) return;
    if (paused()) {
      scheduleWatchHistoryRefresh();
      return;
    }
    watchHistoryConsecutiveFailures = 0;
    if (siteResult.fetched && !siteResult.error) watchHistorySitesFetchedAtMS = Date.now();
    if (tmdbResult.fetched && !tmdbResult.error) watchHistoryTMDBFetchedAtMS = Date.now();
    // siteResult.sites is already normalized by the request promise. A second
    // pass would look for watch_history_enabled on the normalized {enabled}
    // shape and incorrectly turn every site off.
    watchHistorySitesCache = Array.isArray(siteResult.sites) ? siteResult.sites : [];
    watchHistoryState.sitesLoadError = siteResult.error;
    if (!siteResult.error && watchHistoryState.siteId !== 'all' && !watchHistorySitesCache.some(site => site.id === watchHistoryState.siteId)) {
      watchHistoryState.siteId = 'all';
      watchHistoryRenderSiteOptions();
      watchHistoryState.loading = false;
      void loadWatchHistory(true);
      return;
    }
    watchHistoryRenderSiteOptions();

    const incoming = watchHistoryNormalizeItems(response);
    if (reset) watchHistoryState.items = preserveLoadedPages
      ? watchHistoryMergeBackgroundPage(previousItems, incoming)
      : incoming;
    else {
      const existing = new Set(watchHistoryState.items.map(item => String(item && item.id || '')));
      watchHistoryState.items = watchHistoryState.items.concat(incoming.filter(item => {
        const id = String(item && item.id || '');
        return !id || !existing.has(id);
      }));
    }
    watchHistoryState.nextCursor = preserveLoadedPages
      ? previousCursor
      : String((response && response.next_cursor) || '');
    watchHistoryState.hasMore = preserveLoadedPages
      ? previousHasMore
      : !!(response && (response.has_more || response.next_cursor));
    if (typeof tmdbResult.available === 'boolean') watchHistoryState.tmdbConfigured = tmdbResult.available;
    watchHistoryState.tmdbInvalid = tmdbResult.invalid === true;
    watchHistoryState.tmdbLoadError = tmdbResult.error;
    watchHistoryState.liveLoadError = liveResult.error;
    if (liveResult.response) watchHistoryState.liveItems = watchHistoryNormalizeItems(liveResult.response).filter(watchHistoryItemIsActive);
    if (statsResult.response) watchHistoryState.stats = statsResult.response;
    watchHistoryState.statsLoadError = statsResult.error;
    watchHistoryState.bans = Array.isArray(bansResult.items) ? bansResult.items : [];
    watchHistoryState.banCandidates = bansResult.candidates && typeof bansResult.candidates === 'object'
      ? bansResult.candidates
      : { users: [], backend_hosts: [] };
    watchHistoryState.bansLoadError = bansResult.error;
    watchHistoryState.loading = false;
    watchHistoryRenderLive();
    watchHistoryRenderBans();
    watchHistoryRenderStats();
    watchHistoryRenderItems();
    scheduleWatchHistoryRefresh();
  } catch (error) {
    if (generation !== watchHistoryLoadGeneration || Router.current !== 'watch-history' || !page.isConnected) return;
    if (background) watchHistoryConsecutiveFailures += 1;
    else watchHistoryConsecutiveFailures = 0;
    watchHistoryState.loading = false;
    watchHistoryRenderLive();
    watchHistoryRenderItems(error && error.message ? error.message : '请求失败');
    scheduleWatchHistoryRefresh();
  } finally {
    if (generation === watchHistoryLoadGeneration) {
      watchHistoryState.loading = false;
    }
  }
}

async function clearVisibleWatchHistory() {
  const selected = watchHistorySitesCache.find(site => site.id === watchHistoryState.siteId);
  const scope = watchHistoryState.siteId === 'all' ? '全部站点' : (selected ? selected.name : '当前站点');
  if (!confirm(`确认清空${scope}的观看历史？此操作无法撤销。`)) return;
  const button = document.getElementById('watch-history-clear');
  if (button) button.disabled = true;
  try {
    const result = await API.clearWatchHistory(watchHistoryState.siteId === 'all' ? '' : watchHistoryState.siteId);
    if (!result) return;
    if (Router.current !== 'watch-history') return;
    Toast.success(`${scope}的观看历史已清空`);
    await loadWatchHistory(true);
  } catch (error) {
    if (Router.current === 'watch-history') {
      Toast.error(error.message || '清空观看历史失败');
    }
  } finally {
    if (button && button.isConnected) button.disabled = false;
  }
}

function stopWatchHistoryRefresh() {
  if (watchHistoryRefreshTimer) clearTimeout(watchHistoryRefreshTimer);
  watchHistoryRefreshTimer = 0;
  if (watchHistoryVisibilityUnsub) {
    watchHistoryVisibilityUnsub();
    watchHistoryVisibilityUnsub = null;
  }
  watchHistoryConsecutiveFailures = 0;
  if (watchHistorySearchDebounceTimer) clearTimeout(watchHistorySearchDebounceTimer);
  watchHistorySearchDebounceTimer = 0;
  watchHistoryLoadGeneration += 1;
  watchHistoryState.loading = false;
  watchHistoryRenderedItemsSignature = '';
  watchHistoryRenderedLiveSignature = '';
  watchHistoryRenderedStatsSignature = '';
  watchHistoryRenderedBansSignature = '';
  watchHistoryCancelLongPress();
  watchHistoryLongPressTriggered = false;
  watchHistoryDetailPreviousFocus = null;
  watchHistoryImagePreviousFocus = null;
  watchHistoryBanModalPreviousFocus = null;
  watchHistoryCloseBanModal();
  watchHistoryCloseDetails();
  watchHistoryCloseImageViewer();
  if (watchHistoryKeydownHandler && typeof document !== 'undefined' && document.removeEventListener) {
    document.removeEventListener('keydown', watchHistoryKeydownHandler);
  }
  watchHistoryKeydownHandler = null;
}

function watchHistorySetTab(tab) {
  const next = tab === 'stats' || tab === 'bans' ? tab : 'history';
  watchHistoryState.activeTab = next;
  const nav = document.getElementById('watch-history-workspace-nav');
  if (nav) {
    nav.querySelectorAll('[data-history-tab]').forEach(btn => {
      const active = btn.dataset.historyTab === next;
      btn.setAttribute('aria-selected', active ? 'true' : 'false');
      btn.classList.toggle('is-active', active);
    });
  }
  ['history', 'stats', 'bans'].forEach(key => {
    const panel = document.getElementById(`watch-history-panel-${key}`);
    if (panel) panel.hidden = key !== next;
  });
}

function renderWatchHistory() {
  const page = document.getElementById('page-watch-history');
  if (!page) return;
  stopWatchHistoryRefresh();
  watchHistoryState.query = '';
  watchHistoryState.items = [];
  watchHistoryState.liveItems = [];
  watchHistoryState.nextCursor = '';
  watchHistoryState.hasMore = false;
  watchHistoryState.tmdbConfigured = null;
  watchHistoryState.tmdbInvalid = false;
  watchHistoryState.sitesLoadError = '';
  watchHistoryState.tmdbLoadError = '';
  watchHistoryState.liveLoadError = '';
  watchHistoryState.statsLoadError = '';
  watchHistoryState.bansLoadError = '';
  watchHistoryRenderedItemsSignature = '';
  watchHistoryRenderedLiveSignature = '';
  watchHistoryRenderedStatsSignature = '';
  watchHistoryRenderedBansSignature = '';
  page.innerHTML = `<div class="console-page history-console watch-history-page">
    <header class="console-heading">
      <div><p class="console-eyebrow">Meridian / playback</p><h1>观看历史</h1><p class="console-lead">查看实时播放动态、历史记录、账号观看统计与观看封禁管控。</p></div>
      <div class="console-heading-actions"><span class="console-status is-online">${WATCH_HISTORY_REFRESH_INTERVAL_MS / 1000} 秒自动刷新</span><button type="button" class="console-button" id="watch-history-refresh">刷新</button></div>
    </header>
    <nav class="history-workspace-nav" id="watch-history-workspace-nav" role="tablist" aria-label="观看历史视图切换">
      <button type="button" role="tab" class="history-workspace-tab is-active" id="watch-history-tab-history" data-history-tab="history" aria-controls="watch-history-panel-history" aria-selected="true">
        <span>播放记录</span><b class="history-tab-badge is-live" id="watch-history-tab-live-badge" hidden>0 在看</b>
      </button>
      <button type="button" role="tab" class="history-workspace-tab" id="watch-history-tab-stats" data-history-tab="stats" aria-controls="watch-history-panel-stats" aria-selected="false">
        <span>账号统计</span><b class="history-tab-badge" id="watch-history-tab-stats-badge" hidden>0</b>
      </button>
      <button type="button" role="tab" class="history-workspace-tab" id="watch-history-tab-bans" data-history-tab="bans" aria-controls="watch-history-panel-bans" aria-selected="false">
        <span>封禁管理</span><b class="history-tab-badge is-danger" id="watch-history-tab-bans-badge" hidden>0</b>
      </button>
    </nav>
    <div class="watch-history-notice history-notice" id="watch-history-notice" role="status" aria-live="polite" aria-atomic="true" hidden></div>
    <div class="history-tab-panel" id="watch-history-panel-history" role="tabpanel" aria-labelledby="watch-history-tab-history">
      <section class="console-panel history-live-panel" id="watch-history-live-section" aria-labelledby="watch-history-live-title" hidden>
        <header class="console-panel-heading"><div><h2 id="watch-history-live-title"><i class="history-live-pulse" aria-hidden="true"></i>正在观看 <b class="history-count" id="watch-history-live-count">0</b></h2><p id="watch-history-live-description">正在读取播放会话…</p></div><span class="console-status is-online">实时同步</span></header>
        <div class="watch-history-live-grid history-record-list" id="watch-history-live-grid" aria-label="正在观看列表"></div>
      </section>
      <section class="console-panel history-library" aria-labelledby="watch-history-library-title">
        <header class="console-panel-heading"><div><h2 id="watch-history-library-title">观看记录</h2><p id="watch-history-status" role="status" aria-live="polite">正在读取观看历史…</p></div><button type="button" class="console-button history-clear-button" id="watch-history-clear">清空记录</button></header>
        <div class="history-filter-toolbar watch-history-toolbar" aria-label="观看历史筛选">
          <div class="watch-history-filters">
            <label><span>站点</span><select class="form-select" id="watch-history-site">${watchHistorySiteOptionsHTML()}</select></label>
            <label><span>媒体类型</span><select class="form-select" id="watch-history-type"><option value="all">全部类型</option><option value="movie">电影</option><option value="episode">剧集</option><option value="series">剧集合集</option></select></label>
            <label><span>时间</span><select class="form-select" id="watch-history-range"><option value="all">全部时间</option><option value="today">今天</option><option value="7d">最近 7 天</option><option value="30d">最近 30 天</option></select></label>
          </div>
          <div class="history-active-filter-row" id="watch-history-active-filter-row" hidden>
            <div class="history-active-user-chip" id="watch-history-active-user-chip" hidden></div>
          </div>
        </div>
        <div class="watch-history-grid history-record-list" id="watch-history-grid" aria-label="观看历史列表" aria-busy="true"></div>
        <div class="watch-history-more-wrap"><button type="button" class="console-button" id="watch-history-more" hidden>加载更多</button></div>
      </section>
    </div>
    <div class="history-tab-panel" id="watch-history-panel-stats" role="tabpanel" aria-labelledby="watch-history-tab-stats" hidden>
      <section class="console-panel history-stats-panel" id="watch-history-stats-section" aria-labelledby="watch-history-stats-title">
        <header class="console-panel-heading history-stats-heading">
          <div><h2 id="watch-history-stats-title">账号观看统计</h2><p>按日 / 周 / 月 / 全量统计各账号播放次数、真实观看时长与后端分布。</p></div>
          <div class="history-stats-controls">
            <label class="history-search-field" for="watch-history-account-search">
              <svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/></svg>
              <input type="search" id="watch-history-account-search" placeholder="搜索账号、后端域名或影片…" autocomplete="off" spellcheck="false" value="${esc(watchHistoryState.query || '')}">
            </label>
            <div class="history-period-tabs" role="tablist" aria-label="统计周期">
              <button type="button" role="tab" class="history-period-tab" data-stats-period="day" aria-selected="false">日</button>
              <button type="button" role="tab" class="history-period-tab" data-stats-period="week" aria-selected="false">周</button>
              <button type="button" role="tab" class="history-period-tab" data-stats-period="month" aria-selected="false">月</button>
              <button type="button" role="tab" class="history-period-tab" data-stats-period="all" aria-selected="true">全量</button>
            </div>
          </div>
        </header>
        <div class="history-stats-kpi-bar" id="watch-history-stats-summary" aria-label="观看统计摘要"></div>
        <div class="history-panel-body" id="watch-history-stats-body"></div>
      </section>
    </div>
    <div class="history-tab-panel" id="watch-history-panel-bans" role="tabpanel" aria-labelledby="watch-history-tab-bans" hidden>
      <section class="console-panel history-bans-panel" id="watch-history-bans-section" aria-labelledby="watch-history-bans-title">
        <header class="console-panel-heading">
          <div><h2 id="watch-history-bans-title">观看封禁 <b class="history-count" id="watch-history-bans-count" role="status" aria-atomic="true">0</b></h2><p>按“用户名 + 后端域名”维度阻断播放，并自动关联封禁对应设备 ID 与会话 Token。</p></div>
          <button type="button" class="console-button history-add-ban-btn" id="watch-history-bans-add">+ 添加封禁</button>
        </header>
        <div class="history-panel-body" id="watch-history-bans-body"></div>
      </section>
    </div>
    <div class="watch-history-detail-modal" id="watch-history-detail-modal" hidden>
      <div class="watch-history-detail-backdrop" data-watch-history-close></div>
      <div class="watch-history-detail-dialog" role="dialog" aria-modal="true" aria-labelledby="watch-history-detail-title" tabindex="-1">
        <button type="button" class="watch-history-detail-close" data-watch-history-close aria-label="关闭详情">×</button><div id="watch-history-detail-content"></div>
      </div>
    </div>
    <div class="watch-history-detail-modal watch-ban-modal" id="watch-history-ban-modal" hidden>
      <div class="watch-history-detail-backdrop" data-watch-ban-close></div>
      <div class="watch-history-detail-dialog watch-ban-dialog" role="dialog" aria-modal="true" aria-labelledby="watch-ban-dialog-title" tabindex="-1">
        <header class="watch-ban-dialog-header">
          <h2 id="watch-ban-dialog-title">添加观看封禁</h2>
          <button type="button" class="watch-history-detail-close" data-watch-ban-close aria-label="关闭封禁弹窗">×</button>
        </header>
        <form class="watch-ban-form" id="watch-ban-form">
          <div class="watch-ban-field">
            <label for="watch-ban-username">用户名 <b>*</b></label>
            <div class="watch-ban-combobox" data-combobox="user">
              <input type="text" id="watch-ban-username" maxlength="128" placeholder="选择已有账号，或直接输入用户名" required autocomplete="off" role="combobox" aria-autocomplete="list" aria-expanded="false" aria-controls="watch-ban-username-menu">
              <button type="button" class="watch-ban-combo-toggle" id="watch-ban-username-toggle" aria-label="展开已有账号列表" tabindex="-1"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m6 9 6 6 6-6"/></svg></button>
              <div class="watch-ban-combo-menu" id="watch-ban-username-menu" role="listbox" hidden></div>
            </div>
          </div>
          <div class="watch-ban-field">
            <label for="watch-ban-host">后端域名 <b>*</b></label>
            <div class="watch-ban-combobox" data-combobox="host">
              <input type="text" id="watch-ban-host" maxlength="255" placeholder="选择已有后端域名，或直接输入域名" required autocomplete="off" role="combobox" aria-autocomplete="list" aria-expanded="false" aria-controls="watch-ban-host-menu">
              <button type="button" class="watch-ban-combo-toggle" id="watch-ban-host-toggle" aria-label="展开已有后端列表" tabindex="-1"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m6 9 6 6 6-6"/></svg></button>
              <div class="watch-ban-combo-menu" id="watch-ban-host-menu" role="listbox" hidden></div>
            </div>
          </div>
          <div class="watch-ban-field">
            <label for="watch-ban-reason">封禁原因（可选）</label>
            <input type="text" id="watch-ban-reason" maxlength="256" placeholder="例如：多设备异常共享" autocomplete="off">
          </div>
          <p class="watch-ban-linked-meta" id="watch-ban-linked-meta"></p>
          <div class="watch-ban-actions">
            <button type="button" class="console-button" id="watch-ban-cancel" data-watch-ban-close>取消</button>
            <button type="submit" class="console-button is-danger" id="watch-ban-submit">确认封禁</button>
          </div>
        </form>
      </div>
    </div>
    <footer class="watch-history-attribution">This product uses the TMDB API but is not endorsed or certified by TMDB. <a href="https://www.themoviedb.org/" target="_blank" rel="noopener noreferrer">了解 TMDB</a></footer>
  </div>`;
  watchHistoryEnsureImageViewer();

  const siteSelect = document.getElementById('watch-history-site');
  const typeSelect = document.getElementById('watch-history-type');
  const rangeSelect = document.getElementById('watch-history-range');
  const searchInput = document.getElementById('watch-history-account-search');
  siteSelect.value = watchHistoryState.siteId;
  typeSelect.value = watchHistoryState.mediaType;
  rangeSelect.value = watchHistoryState.range;
  siteSelect.onchange = () => {
    watchHistoryState.siteId = siteSelect.value;
    loadWatchHistory(true);
  };
  typeSelect.onchange = () => {
    watchHistoryState.mediaType = typeSelect.value;
    loadWatchHistory(true);
  };
  rangeSelect.onchange = () => {
    watchHistoryState.range = rangeSelect.value;
    loadWatchHistory(true);
  };
  if (searchInput) {
    const triggerSearch = () => {
      const next = String(searchInput.value || '').trim();
      if (next === watchHistoryState.query) return;
      watchHistoryState.query = next;
      loadWatchHistory(true);
    };
    searchInput.addEventListener('input', () => {
      if (watchHistorySearchDebounceTimer) clearTimeout(watchHistorySearchDebounceTimer);
      watchHistorySearchDebounceTimer = setTimeout(() => {
        watchHistorySearchDebounceTimer = 0;
        triggerSearch();
      }, 250);
    });
    searchInput.addEventListener('keydown', event => {
      if (event.key === 'Enter') {
        event.preventDefault();
        if (watchHistorySearchDebounceTimer) clearTimeout(watchHistorySearchDebounceTimer);
        watchHistorySearchDebounceTimer = 0;
        triggerSearch();
      }
    });
  }
  const workspaceNav = document.getElementById('watch-history-workspace-nav');
  if (workspaceNav) {
    workspaceNav.querySelectorAll('[data-history-tab]').forEach(btn => {
      btn.addEventListener('click', () => watchHistorySetTab(btn.dataset.historyTab || 'history'));
    });
  }
  watchHistorySetTab(watchHistoryState.activeTab || 'history');
  const statsSection = document.getElementById('watch-history-stats-section');
  if (statsSection) {
    statsSection.querySelectorAll('[data-stats-period]').forEach(tab => {
      tab.addEventListener('click', () => {
        const period = tab.dataset.statsPeriod || 'all';
        if (period === watchHistoryState.statsPeriod) return;
        watchHistoryState.statsPeriod = period;
        watchHistoryRenderStats();
        loadWatchHistory(true);
      });
    });
  }
  const openManualBan = () => watchHistoryOpenBanModal({});
  const sectionAddBan = document.getElementById('watch-history-bans-add');
  if (sectionAddBan) sectionAddBan.onclick = openManualBan;
  const banForm = document.getElementById('watch-ban-form');
  if (banForm) banForm.addEventListener('submit', watchHistorySubmitBanForm);
  const banUserInput = document.getElementById('watch-ban-username');
  const banHostInput = document.getElementById('watch-ban-host');
  const banUserToggle = document.getElementById('watch-ban-username-toggle');
  const banHostToggle = document.getElementById('watch-ban-host-toggle');
  const bindCombo = (kind, input, toggle) => {
    if (!input) return;
    input.addEventListener('focus', () => watchHistoryOpenBanCombo(kind, true));
    input.addEventListener('click', () => watchHistoryOpenBanCombo(kind, true));
    input.addEventListener('input', () => watchHistoryOpenBanCombo(kind, false));
    input.addEventListener('blur', () => {
      setTimeout(() => {
        const menu = document.getElementById(kind === 'user' ? 'watch-ban-username-menu' : 'watch-ban-host-menu');
        if (menu) menu.hidden = true;
        input.setAttribute('aria-expanded', 'false');
      }, 120);
    });
    if (toggle) {
      toggle.addEventListener('mousedown', event => {
        event.preventDefault();
        const menu = document.getElementById(kind === 'user' ? 'watch-ban-username-menu' : 'watch-ban-host-menu');
        if (menu && !menu.hidden) {
          watchHistoryCloseBanCombos();
        } else {
          input.focus();
          watchHistoryOpenBanCombo(kind, true);
        }
      });
    }
  };
  bindCombo('user', banUserInput, banUserToggle);
  bindCombo('host', banHostInput, banHostToggle);
  document.querySelectorAll('[data-watch-ban-close]').forEach(element => {
    element.addEventListener('click', watchHistoryCloseBanModal);
  });
  watchHistoryRenderActiveUserChip();
  document.getElementById('watch-history-refresh').onclick = () => loadWatchHistory(true);
  document.getElementById('watch-history-clear').onclick = clearVisibleWatchHistory;
  document.getElementById('watch-history-more').onclick = () => loadWatchHistory(false);
  document.querySelectorAll('[data-watch-history-close]').forEach(element => {
    element.addEventListener('click', watchHistoryCloseDetails);
  });
  watchHistoryKeydownHandler = event => {
    if (event.key === 'Escape') {
      if (watchHistoryHasOpenBanCombo()) {
        watchHistoryCloseBanCombos();
        return;
      }
      if (watchHistoryCloseBanModal()) return;
      if (!watchHistoryCloseImageViewer()) watchHistoryCloseDetails();
    }
    watchHistoryTrapDialogFocus(event);
  };
  if (typeof document.addEventListener === 'function') document.addEventListener('keydown', watchHistoryKeydownHandler);
  if (watchHistoryVisibilityUnsub) watchHistoryVisibilityUnsub();
  watchHistoryVisibilityUnsub = typeof meridianOnPollingResume === 'function'
    ? meridianOnPollingResume(() => {
      if (Router.current !== 'watch-history') return;
      watchHistoryConsecutiveFailures = 0;
      if (!watchHistoryState.loading) loadWatchHistory(true, { background: true });
    }, { resumeDetail: () => {
      if (Router.current === 'watch-history' && watchHistoryDetailItemID && watchHistoryDetailSource === 'live') scheduleWatchHistoryRefresh();
    } })
    : null;
  loadWatchHistory(true);
}
