// egress — live updates of the controller page. No frameworks, no build step.
//
// The server sends a snapshot (the HTML of the sections, rendered by the same
// templates as the page, plus the whole report as JSON) on connect, on every
// change and at least every 15 s. Here: replacing sections in place, relative
// times, the latency history and state changes (in browser memory only), the
// raw JSON tree, reconnection and the fallback poll.
//
// Texts: the server embeds the catalog entries ui.js.* of the page language
// (<script id="i18n">); t(key, {name: value}) renders one. Snapshots
// arrive in the same language (the connection carries the language cookie).
(function () {
  "use strict";

  // ---------- texts ----------

  var I18N = { lang: document.documentElement.lang || "en", t: {} };
  try {
    var dictEl = document.getElementById("i18n");
    if (dictEl) I18N = JSON.parse(dictEl.textContent);
  } catch (e) { /* no dictionary: keys are shown as is */ }
  var LANG = I18N.lang || "en";

  // pluralIndex mirrors internal/i18n: English one|other, Russian one|few|many.
  function pluralIndex(n) {
    n = Math.abs(n);
    if (LANG === "ru") {
      var m10 = n % 10, m100 = n % 100;
      if (m10 === 1 && m100 !== 11) return 0;
      if (m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14)) return 1;
      return 2;
    }
    return n === 1 ? 0 : 1;
  }

  // t renders a catalog entry: {name} is a parameter, {name:a|b|c} a plural
  // word form for the number name.
  function t(key, params) {
    var tpl = I18N.t && I18N.t[key];
    if (typeof tpl !== "string") return key;
    params = params || {};
    return tpl.replace(/\{([a-z0-9_]+)(?::([^}]*))?\}/g, function (all, name, forms) {
      if (!(name in params)) return all;
      var v = params[name];
      if (forms === undefined) return String(v);
      var list = forms.split("|");
      var n = Number(v);
      var i = isFinite(n) && n === Math.floor(n) ? pluralIndex(n) : list.length - 1;
      return list[Math.min(i, list.length - 1)];
    });
  }

  var PROTOCOL = Number(document.body.dataset.protocol || "1");
  var HEARTBEAT_MS = 15000;
  var DEAD_AFTER_MS = 3 * HEARTBEAT_MS + 5000;
  var MAX_POINTS = 720; // about an hour with a poll every 5 s
  var MAX_EVENTS = 300;

  var live = document.getElementById("live");
  var liveText = document.getElementById("live-text");

  var state = {
    ws: null,
    mode: "init", // ws | poll | off
    failures: 0,
    opened: false,
    backoff: 1000,
    pollFailed: false,
    lastMsgAt: 0,
    wsSince: 0, // when the current socket was created
    generatedAt: null,
    clockOffset: 0, // server time − browser time, ms
    pollTimer: null,
    pollEvery: 5000,
    wsRetryTimer: null,
    stopped: false,
    lastSections: {},
    prev: null, // previous report (for state changes)
    series: {}, // tunnel id → [{t, v, s}]
    events: [],
    rawOpen: {} // path → open
  };

  // ---------- times ----------

  // fmtDur is the compact duration of internal/i18n (StyleCompact): seconds
  // are dropped from 10 minutes on, zero minor units are omitted.
  function fmtDur(ms) {
    /* i18n:keys ui.js.dur_s ui.js.dur_m ui.js.dur_h ui.js.dur_d */
    function u(k, n) { var key = "ui.js.dur_" + k; return t(key, { n: n }); }
    var s = Math.floor(ms / 1000);
    if (s < 60) return u("s", s);
    if (s < 3600) {
      var m = Math.floor(s / 60), r = s % 60;
      return (r === 0 || s >= 600) ? u("m", m) : u("m", m) + " " + u("s", r);
    }
    if (s < 86400) {
      var h = Math.floor(s / 3600), mm = Math.floor((s % 3600) / 60);
      return mm ? u("h", h) + " " + u("m", mm) : u("h", h);
    }
    var d = Math.floor(s / 86400), hh = Math.floor((s % 86400) / 3600);
    return hh ? u("d", d) + " " + u("h", hh) : u("d", d);
  }

  function relText(at) {
    var d = serverNow() - at;
    var future = d < 0;
    if (future) d = -d;
    if (d < 5000) return t("ui.js.rel_now");
    return future ? t("ui.js.rel_future", { d: fmtDur(d) }) : t("ui.js.rel_past", { d: fmtDur(d) });
  }

  function serverNow() { return Date.now() + state.clockOffset; }

  function clock(at) {
    var d = new Date(at);
    function p(n) { return (n < 10 ? "0" : "") + n; }
    return p(d.getHours()) + ":" + p(d.getMinutes()) + ":" + p(d.getSeconds());
  }

  function updateTimes(root) {
    var list = (root || document).querySelectorAll("time[data-rel]");
    for (var i = 0; i < list.length; i++) {
      var at = Date.parse(list[i].getAttribute("datetime"));
      if (!isNaN(at)) list[i].textContent = relText(at);
    }
  }

  // ---------- connection state ----------

  function setLive(cls, text) {
    live.className = "live " + cls;
    liveText.textContent = text;
  }

  function refreshLive() {
    if (state.stopped) return;
    var age = state.lastMsgAt ? Date.now() - state.lastMsgAt : Infinity;
    var data = state.generatedAt ? t("ui.js.data_at", { clock: clock(state.generatedAt), rel: relText(state.generatedAt) }) : "";
    if (age > DEAD_AFTER_MS) {
      setLive("off", data ? t("ui.js.live_off_data", { data: data }) : t("ui.js.live_off"));
      // A silent socket (sleep, a network change, a proxy that dropped the
      // connection without a FIN): close() alone may take minutes to produce
      // onclose, so the socket is abandoned and a new one is opened. A socket
      // younger than the limit is left alone: it is the reconnection itself and
      // has not had the time to deliver its first message.
      if (state.ws && state.mode === "ws" && Date.now() - state.wsSince > DEAD_AFTER_MS) { dropSocket(); scheduleReconnect(); }
      return;
    }
    if (state.mode === "poll") {
      setLive("poll", t("ui.js.live_poll", { n: Math.round(state.pollEvery / 1000), data: data }));
    } else if (state.mode === "ws") {
      setLive("on", t("ui.js.live_on", { data: data }));
    }
  }

  // ---------- replacing sections ----------

  // The key of an open <details>: its id or a path of summary texts.
  function detailsKey(d) {
    if (d.id) return "#" + d.id;
    var parts = [];
    for (var n = d; n && n.tagName; n = n.parentElement) {
      if (n.tagName === "DETAILS") {
        var s = n.querySelector(":scope > summary");
        parts.unshift(s ? s.textContent.trim().split(/\s+/)[0] : "?");
      }
      if (n.dataset && n.dataset.section) break;
    }
    return parts.join("/");
  }

  function swapSection(name, html) {
    var el = document.getElementById("s-" + name);
    if (!el || state.lastSections[name] === html) return;
    state.lastSections[name] = html;
    var openSet = {}, closedSet = {};
    var ds = el.querySelectorAll("details");
    for (var i = 0; i < ds.length; i++) {
      (ds[i].open ? openSet : closedSet)[detailsKey(ds[i])] = true;
    }
    var active = document.activeElement;
    var focusSel = null;
    if (active && el.contains(active)) {
      if (active.dataset && active.dataset.tunnel) focusSel = 'a[data-tunnel="' + active.dataset.tunnel + '"]';
      else if (active.tagName === "SUMMARY" && active.parentElement.id) focusSel = "#" + active.parentElement.id + " > summary";
    }
    el.innerHTML = html;
    ds = el.querySelectorAll("details");
    for (var j = 0; j < ds.length; j++) {
      var k = detailsKey(ds[j]);
      if (openSet[k]) ds[j].open = true;
      else if (closedSet[k]) ds[j].open = false;
    }
    if (focusSel) {
      var f = el.querySelector(focusSel);
      if (f) f.focus({ preventScroll: true });
    }
    updateTimes(el);
  }

  // ---------- history ----------

  function svgEl(name, attrs) {
    var e = document.createElementNS("http://www.w3.org/2000/svg", name);
    for (var k in attrs) e.setAttribute(k, attrs[k]);
    return e;
  }

  function record(rep, at) {
    var tunnels = rep.tunnels || [];
    for (var i = 0; i < tunnels.length; i++) {
      var tn = tunnels[i];
      var arr = state.series[tn.id] || (state.series[tn.id] = []);
      var last = arr[arr.length - 1];
      if (last && last.t === at) continue;
      arr.push({ t: at, v: typeof tn.latency_ms === "number" ? tn.latency_ms : null, s: tn.stale ? "stale" : tn.state });
      if (arr.length > MAX_POINTS) arr.shift();
    }
  }

  // stateWord is a state code in words; unknown codes are shown as is.
  /* i18n:keys ui.js.st.verdict.ok ui.js.st.verdict.degraded ui.js.st.verdict.critical ui.js.st.verdict.unknown */
  /* i18n:keys ui.js.st.tunnel.healthy ui.js.st.tunnel.unhealthy ui.js.st.tunnel.unavailable ui.js.st.tunnel.unknown */
  /* i18n:keys ui.js.st.tunnel.absent ui.js.st.tunnel.stale */
  /* i18n:keys ui.js.st.instance.ready ui.js.st.instance.not_ready ui.js.st.instance.stopping ui.js.st.instance.unreachable */
  /* i18n:keys ui.js.st.instance.gone ui.js.st.upstream.healthy ui.js.st.upstream.partial ui.js.st.upstream.down */
  function stateWord(kind, s) {
    if (!s) return t("ui.js.no_data");
    var key = "ui.js.st." + kind + "." + s;
    return I18N.t && typeof I18N.t[key] === "string" ? t(key) : s;
  }

  function diffEvents(prev, rep, at) {
    if (!prev) return;
    var out = [];
    if (prev.verdict !== rep.verdict) {
      out.push({ cls: rep.verdict === "ok" ? "s-ok" : rep.verdict === "degraded" ? "s-warn" : "s-bad",
        text: rep.reason ? t("ui.js.ev_verdict_reason", { from: prev.verdict, to: rep.verdict, reason: rep.reason }) :
          t("ui.js.ev_verdict", { from: prev.verdict, to: rep.verdict }) });
    }
    function byKey(list, key) { var m = {}; (list || []).forEach(function (x) { m[x[key]] = x; }); return m; }
    /* i18n:keys ui.js.ev_instance ui.js.ev_upstream ui.js.ev_tunnel ui.js.ev_instance_gone ui.js.ev_upstream_gone ui.js.ev_tunnel_gone */
    function cmp(kind, a, b, key, val) {
      var pa = byKey(a, key), pb = byKey(b, key), evKey = "ui.js.ev_" + kind;
      Object.keys(pb).forEach(function (k) {
        var was = pa[k] ? stateWord(kind, val(pa[k])) : t("ui.js.none"), now = val(pb[k]);
        if (!pa[k] || val(pa[k]) !== now) {
          out.push({ cls: /^(healthy|ready|ok)$/.test(now) ? "s-ok" : "s-warn",
            text: t(evKey, { name: k, from: was, to: stateWord(kind, now) }) });
        }
      });
      Object.keys(pa).forEach(function (k) {
        if (!pb[k]) out.push({ cls: "s-muted", text: t(evKey + "_gone", { name: k }) });
      });
    }
    cmp("instance", prev.instances, rep.instances, "name", function (x) { return x.state; });
    cmp("upstream", prev.upstreams, rep.upstreams, "name", function (x) { return x.state; });
    cmp("tunnel", prev.tunnels, rep.tunnels, "id", function (x) { return x.stale ? "stale" : x.state; });
    for (var i = 0; i < out.length; i++) {
      out[i].t = at;
      state.events.unshift(out[i]);
    }
    if (state.events.length > MAX_EVENTS) state.events.length = MAX_EVENTS;
    if (out.length) renderEvents();
  }

  function renderEvents() {
    var ol = document.getElementById("events");
    if (!ol) return;
    ol.textContent = "";
    if (!state.events.length) {
      var li0 = document.createElement("li");
      li0.className = "muted";
      li0.textContent = t("ui.js.events_none");
      ol.appendChild(li0);
      return;
    }
    state.events.forEach(function (e) {
      var li = document.createElement("li");
      var tm = document.createElement("time");
      tm.setAttribute("datetime", new Date(e.t).toISOString());
      tm.title = new Date(e.t).toISOString().replace("T", " ").replace(/\.\d+Z$/, " UTC");
      tm.textContent = clock(e.t);
      var sp = document.createElement("span");
      sp.className = e.cls;
      sp.textContent = " " + e.text;
      li.appendChild(tm);
      li.appendChild(sp);
      ol.appendChild(li);
    });
  }

  function renderSparks(rep) {
    var box = document.getElementById("spark");
    if (!box) return;
    var ids = (rep.tunnels || []).map(function (t) { return t.id; });
    box.textContent = "";
    if (!ids.length) {
      var p = document.createElement("p");
      p.className = "muted";
      p.textContent = t("ui.js.no_tunnels");
      box.appendChild(p);
      return;
    }
    ids.forEach(function (id) {
      var pts = state.series[id] || [];
      var card = document.createElement("div");
      card.className = "spark";
      var head = document.createElement("div");
      head.className = "spark-head";
      var name = document.createElement("strong");
      name.textContent = id.replace("/", " → ");
      var cur = pts.length ? pts[pts.length - 1] : null;
      var val = document.createElement("span");
      val.textContent = cur && cur.v !== null ? t("ui.js.ms", { v: Math.round(cur.v) }) : stateWord("tunnel", cur ? cur.s : "");
      head.appendChild(name);
      head.appendChild(val);
      card.appendChild(head);

      var W = 300, H = 44;
      var svg = svgEl("svg", { viewBox: "0 0 " + W + " " + H, preserveAspectRatio: "none", role: "img" });
      var vals = pts.filter(function (x) { return x.v !== null; }).map(function (x) { return x.v; });
      var lo = vals.length ? Math.min.apply(null, vals) : 0, hi = vals.length ? Math.max.apply(null, vals) : 1;
      if (hi - lo < 10) { hi = lo + 10; }
      var t0 = pts.length ? pts[0].t : 0, t1 = pts.length ? pts[pts.length - 1].t : 1;
      var span = Math.max(t1 - t0, 1);
      function x(t) { return pts.length < 2 ? W : ((t - t0) / span) * W; }
      function y(v) { return H - 3 - ((v - lo) / (hi - lo)) * (H - 6); }
      // "Unhealthy" / "stale" bands in the background, the latency line on top.
      for (var i = 0; i < pts.length; i++) {
        var s = pts[i].s;
        if (s === "healthy") continue;
        var xa = x(pts[i].t), xb = i + 1 < pts.length ? x(pts[i + 1].t) : W;
        svg.appendChild(svgEl("rect", { x: xa, y: 0, width: Math.max(xb - xa, 2), height: H,
          "class": (s === "unknown" || s === "stale") ? "gap-warn" : "gap-bad" }));
      }
      var d = "", pen = false;
      for (var j = 0; j < pts.length; j++) {
        if (pts[j].v === null) { pen = false; continue; }
        d += (pen ? " L" : " M") + x(pts[j].t).toFixed(1) + " " + y(pts[j].v).toFixed(1);
        pen = true;
      }
      if (d) svg.appendChild(svgEl("path", { d: d, "class": "line" }));
      var label = vals.length ?
        t("ui.js.spark_label", { id: id, lo: Math.round(lo), hi: Math.round(Math.max.apply(null, vals)), n: pts.length }) :
        t("ui.js.spark_label_none", { id: id, n: pts.length });
      svg.setAttribute("aria-label", label);
      card.appendChild(svg);
      var foot = document.createElement("div");
      foot.className = "spark-foot";
      var a = document.createElement("span");
      a.textContent = pts.length ? t("ui.js.since", { clock: clock(t0) }) : "";
      var b = document.createElement("span");
      b.textContent = vals.length ? t("ui.js.ms_range", { lo: Math.round(lo), hi: Math.round(Math.max.apply(null, vals)) }) : "—";
      foot.appendChild(a);
      foot.appendChild(b);
      card.appendChild(foot);
      box.appendChild(card);
    });
  }

  // ---------- raw JSON ----------

  function renderRaw(rep) {
    var box = document.getElementById("raw-box");
    var root = document.getElementById("raw-tree");
    if (!box || !root || !box.open || !rep) return;
    // Remember the open branches.
    var ds = root.querySelectorAll("details[data-path]");
    for (var i = 0; i < ds.length; i++) state.rawOpen[ds[i].dataset.path] = ds[i].open;
    root.textContent = "";
    root.appendChild(treeList(rep, ""));
  }

  function treeList(v, path) {
    var ul = document.createElement("ul");
    ul.className = "tree";
    var keys = Array.isArray(v) ? v.map(function (_, i) { return i; }) : Object.keys(v);
    keys.forEach(function (k) {
      var li = document.createElement("li");
      var val = v[k];
      var p = path + "/" + k;
      var key = document.createElement("span");
      key.className = "k";
      key.textContent = String(k);
      if (val !== null && typeof val === "object") {
        var det = document.createElement("details");
        det.dataset.path = p;
        det.open = state.rawOpen[p] === true || (state.rawOpen[p] === undefined && path === "");
        var sum = document.createElement("summary");
        sum.appendChild(key);
        var info = document.createElement("span");
        info.className = "sub";
        var n = Array.isArray(val) ? val.length : Object.keys(val).length;
        info.textContent = Array.isArray(val) ? "[" + n + "]" : "{" + n + "}";
        sum.appendChild(document.createTextNode(" "));
        sum.appendChild(info);
        det.appendChild(sum);
        // Branches are built when opened: the report is big, the whole tree is not needed.
        var filled = false;
        var fill = function () { if (!filled && det.open) { filled = true; det.appendChild(treeList(val, p)); } };
        det.addEventListener("toggle", function () { state.rawOpen[p] = det.open; fill(); });
        fill();
        li.appendChild(det);
      } else {
        li.appendChild(key);
        li.appendChild(document.createTextNode(": "));
        var vs = document.createElement("span");
        vs.className = "v " + (val === null ? "nul" : typeof val === "string" ? "str" : typeof val === "number" ? "num" : "");
        vs.textContent = val === null ? "null" : typeof val === "string" ? JSON.stringify(val) : String(val);
        li.appendChild(vs);
      }
      ul.appendChild(li);
    });
    return ul;
  }

  // ---------- messages ----------

  function apply(msg) {
    if (!msg || msg.v !== PROTOCOL) { location.reload(); return; }
    if (msg.type === "bye") { bye(msg.reason); return; }
    if (msg.type !== "state") return;
    state.lastMsgAt = Date.now();
    var sent = Date.parse(msg.sent_at);
    if (!isNaN(sent)) state.clockOffset = sent - Date.now();
    state.generatedAt = Date.parse(msg.generated_at) || null;
    if (msg.title) document.title = msg.title;
    var secs = msg.sections || {};
    Object.keys(secs).forEach(function (k) { swapSection(k, secs[k]); });
    var rep = msg.report;
    if (rep) {
      var at = Date.parse(rep.generated_at) || serverNow();
      record(rep, at);
      diffEvents(state.prev, rep, at);
      state.prev = rep;
      renderSparks(rep);
      state.report = rep;
      renderRaw(rep);
    }
    refreshLive();
  }

  function toLogin() {
    state.stopped = true;
    location.assign("/login");
  }

  function bye(reason) {
    if (reason === "session") { toLogin(); return; }
    if (reason === "disabled") {
      state.stopped = true;
      setLive("off", t("ui.js.bye_disabled"));
      return;
    }
    // shutdown — the replica is stopping: the reconnect reaches the other one.
  }

  // ---------- WebSocket and the fallback poll ----------

  // false only when the session is gone (401: to the login page). Any other
  // answer — a 502/503 of the gateway while the controller restarts, a network
  // error — must not stop the reconnection: the caller goes on.
  function checkSession() {
    return fetch("/api/session", { credentials: "same-origin", cache: "no-store" }).then(function (r) {
      if (r.status === 401) { toLogin(); return false; }
      return true;
    }).catch(function () { return true; });
  }

  // dropSocket abandons the current socket without waiting for its close event.
  function dropSocket() {
    var ws = state.ws;
    state.ws = null;
    if (!ws) return;
    ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
    try { ws.close(); } catch (e) { /* already closed */ }
  }

  // reconnectNow: the tab is visible again or the network is back — do not
  // wait for a timer that the browser may have throttled in the background.
  function reconnectNow() {
    if (state.stopped) return;
    var heard = Math.max(state.lastMsgAt, state.wsSince);
    if (state.ws && Date.now() - heard <= DEAD_AFTER_MS) return; // alive or just created
    checkSession().then(function (ok) {
      if (ok === false || state.stopped) return;
      state.backoff = 1000;
      connect();
    });
  }

  function connect() {
    if (state.stopped) return;
    clearTimeout(state.wsRetryTimer);
    dropSocket();
    var url = (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/ws?v=" + PROTOCOL;
    var ws;
    try { ws = new WebSocket(url); } catch (e) { onWsFail(); return; }
    state.ws = ws;
    state.wsSince = Date.now();
    state.opened = false;
    ws.onopen = function () {
      state.opened = true;
      state.failures = 0;
      state.backoff = 1000;
      stopPolling();
      state.mode = "ws";
      refreshLive();
    };
    ws.onmessage = function (ev) {
      var msg;
      try { msg = JSON.parse(ev.data); } catch (e) { return; }
      apply(msg);
    };
    ws.onclose = function (ev) {
      if (state.ws !== ws) return; // an abandoned socket
      state.ws = null;
      if (ev.code === 4001) { toLogin(); return; }
      if (ev.code === 4003) { location.reload(); return; }
      if (ev.code === 4002) { bye("disabled"); return; }
      if (state.stopped) return;
      if (!state.opened) { onWsFail(); return; }
      scheduleReconnect();
    };
  }

  function scheduleReconnect() {
    clearTimeout(state.wsRetryTimer);
    var delay = state.backoff + Math.random() * state.backoff * 0.3;
    state.backoff = Math.min(state.backoff * 2, 30000);
    state.wsRetryTimer = setTimeout(function () {
      checkSession().then(function (ok) { if (ok !== false) connect(); });
    }, delay);
  }

  // The connection did not open: after three failures in a row, poll
  // /api/state and retry WebSocket once a minute.
  function onWsFail() {
    state.failures++;
    if (state.failures >= 3) {
      startPolling();
      clearTimeout(state.wsRetryTimer);
      state.wsRetryTimer = setTimeout(connect, 60000);
      return;
    }
    scheduleReconnect();
  }

  function startPolling() {
    if (state.mode === "poll" && state.pollTimer) return;
    state.mode = "poll";
    var rep = state.report;
    var iv = rep && rep.controller && rep.controller.poll_interval_seconds;
    state.pollEvery = Math.max(2000, Math.min(30000, (iv || 5) * 1000));
    pollOnce();
    state.pollTimer = setInterval(pollOnce, state.pollEvery);
  }

  function stopPolling() {
    clearInterval(state.pollTimer);
    state.pollTimer = null;
  }

  function pollOnce() {
    fetch("/api/state", { credentials: "same-origin", cache: "no-store" }).then(function (r) {
      if (r.status === 401) { toLogin(); return null; }
      if (!r.ok) { state.pollFailed = true; return null; }
      return r.json();
    }).then(function (msg) {
      if (!msg) return;
      apply(msg);
      // The server is back after an outage: the WebSocket most likely works again too,
      // so try it now instead of waiting for the slow retry.
      if (state.pollFailed) {
        state.pollFailed = false;
        clearTimeout(state.wsRetryTimer);
        connect();
      }
    }).catch(function () { state.pollFailed = true; refreshLive(); });
  }

  // ---------- interaction ----------

  function openTunnel(id, focus) {
    var d = document.getElementById(id);
    if (!d || d.tagName !== "DETAILS") return false;
    d.open = true;
    d.scrollIntoView({ block: "nearest" });
    d.classList.add("flash");
    setTimeout(function () { d.classList.remove("flash"); }, 1200);
    if (focus) { var s = d.querySelector("summary"); if (s) s.focus({ preventScroll: true }); }
    return true;
  }

  document.addEventListener("click", function (ev) {
    // A link to a collapsed block (a tunnel, a warning) opens it: without
    // that the jump lands on a closed line and looks like nothing happened.
    var a = ev.target.closest && ev.target.closest("a[data-tunnel], a[data-open]");
    if (!a) return;
    var id = a.dataset.tunnel || a.dataset.open;
    if (openTunnel(id, true)) {
      ev.preventDefault();
      history.replaceState(null, "", "#" + id);
    }
  });

  var rawBox = document.getElementById("raw-box");
  if (rawBox) rawBox.addEventListener("toggle", function () { renderRaw(state.report); });

  var bc = null;
  try { bc = new BroadcastChannel("egress-ui"); } catch (e) { bc = null; }
  if (bc) bc.onmessage = function (ev) { if (ev.data === "logout") toLogin(); };
  var logout = document.getElementById("logout");
  if (logout) logout.addEventListener("submit", function () { state.stopped = true; if (bc) bc.postMessage("logout"); });

  document.addEventListener("visibilitychange", function () {
    if (document.visibilityState === "visible") reconnectNow();
  });
  window.addEventListener("online", reconnectNow);
  window.addEventListener("pageshow", function (ev) { if (ev.persisted) reconnectNow(); });

  // ---------- start ----------

  var init = document.getElementById("initial");
  if (init) {
    try {
      var first = JSON.parse(init.textContent);
      // The sections are already rendered by the server — remember them so as not to replace them needlessly.
      Object.keys(first.sections || {}).forEach(function (k) { state.lastSections[k] = first.sections[k]; });
      first.sections = {};
      apply(first);
    } catch (e) { /* no initial data — wait for the socket */ }
  }
  setLive("", t("ui.js.connecting"));
  if (location.hash.indexOf("#t-") === 0) openTunnel(location.hash.slice(1), false);
  updateTimes();
  setInterval(function () { updateTimes(); refreshLive(); }, 1000);
  setInterval(checkSession, 60000);
  connect();
})();
