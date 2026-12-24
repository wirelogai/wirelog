import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const sdkSource = fs.readFileSync(new URL("../public/wirelog.js", import.meta.url), "utf8");

function createStorage(seed = {}) {
  const map = new Map(Object.entries(seed));
  return {
    getItem(key) { return map.has(key) ? String(map.get(key)) : null; },
    setItem(key, value) { map.set(key, String(value)); },
    removeItem(key) { map.delete(key); },
  };
}

// buildEnv mirrors the existing wirelog_sdk.test.mjs helper but adds:
//   * scriptAttrs.data-rl-* support (passed through unchanged)
//   * a clock hook (window.__wirelogClock) advanced by env.advanceClock(ms)
function buildEnv(opts = {}) {
  const localStorage = opts.localStorage || createStorage();
  const sessionStorage = opts.sessionStorage || createStorage();
  const listeners = { window: {}, document: {} };
  function addListener(scope, type, fn) {
    if (!listeners[scope][type]) listeners[scope][type] = [];
    listeners[scope][type].push(fn);
  }
  function trigger(scope, type) {
    const fns = listeners[scope][type] || [];
    for (const fn of fns) fn();
  }

  let currentURL = new URL(opts.locationHref || "https://app.example.com/");
  const location = {
    get href() { return currentURL.href; },
    set href(next) { currentURL = new URL(next, currentURL.href); },
    get search() { return currentURL.search; },
    get origin() { return currentURL.origin; },
  };

  const history = {
    pushState() {},
    replaceState() {},
  };

  const attrs = Object.assign(
    { "data-key": "pk_test", "data-auto": "false" },
    opts.scriptAttrs || {},
  );

  const document = {
    title: "Test",
    referrer: "",
    visibilityState: "visible",
    currentScript: {
      tagName: "SCRIPT",
      src: "https://cdn.example.com/public/wirelog.js",
      getAttribute(name) {
        return Object.prototype.hasOwnProperty.call(attrs, name) ? attrs[name] : null;
      },
    },
    addEventListener(type, fn) { addListener("document", type, fn); },
  };

  const xhrRequests = [];
  const xhrResponses = Array.isArray(opts.xhrResponses) ? opts.xhrResponses.slice() : [];

  class FakeXMLHttpRequest {
    constructor() {
      this.readyState = 0; this.status = 0; this.headers = {};
      this.onreadystatechange = null; this.onerror = null; this.ontimeout = null;
      this.timeout = 0; this.method = ""; this.url = ""; this.body = "";
      this._respHeaders = {};
    }
    open(method, url) { this.method = method; this.url = url; }
    setRequestHeader(name, value) { this.headers[name] = value; }
    getResponseHeader(name) {
      const lower = String(name).toLowerCase();
      for (const k in this._respHeaders) {
        if (k.toLowerCase() === lower) return this._respHeaders[k];
      }
      return null;
    }
    send(body) {
      this.body = body;
      xhrRequests.push({ method: this.method, url: this.url, body, headers: { ...this.headers } });
      const resp = xhrResponses.length ? xhrResponses.shift() : { status: 200 };
      if (resp && resp.error) {
        if (typeof this.onerror === "function") this.onerror(new Error("net"));
        return;
      }
      this.status = resp && typeof resp.status === "number" ? resp.status : 200;
      this._respHeaders = (resp && resp.headers) || {};
      this.readyState = 4;
      if (typeof this.onreadystatechange === "function") this.onreadystatechange();
    }
  }

  const navigator = { language: "en-US" };
  if (opts.sendBeacon !== false) navigator.sendBeacon = () => true;

  let timerID = 1;
  const timeouts = new Map();
  function setTimeoutMock(fn) { const id = timerID++; timeouts.set(id, fn); return id; }
  function clearTimeoutMock(id) { timeouts.delete(id); }
  function runAllTimers() {
    const pending = Array.from(timeouts.entries());
    timeouts.clear();
    for (const [, fn] of pending) fn();
  }

  // Injectable clock — start at 1.7e12 (2023-ish ms since epoch).
  let clockMs = opts.clockStartMs || 1_700_000_000_000;

  const windowObj = {
    location, history, navigator, localStorage, sessionStorage,
    addEventListener(type, fn) { addListener("window", type, fn); },
    setInterval() { return timerID++; },
    setTimeout: setTimeoutMock,
    clearTimeout: clearTimeoutMock,
    screen: { width: 1920, height: 1080 },
    __wirelogClock: () => clockMs,
  };
  windowObj.window = windowObj;

  const context = vm.createContext({
    window: windowObj, document, navigator, location, history,
    localStorage, sessionStorage, XMLHttpRequest: FakeXMLHttpRequest,
    URL, URLSearchParams, Blob, Intl, Math, Date,
    screen: windowObj.screen,
    crypto: globalThis.crypto,
    setInterval: windowObj.setInterval,
    setTimeout: windowObj.setTimeout,
    clearTimeout: windowObj.clearTimeout,
    console,
  });

  vm.runInContext(sdkSource, context, { filename: "public/wirelog.js" });

  return {
    window: windowObj, xhrRequests, runAllTimers,
    advanceClock: (ms) => { clockMs += ms; },
    triggerWindow(type) { trigger("window", type); },
    triggerDocument(type) { trigger("document", type); },
  };
}

test("default rate limit is active — 100-event flood drops most", () => {
  const env = buildEnv();
  for (let i = 0; i < 100; i++) {
    env.window.wirelog.track("flood");
  }
  const stats = env.window.wirelog.rateLimitStats();
  // burst=10 → first 10 pass, remaining 90 dropped at burst layer.
  assert.equal(stats.droppedBurst, 90);
});

test("data-rl-disabled bypasses all checks", () => {
  const env = buildEnv({ scriptAttrs: { "data-key": "pk_test", "data-auto": "false", "data-rl-disabled": "1" } });
  for (let i = 0; i < 1000; i++) {
    env.window.wirelog.track("test");
  }
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedBurst + stats.droppedPerMinute + stats.droppedPerHour + stats.droppedPerDay, 0);
});

test("burst refills as the clock advances", () => {
  const env = buildEnv({ scriptAttrs: { "data-key": "pk_test", "data-auto": "false", "data-rl-burst": "5", "data-rl-eps": "1" } });
  for (let i = 0; i < 5; i++) env.window.wirelog.track("t");
  env.window.wirelog.track("t"); // dropped
  let s = env.window.wirelog.rateLimitStats();
  assert.equal(s.droppedBurst, 1);

  env.advanceClock(3000); // refill 3 tokens
  for (let i = 0; i < 3; i++) env.window.wirelog.track("t");
  env.window.wirelog.track("t"); // dropped
  s = env.window.wirelog.rateLimitStats();
  assert.equal(s.droppedBurst, 2);
});

test("per-minute window blocks beyond limit", () => {
  const env = buildEnv({
    scriptAttrs: {
      "data-key": "pk_test",
      "data-auto": "false",
      "data-rl-burst": "1000",
      "data-rl-eps": "1000",
      "data-rl-per-min": "5",
    },
  });
  for (let i = 0; i < 5; i++) env.window.wirelog.track("t");
  env.window.wirelog.track("t");
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedPerMinute, 1);
});

test("per-hour window blocks sustained drip", () => {
  const env = buildEnv({
    scriptAttrs: {
      "data-key": "pk_test",
      "data-auto": "false",
      "data-rl-burst": "1000",
      "data-rl-eps": "1000",
      "data-rl-per-min": "1000",
      "data-rl-per-hour": "10",
    },
  });
  for (let i = 0; i < 10; i++) env.window.wirelog.track("t");
  env.window.wirelog.track("t");
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedPerHour, 1);
});

test("payload size cap rejects oversize events", () => {
  // Threshold chosen to comfortably accept a no-prop event (event has ~300
  // bytes of identity + auto-context) but reject a 5 KiB blob.
  const env = buildEnv({
    scriptAttrs: {
      "data-key": "pk_test",
      "data-auto": "false",
      "data-rl-max-bytes": "1024",
    },
  });
  env.window.wirelog.track("small");
  env.window.wirelog.track("big", { blob: "x".repeat(5000) });
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedPayloadSize, 1);
});

test("identify also consumes from the bucket", () => {
  const env = buildEnv({ scriptAttrs: { "data-key": "pk_test", "data-auto": "false", "data-rl-burst": "3", "data-rl-eps": "1" } });
  env.window.wirelog.identify("user_a");
  env.window.wirelog.identify("user_b");
  env.window.wirelog.identify("user_c");
  env.window.wirelog.identify("user_d"); // dropped — burst exhausted
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedBurst, 1);
});

test("configureRateLimit overrides the limiter and resets state", () => {
  const env = buildEnv();
  env.window.wirelog.configureRateLimit({ burst: 3, eventsPerSecond: 0.001 });
  for (let i = 0; i < 3; i++) env.window.wirelog.track("t");
  env.window.wirelog.track("t");
  assert.equal(env.window.wirelog.rateLimitStats().droppedBurst, 1);
});

test("configureRateLimit({ disabled: true }) bypasses checks", () => {
  const env = buildEnv();
  env.window.wirelog.configureRateLimit({ disabled: true });
  for (let i = 0; i < 50; i++) env.window.wirelog.track("t");
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedBurst + stats.droppedPerMinute, 0);
});

test("unserializable event (circular ref) is dropped, not queued", () => {
  const env = buildEnv();
  const circular = {};
  circular.self = circular;
  env.window.wirelog.track("broken", { c: circular });
  // No XHR/Beacon should fire — the event must never reach the queue.
  env.runAllTimers();
  assert.equal(env.xhrRequests.length, 0);
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedPayloadSize, 1);
});

test("unserializable event (BigInt) is dropped, not queued", () => {
  const env = buildEnv();
  env.window.wirelog.track("broken", { big: BigInt(123) });
  env.runAllTimers();
  assert.equal(env.xhrRequests.length, 0);
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedPayloadSize, 1);
});

test("unserializable still rejected when rate limit is disabled", () => {
  const env = buildEnv({ scriptAttrs: { "data-key": "pk_test", "data-auto": "false", "data-rl-disabled": "1" } });
  const circular = {};
  circular.self = circular;
  env.window.wirelog.track("broken", { c: circular });
  env.runAllTimers();
  assert.equal(env.xhrRequests.length, 0);
  const stats = env.window.wirelog.rateLimitStats();
  assert.equal(stats.droppedPayloadSize, 1);
});

test("Retry-After header is parsed and used for backoff", () => {
  const env = buildEnv({
    sendBeacon: false,
    xhrResponses: [
      { status: 429, headers: { "Retry-After": "5" } },
      { status: 200 },
    ],
    scriptAttrs: { "data-key": "pk_test", "data-auto": "false", "data-rl-disabled": "1" },
  });
  env.window.wirelog.track("e1");
  env.window.wirelog.flush();
  // First request should have hit /track and gotten 429.
  assert.ok(env.xhrRequests.length >= 1);
  // The next attempt is scheduled via setTimeout — fire it.
  env.runAllTimers();
  // After timer fires, the retry should have run successfully.
  assert.ok(env.xhrRequests.length >= 2);
});
