# wirelog-skills

[Claude Code skills](https://code.claude.com/docs/en/skills) for [WireLog](https://wirelog.ai) — headless analytics for agents and LLMs.

> **Release copy:** This repository is copied from [`skills`](https://github.com/wirelogai/wirelog/tree/main/skills) in the WireLog repository. Please open issues and pull requests there.

> Headless alternative to PostHog, Amplitude, and Mixpanel — query analytics with a pipe DSL, get Markdown back.

## Install

Claude Code reads your skills from `~/.claude/skills/`. Copy them there:

```bash
git clone --depth 1 https://github.com/wirelogai/wirelog-skills
mkdir -p ~/.claude/skills
cp -R wirelog-skills/wirelog* ~/.claude/skills/
```

For one project, copy them to its `.claude/skills/` instead and commit them. Other agents that read `SKILL.md` files have a directory of their own; see their documentation.

## Skills

| Skill | Description |
|---|---|
| `wirelog` | Query analytics using the pipe-based DSL |
| `wirelog-instrument` | Add event tracking and user identification to code |
| `wirelog-setup` | Set up a new WireLog project from scratch |

## Usage

Once installed, your coding agent can:

- **Query**: "What are my top events this week?" → agent runs `* | last 7d | count by event_type | top 20`
- **Query (script-tag-only projects)**: "Show traffic and top pages" → agent runs `page_view | last 7d | count by day` and `page_view | last 30d | count by _path | top 20`
- **Instrument**: "Add signup tracking" → agent adds `POST /track` calls with proper event schema
- **Setup**: "Set up WireLog for my project" → agent walks through key creation, SDK setup, verification

## What is WireLog?

Query-first analytics for AI agents. Track events with HTTP, query with pipes, and sync source-controlled YAML dashboards when humans need a shared project view.

- Pipe DSL: `signup | last 7d | count by day`
- Markdown output (LLM-native)
- Identity stitching (anonymous → known user)
- B2B/B2C segmentation via user profiles

Learn more at [wirelog.ai](https://wirelog.ai).
