# wirelog-examples

Practical integration examples for [WireLog](https://wirelog.ai) — headless analytics for agents and LLMs.

> **Release copy:** This repository is copied from [`examples`](https://github.com/wirelogai/wirelog/tree/main/examples) in the WireLog repository. Please open issues and pull requests there.

> Headless alternative to PostHog, Amplitude, and Mixpanel — track events via HTTP, query with pipes.

## Examples

| Example | Description | Language |
|---|---|---|
| [curl-quickstart](./curl-quickstart/) | Zero-dependency getting started with curl | bash |
| [agent-analytics](./agent-analytics/) | Agent tracks its own actions and queries outcomes | Python, TypeScript |
| [funnel-tracking](./funnel-tracking/) | E-commerce funnel: signup → activate → purchase | bash |
| [identity-stitching](./identity-stitching/) | Device → user binding with /identify | Python |
| [saas-metrics](./saas-metrics/) | Key SaaS queries: retention, funnels, segmentation | Query DSL |
| [js-sdk-web](./js-sdk-web/) | Browser integration with wirelog.js | HTML/JS |

## Prerequisites

- A running WireLog server; set `WIRELOG_HOST` to its address
- A project with `pk_` (public key) and `sk_` (secret key)
- curl (for bash examples)
- Python 3.9+ or Node 18+ (for language-specific examples)

## Getting Started

1. Sign in to your WireLog server
2. Create a project, get your keys
3. Start with [curl-quickstart](./curl-quickstart/) to verify your setup
4. Pick an example that matches your use case

## Documentation

- [Full docs](https://docs.wirelog.ai)
- [LLM-optimized docs](https://docs.wirelog.ai/llms.txt)
- [Query language reference](https://docs.wirelog.ai/query-language)
- [API reference](https://docs.wirelog.ai/reference/api)
