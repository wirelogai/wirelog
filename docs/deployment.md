# Running WireLog

WireLog is one container. It runs its own ClickHouse for events and SQLite for everything else, keeps both in `/data`, and backs both up to a bucket you own.

## What You Need

- Docker, and **512 MB to 2 GB of free memory**. A new instance uses about 70 MB, and one with a million events about 200 MB. Loads and large queries use more, up to a [limit](#memory) that you can lower for a small server.
- A disk for `/data`. WireLog stops accepting events when less than 1 GB is free (or a tenth of the disk, if that is smaller).
- A bucket for backups: Cloudflare R2, Amazon S3, or another S3-compatible store with conditional writes (`If-Match` and `If-None-Match`). Without a bucket WireLog runs, but its data exists only on that disk.

## Quick Start

```bash
docker build -t wirelog --build-arg VERSION=$(git describe --tags --always) .
cp compose.example.yml /somewhere/compose.yml
cd /somewhere
cat > .env <<EOF
WIRELOG_ADMIN_PASSWORD=$(openssl rand -hex 16)
WIRELOG_BUCKET_URL=https://ACCOUNT.r2.cloudflarestorage.com/BUCKET/wirelog
WIRELOG_BUCKET_KEY_ID=...
WIRELOG_BUCKET_SECRET=...
EOF
chmod 600 .env
docker compose up -d
```

Open `http://localhost:3000` and sign in with the password in `.env`. Create a project; its Setup page has the snippet to install.

Then check **Instance settings**: it should show a backup within a minute. The first one is made right after the first start.

To try WireLog without a bucket:

```bash
export WIRELOG_ADMIN_PASSWORD=$(openssl rand -hex 16)
echo "$WIRELOG_ADMIN_PASSWORD"
docker run -d --name wirelog --restart unless-stopped --stop-timeout 60 \
  --read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges \
  --log-opt max-size=10m --log-opt max-file=3 \
  -p 127.0.0.1:3000:3000 -p 127.0.0.1:3001:3001 -v wirelog:/data \
  -e WIRELOG_ADMIN_PASSWORD -e WIRELOG_TRUSTED_PROXIES=private wirelog
```

Keep the restart policy. When ClickHouse crashes, WireLog stops as a whole, and only Docker starts it again.

### Bucket Permissions

Give WireLog a key for this one bucket that may read, write, list, and delete objects. Give each instance its own bucket or prefix. Do not set a lifecycle rule that expires objects: WireLog removes old backups itself, and newer ones can depend on older ones.

| Store | `WIRELOG_BUCKET_URL` | `WIRELOG_BUCKET_REGION` |
|---|---|---|
| Cloudflare R2 | `https://ACCOUNT.r2.cloudflarestorage.com/BUCKET/PREFIX` | `auto` (default) |
| Amazon S3 | `https://s3.REGION.amazonaws.com/BUCKET/PREFIX` | the bucket's region |

## Settings

Settings are environment variables. WireLog refuses to start when one is wrong, and lists every problem at once. Set a secret either directly or, as `NAME_FILE`, as the path of a file that holds it.

| Variable | Default | Notes |
|---|---|---|
| `WIRELOG_ADMIN_PASSWORD` | (required) | Signs the administrator in. At least 12 characters. Changing it ends every session, but [replaces no key](#if-someone-else-had-access). Also `_FILE` |
| `WIRELOG_BUCKET_URL` | (empty) | Where backups go: endpoint, bucket, and an optional prefix. Use `https://`; with `http://` to anything but a private network, WireLog warns at each start |
| `WIRELOG_BUCKET_KEY_ID` | (empty) | Access key ID. Also `_FILE` |
| `WIRELOG_BUCKET_SECRET` | (empty) | Secret access key. Also `_FILE` |
| `WIRELOG_BUCKET_REGION` | `auto` | Region |
| `WIRELOG_BACKUP_INTERVAL` | `6h` | From `5m` to `168h` |
| `WIRELOG_BACKUP_RETAIN_DAYS` | `30` | How long backups are kept, up to `36500`. With a short interval less: at most 200,000 backups, which is 694 days at `5m` |
| `WIRELOG_CLICKHOUSE_MEMORY_MB` | `2048` | Ceiling for ClickHouse's memory. At least 512 |
| `WIRELOG_TRUSTED_PROXIES` | `127.0.0.0/8,::1/128` | Networks whose forwarding headers are believed; `private` stands for every peer with a private address. Replaces the default. See [below](#wirelog_trusted_proxies) |
| `WIRELOG_VISITOR_LOCATION` | (empty) | `cloudflare` stores where visitors are, as Cloudflare tells it. See [below](#behind-cloudflare) |
| `WIRELOG_EVENTS_PORT` | `3001` | The port that takes events only, and may face the internet. `0` turns it off |
| `WIRELOG_DATA_DIR` | `/data` | Holds both databases. Must be writable by uid 65532 in the container |
| `PORT`, `HOST` | `3000`, `0.0.0.0` | Where the server listens. Keep this port private |
| `BUFFER_MAX_SIZE`, `BUFFER_FLUSH_MS` | `1000`, `1000` | Events are stored in batches of this size, or after this many milliseconds |
| `CLICKHOUSE_URL` | (empty) | A separate ClickHouse server, for development only. Turns backups off |

Limits on request rates, sizes, and queries are policies, not settings. See [`policies.md`](policies.md).

### Memory

`WIRELOG_CLICKHOUSE_MEMORY_MB` limits ClickHouse. The server around it uses about 30 MB at rest, and more while it takes in many large requests. When a query needs more than the limit it fails with an error, and events are still stored. If you also set a container memory limit, make it at least 256 MB larger than this setting, or the kernel may kill the container during a large query.

On a small server, set it to `512`. WireLog then uses fewer threads and smaller buffers, moves large sorts and groupings to the disk, and, below 1024, runs one query at a time. With that setting, 1.1 million events loaded in 40 seconds, and ordinary queries over all of them took up to a second. With `2048` or more, ClickHouse works at full speed.

Backups and restores need far less than the default. Restoring 24 million events, 6 GB on disk, took ClickHouse 560 MB. A container can still show as full in `docker stats`, because files that were read stay cached until something needs the memory. `docker top` and `ps` show up to 500 MB more for ClickHouse than it needs: they count its program file, which is on the disk too.

### Stopping

Keep `stop_grace_period: 60s`. On a stop WireLog finishes open requests, stores buffered events, closes both databases, and lets go of the bucket. That usually takes under 5 seconds and at most 50. A request that takes longer than 10 seconds to finish is cut off without an answer. Docker's default of 10 seconds can cut the stop short. After a kill or a crash, the databases recover on the next start, and up to one second of accepted events is lost.

## Connecting a Website

WireLog listens on two ports:

| Port | Serves | Who may reach it |
|---|---|---|
| `3000` | Everything: sign-in, pages, queries, the API, and events | You and your servers |
| `3001` | `/track`, `/identify`, `/wirelog.js` (also as `/public/wirelog.js`), and `/healthz`. The rest is `404` | Everyone |

Send a path of your own site, such as `/wl/`, to port 3001:

```nginx
# nginx. The slash at the end of proxy_pass matters: it takes /wl off.
location ^~ /wl/ {
    proxy_pass http://127.0.0.1:3001/;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header Cookie "";   # WireLog has no use for your site's cookies
}
```

```caddyfile
# Caddy
handle_path /wl/* {
    reverse_proxy 127.0.0.1:3001 {
        header_up -Cookie
    }
}
```

If the proxy is a container on WireLog's network, use `wirelog:3001` and publish no port for it. Set `WIRELOG_TRUSTED_PROXIES: private`, so that WireLog [tells visitors apart](#wirelog_trusted_proxies). Then load the script from that path. It sends events back to where it came from:

```html
<script src="https://example.com/wl/wirelog.js" data-key="pk_..."></script>
```

With the npm package, give the same address: `wl.init({ apiKey: "pk_...", host: "https://example.com/wl" })`. Enter it once as **Address for browsers** on a project's Setup page, and every example there is ready to paste.

To check it, `https://example.com/wl/healthz` answers `ok`, and `https://example.com/wl/login` answers `404`.

**Or use a name of its own**, such as `events.example.com`: for several sites, for a site without a proxy, or with a Cloudflare Tunnel. Send the whole name to port 3001, and load `https://events.example.com/wirelog.js`. A path on your own site is better when you can have it: browsers send events without asking first, a content security policy with `'self'` already allows it, and blockers stop it less often.

To reach the web UI on port 3000, use a VPN, or a tunnel: `ssh -L 3000:127.0.0.1:3000 server`, then `http://localhost:3000`. Programs on other machines that query need port 3000 on a private address. Never publish port 3000 to the internet.

### `WIRELOG_TRUSTED_PROXIES`

WireLog must know which peers are your proxy. Otherwise every visitor seems to come from the proxy's address and shares its rate limits, sign-in throttling, and location, and the session cookie is not marked `Secure`.

`private` is right for most: it believes whoever connects from this machine or a private network, Docker's among them.

```yaml
WIRELOG_TRUSTED_PROXIES: private
```

A trusted peer can claim any client address, and so get around rate limits, blocked networks, and sign-in throttling. `private` trusts every container and machine that reaches WireLog from a private address, and takes the visitor's address from the last proxy only. If some of those machines are not yours, list only the proxy, such as `172.18.0.10/32`, and give it that address with `ipv4_address` in your compose file. A container sees a proxy that runs on the host as its Docker network's gateway:

```bash
docker inspect -f '{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}' CONTAINER   # such as 172.18.0.1
```

With two proxies in a row, list the first one's address next to `private`, and check that the second passes on the `X-Forwarded-For` it got. nginx does with the line above. Caddy and Traefik drop it unless you name the first proxy in their own `trusted_proxies` or `trustedIPs`. Otherwise every visitor has the first proxy's address.

### Keeping Addresses Out

WireLog stores each visitor's address with their events. To store none, set the [policy](policies.md#ip-anonymization-modes) `ip_anonymization` to `drop`. Rate limits still count the address, in memory only. This is about events: like any web server, WireLog writes the address that connected to it in its log when a request fails or a script is loaded. Behind a proxy that is the proxy's address.

### Behind Cloudflare

Cloudflare can tell WireLog where visitors are. WireLog ignores that until you set `WIRELOG_VISITOR_LOCATION: cloudflare`, because anyone who reaches your proxy around Cloudflare can send those headers themselves. Do all of this:

1. **Let only Cloudflare reach the proxy.** With a Cloudflare Tunnel that is already so. Otherwise allow ports 80 and 443 only from [Cloudflare's addresses](https://www.cloudflare.com/ips/) in your firewall, or in nginx:

   ```nginx
   allow 173.245.48.0/20;   # one line for each range on that page, IPv6 as well
   # ...
   deny all;
   ```

   Other Cloudflare customers can still send requests through it. To keep them out as well, use [authenticated origin pulls](https://developers.cloudflare.com/ssl/origin-configuration/authenticated-origin-pull/) with your own certificate, or a tunnel.
2. **Without a tunnel, list the same ranges in `WIRELOG_TRUSTED_PROXIES`:**

   ```yaml
   WIRELOG_TRUSTED_PROXIES: private,173.245.48.0/20,103.21.244.0/22 # and the others
   ```

   With Caddy, name them there as well (`trusted_proxies static ...` under `servers` in the global options), because Caddy drops what a proxy it doesn't know says.

   Without them, everyone who comes through the same Cloudflare address counts as one visitor: they share its rate limits, and events hold Cloudflare's address. Check the ranges now and then; Cloudflare announces changes there.
3. **Set `WIRELOG_VISITOR_LOCATION: cloudflare`**, and turn on **Add visitor location headers** under Rules → Settings → Managed Transforms in Cloudflare. Without it Cloudflare sends the country at most.

## Backups

Every six hours, and right after the first start, WireLog writes a backup of both databases to the bucket. Most add only the events since the last full one; a new full backup starts every week. A week's backups depend on each other, so they are removed together, once the last of them is older than `WIRELOG_BACKUP_RETAIN_DAYS`. The newest week is always kept. Events keep being accepted and stored: writes wait a fraction of a second while it starts.

**Instance settings** shows the last good backup, the next one, and what is wrong, and has a **Back up now** button. That backup holds every event accepted before you press it. Programs can use the admin key:

```bash
curl -X POST -H "X-API-Key: ak_..." http://localhost:3000/api/admin/backup   # start one
curl -H "X-API-Key: ak_..." http://localhost:3000/api/admin/backup           # see how it went
```

To hear about trouble, watch `/readyz` from outside. It needs no key:

```bash
curl -H "Accept: application/json" http://localhost:3000/readyz
# {"backup":{"last_success":"2026-01-15T10:30:00Z","state":"ok","running":false},"status":"ready"}
```

Alert when it does not answer `200`, when `backup.state` is `failing` or `late`, or when it has `"warning":"disk"`. Neither failed backups nor a full disk make WireLog unready: a restart would not help.

### What a Lost Disk Loses

Everything since the last good backup: events, and changes to projects, keys, and dashboards. Shorten `WIRELOG_BACKUP_INTERVAL` if six hours is too much to lose.

What you took away since then returns with the restore. **A revoked key or token works again, so revoke it again. A deleted project is back, so delete it again.** If a key leaked, press **Back up now** right after you revoke it. **Instance settings** reminds you of this for 30 days after a restore.

### Erased Users

An erased user stays erased after a restore: each erasure is also written to the bucket, and repeated after every restore. If the bucket is away, WireLog keeps trying, and **Instance settings** shows how many erasures wait. Until they are written, a lost disk would bring those users back.

It covers the user's events, sessions, choices, profile, and device links, and what the linked devices sent before the user was known. Data that arrives after the erasure is new and stays, even when a restore repeats the erasure.

Erasures that arrive while one is running are done together. One takes about a second with events in a few months, and several seconds with events in a hundred, because ClickHouse gives every month's files a new version each time. When many erasures follow one another, each waits until the versions before it are gone, so that they do not fill the memory.

ClickHouse first only marks the rows as deleted. Before each weekly full backup, and weekly while there is no bucket or no backup succeeds, WireLog rewrites the files, so the rows leave the disk **within about 7 days**. Its query log, which can name the user, also keeps 7 days.

Backups made before that still contain the user until they expire. That takes `WIRELOG_BACKUP_RETAIN_DAYS` plus 7 days and up to two backup intervals, so **a little over 37 days** with the defaults, as long as backups succeed. The record of the erasure, with the user's ID, stays in the bucket about a week longer. To be rid of the data sooner, lower that setting. If you stop using an instance, delete its bucket yourself.

## Restoring on a New Machine

Start WireLog with an empty `/data` and the same bucket settings. That is all:

1. If the old container still runs, press **Back up now** and wait until **Instance settings** shows the new backup. Stopping makes no backup, so events that arrive later stay behind; stop sending first if every event counts.
2. Stop the old container. A clean stop lets go of the bucket at once.
3. On the new machine, use the same `compose.yml` and `.env`, and run `docker compose up -d`.
4. `docker compose logs -f` shows `Start-up: empty data directory: restoring backup ...`, then `Ready`. Until then `/readyz` answers `not ready: restoring`.

If the old machine died, the new one waits its turn: the old one's claim on the bucket ends after 5 minutes without a sign of life. Until then the new container exits with a message that says how long is left, and `restart: unless-stopped` tries again.

If you move or copy `/data` itself instead, stop WireLog first. After a crash, a moved `/data` waits up to 2.5 minutes to see whether the original still runs.

The same wait follows when the whole machine crashes or loses power, even with `/data` where it was: WireLog cannot tell a restarted machine from a copy of it. `/track` answers `503` meanwhile, so senders should retry. A normal stop, or a crash of only the container, does not lead to this wait.

The admin password comes from your settings, not from the backup. Project keys, access tokens, the admin key, and dashboards come back as they were. Everyone has to sign in again. Then check for keys, tokens, and projects that [should not be back](#what-a-lost-disk-loses).

From then on the old disk is out of date, and WireLog refuses to start on it. This keeps two copies from writing to one bucket.

To go back to an older backup, delete the newer directories under `backups/` in the bucket and start with an empty `/data`. Copy the bucket first.

Practice this once: run the same image on another machine with a **copy** of the bucket.

## If Someone Else Had Access

A new `WIRELOG_ADMIN_PASSWORD` ends every session, and nothing more. Whoever was signed in may have made or copied keys, so also:

1. Replace the admin key under **Instance settings**. It shows when the key was made and last used.
2. In each project's Settings, rotate the secret key, and revoke the additional keys and access tokens you don't know. Rotate the public key if somebody misuses it.
3. Press **Back up now**, so that a restore does not bring the old keys back.

## Upgrading

```bash
git pull && docker build -t wirelog --build-arg VERSION=$(git describe --tags --always) .
docker compose -f /somewhere/compose.yml up -d
```

Press **Back up now** first. Migrations run at start-up and take seconds. WireLog does not run on data that a newer version has used, so going back means restoring a backup made before the upgrade.

### From a Version Before Port 3001

What worked keeps working, except visitor locations. Look at three things:

- **Locations from Cloudflare** stop until you set `WIRELOG_VISITOR_LOCATION: cloudflare` in your compose file. Check first that [the conditions](#behind-cloudflare) hold.
- **New snippets** load `/wirelog.js`. An nginx file that lets through only `/public/wirelog.js` answers 404 for it, so [send the path to port 3001](#connecting-a-website) instead. Snippets that are on your site already keep working.
- **Port 3001** must be published, as in [`compose.example.yml`](../compose.example.yml), when the proxy runs outside Docker.

## When WireLog Refuses to Start

WireLog stops with a message rather than guess when its disk and its bucket disagree. It changes nothing when it does. Read the message with `docker compose logs`.

### Settings

| Message | What to do |
|---|---|
| `configuration invalid: ...` | Correct each setting it names |
| `set the variable or its _FILE form, not both` | Remove one of the two |
| `WIRELOG_BUCKET_URL, WIRELOG_BUCKET_KEY_ID and WIRELOG_BUCKET_SECRET must be set together, or not at all` | Set all three. The variable may be empty in `.env` |
| `ClickHouse needs a memory limit of at least 512 MB` | Raise `WIRELOG_CLICKHOUSE_MEMORY_MB` |

### The Data Directory

| Message | What to do |
|---|---|
| `another WireLog process is using the data directory` | Another container has the same volume. Stop it |
| `the data directory must be writable by uid 65532` | With a bind mount: `sudo chown -R 65532:65532 DIRECTORY` |
| `the data directory is not empty and is not a WireLog instance` | Point `/data` at an empty directory or a new volume |
| `the data directory is damaged: ...` | Files in `/data` are missing, empty, or changed. The message says which: `wirelog.db is missing` or `is empty`, `ClickHouse holds no WireLog database`, `a database lost tables that it had (...)`, which includes the views that fill them, or `wirelog.db failed its integrity check`. Put them back if you can. Otherwise move the directory away and start with an empty one, which restores the last backup |
| `instance.json: written by a newer WireLog`, or `a newer version of WireLog has used this data` | Run that version or a later one |

### The Bucket

| Message | What to do |
|---|---|
| `the data directory is empty and the bucket cannot be used` | WireLog cannot tell whether there is data to restore. Correct the bucket's URL, key, or region, or wait until the store answers. To start without backups, remove the bucket settings |
| `another WireLog container is using this bucket (host ...)` | Stop the other container. If its machine is gone, wait the time the message gives. If the message says `a copy of this data directory runs`, keep one of the two and remove the other |
| `the bucket belongs to another WireLog instance` | Use a different bucket or prefix. Each instance needs its own |
| `the bucket holds backups of more than one instance` | Two instances were given the same prefix. Move one instance's directories under `backups/` elsewhere |
| `this disk is stale: ...` | A newer copy of this instance has run elsewhere. To continue with its data, start with an empty `/data`. To keep this disk instead and give up the other copy's data, delete `instance.json` from the bucket; if the message names a backup, delete that backup and any newer ones too |
| `WireLog stopped: restore: ...` | The restore failed for the reason that follows. Correct it and start the container again: the restore starts over, and nothing needs cleaning up |
| `a restore did not finish and ...` | WireLog starts the restore over once it can reach a backup. Correct the bucket settings. If the bucket has no backup any more, that data is gone: empty `/data` to start new |
| `the full backup it is based on is missing or unreadable` | Part of a backup was deleted from the bucket. Delete that backup's directory to restore the one before it |
| `the SQLite snapshot holds something that WireLog does not create` | Somebody changed the backup. Find out who can write to the bucket, then delete that backup's directory to restore the one before it |
| `the bucket's store does not support conditional writes` | Use a store that does, such as R2 or S3 |
| `the bucket took far too long` | A backup or restore may take 10 minutes plus the time for its size at 256 KB/s. Check the connection to the store |
| `the bucket rejected the request: its answers carry no Date header` | WireLog needs the store's clock. If a proxy stands in between, let that header through |
| `instance.json in the bucket does not list its backups, but there are finished ones` | A test version of WireLog wrote it, or somebody changed it. Stop every WireLog on this bucket, delete `instance.json`, and start again: WireLog then finds the backups by their own manifests |
| `read instance.json: object is larger than expected` | Something other than WireLog wrote it. A server with its data on disk starts, but makes no backups. Delete the file while no WireLog runs |
| `an erasure record in the bucket cannot be read: "erasures/..."` | A restore stops rather than bring an erased user back. The message names the object. Put a good copy back. If there is none, deleting it lets the restore go on, but the user it named may be back: repeat the erasures made since that backup |
| `instance.json in the bucket is not valid`, or `lease.json is not valid` | Something other than WireLog wrote to the bucket. Restore the file, or delete it while no WireLog runs |

If the bucket stops working while `/data` holds an instance, WireLog starts and keeps running. It says so on **Instance settings** and in the log, and backs up again once the bucket answers.

### While Running

| Symptom | What it means |
|---|---|
| The container stops with `another WireLog container took over this bucket` | A second copy started after this one lost touch with the bucket for 5 minutes. Keep the copy you want and remove the other |
| Backups fail with `the SQLite snapshot failed its integrity check` | `wirelog.db` is damaged. Older backups stay as they are. Restore the last good one on an empty `/data` |
| Backups fail with `instance.json in the bucket was changed or removed while WireLog runs` | Somebody edited the bucket. Restart WireLog, which checks everything again |
| `/track` answers `503` with `Retry-After`, and `/readyz` has `"warning":"disk"` | The disk is nearly full. Free some space soon: the SDKs try again only for a short while |
| `/readyz` answers `not ready: ingest` | Events could not be stored for at least a minute. The log says why |
| `/readyz` answers `not ready: database` or `clickhouse` | A database does not answer. The log says why |

## Local Development

1. Copy `.env.example` to `.env`.
2. `docker compose up -d` starts a separate ClickHouse on ports 8123 and 9000.
3. `go run ./cmd/wirelog` starts the server on `http://localhost:3000`. Sign in with the password in `.env`.

With `CLICKHOUSE_URL` set, WireLog uses that server, keeps `wirelog.db` in `WIRELOG_DATA_DIR`, and makes no backups.

| Script | What it does |
|---|---|
| `scripts/test-runtime.sh` | Every Go test, in a container with its own ClickHouse and object store. Needs only Docker |
| `scripts/e2e-container.sh` | Builds the image and runs what only whole containers can prove: kills, a lost disk, two containers on one bucket, a full disk. Name scenarios to run only those |

## How It Fits Together

- **Start-up** (`cmd/wirelog/supervisor.go`): lock `/data`, compare it with the bucket (`internal/instance/decide.go`), take the bucket's lease, start ClickHouse, restore if the disk is empty, migrate, serve. HTTP answers from the first moment: `/healthz` with `ok`, everything else with `503` until ready.
- **ClickHouse** (`internal/chserver`): listens on loopback inside the container, with a new random password at each start. Queries use a second, read-only user that cannot reach files, the network, or other tables. ClickHouse itself can reach one place on the network: the bucket's host and port. It checks that the certificate is for that host, and follows no redirects. All queries together may use 60% of its memory; at most 16 run at once, and a result has at most 20,000 rows and 32 MB. Core dumps are off.
- **Backups** (`internal/backup`): events are cut while writes wait at a gate (`internal/gate`), then uploaded by ClickHouse; SQLite is copied after that. Buffered events are stored first. Writes wait at most 10 seconds; if ClickHouse needs longer, that backup is given up and tried again. A backup counts once `instance.json` in the bucket lists it, which is the last step. Every new holder of the lease stamps that file before it decides anything, and each change to it depends on the version read, so a container that was paused and lost its claim cannot add or remove a backup when it wakes up.
- **Deletions** (`deleteRows` in `internal/service`): ClickHouse replaces every part of a table for each deletion, and keeps the replaced parts in memory for a while. So waiting erasures share one deletion for each table, and any deletion first waits while too many replaced parts are left: 4 for each MB of ClickHouse's memory limit, or 1,000 more than are in use if that is higher. The built-in ClickHouse drops them after about 20 seconds instead of 8 minutes. That is safe in a power failure because WireLog syncs the data disk every 5 seconds (`internal/chserver/syncdisk.go`); events of the last seconds may still be lost.
- **Migrations** (`internal/db`): embedded SQL files, run in name order at start-up and after a restore.
- **Hourly work** (`internal/retention`): deletes events older than each project's `retention_days`, and finishes interrupted erasures.
- **Request limits**: 10 seconds for headers, 30 seconds for a whole request (10 for the body of a large one with a public key), 60 seconds for a response (30 minutes for a user data export, 10 for an erasure), and 2 minutes for an idle connection.
- Request logs leave out query strings and the user IDs in erasure and export paths, and errors from ClickHouse leave out the values in a query. The settings that are secret never reach the log.
- Static files are part of the binary; rebuild after changing `public/`.

## Keeping This Document Updated

The code is ground truth. If you find any inconsistencies, update this document.

Update when: settings, start-up decisions, refusal messages, the image, or backup behavior change.
