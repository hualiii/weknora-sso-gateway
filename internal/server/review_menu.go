package server

// reviewMenuCSS + reviewMenuJS are injected into every proxied WeKnora page
// (same channel as hideLoginCSS / oidcOriginHook in proxy.go). They add two
// sidebar entries — 文档审批 (queue awaiting my decision, with a live badge)
// and 我的提交 (the caller's own submission history) — and render their views
// as an overlay inside the app's content area, styled with the same TDesign
// CSS variables the app itself uses so the panels read as native UI.
//
// The two entries are real routes: URL hashes #/gw-review and #/gw-mine,
// driven by hashchange so browser back/forward and deep links work without
// touching the SPA's vue-router (history mode ignores the fragment). While a
// view is open its entry carries the selected style, like native menu items.
//
// The JS never touches the SPA's router or stores: it only appends its own
// DOM, re-attaches after Vue re-renders via MutationObserver, and talks to
// the gateway's /sso/review/api endpoints (cookie session, with a WeKnora
// Bearer bootstrap on the first call — see session.go).

const reviewMenuCSS = `<style id="gw-review-css">
/* ---- sidebar entries: mirror .menu_item structure/styles ---- */
#gw-menu { display: contents; }
#gw-menu .menu_item { cursor: pointer; display: flex; align-items: center; justify-content: space-between;
  height: 34px; padding: 6px 8px 6px var(--sidebar-inset-x, 10px); box-sizing: border-box;
  margin-bottom: 1px; border-radius: var(--app-radius-xs, 6px);
  transition: background-color var(--app-motion-base, .2s) ease; }
#gw-menu .menu_item:hover { background: var(--td-bg-color-container-hover); }
#gw-menu .menu_item-box { display: flex; align-items: center; }
#gw-menu .menu_icon { display: flex; align-items: center; justify-content: center;
  flex: 0 0 var(--sidebar-icon-size, 18px); width: var(--sidebar-icon-size, 18px);
  height: var(--sidebar-icon-size, 18px); margin-right: var(--sidebar-icon-gap, 8px);
  color: var(--td-text-color-secondary); }
#gw-menu .menu_icon svg { width: 17px; height: 17px; display: block; stroke: currentColor; }
#gw-menu .menu_title { color: var(--td-text-color-primary); text-overflow: ellipsis; overflow: hidden;
  white-space: nowrap; font-family: var(--app-font-family); font-size: var(--app-text-base, 14px);
  font-weight: 500; line-height: 20px; max-width: 120px; flex: 1; }
#gw-menu .menu_item:hover .menu_icon, #gw-menu .menu_item:hover .menu_title,
#gw-menu .menu_item.gw-active .menu_icon, #gw-menu .menu_item.gw-active .menu_title { color: var(--td-brand-color); }
/* selected state, matching the native .menu_item_active look */
#gw-menu .menu_item.gw-active { background: var(--td-bg-color-secondarycontainer); }
#gw-menu .gw-badge { min-width: 16px; height: 16px; padding: 0 5px; border-radius: 8px;
  background: var(--td-brand-color); color: #fff; font-size: 11px; line-height: 16px;
  text-align: center; font-family: var(--app-font-family); box-sizing: border-box; }
.aside_box--collapsed #gw-menu .menu_title, .aside_box--collapsed #gw-menu .gw-badge { display: none; }
.aside_box--collapsed #gw-menu .menu_item { justify-content: center; width: 32px; height: 32px; padding: 0; margin: 0 auto 6px; }
.aside_box--collapsed #gw-menu .menu_item-box { justify-content: center; width: auto; }

/* ---- in-app review dialog ---- */
#gw-panel { position: fixed; inset: 0; z-index: 2400; display: flex; align-items: center; justify-content: center;
  background: rgba(0,0,0,.45); font-family: var(--app-font-family, system-ui); }
#gw-panel .gw-dialog { width: 760px; max-width: 94vw; max-height: 82vh; display: flex; flex-direction: column;
  background: var(--td-bg-color-container, #fff); color: var(--td-text-color-primary, #000);
  border-radius: var(--app-radius-lg, 12px); box-shadow: 0 8px 32px rgba(0,0,0,.2); overflow: hidden; }
#gw-panel .gw-head { display: flex; align-items: center; gap: 12px; padding: 18px 24px 12px; flex-shrink: 0; }
#gw-panel .gw-head h2 { margin: 0; font-size: 16px; font-weight: 600; }
#gw-panel .gw-head .gw-who { color: var(--td-text-color-secondary, #666); font-size: 12px; }
#gw-panel .gw-head .gw-refresh { margin-left: auto; }
#gw-panel .gw-head .gw-close { cursor: pointer; border: none; background: transparent;
  color: var(--td-text-color-secondary, #666); font-size: 20px; line-height: 1; padding: 4px 8px;
  border-radius: var(--app-radius-xs, 6px); }
#gw-panel .gw-head .gw-close:hover { background: var(--td-bg-color-container-hover, #f3f3f3); color: var(--td-text-color-primary, #000); }
#gw-panel .gw-tabs { display: flex; gap: 8px; padding: 0 24px 12px; flex-shrink: 0;
  border-bottom: 1px solid var(--td-component-stroke, #e7e7e7); }
#gw-panel .gw-tabs button { border: 1px solid var(--td-component-stroke, #e7e7e7); background: var(--td-bg-color-container, #fff);
  border-radius: var(--app-radius-sm, 6px); padding: 4px 14px; cursor: pointer; color: var(--td-text-color-secondary, #666);
  font-family: inherit; font-size: 13px; }
#gw-panel .gw-tabs button.gw-on { color: var(--td-brand-color); border-color: var(--td-brand-color);
  background: color-mix(in srgb, var(--td-brand-color) 8%, transparent); }
#gw-panel .gw-list { flex: 1; overflow-y: auto; padding: 14px 24px 20px; box-sizing: border-box; }
#gw-panel .gw-card { background: var(--td-bg-color-container, #fff); border: 1px solid var(--td-component-stroke, #e7e7e7);
  border-radius: var(--app-radius-md, 9px); padding: 12px 16px; margin-bottom: 10px; }
#gw-panel .gw-top { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; }
#gw-panel .gw-title { font-weight: 600; font-size: 14px; }
#gw-panel .gw-meta { color: var(--td-text-color-secondary, #666); font-size: 12px; margin-top: 4px; }
#gw-panel .gw-err { color: var(--td-error-color, #d54941); font-size: 12px; margin-top: 4px; }
#gw-panel .gw-badge { font-size: 12px; padding: 1px 8px; border-radius: 99px; }
#gw-panel .gw-badge.pending { background: color-mix(in srgb, var(--td-warning-color, #ed7b2f) 12%, transparent); color: var(--td-warning-color, #ed7b2f); }
#gw-panel .gw-badge.approved { background: color-mix(in srgb, var(--td-success-color, #2ba471) 12%, transparent); color: var(--td-success-color, #2ba471); }
#gw-panel .gw-badge.rejected { background: color-mix(in srgb, var(--td-error-color, #d54941) 12%, transparent); color: var(--td-error-color, #d54941); }
#gw-panel .gw-badge.expired { background: var(--td-bg-color-secondarycontainer, #f3f3f3); color: var(--td-text-color-secondary, #666); }
#gw-panel .gw-actions { margin-top: 10px; display: flex; gap: 8px; }
#gw-panel button.gw-act { border-radius: var(--app-radius-sm, 6px); border: 1px solid var(--td-component-stroke, #e7e7e7);
  padding: 5px 16px; cursor: pointer; background: var(--td-bg-color-container, #fff); color: var(--td-text-color-primary, #000);
  font-family: inherit; font-size: 13px; }
#gw-panel button.gw-act.gw-approve { background: var(--td-brand-color); border-color: var(--td-brand-color); color: #fff; }
#gw-panel button.gw-act:hover { opacity: .9; }
#gw-panel a.gw-dl { color: var(--td-brand-color); text-decoration: none; font-size: 12px; }
#gw-panel .gw-empty { color: var(--td-text-color-secondary, #666); text-align: center; padding: 56px 0; }

/* ---- submission toast ---- */
#gw-toast-box { position: fixed; top: 20px; left: 50%; transform: translateX(-50%); z-index: 4000;
  display: flex; flex-direction: column; gap: 8px; align-items: center; pointer-events: none; }
.gw-toast { background: var(--td-brand-color, #2ba471); color: #fff; padding: 9px 18px;
  border-radius: var(--app-radius-sm, 6px); font-size: 13px; font-family: var(--app-font-family, system-ui);
  box-shadow: 0 4px 12px rgba(0,0,0,.15); max-width: 60vw; opacity: 0; transition: opacity .25s; }
.gw-toast.gw-show { opacity: 1; }
</style>`

const reviewMenuJS = `<script id="gw-review-js">
(function () {
  var INGEST_RE = /\/api\/v1\/(knowledge-bases\/[\w-]+\/(knowledge|faq|wiki)|knowledgebase\/[\w-]+\/wiki)\//;
  var HASH_REVIEW = '#/gw-review';
  var HASH_MINE = '#/gw-mine';
  var state = { view: 'review', filter: 'pending', items: [], mine: [], canReview: false, pendingForMe: 0, me: null };

  function authHeaders() {
    var h = {};
    try {
      var token = localStorage.getItem('weknora_token');
      if (token) h['Authorization'] = 'Bearer ' + token;
    } catch (e) {}
    return h;
  }

  function toast(msg) {
    var box = document.getElementById('gw-toast-box');
    if (!box) { box = document.createElement('div'); box.id = 'gw-toast-box'; document.body.appendChild(box); }
    var t = document.createElement('div');
    t.className = 'gw-toast'; t.textContent = msg;
    box.appendChild(t);
    requestAnimationFrame(function () { t.classList.add('gw-show'); });
    setTimeout(function () {
      t.classList.remove('gw-show');
      setTimeout(function () { t.remove(); }, 300);
    }, 4200);
  }

  /* Announce submissions: the gateway answers ingestion calls with HTTP 200 +
     success:true (so the upload panel stays green) and code=PENDING_REVIEW;
     this hook is what surfaces the 已提交审批 message. */
  function hookXHR() {
    var XO = XMLHttpRequest;
    var oOpen = XO.prototype.open, oSend = XO.prototype.send;
    XO.prototype.open = function (m, u) {
      this.__gwM = m; this.__gwU = String(u || '');
      return oOpen.apply(this, arguments);
    };
    XO.prototype.send = function () {
      var x = this;
      x.addEventListener('loadend', function () {
        try {
          if (!x.__gwU || !INGEST_RE.test(x.__gwU)) return;
          if (x.status !== 200) return;
          var ct = (x.getResponseHeader('Content-Type') || '').toLowerCase();
          if (ct.indexOf('json') < 0) return;
          var d = JSON.parse(x.responseText);
          if (d && d.code === 'PENDING_REVIEW' && d.message) toast(d.message);
        } catch (e) {}
      });
      return oSend.apply(this, arguments);
    };
  }

  /* ---- sidebar menu ---- */
  var ICON_CHECK = '<svg viewBox="0 0 20 20" fill="none" xmlns="http://www.w3.org/2000/svg"><path d="M10 1.8l6 2.4v4.6c0 4.1-2.6 7-6 8.9-3.4-1.9-6-4.8-6-8.9V4.2l6-2.4z" stroke="currentColor" stroke-width="1.4" stroke-linejoin="round"/><path d="M7.2 9.9l2 2 3.6-3.8" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round"/></svg>';
  var ICON_UPLOAD = '<svg viewBox="0 0 20 20" fill="none" xmlns="http://www.w3.org/2000/svg"><path d="M10 12.5V3.5m0 0L6.5 7M10 3.5L13.5 7" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round"/><path d="M3.5 12.5v2a2 2 0 002 2h9a2 2 0 002-2v-2" stroke="currentColor" stroke-width="1.4" stroke-linecap="round"/></svg>';

  function menuItem(id, icon, label, view) {
    var box = document.createElement('div');
    box.className = 'menu_box';
    box.id = id;
    var item = document.createElement('div');
    item.className = 'menu_item';
    item.dataset.view = view;
    item.innerHTML = '<div class="menu_item-box"><div class="menu_icon">' + icon +
      '</div><span class="menu_title">' + label + '</span></div>';
    item.addEventListener('click', function () { openPanel(view); });
    box.appendChild(item);
    return box;
  }

  function ensureMenu() {
    var top = document.querySelector('.aside_box .menu_top');
    if (!top) return false;
    if (!document.getElementById('gw-menu-mine')) {
      var review = menuItem('gw-menu-review', ICON_CHECK, '文档审批', 'review');
      var mineBox = menuItem('gw-menu-mine', ICON_UPLOAD, '我的提交', 'mine');
      var wrap = document.createElement('div');
      wrap.id = 'gw-menu';
      wrap.appendChild(review);
      wrap.appendChild(mineBox);
      // Insert after the built-in menu boxes, before the session list.
      var boxes = top.querySelectorAll(':scope > .menu_box');
      var last = boxes.length ? boxes[boxes.length - 1] : null;
      if (last && last.nextSibling) top.insertBefore(wrap, last.nextSibling);
      else top.appendChild(wrap);
    }
    return true;
  }

  function refreshMenuFlags() {
    fetch('/sso/review/api/items', { headers: authHeaders() }).then(function (r) {
      if (r.status === 401) throw { loggedOut: true };
      if (!r.ok) throw 0;
      return r.json();
    }).then(function (d) {
      if (!d || !d.success) throw 0;
      state.me = d.data.me;
      state.canReview = !!d.data.can_review;
      state.pendingForMe = d.data.pending_for_me || 0;
      showMenu(true);
      paintMenu();
    }).catch(function () {
      // Logged out (or not signed in yet): hide the entries but keep the
      // structure so a later sign-in on the same tab brings them back on the
      // next 60s tick without a reload.
      showMenu(false);
    });
  }

  function showMenu(visible) {
    var wrap = document.getElementById('gw-menu');
    if (wrap) wrap.style.display = visible ? 'contents' : 'none';
  }

  function paintMenu() {
    var review = document.getElementById('gw-menu-review');
    if (!review) return;
    review.style.display = state.canReview ? '' : 'none';
    var badge = review.querySelector('.gw-badge');
    if (state.pendingForMe > 0) {
      if (!badge) {
        badge = document.createElement('span');
        badge.className = 'gw-badge';
        review.querySelector('.menu_item').appendChild(badge);
      }
      badge.textContent = state.pendingForMe > 99 ? '99+' : String(state.pendingForMe);
    } else if (badge) badge.remove();
  }

  /* ---- routing: #/gw-review, #/gw-mine; back/forward and deep links work ---- */
  function routeFromHash() {
    if (location.hash === HASH_REVIEW) return 'review';
    if (location.hash === HASH_MINE) return 'mine';
    return '';
  }

  function setActiveMenu(view) {
    Array.prototype.forEach.call(document.querySelectorAll('#gw-menu .menu_item'), function (item) {
      item.classList.toggle('gw-active', !!view && item.dataset.view === view);
    });
  }

  function openPanel(view) {
    var target = view === 'review' ? HASH_REVIEW : HASH_MINE;
    if (routeFromHash() === view) renderRoute();
    else location.hash = target;
  }

  function closePanel() {
    if (routeFromHash()) location.hash = '';
    else renderRoute();
  }

  function renderRoute() {
    var view = routeFromHash();
    if (view) state.view = view;
    state.filter = view === 'mine' ? '' : 'pending';
    setActiveMenu(view);
    var panel = document.getElementById('gw-panel');
    if (!view) {
      if (panel) panel.remove();
      return;
    }
    if (!panel) buildPanel(view);
    else {
      var h2 = panel.querySelector('.gw-head h2');
      var title = view === 'review' ? '文档审批' : '我的提交';
      if (h2 && h2.textContent !== title) h2.textContent = title;
    }
    load();
  }

  function buildPanel(view) {
    var title = view === 'review' ? '文档审批' : '我的提交';
    var p = document.createElement('div');
    p.id = 'gw-panel';
    p.innerHTML =
      '<div class="gw-dialog">' +
      '<div class="gw-head"><h2>' + title + '</h2><span class="gw-who" id="gw-who"></span>' +
      '<button class="gw-act gw-refresh" id="gw-refresh">刷新</button>' +
      '<button class="gw-close" title="关闭">✕</button></div>' +
      '<div class="gw-tabs" id="gw-tabs"></div><div class="gw-list" id="gw-list"><div class="gw-empty">加载中…</div></div>' +
      '</div>';
    // Clicking the dark backdrop closes the dialog, like a native dialog.
    p.addEventListener('click', function (e) { if (e.target === p) closePanel(); });
    document.body.appendChild(p);
    p.querySelector('.gw-close').addEventListener('click', closePanel);
    p.querySelector('#gw-refresh').addEventListener('click', load);
  }

  /* ---- data ---- */
  var STATUS_LABEL = { pending: '待审批', approved: '已通过', rejected: '已拒绝', expired: '已过期' };

  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"]/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c];
    });
  }
  function fmtSize(n) {
    if (n == null) return '';
    if (n < 1024) return n + ' B';
    if (n < 1048576) return (n / 1024).toFixed(1) + ' KB';
    return (n / 1048576).toFixed(1) + ' MB';
  }
  function fmtTime(s) { return String(s || '').replace('T', ' ').substring(0, 16); }

  function showLoginHint() {
    var list = document.getElementById('gw-list');
    if (list) list.innerHTML =
      '<div class="gw-empty">尚未登录或登录已过期。<br>请先<a href="/">打开 WeKnora 首页完成登录</a>，再回到本页刷新。</div>';
  }

  function load() {
    fetch('/sso/review/api/items', { headers: authHeaders() }).then(function (r) {
      if (r.status === 401) { showLoginHint(); throw 0; }
      if (!r.ok) throw 0;
      return r.json();
    }).then(function (d) {
      if (!d || !d.success) return;
      var data = d.data;
      state.me = data.me;
      state.canReview = !!data.can_review;
      state.pendingForMe = data.pending_for_me || 0;
      state.items = data.items || [];
      state.mine = data.mine || [];
      showMenu(true);
      paintMenu();
      paintPanel(data);
    }).catch(function () {});
  }

  function paintPanel(data) {
    var who = document.getElementById('gw-who');
    if (who && data) who.textContent = data.me.email + (data.admin_view ? '（管理员）' : '');
    paintTabs();
    paintList();
  }

  function paintTabs() {
    var tabs = document.getElementById('gw-tabs');
    if (!tabs) return;
    var statuses = state.view === 'mine'
      ? ['', 'pending', 'approved', 'rejected', 'expired']
      : ['pending', 'approved', 'rejected', 'expired'];
    tabs.innerHTML = statuses.map(function (s) {
      var label = s === '' ? '全部' : STATUS_LABEL[s];
      return '<button data-s="' + s + '" class="' + (state.filter === s ? 'gw-on' : '') + '">' + label + '</button>';
    }).join('');
    Array.prototype.forEach.call(tabs.children, function (b) {
      b.addEventListener('click', function () { state.filter = b.dataset.s; paintTabs(); paintList(); });
    });
  }

  function paintList() {
    var list = document.getElementById('gw-list');
    if (!list) return;
    var source = state.view === 'mine' ? state.mine : state.items;
    var items = source.filter(function (it) { return !state.filter || it.status === state.filter; });
    if (!items.length) {
      list.innerHTML = '<div class="gw-empty">暂无' + (state.filter && STATUS_LABEL[state.filter] ? STATUS_LABEL[state.filter] : '') + '条目</div>';
      return;
    }
    var mineView = state.view === 'mine';
    list.innerHTML = items.map(function (it) {
      var dl = it.body_size > 0 && it.status === 'pending'
        ? ' · <a class="gw-dl" href="/sso/review/api/items/' + esc(it.id) + '/file" target="_blank">查看原文件</a>' : '';
      /* Folder uploads arrive as one batch; the root row carries the file
         inventory so the reviewer sees the folder, not one lonely file. */
      var files = '';
      if (!mineView && it.batch_count > 1) {
        var names = (it.batch_titles || []).slice(0, 8).map(esc).join('、');
        var more = (it.batch_titles || []).length > 8 ? ' 等' : '';
        files = '<div class="gw-meta">📁 文件夹上传 · 共 ' + it.batch_count + ' 个文件（一次审批整批处理）：' + names + more + '</div>';
      }
      var actions = '';
      if (!mineView && it.status === 'pending') {
        actions = '<div class="gw-actions">'
          + '<button class="gw-act gw-approve" data-id="' + esc(it.id) + '" data-a="approve">通过并入库</button>'
          + '<button class="gw-act" data-id="' + esc(it.id) + '" data-a="reject">拒绝</button></div>';
      }
      return '<div class="gw-card">'
        + '<div class="gw-top"><span class="gw-title">' + esc(it.title || '(未命名)') + '</span>'
        + (!mineView && it.batch_count > 1 ? '<span class="gw-badge pending">📁 等 ' + it.batch_count + ' 个文件</span>' : '')
        + '<span class="gw-badge ' + esc(it.status) + '">' + (STATUS_LABEL[it.status] || esc(it.status)) + '</span>'
        + '<span class="gw-meta">' + esc(it.kb_name || it.kb_id) + ' · ' + fmtSize(it.body_size) + dl + '</span></div>'
        + files
        + '<div class="gw-meta">上传者：' + esc(it.uploader_name || it.uploader_email)
        + ' · ' + esc(fmtTime(it.created_at))
        + (it.status !== 'pending' ? ' · 决定来源：' + (String(it.decided_by || '').indexOf('dingtalk') === 0 ? '钉钉' : '网页') : '')
        + '</div>'
        + (it.last_error ? '<div class="gw-err">' + esc(it.last_error) + '</div>' : '')
        + actions + '</div>';
    }).join('');

    Array.prototype.forEach.call(list.querySelectorAll('button.gw-act[data-id]'), function (b) {
      b.addEventListener('click', function () { decide(b.dataset.id, b.dataset.a === 'approve'); });
    });
  }

  function decide(id, approve) {
    var reason = '';
    if (!approve) {
      reason = prompt('拒绝原因（可留空，将通知上传者）：');
      if (reason === null) return;
    }
    var h = authHeaders();
    h['Content-Type'] = 'application/json';
    fetch('/sso/review/api/items/' + id + '/' + (approve ? 'approve' : 'reject'), {
      method: 'POST', headers: h, body: JSON.stringify({ reason: reason })
    }).then(function (r) { return r.json(); }).then(function (d) {
      toast(d.message || (d.success ? '已处理' : '处理失败'));
      load();
    }).catch(function () { toast('请求失败'); });
  }

  /* ---- boot ---- */
  function boot() {
    window.addEventListener('hashchange', renderRoute);
    var tries = 0;
    var timer = setInterval(function () {
      tries += 1;
      if (ensureMenu()) {
        clearInterval(timer);
        refreshMenuFlags();
        setInterval(refreshMenuFlags, 60000);
        renderRoute();
      } else if (tries > 100) clearInterval(timer);
    }, 300);
    // Vue re-renders can drop our nodes; re-attach and restore the route when
    // they vanish.
    var attach = function () {
      if (!document.getElementById('gw-menu-mine') && document.querySelector('.aside_box .menu_top')) {
        if (ensureMenu()) {
          paintMenu();
          renderRoute();
        }
      }
    };
    if (document.body) {
      new MutationObserver(attach).observe(document.body, { childList: true, subtree: true });
    } else {
      document.addEventListener('DOMContentLoaded', function () {
        new MutationObserver(attach).observe(document.body, { childList: true, subtree: true });
      });
    }
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', function () { hookXHR(); boot(); });
  } else {
    hookXHR(); boot();
  }
})();
</script>`

// reviewInjectedAssets returns the style+script block for proxied pages, or
// "" when the review feature is off.
func (g *Gateway) reviewInjectedAssets() string {
	if g.cfg == nil || !g.cfg.ReviewEnabled {
		return ""
	}
	return reviewMenuCSS + reviewMenuJS
}
