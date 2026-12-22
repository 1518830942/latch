// Latch 内置原生 JS 插件：B 站音乐搜索 + 迷你悬浮播放器（纯 Goja 沙箱 + 纯 Go 音频流引擎）
(function () {
  var MIXIN_KEY_ENC_TAB = [
    46, 47, 18, 2, 53, 8, 23, 32, 15, 50, 10, 31, 58, 3, 45, 35,
    27, 43, 5, 49, 33, 9, 42, 19, 29, 28, 14, 39, 12, 38, 41, 13,
    37, 48, 7, 16, 24, 55, 40, 61, 26, 17, 0, 1, 60, 51, 30, 4,
    22, 25, 54, 21, 56, 59, 6, 63, 57, 62, 11, 36, 20, 34, 44, 52
  ];
  var FLOAT_ID = 'bili-music-mini';
  var HISTORY_KEY = 'search_history_v1';
  var PLAYER_KEY = 'player_queue_v2';
  var CMD_PREFIX_RE = /^(?:b站音乐|b站|音乐|听歌|bili|music|bz)(?:$|\s+)/i;
  var BVID_TOKEN_RE = /(?:^|[^0-9A-Za-z])(BV1[0-9A-Za-z]{9})(?:$|[^0-9A-Za-z])/;
  var BILI_HEADERS = {
    'Referer': 'https://www.bilibili.com/',
    'Origin': 'https://www.bilibili.com',
    'User-Agent': 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36'
  };

  var wbiCache = { mixinKey: '', cookie: '', expiresAt: 0 };
  var currentQuery = '';
  var statusText = '输入歌名、歌手或 BV 号搜索 B 站音乐';
  var tracks = [];
  var history = [];

  function loadHistory() {
    try {
      var raw = utools.dbStorage.getItem(HISTORY_KEY);
      if (raw) {
        var arr = JSON.parse(raw);
        if (Array.isArray(arr)) {
          history = arr.slice(0, 8);
          return;
        }
      }
    } catch (e) {}
    history = [];
  }

  function saveHistory(kw) {
    var clean = String(kw || '').trim();
    if (!clean) return;
    var next = [clean];
    for (var i = 0; i < history.length; i++) {
      if (history[i] !== clean && next.length < 8) {
        next.push(history[i]);
      }
    }
    history = next;
    utools.dbStorage.setItem(HISTORY_KEY, JSON.stringify(history));
  }

  // 仅持久化纯元数据（绝不写死当次随机回环端口与 Token，确保重启 App 后队列 100% 有效）
  function sanitizeTrackForPersist(tr) {
    if (!tr || !tr.bvid) return null;
    return {
      bvid: String(tr.bvid),
      cid: Number(tr.cid || 0),
      title: String(tr.title || ''),
      author: String(tr.author || ''),
      duration: String(tr.duration || ''),
      play: Number(tr.play || 0),
      pic: String(tr.pic || '')
    };
  }

  function hydrateTrack(tr) {
    var base = sanitizeTrackForPersist(tr);
    if (!base) return null;
    base.coverUrl = base.pic ? utools.biliCoverUrl(base.pic) : '';
    base.audioUrl = utools.biliAudioUrl(base.bvid, base.cid);
    return base;
  }

  function persistQueueState(queue, index) {
    var cleanQueue = [];
    if (Array.isArray(queue)) {
      for (var i = 0; i < queue.length; i++) {
        var item = sanitizeTrackForPersist(queue[i]);
        if (item) cleanQueue.push(item);
      }
    }
    utools.dbStorage.setItem(PLAYER_KEY, JSON.stringify({
      queue: cleanQueue,
      index: cleanQueue.length > 0 ? Math.max(0, Math.min(Number(index || 0), cleanQueue.length - 1)) : -1
    }));
  }

  function restorePersistedPlayerState() {
    var st = utools.music.getState();
    if (st && Array.isArray(st.queue) && st.queue.length > 0) {
      return st;
    }
    try {
      var raw = utools.dbStorage.getItem(PLAYER_KEY);
      if (raw) {
        var parsed = JSON.parse(raw);
        if (parsed && Array.isArray(parsed.queue) && parsed.queue.length > 0) {
          var hydrated = [];
          for (var i = 0; i < parsed.queue.length; i++) {
            var h = hydrateTrack(parsed.queue[i]);
            if (h) hydrated.push(h);
          }
          if (hydrated.length > 0) {
            var idx = Math.max(0, Math.min(Number(parsed.index || 0), hydrated.length - 1));
            var next = { queue: hydrated, index: idx, playing: false };
            utools.music.sync(next);
            return next;
          }
        }
      }
    } catch (e) {}
    return { queue: [], index: -1, playing: false };
  }

  function stripTags(html) {
    return String(html || '')
      .replace(/<[^>]+>/g, '')
      .replace(/&amp;/g, '&')
      .replace(/&lt;/g, '<')
      .replace(/&gt;/g, '>')
      .replace(/&quot;/g, '"')
      .replace(/&#39;/g, "'")
      .trim();
  }

  function formatPlay(n) {
    var v = Number(n || 0);
    if (v >= 10000) return (v / 10000).toFixed(1) + '万次播放';
    if (v > 0) return v + '次播放';
    return '';
  }

  function formatSeconds(sec) {
    var total = Math.max(0, Math.floor(Number(sec || 0)));
    var m = Math.floor(total / 60);
    var s = total % 60;
    return m + ':' + (s < 10 ? '0' + s : '' + s);
  }

  function normalizePic(pic) {
    var p = String(pic || '').trim();
    if (!p) return '';
    if (p.indexOf('//') === 0) return 'https:' + p;
    if (p.indexOf('http://') === 0) return 'https://' + p.slice(7);
    return p;
  }

  function encodeWbiPart(str) {
    return encodeURIComponent(String(str)).replace(/[!'()*]/g, function (c) {
      return '%' + c.charCodeAt(0).toString(16).toUpperCase();
    });
  }

  function getMixinKey(orig) {
    var out = '';
    for (var i = 0; i < MIXIN_KEY_ENC_TAB.length; i++) {
      var idx = MIXIN_KEY_ENC_TAB[i];
      if (idx < orig.length) out += orig.charAt(idx);
    }
    return out.slice(0, 32);
  }

  function extractKeyFromUrl(u) {
    if (!u) return '';
    var slash = u.lastIndexOf('/');
    var name = slash >= 0 ? u.slice(slash + 1) : u;
    var dot = name.indexOf('.');
    return dot >= 0 ? name.slice(0, dot) : name;
  }

  function ensureWbiSession(forceRefresh) {
    var now = Date.now();
    if (!forceRefresh && wbiCache.mixinKey && wbiCache.expiresAt > now) {
      return wbiCache;
    }

    var buvid3 = '';
    var buvid4 = '';
    try {
      var spiResp = utools.httpRequest({
        url: 'https://api.bilibili.com/x/frontend/finger/spi',
        headers: BILI_HEADERS,
        directCN: true
      });
      var spiData = JSON.parse(spiResp.body);
      if (spiData && spiData.data) {
        buvid3 = spiData.data.b_3 || '';
        buvid4 = spiData.data.b_4 || '';
      }
    } catch (e) {}

    var cookieParts = [];
    if (buvid3) cookieParts.push('buvid3=' + buvid3);
    if (buvid4) cookieParts.push('buvid4=' + buvid4);
    var cookie = cookieParts.join('; ');

    var navHeaders = {
      'Referer': BILI_HEADERS['Referer'],
      'Origin': BILI_HEADERS['Origin'],
      'User-Agent': BILI_HEADERS['User-Agent']
    };
    if (cookie) navHeaders['Cookie'] = cookie;

    var navResp = utools.httpRequest({
      url: 'https://api.bilibili.com/x/web-interface/nav',
      headers: navHeaders,
      directCN: true
    });
    var navJson = JSON.parse(navResp.body);
    var wbiImg = navJson && navJson.data && navJson.data.wbi_img ? navJson.data.wbi_img : {};
    var imgKey = extractKeyFromUrl(wbiImg.img_url);
    var subKey = extractKeyFromUrl(wbiImg.sub_url);
    if (!imgKey || !subKey) {
      throw new Error('未能获取 B 站搜索签名参数，请稍后重试');
    }

    wbiCache = {
      mixinKey: getMixinKey(imgKey + subKey),
      cookie: cookie,
      expiresAt: now + 20 * 60 * 1000
    };
    return wbiCache;
  }

  function signWbiParams(params, mixinKey) {
    var keys = Object.keys(params).sort();
    var pairs = [];
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      var v = String(params[k]).replace(/[!'()*]/g, '');
      pairs.push(encodeWbiPart(k) + '=' + encodeWbiPart(v));
    }
    var query = pairs.join('&');
    var wRid = utools.md5(query + mixinKey);
    return query + '&w_rid=' + wRid;
  }

  function searchByBVID(bvid) {
    var resp = utools.httpRequest({
      url: 'https://api.bilibili.com/x/web-interface/view?bvid=' + encodeURIComponent(bvid),
      headers: BILI_HEADERS,
      directCN: true
    });
    var data = JSON.parse(resp.body);
    if (!data || data.code !== 0 || !data.data) {
      throw new Error((data && data.message) || '未找到该 BV 视频');
    }
    var v = data.data;
    var pic = normalizePic(v.pic);
    return [hydrateTrack({
      bvid: v.bvid || bvid,
      cid: Number(v.cid || 0),
      title: stripTags(v.title),
      author: (v.owner && v.owner.name) || 'B 站 UP 主',
      duration: formatSeconds(v.duration),
      play: Number((v.stat && v.stat.view) || 0),
      pic: pic
    })];
  }

  function requestWbiSearch(clean, forceRefresh) {
    var session = ensureWbiSession(forceRefresh);
    var qs = signWbiParams({
      search_type: 'video',
      keyword: clean,
      order: 'totalrank',
      page: 1,
      page_size: 16,
      wts: Math.floor(Date.now() / 1000)
    }, session.mixinKey);

    var headers = {
      'Referer': BILI_HEADERS['Referer'],
      'Origin': BILI_HEADERS['Origin'],
      'User-Agent': BILI_HEADERS['User-Agent']
    };
    if (session.cookie) headers['Cookie'] = session.cookie;

    var resp = utools.httpRequest({
      url: 'https://api.bilibili.com/x/web-interface/wbi/search/type?' + qs,
      headers: headers,
      directCN: true
    });
    return JSON.parse(resp.body);
  }

  function searchKeyword(kw) {
    var clean = String(kw || '').trim();
    if (!clean) {
      statusText = '请输入歌名、歌手或 BV 号';
      renderView();
      return;
    }
    currentQuery = clean;
    saveHistory(clean);

    try {
      var bvMatch = clean.match(BVID_TOKEN_RE);
      if (bvMatch && bvMatch[1]) {
        tracks = searchByBVID(bvMatch[1]);
        statusText = '已定位视频 ' + bvMatch[1];
        renderView();
        return;
      }

      var parsed = requestWbiSearch(clean, false);
      if (parsed && (parsed.code === -403 || parsed.code === -352 || parsed.code === -412)) {
        parsed = requestWbiSearch(clean, true);
      }
      if (!parsed || parsed.code !== 0 || !parsed.data) {
        throw new Error((parsed && parsed.message) || 'B 站搜索接口返回异常');
      }
      var list = Array.isArray(parsed.data.result) ? parsed.data.result : [];
      var out = [];
      for (var i = 0; i < list.length; i++) {
        var it = list[i];
        if (!it || !it.bvid) continue;
        var h = hydrateTrack({
          bvid: it.bvid,
          cid: 0,
          title: stripTags(it.title),
          author: stripTags(it.author || 'UP 主'),
          duration: String(it.duration || ''),
          play: Number(it.play || 0),
          pic: normalizePic(it.pic)
        });
        if (h) out.push(h);
      }
      tracks = out;
      statusText = out.length > 0 ? ('找到 ' + out.length + ' 条 B 站音乐结果') : '没有搜到相关歌曲，换个关键词试试';
    } catch (err) {
      statusText = '搜索失败：' + (err && err.message ? err.message : String(err));
    }
    renderView();
  }

  function findTrack(bvid) {
    for (var i = 0; i < tracks.length; i++) {
      if (tracks[i].bvid === bvid) return tracks[i];
    }
    var st = utools.music.getState();
    if (st && Array.isArray(st.queue)) {
      for (var j = 0; j < st.queue.length; j++) {
        if (st.queue[j].bvid === bvid) return hydrateTrack(st.queue[j]);
      }
    }
    return null;
  }

  function openMiniFloating() {
    utools.openFloating({
      id: FLOAT_ID,
      kind: 'music',
      title: 'B 站音乐 · 迷你悬浮窗',
      width: 360,
      height: 148,
      alwaysOnTop: true
    });
  }

  function playTrack(track) {
    if (!track) return;
    var fresh = hydrateTrack(track);
    if (!fresh) return;
    var st = restorePersistedPlayerState();
    var queue = Array.isArray(st.queue) ? st.queue.slice() : [];
    var idx = -1;
    for (var i = 0; i < queue.length; i++) {
      if (queue[i].bvid === fresh.bvid) {
        idx = i;
        break;
      }
    }
    if (idx < 0) {
      queue.unshift(fresh);
      idx = 0;
    } else {
      queue[idx] = fresh;
    }
    persistQueueState(queue, idx);
    utools.music.play({ queue: queue, index: idx, playing: true });
    openMiniFloating();
    statusText = '正在播放：' + fresh.title;
    renderView();
  }

  function enqueueTrack(track) {
    if (!track) return;
    var fresh = hydrateTrack(track);
    if (!fresh) return;
    var st = restorePersistedPlayerState();
    var queue = Array.isArray(st.queue) ? st.queue.slice() : [];
    var exists = false;
    for (var i = 0; i < queue.length; i++) {
      if (queue[i].bvid === fresh.bvid) {
        exists = true;
        break;
      }
    }
    if (!exists) {
      queue.push(fresh);
    }
    var idx = Number(st.index);
    if (!(idx >= 0 && idx < queue.length)) idx = queue.length > 0 ? 0 : -1;
    persistQueueState(queue, idx);
    utools.music.sync({ queue: queue, index: idx, playing: !!st.playing });
    statusText = exists ? ('已在播放队列中：' + fresh.title) : ('已加入播放队列（共 ' + queue.length + ' 首）');
    renderView();
  }

  function renderView() {
    var st = utools.music.getState();
    var curTrack = st && st.queue && st.index >= 0 && st.index < st.queue.length ? st.queue[st.index] : null;
    var banner = null;
    if (curTrack) {
      banner = {
        text: (st.playing ? '正在播放：' : '已暂停：') + curTrack.title + ' · ' + curTrack.author + '（队列 ' + st.queue.length + ' 首）',
        actionId: 'toggle-play',
        actionLabel: st.playing ? '暂停' : '继续播放'
      };
    }

    var chips = history.length > 0 ? history : ['周杰伦', '陈奕迅 Live', '轻音乐 专注', '毛不易'];
    var items = [];
    for (var i = 0; i < tracks.length; i++) {
      var tr = tracks[i];
      var sub = tr.author;
      if (tr.play > 0) sub += ' · ' + formatPlay(tr.play);
      items.push({
        id: tr.bvid,
        title: tr.title,
        subtitle: sub,
        badge: tr.duration || tr.bvid,
        coverUrl: tr.coverUrl,
        actions: [
          { id: 'play', label: '播放', primary: true },
          { id: 'queue', label: '加队列' },
          { id: 'todo', label: '加待办' },
          { id: 'open', label: 'B 站' }
        ]
      });
    }

    utools.render({
      title: 'B 站音乐',
      status: statusText,
      actions: [
        { id: 'open-mini', label: '迷你悬浮窗', primary: true }
      ],
      search: {
        placeholder: '输入歌名、歌手、Live 或 BV 号（回车搜索）',
        value: currentQuery,
        buttonLabel: '搜索',
        chips: chips
      },
      banner: banner,
      items: items,
      emptyTitle: '搜一首想听的 B 站音乐',
      emptySub: '支持歌名、歌手、演唱会 Live 或直接粘贴 BV 号，点击播放自动呼出置顶迷你悬浮窗'
    });
  }

  utools.onPluginEnter(function (ctx) {
    loadHistory();
    restorePersistedPlayerState();
    var payload = ctx && ctx.payload ? String(ctx.payload).trim() : '';
    var kw = payload.replace(CMD_PREFIX_RE, '').trim();
    if (kw) {
      currentQuery = kw;
      statusText = '正在搜索「' + kw + '」…';
    }
    renderView();
  });

  utools.onSearch(function (q) {
    searchKeyword(q);
  });

  utools.onAction(function (ev) {
    var actionId = ev && ev.actionId ? String(ev.actionId) : '';
    var itemId = ev && ev.itemId ? String(ev.itemId) : '';

    if (actionId === 'open-mini') {
      restorePersistedPlayerState();
      openMiniFloating();
      statusText = '已呼出 B 站音乐迷你悬浮窗';
      renderView();
      return;
    }

    if (actionId === 'toggle-play') {
      utools.music.toggle();
      renderView();
      return;
    }

    var track = findTrack(itemId);
    if (!track) return;

    if (actionId === 'play') {
      playTrack(track);
    } else if (actionId === 'queue') {
      enqueueTrack(track);
    } else if (actionId === 'todo') {
      var safeBVID = encodeURIComponent(String(track.bvid));
      var url = 'https://www.bilibili.com/video/' + safeBVID;
      utools.addTodo({
        title: '听歌：' + track.title,
        note: 'UP主：' + track.author + (track.duration ? (' · 时长 ' + track.duration) : ''),
        attachments: [
          { kind: 'url', target: url, label: '在 B 站打开 ' + track.bvid }
        ]
      });
      statusText = '已加入待办：' + track.title;
      renderView();
    } else if (actionId === 'open') {
      utools.openExternal('https://www.bilibili.com/video/' + encodeURIComponent(String(track.bvid)));
    }
  });
})();
