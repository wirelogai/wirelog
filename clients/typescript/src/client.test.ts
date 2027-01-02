/**
 * Tests for the WireLog client. Uses node:test (no external deps).
 */

import { describe, it, before, after, beforeEach, mock } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import { WireLog, WireLogError, __wirelogInternals, wl as singleton } from "./client.js";

// Node 18 can mock neither Date nor timers this way. The client itself runs there.
const mocksTime = { skip: Number(process.versions.node.split(".")[0]) < 20 };

interface MockRequest {
  path: string;
  method: string;
  headers: http.IncomingHttpHeaders;
  body: Record<string, unknown>;
}

let lastRequest: MockRequest | null = null;
let requestCount = 0;
let mockResponse = { body: "{}", status: 200, contentType: "application/json" };

const server = http.createServer((req, res) => {
  const chunks: Buffer[] = [];
  req.on("data", (chunk: Buffer) => chunks.push(chunk));
  req.on("end", () => {
    const bodyStr = Buffer.concat(chunks).toString();
    requestCount++;
    lastRequest = {
      path: req.url ?? "",
      method: req.method ?? "",
      headers: req.headers,
      body: bodyStr ? JSON.parse(bodyStr) : {},
    };
    res.writeHead(mockResponse.status, {
      "Content-Type": mockResponse.contentType,
    });
    res.end(
      typeof mockResponse.body === "string"
        ? mockResponse.body
        : JSON.stringify(mockResponse.body),
    );
  });
});

let baseUrl = "";

before(async () => {
  await new Promise<void>((resolve) => {
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      if (addr && typeof addr === "object") {
        baseUrl = `http://127.0.0.1:${addr.port}`;
      }
      resolve();
    });
  });
});

after(() => {
  server.close();
});

beforeEach(() => {
  lastRequest = null;
  requestCount = 0;
});

function client(): WireLog {
  return new WireLog({ apiKey: "sk_test_key", host: baseUrl });
}

function createStorage(seed: Record<string, string> = {}) {
  const map = new Map<string, string>(Object.entries(seed));
  return {
    getItem(key: string): string | null {
      return map.has(key) ? map.get(key) ?? null : null;
    },
    setItem(key: string, value: string): void {
      map.set(key, String(value));
    },
    removeItem(key: string): void {
      map.delete(key);
    },
  };
}

async function withBrowserEnv(
  href: string,
  fn: (env: { localStorage: ReturnType<typeof createStorage>; sessionStorage: ReturnType<typeof createStorage> }) => Promise<void>,
): Promise<void> {
  const localStorage = createStorage();
  const sessionStorage = createStorage();
  const location = new URL(href);

  const originalWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  const originalDocument = Object.getOwnPropertyDescriptor(globalThis, "document");
  const originalLocalStorage = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
  const originalSessionStorage = Object.getOwnPropertyDescriptor(globalThis, "sessionStorage");

  Object.defineProperty(globalThis, "window", {
    configurable: true,
    writable: true,
    value: { location: { href: location.href, search: location.search } },
  });
  Object.defineProperty(globalThis, "document", {
    configurable: true,
    writable: true,
    value: {},
  });
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    writable: true,
    value: localStorage,
  });
  Object.defineProperty(globalThis, "sessionStorage", {
    configurable: true,
    writable: true,
    value: sessionStorage,
  });

  try {
    await fn({ localStorage, sessionStorage });
  } finally {
    if (originalWindow) Object.defineProperty(globalThis, "window", originalWindow);
    else delete (globalThis as Record<string, unknown>).window;
    if (originalDocument) Object.defineProperty(globalThis, "document", originalDocument);
    else delete (globalThis as Record<string, unknown>).document;
    if (originalLocalStorage) Object.defineProperty(globalThis, "localStorage", originalLocalStorage);
    else delete (globalThis as Record<string, unknown>).localStorage;
    if (originalSessionStorage) Object.defineProperty(globalThis, "sessionStorage", originalSessionStorage);
    else delete (globalThis as Record<string, unknown>).sessionStorage;
  }
}

describe("WireLog client", () => {
  it("builds stable choice hashes and assignment ids", () => {
    const bucket = __wirelogInternals.hashBucket("pk_test", "production", "landing_h1", "landing_h1:variant", "u_123");
    assert.equal(bucket >= 0 && bucket < 100000, true);
    assert.equal(__wirelogInternals.subjectHash("u_123").startsWith("sha256:"), true);
    assert.equal(
      __wirelogInternals.choiceAssignmentId("pk_test", "production", "landing_h1", "v1", "u_123").startsWith("chas_"),
      true,
    );
  });

  it("node track buffers and flush sends batched payload", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };
    const wl = client();
    const result = await wl.track({
      event_type: "signup",
      user_id: "u_123",
      event_properties: { plan: "free" },
    });
    assert.equal(result.accepted, 1);
    assert.equal(result.buffered, true);
    assert.equal(requestCount, 0, "track should buffer, not send immediately");

    await wl.flush();

    assert.equal(requestCount, 1);
    assert.equal(lastRequest?.path, "/track");
    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.equal(events.length, 1);
    assert.equal(events[0].event_type, "signup");
    assert.equal(events[0].user_id, "u_123");
    assert.ok(events[0].insert_id);
    assert.ok(events[0].time);
    assert.equal(events[0].clientOriginated, undefined, "Node events should not be client-originated");

    await wl.close();
  });

  it("trackBatch sends immediately", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 2 }),
      status: 200,
      contentType: "application/json",
    };
    const result = await client().trackBatch([
      { event_type: "a" },
      { event_type: "b" },
    ]);
    assert.equal(result.accepted, 2);
    assert.ok(Array.isArray(lastRequest?.body.events));
  });

  it("close flushes remaining events", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 3 }),
      status: 200,
      contentType: "application/json",
    };
    const wl = client();
    await wl.track({ event_type: "a" });
    await wl.track({ event_type: "b" });
    await wl.track({ event_type: "c" });
    assert.equal(requestCount, 0);

    await wl.close();

    assert.ok(requestCount >= 1, "close should flush events");
    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.ok(events.length > 0);
  });

  it("track after close is no-op", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };
    const wl = client();
    await wl.close();

    const result = await wl.track({ event_type: "test" });
    assert.equal(result.accepted, 0);
    assert.equal(requestCount, 0);
  });

  it("close is idempotent", async () => {
    const wl = client();
    await wl.close();
    await wl.close();
    // Should not throw
  });

  it("disabled client is no-op", async () => {
    const wl = new WireLog({ apiKey: "sk_test", host: baseUrl, disabled: true });
    const result = await wl.track({ event_type: "test" });
    assert.equal(result.accepted, 0);
    assert.equal(requestCount, 0);
    await wl.close();
  });

  it("query sends DSL and returns result", async () => {
    mockResponse = {
      body: JSON.stringify({ rows: [{ count: 42 }] }),
      status: 200,
      contentType: "application/json",
    };
    const result = await client().query("* | last 7d | count");
    assert.deepEqual(result, { rows: [{ count: 42 }] });
    assert.equal(lastRequest?.path, "/query");
    assert.equal(lastRequest?.body.q, "* | last 7d | count");
    assert.equal(lastRequest?.body.format, "llm");
  });

  it("identify sends user binding", async () => {
    mockResponse = {
      body: JSON.stringify({ ok: true }),
      status: 200,
      contentType: "application/json",
    };
    const result = await client().identify({
      user_id: "alice@example.com",
      device_id: "dev_123",
      user_properties: { email: "alice@example.com" },
    });
    assert.equal(result.ok, true);
    assert.equal(lastRequest?.path, "/identify");
    assert.equal(lastRequest?.body.user_id, "alice@example.com");
  });

  it("choice requires identify, visitor, or an explicit subject before assignment", () => {
    const wl = client();

    assert.throws(
      () => wl.choice("landing_h1", ["Welcome", "Best site"]),
      /wirelog\.choice requires/,
    );
  });

  it("choice resolves synchronously for explicit visitors and tracks exposure async", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };
    const wl = client();

    const did = wl.visitor();
    const selected = wl.choice("landing_h1", ["Welcome", "Best site"]);
    assert.ok(["Welcome", "Best site"].includes(selected));

    await wl.flush();
    assert.equal(lastRequest?.path, "/track");
    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.equal(events[0].event_type, "wirelog.exposure");
    assert.equal(events[0].device_id, did);
    const props = events[0].event_properties as Record<string, unknown>;
    assert.equal(props.choice_key, "landing_h1");
    assert.equal(props.choice_kind, "choice");
    assert.equal(props.reason, "client_choice");
    assert.equal(props.randomization_unit, "device_id");
    assert.equal(String(events[0].insert_id).startsWith("chas_"), true);
    await wl.close();
  });

  it("choice can use identify state before the identify request returns", async () => {
    mockResponse = {
      body: JSON.stringify({ ok: true, accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };
    const wl = client();

    const identifyPromise = wl.identify({ user_id: "user_123" });
    const assignment = wl.assignment("landing_h1", [
      { key: "welcome", value: "Welcome", weight: 20 },
      { key: "best", value: "Best site", weight: 80 },
    ]);

    assert.equal(assignment.randomization_unit, "user_id");
    assert.equal(assignment.reason, "client_choice");
    await identifyPromise;
    await wl.flush();

    assert.equal(lastRequest?.path, "/track");
    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.equal(events[0].user_id, "user_123");
    const props = events[0].event_properties as Record<string, unknown>;
    assert.equal(props.choice_key, "landing_h1");
    assert.equal(props.variant_weight, String(assignment.variant_weight));
    await wl.close();
  });

  it("choice version ignores localized payload changes when keys and weights are stable", () => {
    const wl = client();

    const english = wl.assignment("landing_h1", [
      { key: "welcome", value: "Welcome to our site", weight: 50 },
      { key: "best", value: "The best site in the world", weight: 50 },
    ], {
      subject: { user_id: "u_123" },
      expose: false,
    });
    const spanish = wl.assignment("landing_h1", [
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

  it("choiceSeed preserves assignment across API key rotation", () => {
    const variants = [
      { key: "welcome", value: "Welcome", weight: 50 },
      { key: "best", value: "Best", weight: 50 },
    ];
    const oldKey = new WireLog({ apiKey: "pk_old", host: baseUrl, choiceSeed: "proj_stable" });
    const newKey = new WireLog({ apiKey: "pk_new", host: baseUrl, choiceSeed: "proj_stable" });

    const a = oldKey.assignment("landing_h1", variants, {
      subject: { user_id: "u_123" },
      expose: false,
    });
    const b = newKey.assignment("landing_h1", variants, {
      subject: { user_id: "u_123" },
      expose: false,
    });

    assert.equal(b.assignment_id, a.assignment_id);
    assert.equal(b.variant_key, a.variant_key);
  });

  it("choice warns when one key uses mixed randomization units", () => {
    const wl = client();
    const warnings: string[] = [];
    const originalWarn = console.warn;
    console.warn = (message?: unknown): void => {
      warnings.push(String(message));
    };
    try {
      wl.assignment("landing_h1", ["A", "B"], {
        subject: { user_id: "u_123" },
        expose: false,
      });
      wl.assignment("landing_h1", ["A", "B"], {
        subject: { device_id: "dev_123" },
        expose: false,
      });
    } finally {
      console.warn = originalWarn;
    }

    assert.equal(warnings.length, 1);
    assert.match(warnings[0], /used randomization unit 'user_id' and now 'device_id'/);
  });

  it("sends X-API-Key header", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };
    const wl = client();
    await wl.track({ event_type: "test" });
    await wl.flush();
    assert.equal(lastRequest?.headers["x-api-key"], "sk_test_key");
    await wl.close();
  });

  it("requires a host", async () => {
    assert.throws(() => new WireLog({ apiKey: "sk_test" }), /host is required/);
    assert.throws(() => new WireLog({ apiKey: "sk_test", host: "" }), /host is required/);
    assert.throws(() => singleton.init({ apiKey: "sk_test" }), /host is required/);

    const disabled = new WireLog({ apiKey: "sk_test", disabled: true });
    assert.deepEqual(await disabled.track({ event_type: "ignored" }), { accepted: 0 });
    await assert.rejects(disabled.query("* | count"), /host is required/);
  });

  it("reads the host from the environment", async () => {
    process.env.WIRELOG_HOST = baseUrl;
    try {
      const fromEnv = new WireLog({ apiKey: "sk_test" });
      await fromEnv.query("* | count");
      assert.equal(lastRequest?.path, "/query");
    } finally {
      delete process.env.WIRELOG_HOST;
    }
  });

  it("keeps a path in host, without trailing slashes", async () => {
    const wl = new WireLog({ apiKey: "sk_test", host: `${baseUrl}/v1/events//` });
    await wl.query("* | count");
    assert.equal(lastRequest?.path, "/v1/events/query");
  });

  it("runtime browser detection is evaluated at runtime", async () => {
    const nodeClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
    assert.equal(nodeClient.deviceId, null);

    await withBrowserEnv("https://app.example.com/home", async () => {
      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      assert.ok(browserClient.deviceId);
    });
  });

  it("the shared client stores nothing about a visitor before init", async () => {
    await withBrowserEnv("https://example.com/?gclid=abc", async ({ localStorage, sessionStorage }) => {
      for (const config of [{ _deferInit: true }, { apiKey: "pk_test", host: baseUrl, disabled: true }]) {
        const shared = new WireLog(config);
        assert.equal(shared.deviceId, null);
        assert.equal(localStorage.getItem("wl_did"), null);
        assert.equal(sessionStorage.getItem("wl_attr_first"), null);
      }
      const shared = new WireLog({ _deferInit: true });
      shared.init({ apiKey: "pk_test", host: baseUrl });
      assert.ok(shared.deviceId);
      assert.equal(localStorage.getItem("wl_did"), shared.deviceId);
    });
  });

  it("page addresses leave out the fragment unless it is a route", async () => {
    for (const [href, url] of [
      ["https://example.com/callback?a=1#access_token=secret", "https://example.com/callback?a=1"],
      ["https://example.com/app#/settings", "https://example.com/app#/settings"],
    ]) {
      await withBrowserEnv(href, async () => {
        const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
        await browserClient.track({ event_type: "click" });
        await browserClient.flush();
        const events = lastRequest?.body.events as Array<{ event_properties: Record<string, unknown> }>;
        assert.equal(events[0].event_properties.url, url);
      });
    }
  });

  it("browser track buffers by default and flush sends batched payload", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };

    await withBrowserEnv("https://app.example.com/home", async () => {
      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      const buffered = await browserClient.track({
        event_type: "cta_clicked",
        event_properties: {
          url: "https://override.example.com/path",
          language: "fr-FR",
        },
      });
      assert.equal(buffered.accepted, 1);
      assert.equal(buffered.buffered, true);
      assert.equal(requestCount, 0);

      const flushed = await browserClient.flush();
      assert.equal(flushed.accepted, 1);
    });

    assert.equal(requestCount, 1);
    assert.equal(lastRequest?.path, "/track");
    assert.equal(lastRequest?.body.clientOriginated, true);
    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.equal(events.length, 1);

    const props = events[0].event_properties as Record<string, unknown>;
    assert.equal(props.url, "https://override.example.com/path");
    assert.equal(props.language, "fr-FR");
    assert.ok(events[0].session_id);
    assert.ok(events[0].device_id);
    assert.equal(events[0].clientOriginated, true);
  });

  it("browser trackBatch marks request as client-originated", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 2 }),
      status: 200,
      contentType: "application/json",
    };

    await withBrowserEnv("https://app.example.com/home", async () => {
      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      await browserClient.trackBatch([{ event_type: "a" }, { event_type: "b" }]);
    });

    assert.equal(lastRequest?.body.clientOriginated, true);
    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.equal(events[0].clientOriginated, true);
    assert.equal(events[1].clientOriginated, true);
  });

  it("hydrates session from sessionStorage (shared with wirelog.js)", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };

    await withBrowserEnv("https://app.example.com/home", async ({ sessionStorage }) => {
      // Simulate wirelog.js having already created a session.
      const wirelogSessionId = "aabbccddeeff001122334455";
      const wirelogLastActivity = String(Date.now() - 5000); // 5s ago, well within timeout
      sessionStorage.setItem("wl_sid", wirelogSessionId);
      sessionStorage.setItem("wl_slast", wirelogLastActivity);

      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      await browserClient.track({ event_type: "click" });
      await browserClient.flush();
    });

    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.equal(events[0].session_id, "aabbccddeeff001122334455");
  });

  it("persists new session to sessionStorage so wirelog.js can find it", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };

    await withBrowserEnv("https://app.example.com/home", async ({ sessionStorage }) => {
      // No pre-existing session — TypeScript SDK should create one and persist.
      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      await browserClient.track({ event_type: "click" });
      await browserClient.flush();

      const storedSid = sessionStorage.getItem("wl_sid");
      const storedLast = sessionStorage.getItem("wl_slast");
      assert.ok(storedSid, "session ID should be persisted to sessionStorage");
      assert.ok(storedLast, "last activity should be persisted to sessionStorage");
      assert.equal(storedSid!.length, 24, "session ID should be 24-char hex");
    });
  });

  it("rotates session after timeout and persists the new one", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };

    await withBrowserEnv("https://app.example.com/home", async ({ sessionStorage }) => {
      // Simulate an expired session (31 minutes ago).
      const expiredSessionId = "deadbeefdeadbeefdeadbeef";
      const expiredLast = String(Date.now() - 31 * 60 * 1000);
      sessionStorage.setItem("wl_sid", expiredSessionId);
      sessionStorage.setItem("wl_slast", expiredLast);

      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      await browserClient.track({ event_type: "click" });
      await browserClient.flush();

      // Session should have been rotated.
      const newSid = sessionStorage.getItem("wl_sid");
      assert.ok(newSid);
      assert.notEqual(newSid, expiredSessionId, "expired session should be rotated");
    });
  });

  it("shares device ID with wirelog.js via localStorage", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };

    await withBrowserEnv("https://app.example.com/home", async ({ localStorage }) => {
      // Simulate wirelog.js having already created a device ID.
      localStorage.setItem("wl_did", "wirelog_device_aabbccdd1122");

      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      assert.equal(browserClient.deviceId, "wirelog_device_aabbccdd1122");

      await browserClient.track({ event_type: "click" });
      await browserClient.flush();
    });

    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.equal(events[0].device_id, "wirelog_device_aabbccdd1122");
  });

  it("picks up device ID changes from wirelog.js reset on next track", async () => {
    mockResponse = {
      body: JSON.stringify({ accepted: 1 }),
      status: 200,
      contentType: "application/json",
    };

    await withBrowserEnv("https://app.example.com/home", async ({ localStorage }) => {
      localStorage.setItem("wl_did", "original_device_id_aabbcc");

      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      assert.equal(browserClient.deviceId, "original_device_id_aabbcc");

      // Simulate wirelog.js calling reset() — removes old, writes new.
      localStorage.removeItem("wl_did");
      localStorage.setItem("wl_did", "new_device_after_reset_dd");

      await browserClient.track({ event_type: "click" });
      await browserClient.flush();
    });

    const events = lastRequest?.body.events as Array<Record<string, unknown>>;
    assert.equal(events[0].device_id, "new_device_after_reset_dd");
  });

  it("reset clears session from sessionStorage", async () => {
    await withBrowserEnv("https://app.example.com/home", async ({ sessionStorage, localStorage }) => {
      sessionStorage.setItem("wl_sid", "session_to_clear_aabbcc");
      sessionStorage.setItem("wl_slast", String(Date.now()));

      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });
      browserClient.reset();

      assert.equal(sessionStorage.getItem("wl_sid"), null, "session ID should be removed");
      assert.equal(sessionStorage.getItem("wl_slast"), null, "last activity should be removed");
      assert.equal(localStorage.getItem("wl_uid"), null, "user ID should be removed");
      // Device ID should be regenerated.
      assert.ok(localStorage.getItem("wl_did"), "device ID should be regenerated");
    });
  });

  it("identify merges attribution and dedupes only after successful response", async () => {
    await withBrowserEnv("https://app.example.com/?utm_source=google&utm_campaign=spring", async () => {
      const browserClient = new WireLog({ apiKey: "sk_test_key", host: baseUrl });

      mockResponse = { body: "failed", status: 500, contentType: "text/plain" };
      assert.deepEqual(await browserClient.identify({ user_id: "user_123" }), { ok: false });
      const firstOps = (lastRequest?.body.user_property_ops || {}) as Record<string, unknown>;
      assert.equal(
        ((firstOps.$set_once || {}) as Record<string, unknown>).initial_utm_source,
        "google",
      );
      assert.equal(
        ((firstOps.$set || {}) as Record<string, unknown>).last_utm_campaign,
        "spring",
      );

      mockResponse = { body: JSON.stringify({ ok: true }), status: 200, contentType: "application/json" };
      await browserClient.identify({ user_id: "user_123" });
      const secondOps = (lastRequest?.body.user_property_ops || {}) as Record<string, unknown>;
      assert.equal(
        ((secondOps.$set_once || {}) as Record<string, unknown>).initial_utm_source,
        "google",
      );

      await browserClient.identify({ user_id: "user_123" });
      const thirdOps = (lastRequest?.body.user_property_ops || {}) as Record<string, unknown>;
      assert.equal((thirdOps.$set_once as Record<string, unknown> | undefined)?.initial_utm_source, undefined);
      assert.equal((thirdOps.$set as Record<string, unknown> | undefined)?.last_utm_source, undefined);
    });
  });

  it("onError callback receives flush errors in Node", async () => {
    const errors: Error[] = [];
    mockResponse = { body: "bad", status: 400, contentType: "text/plain" };

    const wl = new WireLog({
      apiKey: "sk_test_key",
      host: baseUrl,
      onError: (err) => errors.push(err),
    });

    await wl.track({ event_type: "test" });
    await wl.flush();

    assert.ok(errors.length > 0, "onError should be called on flush failure");
    assert.ok(errors[0].message.includes("400"));
    await wl.close();
  });
});

/** Runs fn against a server with its own handler. */
async function withServer(handler: http.RequestListener, fn: (url: string) => Promise<void>): Promise<void> {
  const own = http.createServer((req, res) => {
    req.resume();
    req.on("end", () => handler(req, res));
  });
  await new Promise<void>((resolve) => own.listen(0, "127.0.0.1", resolve));
  const addr = own.address();
  assert.ok(addr && typeof addr === "object");
  try {
    await fn(`http://127.0.0.1:${addr.port}`);
  } finally {
    own.closeAllConnections();
    own.close();
  }
}

describe("identify never ends the app", () => {
  const failures: Array<[string, () => WireLog, string]> = [
    ["the server is unreachable", () => new WireLog({ apiKey: "k", host: "http://127.0.0.1:1" }), "u"],
    ["the user ID is empty", client, "  "],
    ["it runs before init()", () => new WireLog({ _deferInit: true }), "u"],
    ["the client is disabled without a host", () => new WireLog({ apiKey: "k", disabled: true }), "u"],
  ];
  for (const [when, make, userID] of failures) {
    it(`resolves when ${when}`, async () => {
      assert.deepEqual(await make().identify({ user_id: userID }), { ok: false });
    });
  }

  it("reports the failure and still sets the user", async () => {
    const errors: Error[] = [];
    const wl = new WireLog({ apiKey: "k", host: "http://127.0.0.1:1", onError: (e) => errors.push(e) });
    await wl.identify({ user_id: "user_1" });
    assert.equal(wl.userId, "user_1");
    assert.equal(errors.length, 1);
  });
});

describe("answers from the server", () => {
  it("never follows a redirect with the key", async () => {
    let followed = 0;
    await withServer((_req, res) => { followed++; res.end("{}"); }, async (elsewhere) => {
      await withServer((_req, res) => { res.writeHead(307, { Location: elsewhere }).end(); }, async (url) => {
        const errors: Error[] = [];
        const wl = new WireLog({ apiKey: "sk_test_key", host: url, onError: (e) => errors.push(e) });
        await wl.track({ event_type: "x" });
        await wl.close();
        await wl.identify({ user_id: "u" });
        assert.equal(errors.length, 2);
        await assert.rejects(
          wl.query("* | count"),
          (err: unknown) => err instanceof WireLogError && err.status === 307 && /final address/.test(err.message),
        );
      });
    });
    assert.equal(followed, 0);
  });

  it("stops waiting for a server that never finishes its answer", mocksTime, async () => {
    mock.timers.enable({ apis: ["setTimeout"] });
    let answering: () => void = () => {};
    const realFetch = globalThis.fetch;
    mock.method(globalThis, "fetch", async (...args: Parameters<typeof fetch>) => {
      const resp = await realFetch(...args);
      setImmediate(() => answering());
      return resp;
    });
    try {
      await withServer((_req, res) => {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.write("{");
      }, async (url) => {
        for (const [seconds, call] of [
          [30, (wl: WireLog) => wl.trackBatch([{ event_type: "x" }])],
          [60, (wl: WireLog) => wl.query("* | count")],
        ] as const) {
          const started = new Promise<void>((resolve) => { answering = resolve; });
          const wl = new WireLog({ apiKey: "k", host: url });
          const outcome = call(wl).then(() => "done", (err: Error) => err.message);
          await started;
          mock.timers.tick(seconds * 1000);
          // An event that already reached the server isn't sent again.
          assert.equal(await outcome, seconds === 30 ? "done" : "wirelog: no answer within 60 seconds");
        }
      });
    } finally {
      mock.reset();
      mock.timers.reset();
    }
  });

  it("reads a bounded answer", async () => {
    let written = 0;
    await withServer((req, res) => {
      written = 0;
      res.writeHead(req.url === "/identify" ? 500 : 200, { "Content-Type": "text/plain" });
      const chunk = Buffer.alloc(1 << 20, "x");
      const write = (): void => {
        while (!res.destroyed && written < 200) {
          written++;
          if (!res.write(chunk)) return void res.once("drain", write);
        }
        res.end();
      };
      write();
    }, async (url) => {
      const errors: Error[] = [];
      const wl = new WireLog({ apiKey: "k", host: url, onError: (e) => errors.push(e) });
      await assert.rejects(wl.query("* | count"), /answer is larger than/);
      assert.ok(written < 100, `${written} MB sent`);
      assert.deepEqual(await wl.trackBatch([{ event_type: "x" }]), { accepted: 1 });
      assert.ok(written < 100, `${written} MB sent`);
      await wl.identify({ user_id: "u" });
      assert.ok(errors[0].message.length < 70_000);
    });
  });

  it("counts a 2xx answer that isn't JSON as delivered", async () => {
    let requests = 0;
    await withServer((_req, res) => {
      requests++;
      res.writeHead(200, { "Content-Type": "application/json" }).end("<html>");
    }, async (url) => {
      const wl = new WireLog({ apiKey: "k", host: url });
      await wl.track({ event_type: "x" });
      assert.deepEqual(await wl.close(), { accepted: 1 });
      assert.equal(requests, 1);
    });
  });
});

describe("identity shared with the script tag", () => {
  beforeEach(() => {
    mockResponse = { body: JSON.stringify({ ok: true }), status: 200, contentType: "application/json" };
  });

  it("signing out in the script tag ends this client's user and session", async () => {
    await withBrowserEnv("https://app.example.com/", async ({ localStorage, sessionStorage }) => {
      const wl = client();
      await wl.identify({ user_id: "user_1" });
      await wl.track({ event_type: "before" });

      // What wirelog.js reset() does.
      for (const key of ["wl_sid", "wl_slast"]) sessionStorage.removeItem(key);
      localStorage.removeItem("wl_uid");
      localStorage.setItem("wl_did", "new_device");

      assert.equal(wl.userId, null);
      assert.equal(wl.choice("hero", ["a", "b"], { fallback: "none" }), "none");
      await wl.track({ event_type: "after" });
      await wl.flush();
      const [before, after] = lastRequest?.body.events as Array<Record<string, unknown>>;
      assert.equal(before.user_id, "user_1");
      assert.equal(after.user_id, undefined);
      assert.equal(after.device_id, "new_device");
      assert.notEqual(after.session_id, before.session_id);
    });
  });

  it("honours an opt-out in the script tag", async () => {
    await withBrowserEnv("https://app.example.com/", async ({ localStorage }) => {
      const wl = client();
      await wl.track({ event_type: "queued" });
      localStorage.removeItem("wl_did");
      localStorage.setItem("wl_consent", "0");
      await wl.track({ event_type: "late" });
      await wl.trackBatch([{ event_type: "late" }]);
      assert.deepEqual(await wl.identify({ user_id: "u" }), { ok: false });
      await wl.flush();
      await client().flush();
      assert.equal(requestCount, 0);
      assert.equal(localStorage.getItem("wl_did"), null);
      assert.equal(localStorage.getItem("wl_uid"), null);

      localStorage.setItem("wl_consent", "1");
      assert.equal((await wl.track({ event_type: "again" })).accepted, 1);
      await wl.close();
    });
  });

  it("keeps identity in memory when the browser blocks storage", async () => {
    await withBrowserEnv("https://app.example.com/", async ({ localStorage, sessionStorage }) => {
      for (const storage of [localStorage, sessionStorage]) {
        storage.getItem = () => { throw new Error("blocked"); };
        storage.setItem = () => { throw new Error("blocked"); };
      }
      const wl = client();
      await wl.identify({ user_id: "user_1" });
      await wl.track({ event_type: "one" });
      await wl.track({ event_type: "two" });
      await wl.flush();
      const [one, two] = lastRequest?.body.events as Array<Record<string, unknown>>;
      assert.equal(two.user_id, "user_1");
      assert.ok(one.device_id);
      assert.equal(two.device_id, one.device_id);
      assert.equal(two.session_id, one.session_id);
    });
  });

  it("expose for another subject leaves the signed-in user alone", async () => {
    await withBrowserEnv("https://app.example.com/", async ({ localStorage }) => {
      const wl = client();
      await wl.identify({ user_id: "user_1" });
      wl.choice("hero", ["a", "b"], { subject: { user_id: "user_2" } });
      assert.equal(wl.userId, "user_1");
      await wl.identify({ user_id: "user_3" });
      assert.equal(wl.userId, "user_3");
      await wl.track({ event_type: "clicked" });
      await wl.flush();
      const [exposure, clicked] = lastRequest?.body.events as Array<Record<string, unknown>>;
      assert.equal(exposure.user_id, "user_2");
      assert.equal(clicked.user_id, "user_3");
      assert.equal(localStorage.getItem("wl_uid"), "user_3");
    });
  });
});

describe("close", () => {
  // A server whose answers the test decides, and a clock that it moves.
  async function closing(
    respond: (hit: number, res: http.ServerResponse) => void,
    fn: (wl: WireLog, state: { hits: number; errors: Error[] }, pass: (ms: number) => Promise<void>) => Promise<void>,
  ): Promise<void> {
    const state = { hits: 0, errors: [] as Error[] };
    await withServer((_req, res) => respond(++state.hits, res), async (url) => {
      mock.timers.enable({ apis: ["setTimeout", "Date"], now: Date.now() });
      try {
        const wl = new WireLog({ apiKey: "sk_test_key", host: url, onError: (e) => state.errors.push(e) });
        await fn(wl, state, async (ms) => {
          mock.timers.tick(ms);
          await settle();
        });
      } finally {
        mock.timers.reset();
      }
    });
  }

  /** Lets requests on this machine finish without the mocked clock. */
  const settle = () => new Promise<void>((resolve) => {
    let turns = 0;
    const next = () => (++turns < 200 ? setImmediate(next) : resolve());
    next();
  });
  const until = async (done: () => boolean) => {
    for (let i = 0; i < 10_000 && !done(); i++) await new Promise((resolve) => setImmediate(resolve));
    assert.ok(done());
  };

  it("tries again before it ends", mocksTime, async () => {
    await closing((hit, res) => {
      res.writeHead(hit === 1 ? 503 : 200, { "Content-Type": "application/json", "Retry-After": "2" });
      res.end('{"accepted":1}');
    }, async (wl, state, pass) => {
      await wl.track({ event_type: "bye" });
      const closed = wl.close();
      await until(() => state.errors.length === 1);
      await settle();
      await pass(2000);
      assert.deepEqual(await closed, { accepted: 1 });
      assert.equal(state.hits, 2);
      assert.equal(state.errors.length, 1);
    });
  });

  it("sends nothing after it ended", mocksTime, async () => {
    await closing((_hit, res) => {
      res.writeHead(503, { "Retry-After": "20" }).end();
    }, async (wl, state, pass) => {
      await wl.track({ event_type: "bye" });
      assert.deepEqual(await wl.close(), { accepted: 0 });
      assert.match(state.errors.at(-1)?.message ?? "", /1 events were not sent/);
      await pass(60_000);
      assert.equal(state.hits, 1);
    });
  });

  it("ends after 10 seconds without an answer, also when a flush was under way", mocksTime, async () => {
    await closing(() => {}, async (wl, state, pass) => {
      await wl.track({ event_type: "bye" });
      const flushed = wl.flush();
      await until(() => state.hits === 1);
      let ended = false;
      const closed = wl.close().then((result) => { ended = true; return result; });
      await pass(9_999);
      assert.equal(ended, false);
      await pass(1);
      assert.deepEqual(await closed, { accepted: 0 });
      await flushed;
      await pass(60_000);
      assert.equal(state.hits, 1);
      assert.match(state.errors.at(-1)?.message ?? "", /1 events were not sent/);
    });
  });
});
