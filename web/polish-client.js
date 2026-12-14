/*
 * polish-client.js — reports test results from the page to the polish server.
 *
 * Include it as early as possible (before your tests and before other
 * scripts) so console output and errors are captured from the start:
 *
 *   <script src="polish-client.js"></script>
 *
 * The callback URL comes from the ?cb=... query parameter and is exposed as
 * window.callbackurl. When there is no cb parameter every call is a no-op, so
 * the page still works when opened by hand.
 *
 * API (window.polish):
 *   polish.test({suite, name, status, durationMs, error, logs})  one finished test
 *   await polish.run(suite, name, fn)     runs fn, times it and reports it
 *   polish.progress(done, total, current) optional; sent with heartbeats
 *   polish.log(level, message)            extra log line
 *   polish.env(extra)                     merge extra fields into the start env
 *   await polish.result({status, summary, extra})   final message; ends the run
 *
 * Wire format: contract v1, see README.md.
 */
(function () {
  "use strict";

  var params = new URLSearchParams(location.search);
  var cb = params.get("cb");
  window.callbackurl = cb;

  var seq = 0;
  var startedAt = Date.now();
  var tests = [];          // every reported test, for the summary
  var pendingTests = [];   // not yet sent
  var pendingLogs = [];    // not yet sent
  var progress = { done: 0, total: 0, current: "" };
  var extraEnv = {};
  var finished = false;
  var longTasks = { count: 0, totalMs: 0, maxMs: 0 };
  var heartbeatTimer = null;
  var flushTimer = null;
  var HEARTBEAT_MS = 15000;
  var FLUSH_MS = 1000;
  var KEEPALIVE_LIMIT = 60000; // fetch keepalive bodies are capped at 64 KiB

  // ------------------------------------------------------------ transport

  // text/plain keeps requests "simple" (no CORS preflight); the server
  // parses the body as JSON whatever the content type.
  function post(msg, opts) {
    if (!cb) return Promise.resolve();
    msg.v = 1;
    msg.seq = ++seq;
    msg.ts = Date.now();
    var body;
    try {
      body = JSON.stringify(msg, safeReplacer());
    } catch (e) {
      body = JSON.stringify({ v: 1, seq: msg.seq, ts: msg.ts, type: "log",
        entries: [{ level: "error", ts: Date.now(), message: "polish: could not serialise " + msg.type + ": " + e }] });
    }
    if (opts && opts.beacon && navigator.sendBeacon && body.length < KEEPALIVE_LIMIT) {
      if (navigator.sendBeacon(cb, new Blob([body], { type: "text/plain" }))) return Promise.resolve();
    }
    var init = { method: "POST", body: body, headers: { "Content-Type": "text/plain" }, mode: "cors", credentials: "omit" };
    if (body.length < KEEPALIVE_LIMIT) init.keepalive = true;
    return origFetch(cb, init).catch(function () {
      // One retry for transient failures (e.g. adb reverse being re-applied).
      return new Promise(function (r) { setTimeout(r, 1000); }).then(function () {
        delete init.keepalive;
        return origFetch(cb, init);
      });
    }).catch(function () {});
  }
  var origFetch = window.fetch ? window.fetch.bind(window) : null;

  function safeReplacer() {
    var seen = new WeakSet();
    return function (key, value) {
      if (typeof value === "bigint") return value.toString() + "n";
      if (value instanceof Error) return { name: value.name, message: value.message, stack: value.stack };
      if (typeof value === "function") return "[function " + (value.name || "anonymous") + "]";
      if (typeof Element !== "undefined" && value instanceof Element) return "<" + value.tagName.toLowerCase() + ">";
      if (value && typeof value === "object") {
        if (seen.has(value)) return "[circular]";
        seen.add(value);
      }
      return value;
    };
  }

  function flush(opts) {
    if (!cb) return Promise.resolve();
    var ps = [];
    if (pendingTests.length) {
      ps.push(post({ type: "test", tests: pendingTests.splice(0) }, opts));
    }
    if (pendingLogs.length) {
      ps.push(post({ type: "log", entries: pendingLogs.splice(0) }, opts));
    }
    return Promise.all(ps);
  }

  function scheduleFlush() {
    if (!flushTimer) {
      flushTimer = setTimeout(function () { flushTimer = null; flush(); }, FLUSH_MS);
    }
  }

  // ------------------------------------------------------------- capture

  function fmt(arg) {
    if (typeof arg === "string") return arg;
    if (arg instanceof Error) return (arg.stack || arg.name + ": " + arg.message);
    try { return JSON.stringify(arg, safeReplacer()); } catch (e) { return String(arg); }
  }

  function addLog(entry) {
    if (!cb || finished) return;
    entry.ts = entry.ts || Date.now();
    if (entry.message && entry.message.length > 20000) entry.message = entry.message.slice(0, 20000) + "…[truncated]";
    pendingLogs.push(entry);
    if (pendingLogs.length >= 200) flush(); else scheduleFlush();
  }

  ["log", "info", "warn", "error", "debug", "trace", "assert"].forEach(function (level) {
    var orig = console[level];
    if (!orig) return;
    console[level] = function () {
      try {
        var args = Array.prototype.slice.call(arguments);
        if (level === "assert") {
          if (args[0]) return orig.apply(console, arguments);
          args = ["Assertion failed:"].concat(args.slice(1));
        }
        var entry = { level: level === "assert" ? "error" : level, message: args.map(fmt).join(" ") };
        if (level === "trace" || level === "error") entry.stack = new Error().stack;
        addLog(entry);
      } catch (e) { /* never break the page */ }
      return orig.apply(console, arguments);
    };
  });

  window.addEventListener("error", function (ev) {
    if (ev.error || ev.message) {
      addLog({ level: "uncaught", message: ev.message || String(ev.error), source: ev.filename || "",
        line: ev.lineno || 0, col: ev.colno || 0, stack: ev.error && ev.error.stack || "" });
    } else if (ev.target && ev.target !== window) {
      // Resource load failure (img/script/link).
      addLog({ level: "error", message: "failed to load <" + (ev.target.tagName || "?").toLowerCase() + "> " + (ev.target.src || ev.target.href || "") });
    }
  }, true);

  window.addEventListener("unhandledrejection", function (ev) {
    var r = ev.reason;
    addLog({ level: "unhandledrejection", message: r && r.message ? r.message : fmt(r), stack: r && r.stack || "" });
  });

  document.addEventListener("securitypolicyviolation", function (ev) {
    addLog({ level: "csp", message: ev.violatedDirective + " blocked " + ev.blockedURI, source: ev.sourceFile || "", line: ev.lineNumber || 0, col: ev.columnNumber || 0 });
  });

  if (window.ReportingObserver) {
    try {
      new ReportingObserver(function (reports) {
        reports.forEach(function (r) {
          addLog({ level: "report", message: r.type + ": " + (r.body && (r.body.message || r.body.id) || ""),
            source: r.body && r.body.sourceFile || "", line: r.body && r.body.lineNumber || 0, col: r.body && r.body.columnNumber || 0 });
        });
      }, { types: ["deprecation", "intervention", "crash"], buffered: true }).observe();
    } catch (e) {}
  }

  if (window.PerformanceObserver) {
    try {
      new PerformanceObserver(function (list) {
        list.getEntries().forEach(function (e) {
          longTasks.count++;
          longTasks.totalMs += e.duration;
          longTasks.maxMs = Math.max(longTasks.maxMs, e.duration);
        });
      }).observe({ type: "longtask", buffered: true });
    } catch (e) {}
  }

  // ---------------------------------------------------------- environment

  function memory() {
    var m = performance && performance.memory;
    var out = {};
    if (m) {
      out.usedJSHeapSize = m.usedJSHeapSize;
      out.totalJSHeapSize = m.totalJSHeapSize;
      out.jsHeapSizeLimit = m.jsHeapSizeLimit;
    }
    if (navigator.deviceMemory) out.deviceMemoryGB = navigator.deviceMemory;
    return out;
  }

  function webgl() {
    try {
      var c = document.createElement("canvas");
      var gl = c.getContext("webgl2") || c.getContext("webgl");
      if (!gl) return null;
      var dbg = gl.getExtension("WEBGL_debug_renderer_info");
      return {
        version: gl.getParameter(gl.VERSION),
        vendor: dbg ? gl.getParameter(dbg.UNMASKED_VENDOR_WEBGL) : gl.getParameter(gl.VENDOR),
        renderer: dbg ? gl.getParameter(dbg.UNMASKED_RENDERER_WEBGL) : gl.getParameter(gl.RENDERER),
        webgl2: typeof WebGL2RenderingContext !== "undefined" && gl instanceof WebGL2RenderingContext
      };
    } catch (e) { return null; }
  }

  function features() {
    var f = {};
    function has(name, test) { try { f[name] = !!test(); } catch (e) { f[name] = false; } }
    has("serviceWorker", function () { return "serviceWorker" in navigator; });
    has("indexedDB", function () { return window.indexedDB; });
    has("webAssembly", function () { return window.WebAssembly; });
    has("sharedArrayBuffer", function () { return window.SharedArrayBuffer; });
    has("crossOriginIsolated", function () { return window.crossOriginIsolated; });
    has("webGPU", function () { return navigator.gpu; });
    has("offscreenCanvas", function () { return window.OffscreenCanvas; });
    has("webCodecs", function () { return window.VideoDecoder; });
    has("webTransport", function () { return window.WebTransport; });
    has("compressionStream", function () { return window.CompressionStream; });
    has("clipboard", function () { return navigator.clipboard; });
    has("bluetooth", function () { return navigator.bluetooth; });
    has("usb", function () { return navigator.usb; });
    has("cssContainerQueries", function () { return CSS.supports("container-type: inline-size"); });
    has("cssHas", function () { return CSS.supports("selector(:has(a))"); });
    has("viewTransitions", function () { return document.startViewTransition; });
    has("secureContext", function () { return window.isSecureContext; });
    return f;
  }

  function navTiming() {
    try {
      var n = performance.getEntriesByType("navigation")[0];
      if (!n) return null;
      return { type: n.type, protocol: n.nextHopProtocol, ttfbMs: n.responseStart - n.startTime,
        domContentLoadedMs: n.domContentLoadedEventEnd - n.startTime, loadMs: n.loadEventEnd - n.startTime,
        transferSize: n.transferSize, decodedBodySize: n.decodedBodySize };
    } catch (e) { return null; }
  }

  function collectEnv() {
    var env = {
      userAgent: navigator.userAgent,
      url: location.href.replace(/([?&])cb=[^&]*/, "$1cb=…"),
      referrer: document.referrer,
      language: navigator.language,
      languages: navigator.languages,
      timezone: (Intl.DateTimeFormat().resolvedOptions() || {}).timeZone,
      viewport: { width: innerWidth, height: innerHeight, visualScale: window.visualViewport && visualViewport.scale },
      screen: { width: screen.width, height: screen.height, colorDepth: screen.colorDepth,
        orientation: screen.orientation && screen.orientation.type },
      devicePixelRatio: window.devicePixelRatio,
      hardwareConcurrency: navigator.hardwareConcurrency,
      deviceMemory: navigator.deviceMemory,
      maxTouchPoints: navigator.maxTouchPoints,
      cookieEnabled: navigator.cookieEnabled,
      online: navigator.onLine,
      connection: navigator.connection ? { effectiveType: navigator.connection.effectiveType,
        downlink: navigator.connection.downlink, rtt: navigator.connection.rtt, saveData: navigator.connection.saveData } : null,
      prefersColorScheme: matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light",
      prefersReducedMotion: matchMedia("(prefers-reduced-motion: reduce)").matches,
      webgl: webgl(),
      features: features(),
      memory: memory(),
      pageLoad: navTiming()
    };
    for (var k in extraEnv) env[k] = extraEnv[k];
    var uad = navigator.userAgentData;
    if (!uad) return Promise.resolve(env);
    env.userAgentData = { brands: uad.brands, mobile: uad.mobile, platform: uad.platform };
    if (!uad.getHighEntropyValues) return Promise.resolve(env);
    return uad.getHighEntropyValues(["fullVersionList", "platformVersion", "model", "architecture", "bitness", "wow64", "formFactors"])
      .then(function (h) { for (var k in h) env.userAgentData[k] = h[k]; return env; })
      .catch(function () { return env; });
  }

  // ---------------------------------------------------------------- API

  function errorObj(err) {
    if (err == null) return undefined;
    if (typeof err === "string") return { message: err };
    var o = { message: err.message || String(err), stack: err.stack || "" };
    if ("expected" in err) o.expected = err.expected;
    if ("actual" in err) o.actual = err.actual;
    return o;
  }

  var polish = {
    enabled: !!cb,

    env: function (extra) { for (var k in extra) extraEnv[k] = extra[k]; },

    test: function (t) {
      if (finished) return;
      var rec = {
        suite: t.suite || "", name: t.name || "(unnamed)", status: t.status || "pass",
        durationMs: t.durationMs || 0, error: errorObj(t.error), logs: t.logs
      };
      tests.push(rec);
      progress.done = tests.length;
      if (cb) { pendingTests.push(rec); if (pendingTests.length >= 50) flush(); else scheduleFlush(); }
    },

    run: function (suite, name, fn) {
      var t0 = performance.now();
      progress.current = (suite ? suite + " › " : "") + name;
      return Promise.resolve().then(fn).then(function () {
        polish.test({ suite: suite, name: name, status: "pass", durationMs: performance.now() - t0 });
      }, function (err) {
        polish.test({ suite: suite, name: name, status: "fail", durationMs: performance.now() - t0, error: err });
      });
    },

    progress: function (done, total, current) {
      progress.done = done; progress.total = total;
      if (current !== undefined) progress.current = current;
    },

    log: function (level, message) { addLog({ level: level || "log", message: fmt(message) }); },

    result: function (r) {
      r = r || {};
      if (finished) return Promise.resolve();
      var summary = r.summary || {
        total: tests.length,
        passed: tests.filter(function (t) { return t.status === "pass"; }).length,
        failed: tests.filter(function (t) { return t.status === "fail" || t.status === "error"; }).length,
        skipped: tests.filter(function (t) { return t.status === "skip"; }).length
      };
      if (summary.durationMs == null) summary.durationMs = Date.now() - startedAt;
      var status = r.status || (summary.failed > 0 ? "fail" : "pass");
      clearInterval(heartbeatTimer);
      return flush().then(function () {
        finished = true;
        var msg = { type: "result", status: status, summary: summary, memory: memory(),
          performance: { longTasks: longTasks, measures: measures(), pageLoad: navTiming() } };
        if (r.extra) msg.extra = r.extra;
        return post(msg);
      });
    }
  };

  function measures() {
    try {
      return performance.getEntriesByType("measure").slice(0, 500).map(function (m) {
        return { name: m.name, startMs: m.startTime, durationMs: m.duration };
      });
    } catch (e) { return []; }
  }

  window.polish = polish;

  // ------------------------------------------------------------ lifecycle

  if (cb) {
    var sendStart = function () {
      collectEnv().then(function (env) { post({ type: "start", env: env }); });
    };
    if (document.readyState === "complete") sendStart();
    else window.addEventListener("load", sendStart, { once: true });

    heartbeatTimer = setInterval(function () {
      if (!finished) post({ type: "heartbeat", progress: progress, memory: memory() });
    }, HEARTBEAT_MS);

    // Last-chance delivery if the page is being torn down.
    window.addEventListener("pagehide", function () { if (!finished) flush({ beacon: true }); });
    document.addEventListener("visibilitychange", function () {
      if (document.visibilityState === "hidden" && !finished) flush({ beacon: true });
    });
  }
})();
