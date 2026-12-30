# WireLog

Self-hosted product analytics that you and your AI agents can query. Your app sends events over HTTP. You ask questions in a short pipe language, and the answer is a Markdown table (or JSON, or CSV).

```text
signup | last 30d | count by event_properties.plan
funnel signup -> activate -> purchase | last 30d
retention signup | last 90d
```

Everything runs in one container: the server, its web pages, and the [ClickHouse](https://clickhouse.com) database that holds the events. It backs itself up to a bucket you own.

## Run It

You need Docker and 512 MB to 2 GB of free memory, [as you choose](docs/deployment.md#memory). No image is published yet, so build it once:

```bash
git clone https://github.com/wirelogai/wirelog
cd wirelog
docker build -t wirelog --build-arg VERSION=$(git describe --tags --always) .
```

Then start it. This prints the password you sign in with:

```bash
export WIRELOG_ADMIN_PASSWORD=$(openssl rand -hex 16)
echo "$WIRELOG_ADMIN_PASSWORD"
docker run -d --name wirelog --restart unless-stopped --stop-timeout 60 \
  -p 127.0.0.1:3000:3000 -p 127.0.0.1:3001:3001 -v wirelog:/data \
  -e WIRELOG_ADMIN_PASSWORD -e WIRELOG_TRUSTED_PROXIES=private wirelog
```

Open <http://localhost:3000>, sign in, and create a project. You get two keys: a public one (`pk_`) that can only send, and a secret one (`sk_`) that can also query. The secret key is shown once. Put them where the commands below find them:

```bash
PUBLIC_KEY=pk_...
SECRET_KEY=sk_...
```

## Send an Event

```bash
curl http://localhost:3000/track \
  -H "X-API-Key: $PUBLIC_KEY" -H "Content-Type: application/json" \
  -d '{"event_type":"signup","user_id":"alice","event_properties":{"plan":"free"}}'
```

On a website, one line sends a `page_view` for every page:

```html
<script src="http://localhost:3000/wirelog.js" data-key="pk_YOUR_PUBLIC_KEY"></script>
```

There are also clients for [TypeScript](clients/typescript), [Python](clients/python), and [Go](clients/go).

## Ask a Question

An event can be queried about a second after it arrives:

```bash
curl http://localhost:3000/query \
  -H "X-API-Key: $SECRET_KEY" -H "Content-Type: application/json" \
  -d '{"q":"signup | last 7d | count by event_properties.plan"}'
```

```text
# signup
**Results:** 1

| plan | count |
|------|-------|
| free | 1     |

*2ms · 1 rows scanned*
```

`inspect * | last 7d` lists the events you have and their properties. The [query language](docs/query-language.md) also has funnels, retention, paths, sessions, and lifecycle counts.

To let an agent do this, give it an access token from the project's page and the address `http://localhost:3000/public/llms.txt`, which explains everything it needs. There are also [skills](skills) for coding agents, and [`wl`](tools/cli), a command-line client that draws dashboards from YAML files.

## Before You Rely on It

- **Backups.** The commands above keep your data on one disk only. Give WireLog a bucket (Cloudflare R2, Amazon S3, or another S3-compatible store with conditional writes) and it backs up every six hours. A new container with an empty disk and the same bucket restores the last backup by itself. Start from [`compose.example.yml`](compose.example.yml).
- **Access.** WireLog listens on your own machine only, as started above. Port 3000 is for you. Port 3001 takes events and nothing else, so your site's proxy can send it a whole path:

  ```nginx
  location ^~ /wl/ {
      proxy_pass http://127.0.0.1:3001/;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header Cookie "";
  }
  ```

  Visitors then load `https://example.com/wl/wirelog.js`, and their events go back the same way. [Connecting a website](docs/deployment.md#connecting-a-website) has Caddy, Cloudflare, and more.

[Running WireLog](docs/deployment.md) covers both, and settings, upgrades, and what each error means.

## Documentation

- [docs.wirelog.ai](https://docs.wirelog.ai): guides for tracking, identity, and queries
- [Query language](docs/query-language.md), [HTTP API](docs/api.md), [dashboards](docs/dashboards.md), [keys and access](docs/auth.md), [limits](docs/policies.md)

## Security

Please report a security problem [privately](https://github.com/wirelogai/wirelog/security/advisories/new), not in an issue. See [`SECURITY.md`](SECURITY.md).

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md).

## Licence

[MIT](LICENSE). [`THIRD_PARTY_NOTICES.txt`](THIRD_PARTY_NOTICES.txt) lists the licences of what WireLog includes. The image also carries ClickHouse and its notices, under `/usr/share/doc/wirelog`.
