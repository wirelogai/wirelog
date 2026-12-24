# Choices

`wirelog.choice()` is the default experimentation API. Choices are declared in
application code, resolve synchronously, and record exposure asynchronously
through the normal ingest path.

```js
wirelog.identify("u_123");

const headline = wirelog.choice("landing_h1", [
  { key: "welcome", value: "Welcome to our site" },
  { key: "best", value: "The best site in the world" },
]);

wirelog.track("signup");
```

Use `wirelog.visitor()` before `choice()` for anonymous device-level tests.
Weighted variants use `{ key, value, weight }`; `assignment()` returns the full
packet when application code needs the selected variant key.

For internationalization, keep `key` stable and make `value` an i18n lookup key
or locale-specific payload. The generated `choice_version` ignores `value`, so
copy and translation edits do not rebucket users when variant keys and weights
stay the same.

```js
const assignment = wirelog.assignment("landing_h1", [
  { key: "welcome", value: "landing.h1.welcome", weight: 1 },
  { key: "best", value: "landing.h1.best", weight: 1 },
]);

headline.textContent = i18n.t(assignment.value);
```

Set a stable choice seed, such as your WireLog project ID, to preserve
assignments across API key rotation:

```html
<script src="https://wirelog.example.com/public/wirelog.js"
        data-key="pk_..."
        data-choice-seed="proj_..."></script>
```

The SDK warns when the same `choice_key` is evaluated with different
randomization units in one runtime. Keep one unit per choice key: usually
`user_id` for product experiments, or `device_id` for anonymous visitor tests.

Analyze results with the CLI or query DSL:

```bash
wl choice results landing_h1 --conversion signup --window 7d
wl query "choice landing_h1 | results signup | window 7d | unit user_id" --json
```
