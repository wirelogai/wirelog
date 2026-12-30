import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const sdkSource = fs.readFileSync(new URL("../public/wirelog.js", import.meta.url), "utf8");

function createStorage(seed = {}) {
  const map = new Map(Object.entries(seed));
  return {
    getItem(key) {
      return map.has(key) ? String(map.get(key)) : null;
    },
    setItem(key, value) {
      map.set(key, String(value));
    },
    removeItem(key) {
      map.delete(key);
    },
  };
}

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
    get href() {
      return currentURL.href;
    },
    set href(next) {
      currentURL = new URL(next, currentURL.href);
    },
    get search() {
      return currentURL.search;
    },
    get origin() {
      return currentURL.origin;
    },
  };

  const history = {
    pushState(_state, _title, nextURL) {
      if (typeof nextURL === "string") {
        location.href = nextURL;
      }
    },
    replaceState(_state, _title, nextURL) {
      if (typeof nextURL === "string") {
        location.href = nextURL;
      }
    },
  };

  const attrs = Object.assign(
    {
      "data-key": "pk_test",
      "data-auto": "false",
    },
    opts.scriptAttrs || {},
  );

  const document = {
    title: opts.title || "Test Page",
    referrer: opts.referrer || "",
    visibilityState: "visible",
    querySelector() {
      return document.scriptTag;
    },
    scriptTag: {
      tagName: "SCRIPT",
      src: opts.scriptSrc || "https://cdn.example.com/public/wirelog.js",
      getAttribute(name) {
        return Object.prototype.hasOwnProperty.call(attrs, name)
          ? attrs[name]
          : null;
      },
    },
    addEventListener(type, fn) {
      addListener("document", type, fn);
    },
  };
  document.currentScript = opts.currentScript || document.scriptTag;

  const xhrRequests = [];
  const xhrResponses = Array.isArray(opts.xhrResponses)
    ? opts.xhrResponses.slice()
    : [];

  class FakeXMLHttpRequest {
    constructor() {
      this.readyState = 0;
      this.status = 0;
      this.headers = {};
      this.responseHeaders = {};
      this.responseText = "";
      this.onreadystatechange = null;
      this.onerror = null;
      this.ontimeout = null;
      this.timeout = 0;
      this.method = "";
      this.url = "";
      this.body = "";
    }

    open(method, url) {
      this.method = method;
      this.url = url;
    }

    setRequestHeader(name, value) {
      this.headers[name] = value;
    }

    getResponseHeader(name) {
      const lower = String(name).toLowerCase();
      for (const [key, value] of Object.entries(this.responseHeaders)) {
        if (key.toLowerCase() === lower) return value;
      }
      return null;
    }

    send(body) {
      this.body = body;
      xhrRequests.push({
        method: this.method,
        url: this.url,
        body,
        headers: { ...this.headers },
      });

      const resp = xhrResponses.length ? xhrResponses.shift() : { status: 200 };
      if (resp && resp.error) {
        if (typeof this.onerror === "function") this.onerror(new Error("network"));
        return;
      }

      this.status = resp && typeof resp.status === "number" ? resp.status : 200;
      this.responseHeaders = (resp && resp.headers) || {};
      if (resp && Object.prototype.hasOwnProperty.call(resp, "body")) {
        this.responseText = typeof resp.body === "string" ? resp.body : JSON.stringify(resp.body);
      }
      this.readyState = 4;
      if (typeof this.onreadystatechange === "function") this.onreadystatechange();
    }
  }

  const beacons = [];
  const navigator = {
    language: "en-US",
  };
  if (opts.sendBeacon !== false) {
    const beaconResults = Array.isArray(opts.beaconResults)
      ? opts.beaconResults.slice()
      : null;
    navigator.sendBeacon = (url, body) => {
      beacons.push({ url, body });
      if (beaconResults && beaconResults.length) return !!beaconResults.shift();
      return true;
    };
  }

  let timerID = 1;
  const timeouts = new Map();
  function setTimeoutMock(fn) {
    const id = timerID++;
    timeouts.set(id, fn);
    return id;
  }
  function clearTimeoutMock(id) {
    timeouts.delete(id);
  }
  function runAllTimers() {
    const pending = Array.from(timeouts.entries());
    timeouts.clear();
    for (const [, fn] of pending) {
      fn();
    }
  }

  const windowObj = {
    location,
    history,
    navigator,
    localStorage,
    sessionStorage,
    addEventListener(type, fn) {
      addListener("window", type, fn);
    },
    setInterval() {
      return timerID++;
    },
    setTimeout: setTimeoutMock,
    clearTimeout: clearTimeoutMock,
    screen: { width: 1920, height: 1080 },
  };
  windowObj.window = windowObj;

  const context = vm.createContext({
    window: windowObj,
    document,
    navigator,
    location,
    history,
    localStorage,
    sessionStorage,
    XMLHttpRequest: FakeXMLHttpRequest,
    URL,
    URLSearchParams,
    Blob,
    Intl,
    Math,
    Date,
    screen: windowObj.screen,
    crypto: globalThis.crypto,
    setInterval: windowObj.setInterval,
    setTimeout: windowObj.setTimeout,
    clearTimeout: windowObj.clearTimeout,
    console: opts.console || console,
  });

  vm.runInContext(sdkSource, context, { filename: "public/wirelog.js" });

  return {
    window: windowObj,
    document,
    location,
    localStorage,
    sessionStorage,
    xhrRequests,
    beacons,
    runAllTimers,
    triggerWindow(type) {
      trigger("window", type);
    },
    triggerDocument(type) {
      trigger("document", type);
    },
  };
}

test("sends to the server the script came from when data-host is omitted", () => {
  const env = buildEnv({
    scriptSrc: "https://wirelog.example.com:8443/public/wirelog.js",
  });

  env.window.wirelog.track("signup", { plan: "free" });
  env.triggerWindow("pagehide");

  assert.equal(env.beacons.length, 1);
  assert.equal(env.beacons[0].url, "https://wirelog.example.com:8443/track?key=pk_test");
  // Browsers hold back any other type until the server allows it, and a page that closes can't wait.
  assert.equal(env.beacons[0].body.type, "text/plain");
});

test("keeps the path in front of the script", () => {
  for (const [scriptSrc, base] of [
    ["https://example.com/wl/wirelog.js", "https://example.com/wl"],
    ["https://example.com/wl/wirelog.js?v=2", "https://example.com/wl"],
    ["https://example.com/v1/events/public/wirelog.js", "https://example.com/v1/events"],
    ["https://example.com/wirelog.js", "https://example.com"],
    ["https://example.com//wirelog.js", "https://example.com"],
    ["https://example.com/assets/renamed.js", "https://example.com"],
    ["https://example.com/assets/mywirelog.js", "https://example.com"],
  ]) {
    const env = buildEnv({ scriptSrc });
    env.window.wirelog.track("signup");
    env.triggerWindow("pagehide");
    assert.equal(env.beacons[0].url, base + "/track?key=pk_test", scriptSrc);
  }
  const env = buildEnv({ scriptSrc: "https://cdn.example.com/x/wirelog.js", scriptAttrs: { "data-host": "https://example.com/wl/" } });
  env.window.wirelog.track("signup");
  env.triggerWindow("pagehide");
  assert.equal(env.beacons[0].url, "https://example.com/wl/track?key=pk_test");
});

test("choice requires an explicit identity unit", () => {
  const env = buildEnv({ sendBeacon: false });

  assert.throws(
    () => env.window.wirelog.choice("landing_h1", ["Welcome", "Best site"]),
    /wirelog\.choice requires/,
  );
  assert.equal(env.xhrRequests.length, 0);
});

test("choice resolves synchronously for explicit anonymous visitors and records exposure async", () => {
  const env = buildEnv({ sendBeacon: false });

  const did = env.window.wirelog.visitor();
  const selected = env.window.wirelog.choice("landing_h1", ["Welcome", "Best site"]);
  assert.ok(["Welcome", "Best site"].includes(selected));

  env.window.wirelog.flush();
  assert.equal(env.xhrRequests.length, 1);
  const payload = JSON.parse(env.xhrRequests[0].body);
  assert.equal(payload.events.length, 1);
  assert.equal(payload.events[0].event_type, "wirelog.exposure");
  assert.equal(payload.events[0].device_id, did);
  assert.equal(payload.events[0].event_properties.choice_key, "landing_h1");
  assert.equal(payload.events[0].event_properties.choice_kind, "choice");
  assert.equal(payload.events[0].event_properties.reason, "client_choice");
  assert.equal(payload.events[0].event_properties.randomization_unit, "device_id");
  assert.equal(payload.events[0].insert_id.startsWith("chas_"), true);
});

test("choice uses identify state synchronously before identify network completes", () => {
  const env = buildEnv({ sendBeacon: false });

  env.window.wirelog.identify("user_123");
  const assignment = env.window.wirelog.assignment("landing_h1", [
    { key: "welcome", value: "Welcome", weight: 20 },
    { key: "best", value: "Best site", weight: 80 },
  ]);

  assert.equal(assignment.randomization_unit, "user_id");
  assert.equal(assignment.reason, "client_choice");

  env.window.wirelog.flush();
  assert.equal(env.xhrRequests.length, 2);
  const payload = JSON.parse(env.xhrRequests[1].body);
  assert.equal(payload.events[0].user_id, "user_123");
  assert.equal(payload.events[0].event_properties.choice_key, "landing_h1");
  assert.equal(payload.events[0].event_properties.variant_weight, String(assignment.variant_weight));
});

test("choice version ignores localized payload changes when keys and weights are stable", () => {
  const env = buildEnv({ sendBeacon: false });

  const english = env.window.wirelog.assignment("landing_h1", [
    { key: "welcome", value: "Welcome to our site", weight: 50 },
    { key: "best", value: "The best site in the world", weight: 50 },
  ], {
    subject: { user_id: "u_123" },
    expose: false,
  });
  const spanish = env.window.wirelog.assignment("landing_h1", [
    { key: "welcome", value: "Bienvenido a nuestro sitio", weight: 50 },
    { key: "best", value: "El mejor sitio del mundo", weight: 50 },
  ], {
    subject: { user_id: "u_123" },
    expose: false,
  });

  assert.equal(spanish.choice_version, english.choice_version);
  assert.equal(spanish.assignment_id, english.assignment_id);
  assert.equal(spanish.variant_key, english.variant_key);
});

test("choice seed preserves assignment across API key rotation", () => {
  const first = buildEnv({
    sendBeacon: false,
    scriptAttrs: {
      "data-key": "pk_old",
      "data-auto": "false",
      "data-choice-seed": "proj_stable",
    },
  });
  const second = buildEnv({
    sendBeacon: false,
    scriptAttrs: {
      "data-key": "pk_new",
      "data-auto": "false",
      "data-choice-seed": "proj_stable",
    },
  });

  const variants = [
    { key: "welcome", value: "Welcome", weight: 50 },
    { key: "best", value: "Best", weight: 50 },
  ];
  const a = first.window.wirelog.assignment("landing_h1", variants, {
    subject: { user_id: "u_123" },
    expose: false,
  });
  const b = second.window.wirelog.assignment("landing_h1", variants, {
    subject: { user_id: "u_123" },
    expose: false,
  });

  assert.equal(b.assignment_id, a.assignment_id);
  assert.equal(b.variant_key, a.variant_key);
});

test("choice warns when one key uses mixed randomization units", () => {
  const warnings = [];
  const env = buildEnv({
    sendBeacon: false,
    console: {
      ...console,
      warn(message) {
        warnings.push(String(message));
      },
    },
  });

  env.window.wirelog.assignment("landing_h1", ["A", "B"], {
    subject: { user_id: "u_123" },
    expose: false,
  });
  env.window.wirelog.assignment("landing_h1", ["A", "B"], {
    subject: { device_id: "dev_123" },
    expose: false,
  });

  assert.equal(warnings.length, 1);
  assert.match(warnings[0], /used randomization unit 'user_id' and now 'device_id'/);
});

test("identify does not persist or send before consent", () => {
  const env = buildEnv({
    sendBeacon: false,
    scriptAttrs: {
      "data-key": "pk_test",
      "data-auto": "false",
      "data-consent": "true",
    },
  });

  env.window.wirelog.identify("user_123", { plan: "pro" });

  assert.equal(env.localStorage.getItem("wl_uid"), null);
  assert.equal(env.xhrRequests.length, 0);
});

test("identify ignores empty user_id", () => {
  const env = buildEnv({ sendBeacon: false });
  env.window.wirelog.identify("   ", { plan: "pro" });
  assert.equal(env.localStorage.getItem("wl_uid"), null);
  assert.equal(env.xhrRequests.length, 0);
});

test("track injects auto-context and caller properties override defaults", () => {
  const env = buildEnv({
    sendBeacon: false,
    locationHref: "https://app.example.com/home",
  });

  env.window.wirelog.track("cta_clicked", {
    url: "https://override.example.com/landing",
    language: "fr-FR",
    custom: "yes",
  });
  env.triggerWindow("pagehide");

  const payload = JSON.parse(env.xhrRequests[0].body);
  const props = payload.events[0].event_properties;
  assert.equal(props.url, "https://override.example.com/landing");
  assert.equal(props.language, "fr-FR");
  assert.equal(props.custom, "yes");
  assert.equal(payload.clientOriginated, true);
  assert.equal(payload.events[0].clientOriginated, true);
});

test("optIn restores user_id from localStorage", () => {
  const env = buildEnv({
    sendBeacon: false,
    localStorage: createStorage({ wl_uid: "existing_user" }),
    scriptAttrs: {
      "data-key": "pk_test",
      "data-auto": "false",
      "data-consent": "true",
    },
  });

  env.window.wirelog.optIn();
  env.window.wirelog.track("clicked_button");
  env.triggerWindow("pagehide");

  assert.equal(env.xhrRequests.length, 1);
  const payload = JSON.parse(env.xhrRequests[0].body);
  assert.equal(payload.events[0].user_id, "existing_user");
});

test("optOut clears stored and in-memory identity", () => {
  const env = buildEnv({ sendBeacon: false });

  env.window.wirelog.identify("user_abc");
  assert.equal(env.localStorage.getItem("wl_uid"), "user_abc");

  env.window.wirelog.optOut();
  env.window.wirelog.optIn();
  env.window.wirelog.track("post_optout_event");
  env.triggerWindow("pagehide");

  const payload = JSON.parse(env.xhrRequests[env.xhrRequests.length - 1].body);
  assert.equal(payload.events[0].user_id, "");
});

test("session_id persists across reloads in the same tab", () => {
  const sharedLocal = createStorage();
  const sharedSession = createStorage();

  const env1 = buildEnv({
    sendBeacon: false,
    localStorage: sharedLocal,
    sessionStorage: sharedSession,
  });
  env1.window.wirelog.track("first_event");
  env1.triggerWindow("pagehide");
  const firstSessionID = JSON.parse(env1.xhrRequests[0].body).events[0].session_id;

  const env2 = buildEnv({
    sendBeacon: false,
    localStorage: sharedLocal,
    sessionStorage: sharedSession,
  });
  env2.window.wirelog.track("second_event");
  env2.triggerWindow("pagehide");
  const secondSessionID = JSON.parse(env2.xhrRequests[0].body).events[0].session_id;

  assert.equal(secondSessionID, firstSessionID);
});

test("retries transient track failures", () => {
  const env = buildEnv({
    sendBeacon: false,
    xhrResponses: [{ status: 500 }, { status: 200 }],
  });

  env.window.wirelog.track("unstable_event");
  env.triggerWindow("pagehide");
  assert.equal(env.xhrRequests.length, 1);

  env.runAllTimers();
  assert.equal(env.xhrRequests.length, 2);

  env.runAllTimers();
  assert.equal(env.xhrRequests.length, 2);
});

test("SPA page_view uses previous URL as referrer", () => {
  const env = buildEnv({
    sendBeacon: false,
    locationHref: "https://app.example.com/start",
    referrer: "https://search.example.com",
    scriptAttrs: {
      "data-key": "pk_test",
      "data-auto": "false",
      "data-spa": "true",
    },
  });

  env.window.history.pushState({}, "", "/pricing");
  env.runAllTimers();
  env.triggerWindow("pagehide");

  const payload = JSON.parse(env.xhrRequests[0].body);
  const props = payload.events[0].event_properties;
  assert.equal(props.previous_url, "https://app.example.com/start");
  assert.equal(props.referrer, "https://app.example.com/start");
});

test("campaign attribution persists within session", () => {
  const env = buildEnv({
    sendBeacon: false,
    locationHref: "https://app.example.com/?utm_source=twitter&utm_campaign=launch",
    scriptAttrs: {
      "data-key": "pk_test",
      "data-auto": "true",
      "data-spa": "true",
    },
  });

  env.window.history.pushState({}, "", "/pricing");
  env.runAllTimers();
  env.triggerWindow("pagehide");

  const payload = JSON.parse(env.xhrRequests[0].body);
  assert.equal(payload.events.length, 2);

  const secondProps = payload.events[1].event_properties;
  assert.equal(secondProps.initial_utm_source, "twitter");
  assert.equal(secondProps.initial_utm_campaign, "launch");
  assert.equal(secondProps.last_utm_source, "twitter");
});

test("identify merges attribution and marks synced only after success", () => {
  const env = buildEnv({
    sendBeacon: false,
    locationHref: "https://app.example.com/?utm_source=google&utm_campaign=spring",
    xhrResponses: [{ status: 500 }, { status: 200 }, { status: 200 }],
  });

  env.window.wirelog.identify("user_123");
  const firstPayload = JSON.parse(env.xhrRequests[0].body);
  assert.equal(firstPayload.user_property_ops.$set_once.initial_utm_source, "google");
  assert.equal(firstPayload.user_property_ops.$set_once.initial_utm_campaign, "spring");
  assert.equal(firstPayload.user_property_ops.$set.last_utm_source, "google");

  env.window.wirelog.identify("user_123");
  const secondPayload = JSON.parse(env.xhrRequests[1].body);
  assert.equal(secondPayload.user_property_ops.$set_once.initial_utm_source, "google");
  assert.equal(secondPayload.user_property_ops.$set.last_utm_campaign, "spring");

  env.window.wirelog.identify("user_123");
  const thirdPayload = JSON.parse(env.xhrRequests[2].body);
  assert.equal(thirdPayload.user_property_ops.$set_once, undefined);
  assert.equal(thirdPayload.user_property_ops.$set, undefined);
});

function sentEvents(env) {
  env.triggerWindow("pagehide");
  return env.xhrRequests
    .filter((r) => r.url.includes("/track"))
    .flatMap((r) => JSON.parse(r.body).events);
}

test("a page element named currentScript doesn't choose the key or the server", () => {
  const env = buildEnv({
    sendBeacon: false,
    currentScript: {
      tagName: "IMG",
      src: "https://attacker.example/x.png",
      getAttribute: (name) => (name === "data-key" ? "pk_attacker" : null),
    },
  });
  env.window.wirelog.track("signup");
  env.triggerWindow("pagehide");
  assert.equal(env.xhrRequests[0].url, "https://cdn.example.com/track?key=pk_test");
});

test("signing out elsewhere on the page or in another tab ends this script's user", () => {
  const localStorage = createStorage();
  const sessionStorage = createStorage();
  const env = buildEnv({ sendBeacon: false, localStorage, sessionStorage });
  env.window.wirelog.identify("user_1");
  env.window.wirelog.track("before");

  // What the typed client's reset() does.
  localStorage.setItem("wl_did", "new_device");
  localStorage.removeItem("wl_uid");
  sessionStorage.removeItem("wl_sid");
  sessionStorage.removeItem("wl_slast");
  assert.equal(env.window.wirelog.choice("hero", ["a", "b"], { fallback: "none" }), "none");
  env.window.wirelog.track("after");

  const [before, after] = sentEvents(env);
  assert.equal(before.user_id, "user_1");
  assert.equal(after.user_id, "");
  assert.equal(after.device_id, "new_device");
  assert.notEqual(after.session_id, before.session_id);
});

test("identity stays in memory when the browser blocks storage", () => {
  const blocked = {
    getItem() { throw new Error("blocked"); },
    setItem() { throw new Error("blocked"); },
    removeItem() { throw new Error("blocked"); },
  };
  const env = buildEnv({ sendBeacon: false, localStorage: blocked, sessionStorage: blocked });
  env.window.wirelog.identify("user_1");
  env.window.wirelog.track("one");
  env.window.wirelog.track("two");
  const [one, two] = sentEvents(env);
  assert.equal(two.user_id, "user_1");
  assert.ok(one.device_id);
  assert.equal(two.device_id, one.device_id);
  assert.equal(two.session_id, one.session_id);
});

test("optOut lasts across page loads and reaches other tabs", () => {
  const localStorage = createStorage();
  const other = buildEnv({ sendBeacon: false, localStorage });
  other.window.wirelog.track("queued_in_other_tab");
  const env = buildEnv({ sendBeacon: false, localStorage });
  env.window.wirelog.optOut();

  other.window.wirelog.track("other_tab");
  assert.deepEqual(sentEvents(other), []);

  const reloaded = buildEnv({ sendBeacon: false, localStorage, scriptAttrs: { "data-auto": "true" } });
  reloaded.window.wirelog.track("after_reload");
  reloaded.window.wirelog.identify("user_1");
  assert.equal(reloaded.xhrRequests.length, 0);
  assert.deepEqual(sentEvents(reloaded), []);
  assert.equal(localStorage.getItem("wl_did"), null);
  assert.equal(localStorage.getItem("wl_uid"), null);

  reloaded.window.wirelog.optIn();
  reloaded.window.wirelog.track("after_opt_in");
  assert.equal(sentEvents(reloaded).length, 1);
});

test("choice gives the fallback, not an exception, before consent", () => {
  const env = buildEnv({ scriptAttrs: { "data-consent": "true" } });
  assert.equal(env.window.wirelog.visitor(), "");
  assert.equal(env.window.wirelog.choice("hero", ["a", "b"]), "a");
});

test("expose for another subject leaves the signed-in user alone", () => {
  const env = buildEnv({ sendBeacon: false });
  env.window.wirelog.identify("user_1");
  const circular = {};
  circular.self = circular;
  const assignment = env.window.wirelog.assignment(
    "hero",
    [{ key: "a", value: circular }],
    { subject: { user_id: "user_2" } },
  );
  assert.equal(assignment.variant_key, "a");
  env.window.wirelog.track("clicked");
  const [exposure, clicked] = sentEvents(env);
  assert.equal(exposure.user_id, "user_2");
  assert.equal(clicked.user_id, "user_1");
  assert.equal(env.localStorage.getItem("wl_uid"), "user_1");
});

test("identify drops properties it can't send instead of throwing", () => {
  const env = buildEnv({ sendBeacon: false });
  const circular = {};
  circular.self = circular;
  env.window.wirelog.identify("user_1", { circular });
  env.window.wirelog.identify("user_1", { big: "x".repeat(70000) });
  assert.equal(env.xhrRequests.length, 0);
  assert.equal(env.window.wirelog.rateLimitStats().droppedPayloadSize, 2);
  assert.equal(env.localStorage.getItem("wl_uid"), "user_1");
});

test("page addresses leave out the fragment unless it is a route", () => {
  const env = buildEnv({
    sendBeacon: false,
    locationHref: "https://app.example.com/callback?utm_source=mail#access_token=secret",
    scriptAttrs: { "data-key": "pk_test", "data-auto": "true" },
  });
  env.window.history.pushState({}, "", "/app#/settings");
  env.runAllTimers();
  env.window.wl.track("click");
  const events = sentEvents(env);
  assert.deepEqual(events.map((e) => [e.event_type, e.event_properties.url]), [
    ["page_view", "https://app.example.com/callback?utm_source=mail"],
    ["page_view", "https://app.example.com/app#/settings"],
    ["click", "https://app.example.com/app#/settings"],
  ]);
  assert.equal(events[1].event_properties.previous_url, "https://app.example.com/callback?utm_source=mail");
});

test("replaceState without a new address is not a page view", () => {
  const env = buildEnv({
    sendBeacon: false,
    locationHref: "https://app.example.com/feed",
    scriptAttrs: { "data-key": "pk_test", "data-auto": "true" },
  });
  for (let y = 0; y < 5; y++) env.window.history.replaceState({ y }, "", "/feed");
  env.runAllTimers();
  assert.equal(sentEvents(env).length, 1);
});
