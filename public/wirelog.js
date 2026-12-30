(function() {
    "use strict";
    var BATCH_INTERVAL = 2000;
    var BATCH_MAX = 10;
    var QUEUE_MAX = 500;
    var SESSION_TIMEOUT = 30 * 60 * 1000;
    var RETRY_MAX = 3;
    var RETRY_BASE_MS = 1000;
    var LIB = "wirelog-script/1.0";

    // Rate limiter defaults (per-page-instance). Override via
    // wirelog.configureRateLimit({ ... }) at runtime, or set
    // data-rl-disabled="1" on the script tag to bypass entirely.
    var RL_DEFAULT_EPS = 1;          // token bucket refill (events/sec)
    var RL_DEFAULT_BURST = 10;        // token bucket capacity
    var RL_DEFAULT_PER_MIN = 60;
    var RL_DEFAULT_PER_HOUR = 1000;
    var RL_DEFAULT_PER_DAY = 10000;
    var RL_DEFAULT_MAX_BYTES = 65536; // 64 KiB per event

    var CONSENT_KEY = "wl_consent"; // "1" opted in, "0" opted out
    var SESSION_ID_KEY = "wl_sid";
    var SESSION_LAST_ACTIVITY_KEY = "wl_slast";
    var ATTR_FIRST_KEY = "wl_attr_first";
    var ATTR_LAST_KEY = "wl_attr_last";
    var ATTR_SYNC_USER_KEY = "wl_attr_sync_user";

    // An element named "currentScript" takes the place of document.currentScript,
    // so HTML in a comment could otherwise choose the key and the server.
    var script = document.currentScript;
    if (!script || String(script.tagName).toUpperCase() !== "SCRIPT") {
        script = document.querySelector('script[data-key][src*="wirelog"]');
    }
    if (!script) return;
    var key = script.getAttribute("data-key");
    if (!key) return;
    var consentRequired = script.getAttribute("data-consent") === "true";

    function resolveEndpoint(scriptEl) {
        var explicit = (scriptEl.getAttribute("data-host") || "").replace(/\/+$/, "");
        if (explicit) return explicit;
        // Send events to where this script came from, and keep a path in front of
        // it: https://example.com/wl/wirelog.js sends to https://example.com/wl.
        try {
            var url = new URL(scriptEl.src);
            var prefix = /^(.*?)(?:\/public)?\/wirelog\.js$/.exec(url.pathname);
            return url.origin + (prefix ? prefix[1].replace(/\/+$/, "") : "");
        } catch(e) { return window.location.origin; }
    }

    function getLocalStorage() {
        try { return window.localStorage; } catch(e) { return null; }
    }

    function getSessionStorage() {
        try { return window.sessionStorage; } catch(e) { return null; }
    }

    function getStorageItem(storage, keyName) {
        if (!storage) return null;
        try { return storage.getItem(keyName); } catch(e) { return null; }
    }

    function setStorageItem(storage, keyName, value) {
        if (!storage) return;
        try { storage.setItem(keyName, value); } catch(e) {}
    }

    function removeStorageItem(storage, keyName) {
        if (!storage) return;
        try { storage.removeItem(keyName); } catch(e) {}
    }

    function writeSessionJSON(keyName, value) {
        var ss = getSessionStorage();
        if (!ss) return;
        try { ss.setItem(keyName, JSON.stringify(value)); } catch(e) {}
    }

    function readSessionJSON(keyName) {
        var ss = getSessionStorage();
        if (!ss) return {};
        try {
            var raw = ss.getItem(keyName);
            if (!raw) return {};
            var parsed = JSON.parse(raw);
            if (parsed && typeof parsed === "object") return parsed;
            return {};
        } catch(e) {
            return {};
        }
    }

    function clearSessionState() {
        sessionId = "";
        lastActivity = 0;
        var ss = getSessionStorage();
        removeStorageItem(ss, SESSION_ID_KEY);
        removeStorageItem(ss, SESSION_LAST_ACTIVITY_KEY);
        removeStorageItem(ss, ATTR_FIRST_KEY);
        removeStorageItem(ss, ATTR_LAST_KEY);
        removeStorageItem(ss, ATTR_SYNC_USER_KEY);
    }

    function hasProperties(obj) {
        for (var k in obj) {
            if (Object.prototype.hasOwnProperty.call(obj, k)) return true;
        }
        return false;
    }

    function cloneMap(obj) {
        var out = {};
        if (!obj || typeof obj !== "object") return out;
        for (var k in obj) {
            if (Object.prototype.hasOwnProperty.call(obj, k)) out[k] = obj[k];
        }
        return out;
    }

    function mergeMaps(base, override) {
        var out = cloneMap(base);
        if (!override || typeof override !== "object") return out;
        for (var k in override) {
            if (Object.prototype.hasOwnProperty.call(override, k)) out[k] = override[k];
        }
        return out;
    }

    var endpoint = resolveEndpoint(script);
    var queue = [];
    var deviceId = "";
    var sessionId = "";
    var identityInMemory = false;
    var sessionInMemory = false;
    var lastActivity = 0;
    var userId = "";
    var choiceSubjectUnit = "";
    var choiceSeed = script.getAttribute("data-choice-seed") || script.getAttribute("data-project-id") || key;
    var choiceUnits = {};
    var choiceUnitWarnings = {};
    var consented = mayTrack();
    var environmentKey = script.getAttribute("data-env") || "production";
    var sdkStats = {
        exposureCount: 0
    };

    var inflight = false;
    var retryCount = 0;
    var retryTimer = null;
    var lastPageURL = pageURL();
    var pendingRetryAfterMs = 0;

    // --- Rate limiter (per-page-instance) ----------------------------------
    // Layered protection against hot loops, sustained drips, and oversize
    // events. Always-on by default; opt-out with data-rl-disabled="1" or
    // wirelog.configureRateLimit({ disabled: true }).

    function nowMs() {
        // window.__wirelogClock is a test-only hook for deterministic time.
        var hook = window.__wirelogClock;
        if (typeof hook === "function") {
            try { return hook() | 0; } catch(e) {}
        }
        return Date.now();
    }

    function makeWindowCounter(windowMsTotal, numBuckets) {
        var bucketMs = windowMsTotal / numBuckets;
        var buckets = [];
        for (var i = 0; i < numBuckets; i++) buckets.push({ start: -Infinity, count: 0 });
        return {
            total: function(t) {
                var cutoff = t - bucketMs * numBuckets;
                var sum = 0;
                for (var j = 0; j < numBuckets; j++) {
                    var b = buckets[j];
                    if (b.count && b.start >= cutoff) sum += b.count;
                }
                return sum;
            },
            add: function(t) {
                var bucketStart = Math.floor(t / bucketMs) * bucketMs;
                for (var j = 0; j < numBuckets; j++) {
                    if (buckets[j].start === bucketStart) {
                        buckets[j].count += 1;
                        return;
                    }
                }
                var oldestIdx = 0;
                for (var k = 1; k < numBuckets; k++) {
                    if (buckets[k].start < buckets[oldestIdx].start) oldestIdx = k;
                }
                buckets[oldestIdx] = { start: bucketStart, count: 1 };
            }
        };
    }

    function readRLAttr(name) {
        var v = script.getAttribute(name);
        if (v === null || v === "") return null;
        var n = parseInt(v, 10);
        return isNaN(n) ? null : n;
    }

    var rlDisabled = script.getAttribute("data-rl-disabled") === "1";
    var rlConfig = {
        eventsPerSecond: readRLAttr("data-rl-eps") || RL_DEFAULT_EPS,
        burst: readRLAttr("data-rl-burst") || RL_DEFAULT_BURST,
        perMinute: readRLAttr("data-rl-per-min") || RL_DEFAULT_PER_MIN,
        perHour: readRLAttr("data-rl-per-hour") || RL_DEFAULT_PER_HOUR,
        perDay: readRLAttr("data-rl-per-day") || RL_DEFAULT_PER_DAY,
        maxBytes: readRLAttr("data-rl-max-bytes") || RL_DEFAULT_MAX_BYTES
    };

    var rlTokens, rlLastRefill, rlMinute, rlHour, rlDay;
    var rlStats = {
        droppedBurst: 0,
        droppedPerMinute: 0,
        droppedPerHour: 0,
        droppedPerDay: 0,
        droppedPayloadSize: 0
    };

    function resetLimiter() {
        rlTokens = rlConfig.burst;
        rlLastRefill = nowMs();
        rlMinute = makeWindowCounter(60000, 6);
        rlHour = makeWindowCounter(3600000, 12);
        rlDay = makeWindowCounter(86400000, 24);
    }

    resetLimiter();

    // Returns "" on pass, otherwise the drop reason. When rlDisabled,
    // always returns "" without modifying counters.
    function rlAllow() {
        if (rlDisabled) return "";
        var t = nowMs();
        var elapsed = t - rlLastRefill;
        if (elapsed > 0) {
            rlTokens = Math.min(
                rlConfig.burst,
                rlTokens + elapsed * rlConfig.eventsPerSecond / 1000
            );
            rlLastRefill = t;
        }
        if (rlTokens < 1) {
            rlStats.droppedBurst++;
            return "burst";
        }
        if (rlMinute.total(t) >= rlConfig.perMinute) {
            rlStats.droppedPerMinute++;
            return "per_minute";
        }
        if (rlHour.total(t) >= rlConfig.perHour) {
            rlStats.droppedPerHour++;
            return "per_hour";
        }
        if (rlDay.total(t) >= rlConfig.perDay) {
            rlStats.droppedPerDay++;
            return "per_day";
        }
        rlTokens -= 1;
        rlMinute.add(t);
        rlHour.add(t);
        rlDay.add(t);
        return "";
    }

    function rlMaxBytes() {
        if (rlDisabled) return 0;
        return rlConfig.maxBytes < 0 ? 0 : rlConfig.maxBytes;
    }

    // payloadSize returns the UTF-8 byte size of obj's JSON serialization,
    // or -1 when the value can't be serialized (circular references, BigInt,
    // etc.). Returning -1 lets the caller treat unserializable payloads as
    // payload drops instead of letting them flow into the queue and explode
    // later inside the inflight XHR send path.
    function payloadSize(obj) {
        var json;
        try {
            json = JSON.stringify(obj);
        } catch(e) {
            return -1;
        }
        if (typeof json !== "string") return -1;
        if (typeof Blob === "function") {
            try { return new Blob([json]).size; } catch(e) {}
        }
        return json.length;
    }

    function parseRetryAfterMs(headerValue) {
        if (!headerValue) return 0;
        var trimmed = String(headerValue).replace(/^\s+|\s+$/g, "");
        if (!trimmed) return 0;
        if (/^-?\d+$/.test(trimmed)) {
            var n = parseInt(trimmed, 10);
            return n > 0 ? n * 1000 : 0;
        }
        var t = Date.parse(trimmed);
        if (isNaN(t)) return 0;
        var delta = t - nowMs();
        return delta > 0 ? delta : 0;
    }

    function generateId() {
        var arr = new Uint8Array(12);
        crypto.getRandomValues(arr);
        return Array.from(arr, function(b) { return b.toString(16).padStart(2, "0"); }).join("");
    }

    function getDeviceId() {
        var ls = getLocalStorage();
        var id = getStorageItem(ls, "wl_did");
        if (!id) {
            id = generateId();
            setStorageItem(ls, "wl_did", id);
        }
        return id;
    }

    // An opt-out is stored, so it lasts in every consent mode.
    function mayTrack() {
        var stored = getStorageItem(getLocalStorage(), CONSENT_KEY);
        return consentRequired ? stored === "1" : stored !== "0";
    }

    // The typed client and other tabs share this identity, and any of them can sign
    // the user out or opt out. So storage decides at every use, not memory.
    // Returns whether tracking is allowed.
    function syncIdentity() {
        if (!consented) return false;
        var ls = getLocalStorage();
        if (getStorageItem(ls, CONSENT_KEY) === "0") {
            forgetVisitor();
            return false;
        }
        if (!identityInMemory) loadIdentity();
        return true;
    }

    // Blocked or full storage refuses writes. Then memory is all there is.
    function loadIdentity() {
        var ls = getLocalStorage();
        deviceId = getDeviceId();
        identityInMemory = getStorageItem(ls, "wl_did") !== deviceId;
        userId = getStorageItem(ls, "wl_uid") || "";
    }

    function setUser(uid) {
        var ls = getLocalStorage();
        setStorageItem(ls, "wl_uid", uid);
        if (getStorageItem(ls, "wl_uid") !== uid) identityInMemory = true;
        userId = uid;
    }

    // forgetVisitor stops tracking on this page and drops what it knows and holds.
    function forgetVisitor() {
        consented = false;
        queue = [];
        userId = "";
        deviceId = "";
        clearSessionState();
        retryCount = 0;
        clearRetryTimer();
    }

    function hydrateSession() {
        if (sessionInMemory) return;
        var ss = getSessionStorage();
        sessionId = getStorageItem(ss, SESSION_ID_KEY) || "";
        lastActivity = parseInt(getStorageItem(ss, SESSION_LAST_ACTIVITY_KEY), 10) || 0;
    }

    function persistSession() {
        var ss = getSessionStorage();
        if (!sessionId) return;
        setStorageItem(ss, SESSION_ID_KEY, sessionId);
        setStorageItem(ss, SESSION_LAST_ACTIVITY_KEY, String(lastActivity));
        sessionInMemory = getStorageItem(ss, SESSION_ID_KEY) !== sessionId;
    }

    function getSessionId() {
        var now = Date.now();
        hydrateSession();
        if (!sessionId || !lastActivity || (now - lastActivity) > SESSION_TIMEOUT) {
            sessionId = generateId();
        }
        lastActivity = now;
        persistSession();
        return sessionId;
    }

    function buildURL(path) {
        var sep = path.indexOf("?") === -1 ? "?" : "&";
        return endpoint + path + sep + "key=" + encodeURIComponent(key);
    }

    function isRetryableStatus(status) {
        return status === 429 || (status >= 500 && status < 600) || status === 0;
    }

    function sendXHR(url, body, cb) {
        try {
            var xhr = new XMLHttpRequest();
            var done = false;
            function finish(ok, retryable, retryAfterMs) {
                if (done || !cb) return;
                done = true;
                cb(ok, retryable, retryAfterMs || 0);
            }
            xhr.open("POST", url);
            xhr.setRequestHeader("Content-Type", "application/json");
            if (cb) {
                xhr.timeout = 8000;
                xhr.onreadystatechange = function() {
                    if (xhr.readyState !== 4) return;
                    var status = xhr.status || 0;
                    if (status >= 200 && status < 300) {
                        finish(true, false, 0);
                        return;
                    }
                    var ra = 0;
                    if (status === 429 || status === 503) {
                        try { ra = parseRetryAfterMs(xhr.getResponseHeader("Retry-After")); } catch(e) {}
                    }
                    finish(false, isRetryableStatus(status), ra);
                };
                xhr.onerror = function() { finish(false, true, 0); };
                xhr.ontimeout = function() { finish(false, true, 0); };
            }
            xhr.send(body);
        } catch(e) {
            if (cb) cb(false, true, 0);
        }
    }

    function clearRetryTimer() {
        if (!retryTimer) return;
        clearTimeout(retryTimer);
        retryTimer = null;
    }

    function scheduleRetry() {
        if (retryTimer || !queue.length || !consented) return;
        // L6: prefer the server-provided Retry-After (set by sendXHR).
        var delay;
        if (pendingRetryAfterMs > 0) {
            delay = Math.min(30000, pendingRetryAfterMs);
            pendingRetryAfterMs = 0;
        } else {
            delay = Math.min(30000, RETRY_BASE_MS * Math.pow(2, retryCount));
        }
        retryTimer = setTimeout(function() {
            retryTimer = null;
            flush("retry");
        }, delay + Math.floor(Math.random() * 250));
    }

    function sendTrackBatch(batch, reason, cb) {
        var body = JSON.stringify({ events: batch, clientOriginated: true });
        var url = buildURL("/track");
        if ((reason === "pagehide" || reason === "hidden") && navigator.sendBeacon) {
            try {
                // Browsers ask another site first before they send it JSON, with
                // cookies allowed, which the server refuses. Text goes out at once.
                var ok = navigator.sendBeacon(url, new Blob([body], { type: "text/plain" }));
                if (ok) {
                    cb(true, false, 0);
                    return;
                }
            } catch(e) {}
        }
        sendXHR(url, body, cb);
    }

    function flush(reason) {
        if (!queue.length || inflight || !syncIdentity()) return;
        clearRetryTimer();
        var batch = queue.splice(0, Math.min(BATCH_MAX, queue.length));
        inflight = true;
        sendTrackBatch(batch, reason || "interval", function(ok, retryable, retryAfterMs) {
            inflight = false;
            if (ok) {
                retryCount = 0;
                if (queue.length) flush("drain");
                return;
            }

            if (!retryable || !consented) {
                retryCount = 0;
                if (queue.length) flush("drain");
                return;
            }

            queue = batch.concat(queue);
            retryCount++;
            if (retryCount > RETRY_MAX) {
                queue.splice(0, batch.length);
                retryCount = 0;
                if (queue.length) flush("drain");
                return;
            }
            pendingRetryAfterMs = retryAfterMs || 0;
            scheduleRetry();
        });
    }

    var UTM_PARAMS = ["utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content"];
    var ATTR_PARAMS = UTM_PARAMS.concat(["gclid", "fbclid"]);

    function extractAttributionFromURL() {
        var attrs = {};
        try {
            var sp = new URLSearchParams(location.search || "");
            for (var i = 0; i < ATTR_PARAMS.length; i++) {
                var keyName = ATTR_PARAMS[i];
                var val = sp.get(keyName);
                if (val) attrs[keyName] = val;
            }
        } catch(e) { /* URLSearchParams unsupported */ }
        return attrs;
    }

    function applyAttributionProps(props, prefix, attrs) {
        for (var i = 0; i < ATTR_PARAMS.length; i++) {
            var keyName = ATTR_PARAMS[i];
            if (attrs[keyName]) props[prefix + keyName] = attrs[keyName];
        }
    }

    function updateSessionAttribution() {
        var current = extractAttributionFromURL();
        var first = readSessionJSON(ATTR_FIRST_KEY);
        var last = readSessionJSON(ATTR_LAST_KEY);

        if (hasProperties(current)) {
            if (!hasProperties(first)) {
                first = current;
                writeSessionJSON(ATTR_FIRST_KEY, first);
            }
            last = current;
            writeSessionJSON(ATTR_LAST_KEY, last);
        }

        return {
            current: current,
            first: first,
            last: last
        };
    }

    // The fragment can hold a sign-in token, and browsers don't send it to servers.
    // One that is a route, such as #/settings, belongs to the page's address.
    function pageURL() {
        return location.href.replace(/#(?!!?\/).*$/, "");
    }

    function pageViewProps(previousURL) {
        var referrer = previousURL || document.referrer || "";
        var props = {
            url: pageURL(),
            previous_url: previousURL || "",
            referrer: referrer,
            title: document.title
        };

        if (typeof window.innerWidth === "number" && window.innerWidth > 0) {
            props.viewport_width = window.innerWidth;
        }
        if (typeof window.innerHeight === "number" && window.innerHeight > 0) {
            props.viewport_height = window.innerHeight;
        }
        if (typeof screen !== "undefined") {
            if (typeof screen.width === "number" && screen.width > 0) props.screen_width = screen.width;
            if (typeof screen.height === "number" && screen.height > 0) props.screen_height = screen.height;
        }
        if (navigator.language) props.language = navigator.language;
        try {
            var tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
            if (tz) props.timezone = tz;
        } catch(e) {}

        var attrs = updateSessionAttribution();
        applyAttributionProps(props, "", attrs.current);
        applyAttributionProps(props, "initial_", attrs.first);
        applyAttributionProps(props, "last_", attrs.last);

        if (referrer) {
            try { props.referring_domain = new URL(referrer).hostname; } catch(e) {}
        }

        return props;
    }

    function autoContextProps() {
        var props = { url: pageURL() };
        if (navigator.language) props.language = navigator.language;
        try {
            var tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
            if (tz) props.timezone = tz;
        } catch(e) {}
        return props;
    }

    function syncedAttributionUser() {
        return getStorageItem(getSessionStorage(), ATTR_SYNC_USER_KEY) || "";
    }

    function setSyncedAttributionUser(uid) {
        setStorageItem(getSessionStorage(), ATTR_SYNC_USER_KEY, uid);
    }

    function mergeIdentifyAttributionOps(uid, userPropOps) {
        var ops = cloneMap(userPropOps);
        var shouldSync = syncedAttributionUser() !== uid;
        if (!shouldSync) return { ops: ops, shouldSync: false };

        var attrs = updateSessionAttribution();
        var setOnce = cloneMap(ops.$set_once);
        var set = cloneMap(ops.$set);

        if (hasProperties(attrs.first)) {
            applyAttributionProps(setOnce, "initial_", attrs.first);
        }
        if (hasProperties(attrs.last)) {
            applyAttributionProps(set, "last_", attrs.last);
        }

        if (hasProperties(setOnce)) ops.$set_once = setOnce;
        if (hasProperties(set)) ops.$set = set;
        return { ops: ops, shouldSync: hasProperties(setOnce) || hasProperties(set) };
    }

    function utf8Bytes(input) {
        var str = String(input);
        var out = "";
        for (var i = 0; i < str.length; i++) {
            var code = str.charCodeAt(i);
            if (code >= 0xd800 && code <= 0xdbff && i + 1 < str.length) {
                var next = str.charCodeAt(i + 1);
                if (next >= 0xdc00 && next <= 0xdfff) {
                    code = 0x10000 + ((code - 0xd800) << 10) + (next - 0xdc00);
                    i++;
                }
            }
            if (code < 0x80) {
                out += String.fromCharCode(code);
            } else if (code < 0x800) {
                out += String.fromCharCode(0xc0 | (code >> 6));
                out += String.fromCharCode(0x80 | (code & 0x3f));
            } else if (code < 0x10000) {
                out += String.fromCharCode(0xe0 | (code >> 12));
                out += String.fromCharCode(0x80 | ((code >> 6) & 0x3f));
                out += String.fromCharCode(0x80 | (code & 0x3f));
            } else {
                out += String.fromCharCode(0xf0 | (code >> 18));
                out += String.fromCharCode(0x80 | ((code >> 12) & 0x3f));
                out += String.fromCharCode(0x80 | ((code >> 6) & 0x3f));
                out += String.fromCharCode(0x80 | (code & 0x3f));
            }
        }
        return out;
    }

    function sha256Hex(input) {
        var ascii = utf8Bytes(input);
        function rightRotate(value, amount) {
            return (value >>> amount) | (value << (32 - amount));
        }
        var mathPow = Math.pow;
        var maxWord = mathPow(2, 32);
        var words = [];
        var asciiBitLength = ascii.length * 8;
        var initialHash = sha256Hex.h = sha256Hex.h || [];
        var k = sha256Hex.k = sha256Hex.k || [];
        var primeCounter = k.length;
        var isComposite = {};
        for (var candidate = 2; primeCounter < 64; candidate++) {
            if (!isComposite[candidate]) {
                for (var i = 0; i < 313; i += candidate) isComposite[i] = candidate;
                initialHash[primeCounter] = (mathPow(candidate, 0.5) * maxWord) | 0;
                k[primeCounter++] = (mathPow(candidate, 1 / 3) * maxWord) | 0;
            }
        }
        var hash = initialHash.slice(0);
        ascii += "\x80";
        while (ascii.length % 64 - 56) ascii += "\x00";
        for (var j = 0; j < ascii.length; j++) {
            var code = ascii.charCodeAt(j);
            words[j >> 2] |= code << ((3 - j) % 4) * 8;
        }
        words[words.length] = ((asciiBitLength / maxWord) | 0);
        words[words.length] = (asciiBitLength);
        for (var offset = 0; offset < words.length;) {
            var w = words.slice(offset, offset += 16);
            var oldHash = hash.slice(0);
            for (var round = 0; round < 64; round++) {
                var w15 = w[round - 15];
                var w2 = w[round - 2];
                var a = hash[0];
                var e = hash[4];
                var temp1 = hash[7]
                    + (rightRotate(e, 6) ^ rightRotate(e, 11) ^ rightRotate(e, 25))
                    + ((e & hash[5]) ^ ((~e) & hash[6]))
                    + k[round]
                    + (w[round] = (round < 16) ? w[round] : (
                        w[round - 16]
                        + (rightRotate(w15, 7) ^ rightRotate(w15, 18) ^ (w15 >>> 3))
                        + w[round - 7]
                        + (rightRotate(w2, 17) ^ rightRotate(w2, 19) ^ (w2 >>> 10))
                    ) | 0);
                var temp2 = (rightRotate(a, 2) ^ rightRotate(a, 13) ^ rightRotate(a, 22))
                    + ((a & hash[1]) ^ (a & hash[2]) ^ (hash[1] & hash[2]));
                hash = [(temp1 + temp2) | 0].concat(hash);
                hash[4] = (hash[4] + temp1) | 0;
            }
            for (var h = 0; h < 8; h++) hash[h] = (hash[h] + oldHash[h]) | 0;
        }
        var result = "";
        for (var x = 0; x < 8; x++) {
            for (var y = 3; y + 1; y--) {
                var b = (hash[x] >> (y * 8)) & 255;
                result += ((b < 16) ? "0" : "") + b.toString(16);
            }
        }
        return result;
    }

    function hashInput(parts) {
        return parts.join("\x1f");
    }

    function subjectValue(subject, unit) {
        subject = subject || {};
        var aliases = {
            user: "user_id",
            device: "device_id",
            account: "account_id",
            org: "org_id",
            session: "session_id",
            thread: "thread_id",
            request: "request_id",
            custom: "custom_key"
        };
        var key = aliases[unit] || unit;
        if (key === "user_id") return subject.user_id || userId || "";
        if (key === "device_id") return subject.device_id || deviceId || "";
        if (key === "session_id") return subject.session_id || sessionId || getSessionId();
        if (key.indexOf("attr.") === 0) return (subject.attributes || {})[key.slice(5)] || "";
        return subject[key] || "";
    }

    function bucket(projectID, envKey, entityKey, salt, subjectKey) {
        var hex = sha256Hex(hashInput([projectID, envKey, entityKey, salt, subjectKey]));
        if (!hex) return 0;
        var bytes = [];
        for (var i = 0; i < 7; i++) bytes.push(parseInt(hex.slice(i * 2, i * 2 + 2), 16));
        var value = bytes[0] * Math.pow(2, 45)
            + bytes[1] * Math.pow(2, 37)
            + bytes[2] * Math.pow(2, 29)
            + bytes[3] * Math.pow(2, 21)
            + bytes[4] * Math.pow(2, 13)
            + bytes[5] * Math.pow(2, 5)
            + (bytes[6] >>> 3);
        return Math.floor((value / Math.pow(2, 53)) * 100000);
    }

    function pickVariant(variants, b) {
        if (!variants || !variants.length) return null;
        var total = 0;
        for (var i = 0; i < variants.length; i++) total += Math.max(0, Number(variants[i].weight || 0));
        if (total <= 0) return null;
        var point = (b / 100000) * total;
        var cursor = 0;
        for (var j = 0; j < variants.length; j++) {
            cursor += Math.max(0, Number(variants[j].weight || 0));
            if (point < cursor) return variants[j];
        }
        return variants[variants.length - 1];
    }

    function subjectHash(value) {
        return value ? "sha256:" + sha256Hex(String(value)) : "";
    }

    function choiceAssignmentID(projectID, envKey, choiceKey, version, subjectKey) {
        return "chas_" + sha256Hex(hashInput([projectID, envKey, choiceKey, String(version), subjectKey])).slice(0, 32);
    }

    function choiceVariantKey(value, index) {
        if (typeof value === "string" && value) return value;
        if (typeof value === "number" || typeof value === "boolean") return String(value);
        return "v" + (index + 1);
    }

    function normalizeChoiceVariants(rawVariants, options) {
        var out = [];
        if (!rawVariants || !rawVariants.length) return out;
        var weights = (options && options.weights) || [];
        for (var i = 0; i < rawVariants.length; i++) {
            var raw = rawVariants[i];
            var value = raw;
            var keyName = "";
            var weight = Number(weights[i] || 0);
            if (raw && typeof raw === "object" && !Array.isArray(raw) &&
                (Object.prototype.hasOwnProperty.call(raw, "value") ||
                    Object.prototype.hasOwnProperty.call(raw, "payload") ||
                    Object.prototype.hasOwnProperty.call(raw, "key") ||
                    Object.prototype.hasOwnProperty.call(raw, "weight"))) {
                value = Object.prototype.hasOwnProperty.call(raw, "value") ? raw.value : raw.payload;
                keyName = raw.key ? String(raw.key) : choiceVariantKey(value, i);
                if (!weight) weight = Number(raw.weight || 0);
            } else {
                keyName = choiceVariantKey(value, i);
            }
            if (!weight) weight = 1;
            out.push({ key: keyName, value: value, weight: weight });
        }
        return out;
    }

    function choiceVersion(variants, explicit, salt) {
        if (explicit !== undefined && explicit !== null && explicit !== "") return String(explicit);
        try {
            return sha256Hex(JSON.stringify(stableChoiceSchema(variants, salt))).slice(0, 12);
        } catch(e) {
            return sha256Hex(String(variants.length)).slice(0, 12);
        }
    }

    function stableChoiceSchema(variants, salt) {
        var schema = [];
        for (var i = 0; i < variants.length; i++) {
            schema.push({
                key: variants[i].key,
                weight: variants[i].weight
            });
        }
        return { salt: salt || "", variants: schema };
    }

    function resolveChoiceSubject(subject, unit) {
        subject = subject || {};
        if (unit) {
            return { unit: unit, key: subjectValue(subject, unit) };
        }
        if (subject.user_id) return { unit: "user_id", key: subject.user_id };
        if (subject.device_id) return { unit: "device_id", key: subject.device_id };
        if (subject.account_id) return { unit: "account_id", key: subject.account_id };
        if (subject.org_id) return { unit: "org_id", key: subject.org_id };
        if (subject.session_id) return { unit: "session_id", key: subject.session_id };
        if (subject.custom_key) return { unit: "custom_key", key: subject.custom_key };
        if (choiceSubjectUnit) return { unit: choiceSubjectUnit, key: subjectValue(subject, choiceSubjectUnit) };
        return null;
    }

    function warnChoiceUnitChange(choiceKey, unit) {
        var previous = choiceUnits[choiceKey];
        if (!previous) {
            choiceUnits[choiceKey] = unit;
            return;
        }
        if (previous === unit) return;
        var warningKey = choiceKey + "\x1f" + unit;
        if (choiceUnitWarnings[warningKey]) return;
        choiceUnitWarnings[warningKey] = true;
        if (typeof console !== "undefined" && console && typeof console.warn === "function") {
            console.warn("wirelog.choice: choice '" + choiceKey + "' used randomization unit '" + previous + "' and now '" + unit + "'. Use a stable unit per choice key to preserve stickiness.");
        }
    }

    function localChoice(choiceKey, rawVariants, options) {
        syncIdentity();
        options = options || {};
        var variants = normalizeChoiceVariants(rawVariants, options);
        var fallback = Object.prototype.hasOwnProperty.call(options, "fallback")
            ? options.fallback
            : (variants.length ? variants[0].value : undefined);
        if (!choiceKey || !variants.length) {
            return { choice_key: choiceKey || "", value: fallback, reason: "invalid_choice", exposure_allowed: false };
        }
        var subject = options.subject || {};
        var resolved = resolveChoiceSubject(subject, options.unit || "");
        if (resolved && !resolved.key && !options.unit) {
            // The page named its visitor, who has since signed out or not consented.
            return { choice_key: choiceKey, value: fallback, reason: "no_subject", exposure_allowed: false };
        }
        if (!resolved || !resolved.key) {
            throw new Error("wirelog.choice requires wirelog.identify(userId), wirelog.visitor(), or an explicit subject before assignment");
        }
        warnChoiceUnitChange(choiceKey, resolved.unit);
        var envKey = options.environment || environmentKey || "production";
        var projectKey = options.seed || options.choiceSeed || choiceSeed || key;
        var salt = options.salt || choiceKey;
        var versionText = choiceVersion(variants, options.version, salt);
        var allocation = Object.prototype.hasOwnProperty.call(options, "allocation")
            ? Number(options.allocation)
            : 100;
        if (isNaN(allocation)) allocation = 100;
        if (allocation < 100) {
            var allocationBucket = bucket(projectKey, envKey, choiceKey, salt + ":allocation", resolved.key);
            if (allocationBucket >= Math.floor(Math.max(0, allocation) * 1000)) {
                return {
                    choice_key: choiceKey,
                    value: fallback,
                    reason: "not_allocated",
                    choice_version: versionText,
                    environment_key: envKey,
                    allocation_key: choiceKey,
                    randomization_unit: resolved.unit,
                    subject_key_hash: subjectHash(resolved.key),
                    exposure_allowed: false
                };
            }
        }
        var variant = pickVariant(variants, bucket(projectKey, envKey, choiceKey, salt + ":variant", resolved.key));
        if (!variant) {
            return {
                choice_key: choiceKey,
                value: fallback,
                reason: "default",
                choice_version: versionText,
                environment_key: envKey,
                allocation_key: choiceKey,
                randomization_unit: resolved.unit,
                subject_key_hash: subjectHash(resolved.key),
                exposure_allowed: false
            };
        }
        var assignment = {
            choice_key: choiceKey,
            value: variant.value,
            variant_key: variant.key,
            variant_weight: variant.weight,
            reason: "client_choice",
            choice_version: versionText,
            environment_key: envKey,
            assignment_id: choiceAssignmentID(projectKey, envKey, choiceKey, versionText, resolved.key),
            allocation_key: choiceKey,
            randomization_unit: resolved.unit,
            subject_key_hash: subjectHash(resolved.key),
            exposure_allowed: true
        };
        if (options.expose !== false) api.expose(assignment, subject);
        return assignment;
    }

    function enqueueEvent(eventType, props, userProps, insertID, asUser) {
        if (!consented) return false;
        if (rlAllow() !== "") return false;
        if (!syncIdentity()) return false;
        updateSessionAttribution();
        var mergedProps = mergeMaps(autoContextProps(), props || {});
        var event = {
            event_type: eventType,
            device_id: deviceId || "",
            session_id: getSessionId(),
            user_id: asUser || userId || "",
            time: new Date().toISOString(),
            event_properties: mergedProps,
            user_properties: userProps || {},
            insert_id: insertID || generateId(),
            library: LIB,
            clientOriginated: true
        };
        var maxBytes = rlMaxBytes();
        var size = payloadSize(event);
        if (size < 0 || (maxBytes > 0 && size > maxBytes)) {
            rlStats.droppedPayloadSize++;
            return false;
        }
        if (queue.length >= QUEUE_MAX) queue.shift();
        queue.push(event);
        if (queue.length >= BATCH_MAX) flush("batch");
        return true;
    }

    function payloadHash(value) {
        if (value === undefined) return "";
        try {
            return "sha256:" + sha256Hex(JSON.stringify(value));
        } catch(e) {
            return "";
        }
    }

    function exposureProps(assignment) {
        assignment = assignment || {};
        return {
            environment_key: assignment.environment_key || environmentKey,
            choice_key: assignment.choice_key || "",
            choice_version: assignment.choice_version || "",
            choice_kind: "choice",
            variant_key: assignment.variant_key || "",
            variant_weight: assignment.variant_weight === undefined ? "" : String(assignment.variant_weight),
            randomization_unit: assignment.randomization_unit || "",
            subject_key_hash: assignment.subject_key_hash || "",
            assignment_id: assignment.assignment_id || "",
            allocation_key: assignment.allocation_key || "",
            reason: assignment.reason || "",
            payload_hash: payloadHash(assignment.value)
        };
    }

    var api = {
        track: function(eventType, props, userProps) {
            enqueueEvent(eventType, props, userProps, "");
        },
        identify: function(uid, userProps, userPropOps) {
            var trimmed = (uid || "").trim();
            if (!trimmed) return;
            choiceSubjectUnit = "user_id";
            if (!syncIdentity()) return;
            // Later events belong to this user even when the request isn't sent.
            setUser(trimmed);
            // L1+L2: identify also counts against the per-instance limit so
            // a remount loop can't open unbounded XHRs.
            if (rlAllow() !== "") return;

            var merged = mergeIdentifyAttributionOps(trimmed, userPropOps || {});
            var body = {
                user_id: trimmed,
                device_id: deviceId || "",
                user_properties: userProps || {},
                user_property_ops: merged.ops
            };
            var size = payloadSize(body);
            if (size < 0 || (rlMaxBytes() > 0 && size > rlMaxBytes())) {
                rlStats.droppedPayloadSize++;
                return;
            }
            sendXHR(buildURL("/identify"), JSON.stringify(body), function(ok) {
                if (ok && merged.shouldSync) {
                    setSyncedAttributionUser(trimmed);
                }
            });
        },
        reset: function() {
            userId = "";
            choiceSubjectUnit = "";
            clearSessionState();
            var ls = getLocalStorage();
            removeStorageItem(ls, "wl_did");
            removeStorageItem(ls, "wl_uid");
            deviceId = "";
            if (consented) loadIdentity();
        },
        optIn: function() {
            consented = true;
            setStorageItem(getLocalStorage(), CONSENT_KEY, "1");
            loadIdentity();
        },
        optOut: function() {
            forgetVisitor();
            var ls = getLocalStorage();
            removeStorageItem(ls, "wl_did");
            removeStorageItem(ls, "wl_uid");
            setStorageItem(ls, CONSENT_KEY, "0");
        },
        flush: function() {
            flush("manual");
        },
        visitor: function() {
            choiceSubjectUnit = "device_id";
            return syncIdentity() ? deviceId : "";
        },
        assignment: function(choiceKey, variants, opts) {
            return localChoice(choiceKey, variants || [], opts || {});
        },
        choice: function(choiceKey, variants, opts) {
            return localChoice(choiceKey, variants || [], opts || {}).value;
        },
        choiceAsync: function(choiceKey, variants, opts) {
            return Promise.resolve(api.choice(choiceKey, variants || [], opts || {}));
        },
        expose: function(assignment, subject) {
            if (!assignment || !assignment.exposure_allowed || !assignment.choice_key) return false;
            subject = subject || {};
            var ok = enqueueEvent("wirelog.exposure", exposureProps(assignment), {}, assignment.assignment_id || "", subject.user_id);
            if (ok) sdkStats.exposureCount++;
            return ok;
        },
        rateLimitStats: function() {
            return {
                droppedBurst: rlStats.droppedBurst,
                droppedPerMinute: rlStats.droppedPerMinute,
                droppedPerHour: rlStats.droppedPerHour,
                droppedPerDay: rlStats.droppedPerDay,
                droppedPayloadSize: rlStats.droppedPayloadSize
            };
        },
        choiceStats: function() {
            return {
                exposureCount: sdkStats.exposureCount
            };
        },
        configureChoices: function(opts) {
            if (!opts || typeof opts !== "object") return;
            var nextSeed = opts.seed || opts.choiceSeed || opts.projectId;
            if (nextSeed) choiceSeed = String(nextSeed);
        },
        configureRateLimit: function(opts) {
            if (!opts || typeof opts !== "object") return;
            if (opts.disabled !== undefined) rlDisabled = !!opts.disabled;
            if (typeof opts.eventsPerSecond === "number" && opts.eventsPerSecond > 0) rlConfig.eventsPerSecond = opts.eventsPerSecond;
            if (typeof opts.burst === "number" && opts.burst > 0) rlConfig.burst = opts.burst;
            if (typeof opts.eventsPerMinute === "number" && opts.eventsPerMinute > 0) rlConfig.perMinute = opts.eventsPerMinute;
            if (typeof opts.eventsPerHour === "number" && opts.eventsPerHour > 0) rlConfig.perHour = opts.eventsPerHour;
            if (typeof opts.eventsPerDay === "number" && opts.eventsPerDay > 0) rlConfig.perDay = opts.eventsPerDay;
            if (typeof opts.maxEventBytes === "number") rlConfig.maxBytes = opts.maxEventBytes;
            resetLimiter();
        }
    };
    window.wirelog = api;
    window.wl = api;

    if (consented) loadIdentity();
    window.addEventListener("pagehide", function() { flush("pagehide"); });
    document.addEventListener("visibilitychange", function() {
        if (document.visibilityState === "hidden") flush("hidden");
    });

    setInterval(function() { flush("interval"); }, BATCH_INTERVAL);

    // Auto page_view
    if (script.getAttribute("data-auto") !== "false" && consented) {
        api.track("page_view", pageViewProps(""));
        lastPageURL = pageURL();
    }

    // SPA navigation tracking (on by default, opt-out via data-spa="false")
    if (script.getAttribute("data-spa") !== "false") {
        var origPush = history.pushState;
        var origReplace = history.replaceState;
        function onNav() {
            setTimeout(function() {
                // Routers also call replaceState to keep a scroll position.
                var previous = lastPageURL;
                if (previous === pageURL()) return;
                lastPageURL = pageURL();
                if (syncIdentity()) api.track("page_view", pageViewProps(previous));
            }, 0);
        }
        history.pushState = function() {
            var out = origPush.apply(this, arguments);
            onNav();
            return out;
        };
        history.replaceState = function() {
            var out = origReplace.apply(this, arguments);
            onNav();
            return out;
        };
        window.addEventListener("popstate", onNav);
    }
})();
