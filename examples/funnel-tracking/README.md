# Funnel Tracking

Track an e-commerce funnel (signup → activate → purchase) and query conversion rates. Pure curl — no dependencies.

## Setup

```bash
export WIRELOG_PK="pk_your_public_key"
export WIRELOG_SK="sk_your_secret_key"
export WIRELOG_HOST="https://wirelog.example.com"
```

## Run

```bash
./track-funnel.sh
```

The script lets 10 users sign up, 7 of them activate, and 3 of those purchase. The funnel answers:

```text
| level | users |
|-------|-------|
| 1     | 3     |
| 2     | 4     |
| 3     | 3     |
```

`level` is the furthest step that a user reached, so everyone is counted once. To get how many reached at least a step, add up its row and those below it: 3 + 4 + 3 = 10 signed up, 4 + 3 = 7 activated, 3 purchased.
