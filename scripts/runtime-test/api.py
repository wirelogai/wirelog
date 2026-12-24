#!/usr/bin/env python3
"""Uses WireLog's real API for scripts/e2e-container.sh.

  api.py setup URL STATE            create a project and give it one of everything
  api.py erase URL STATE USER       erase a user
  api.py backup URL STATE           back up now, and wait until it is done
  api.py answers URL STATE          print what the queries answer
  api.py check URL STATE            prove that keys, password and dashboard work
  api.py load URL STATE RATE SECS   send RATE events a second, then compare counts;
                                    0 seconds only makes the projects

STATE is a file that carries keys from one command to the next. The password is
read from PASSWORD.
"""

import concurrent.futures
import http.cookiejar
import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

DASHBOARD = """version: 1
id: focus
title: Focus
sections:
  - title: Activity
    cards:
      - id: active-users
        title: Active users
        kind: chart
        viz: line
        query: active | last 30d | unique distinct_id by day
"""

QUERIES = [
    "* | last 30d | count by event_type | top 20",
    "purchase | last 30d | sum event_properties.amount by event_properties.plan",
    "* | last 30d | unique distinct_id",
    "funnel signup -> purchase | last 30d",
    "sessions | last 30d | count by session.country",
    "users | where user.plan = \"pro\" | count",
    "inspect * | last 30d",
]

LOAD_PROJECTS = 10  # one project may send 10,000 events a minute


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


class Client:
    def __init__(self, url):
        self.url = url
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(NoRedirect, urllib.request.HTTPCookieProcessor(self.jar))

    def call(self, method, path, body=None, key=None, form=False):
        """Returns the status and the decoded answer."""
        data, headers = None, {}
        if form:
            data = urllib.parse.urlencode(body).encode()
        elif body is not None:
            data, headers["Content-Type"] = json.dumps(body).encode(), "application/json"
        if key:
            headers["X-API-Key"] = key
        request = urllib.request.Request(self.url + path, data=data, headers=headers, method=method)
        try:
            with self.opener.open(request, timeout=60) as answer:
                status, raw = answer.status, answer.read()
        except urllib.error.HTTPError as error:
            status, raw = error.code, error.read()
        try:
            return status, json.loads(raw)
        except ValueError:
            return status, raw.decode(errors="replace")

    def must(self, want, *args, **kwargs):
        status, answer = self.call(*args, **kwargs)
        if status != want:
            sys.exit(f"{args[0]} {args[1]} answered {status}, expected {want}: {str(answer)[:300]}")
        return answer

    def sign_in(self, password, want=303):
        self.must(want, "POST", "/login", {"password": password}, form=True)


def admin(client, state):
    """The admin key. Making one ends the one before it."""
    if "admin" not in state:
        client.sign_in(os.environ["PASSWORD"])
        state["admin"] = client.must(200, "POST", "/api/instance/admin-key")["admin_key"]
    return state["admin"]


def setup(client, state):
    admin(client, state)
    project = client.must(201, "POST", "/api/admin/projects", {"name": "Shop"}, key=state["admin"])
    state["id"], state["public"], state["secret"] = project["id"], project["public_key"], project["secret_key"]
    base = "/api/projects/" + state["id"]
    state["named"] = client.must(201, "POST", base + "/keys", {"name": "CI", "kind": "secret"})["key"]
    state["token"] = client.must(201, "POST", base + "/tokens", {"name": "agent", "scopes": ["query"]})["token"]
    state["cookies"] = {cookie.name: cookie.value for cookie in client.jar}

    now = time.time()
    events = []
    for n in range(300):
        user = f"user-{n % 30}"
        events.append({
            "event_type": ["page_view", "signup", "purchase"][n % 3], "insert_id": f"e{n}",
            "user_id": user, "device_id": f"device-{n % 30}", "session_id": f"session-{n % 60}",
            "time": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now - (n % 20) * 86_400 - n)),
            "event_properties": {"plan": ["free", "pro"][n % 2], "amount": n, "url": f"https://shop.example/p/{n % 7}"},
        })
    accepted = client.must(200, "POST", "/track", {"events": events}, key=state["public"])
    if accepted["accepted"] != len(events):
        sys.exit(f"accepted {accepted}")
    for n in range(5):
        client.must(200, "POST", "/identify", {
            "user_id": f"user-{n}", "device_id": f"laptop-{n}",
            "user_properties": {"plan": "pro", "email": f"user-{n}@shop.example"},
        }, key=state["public"])
    dashboard = {"source_yaml": DASHBOARD}
    client.must(200, "PUT", "/api/dashboard-sync/focus", dashboard, key=state["secret"])
    wait_for(lambda: count(client, state["secret"]) == len(events), "the events to be stored")


def wait_for(done, what, seconds=30):
    until = time.monotonic() + seconds
    while not done():
        if time.monotonic() > until:
            sys.exit(f"waited too long for {what}")
        time.sleep(0.1)


def rows(client, key, query):
    return client.must(200, "POST", "/query", {"q": query, "format": "json"}, key=key)["rows"]


def count(client, key, query="* | last 40d | count"):
    return sum(row["count"] for row in rows(client, key, query))


def erase(client, state, user):
    client.must(200, "DELETE", f"/api/gdpr/users/{user}", key=state["secret"])


def backup(client, state):
    path = "/api/admin/backup"
    admin(client, state)
    before = client.must(200, "GET", path, key=state["admin"]).get("last_backup")
    client.must(202, "POST", path, key=state["admin"])

    def done():
        status = client.must(200, "GET", path, key=state["admin"])
        if status.get("error"):
            sys.exit(f"backup failed: {status}")
        return not status["running"] and status.get("last_backup") != before

    wait_for(done, "the backup")


def answers(client, state):
    out = {query: sorted(rows(client, state["secret"], query), key=json.dumps) for query in QUERIES}
    users = rows(client, state["secret"], "* | last 40d | count by user_id | top 100")
    out["users"] = sorted(row["user_id"] for row in users)
    if not all(out.values()):
        sys.exit(f"a query answered nothing: {[query for query, got in out.items() if not got]}")
    print(json.dumps(out, sort_keys=True, indent=1))


def check(client, state):
    client.sign_in("not the password", want=401)
    base = "/api/projects/" + state["id"]
    client.must(401, "GET", base)
    client.sign_in(os.environ["PASSWORD"])
    dashboards = client.must(200, "GET", base + "/dashboards")
    if [d["title"] for d in dashboards] != ["Focus"]:
        sys.exit(f"dashboards: {dashboards}")
    client.must(200, "GET", base + "/dashboards/" + dashboards[0]["id"])
    earlier = Client(client.url)
    cookies = "; ".join(f"{name}={value}" for name, value in state["cookies"].items())
    earlier.opener.addheaders = [("Cookie", cookies)]
    earlier.must(401, "GET", base)  # a restore ends every session

    projects = client.must(200, "GET", "/api/admin/projects", key=state["admin"])
    if [p["id"] for p in projects if p["name"] == "Shop"] != [state["id"]]:
        sys.exit(f"projects: {projects}")
    before = count(client, state["token"])
    if before != count(client, state["named"]) or before == 0:
        sys.exit("the keys disagree")
    client.must(401, "POST", "/query", {"q": "* | last 1d | count"}, key="sk_wrong")
    client.must(200, "POST", "/track", {"event_type": "after", "user_id": "new"}, key=state["public"])
    wait_for(lambda: count(client, state["secret"]) == before + 1, "a new event to be stored")


def load(client, state, rate, seconds):
    """Every event must be counted exactly once, whatever else the server does."""
    rate, seconds = int(rate), int(seconds)
    if "load" not in state:
        admin(client, state)
        state["load"] = [
            client.must(201, "POST", "/api/admin/projects", {"name": f"Load {n}"}, key=state["admin"])
            for n in range(LOAD_PROJECTS)
        ]
    if seconds == 0:
        return
    batch = rate // LOAD_PROJECTS
    sent = {project["id"]: 0 for project in state["load"]}
    took = []

    def send(project, round_number):
        events = [{
            "event_type": ["page_view", "click", "signup"][n % 3], "insert_id": f"{round_number}-{n}",
            "user_id": f"u{(round_number * batch + n) % 5000}", "session_id": f"s{(round_number * batch + n) // 12}",
            "event_properties": {"url": f"https://shop.example/p/{n}", "plan": "pro", "ms": n},
        } for n in range(batch)]
        began = time.monotonic()
        answer = Client(client.url).must(200, "POST", "/track", {"events": events}, key=project["public_key"])
        if answer["accepted"] != batch:
            sys.exit(f"accepted {answer}")
        return project["id"], time.monotonic() - began

    began = time.monotonic()
    with concurrent.futures.ThreadPoolExecutor(LOAD_PROJECTS * 2) as pool:
        waiting = []
        for step in range(seconds * LOAD_PROJECTS):
            pause = began + step / LOAD_PROJECTS - time.monotonic()
            if pause > 0:
                time.sleep(pause)
            waiting.append(pool.submit(send, state["load"][step % LOAD_PROJECTS], step // LOAD_PROJECTS))
        for done in waiting:
            project_id, elapsed = done.result()
            sent[project_id] += batch
            took.append(elapsed)
    spent = time.monotonic() - began
    took.sort()
    for project in state["load"]:
        key, want = project["secret_key"], sent[project["id"]]
        wait_for(lambda k=key, w=want: count(client, k) >= w, "the events to be stored")
        got = count(client, key)
        if got != want:
            sys.exit(f"sent {want} events, stored {got}")
    total = sum(sent.values())
    print(f"{total} events in {spent:.0f} s, all stored once; answers: half within "
          f"{took[len(took) // 2] * 1000:.0f} ms, 99% within {took[int(len(took) * 0.99)] * 1000:.0f} ms, slowest {took[-1] * 1000:.0f} ms")


def main():
    if len(sys.argv) < 4:
        sys.exit(__doc__)
    command, url, path, *rest = sys.argv[1:]
    commands = {
        "setup": setup, "erase": erase, "backup": backup, "answers": answers, "check": check,
        "load": load,
    }
    state = {}
    if os.path.exists(path):
        with open(path, encoding="utf-8") as file:
            state = json.load(file)
    commands[command](Client(url), state, *rest)
    with open(path, "w", encoding="utf-8") as file:
        json.dump(state, file)


if __name__ == "__main__":
    main()
