# Security

## Report a Problem

Use GitHub's private reporting: [open a report](https://github.com/wirelogai/wirelog/security/advisories/new). Only the maintainers can read it. Please don't open a public issue, and don't test on an instance that isn't yours.

Say which version (the commit you built from), what an attacker needs, and how to reproduce it. We answer in the report, and credit you in the advisory unless you prefer otherwise.

This covers everything in this repository: the server, the browser script, the SDKs, the CLI, and the skills.

## Versions

Fixes go into `main` and the newest release of each package. Older versions get none, so please update.

## What to Expect of WireLog

- A public key (`pk_`) is visible to every visitor of your site. It can send events and set profile properties, but reads nothing. Anyone who has it can send made-up events.
- A secret key (`sk_`) or the admin password gives full access to a project or the instance.
- WireLog trusts its administrator, the machine it runs on, and whoever can write to its bucket.

[`docs/auth.md`](docs/auth.md) says what each key can do, and [`docs/deployment.md`](docs/deployment.md) what to expose to the internet.
