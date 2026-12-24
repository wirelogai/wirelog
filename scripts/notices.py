#!/usr/bin/env python3
"""Writes the licences of everything that is built into our two programs.

scripts/notices.py           writes both THIRD_PARTY_NOTICES.txt files
scripts/notices.py --check   fails when one of them is out of date
"""

import json
import os
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
LICENCE_FILE = re.compile(r"^(licen[sc]e|copying|notice|patents|.*-licen[sc]e)", re.IGNORECASE)
RULE = "=" * 80

SERVER_FILES = [
    ("Apache ECharts 6.1.0", "https://echarts.apache.org", ["public/echarts.LICENSE.txt", "public/echarts.NOTICE.txt"]),
    ("zrender 6.1.0, in Apache ECharts", "https://github.com/ecomfe/zrender", ["public/zrender.LICENSE.txt"]),
    ("tslib 2.3.0, in Apache ECharts", "https://github.com/microsoft/tslib", ["public/tslib.LICENSE.txt"]),
    ("Tailwind CSS 4.3.5", "https://tailwindcss.com", ["public/tailwind.LICENSE.txt"]),
    ("JetBrains Mono", "https://www.jetbrains.com/lp/mono", ["public/fonts/OFL.txt", "public/fonts/AUTHORS.txt"]),
    ("ClickHouse, in the container image", "https://clickhouse.com", ["scripts/clickhouse.LICENSE.txt"]),
]
CLI_FILES = [
    (name, url, [f.replace("public/echarts", "tools/cli/internal/dashboard/assets/echarts") for f in files])
    for name, url, files in SERVER_FILES[:3]
]


def go(directory: str, goos: str, *args: str) -> str:
    env = {**os.environ, "GOOS": goos, "GOARCH": "amd64", "CGO_ENABLED": "0"}
    return subprocess.run(["go", *args], cwd=ROOT / directory, env=env, check=True, capture_output=True, text=True).stdout


def modules(directory: str, package: str, systems: list[str]) -> dict[tuple[str, str], set[pathlib.Path]]:
    """The modules that a program contains, each with its licence files."""
    found: dict[tuple[str, str], set[pathlib.Path]] = {}
    for goos in systems:
        decoder, text, at = json.JSONDecoder(), go(directory, goos, "list", "-deps", "-json=Dir,Module", package), 0
        while at < len(text.rstrip()):
            listed, at = decoder.raw_decode(text, at)
            at += len(text[at:]) - len(text[at:].lstrip())
            module = listed.get("Module")
            if not module or module.get("Main"):
                continue
            files = found.setdefault((module["Path"], module["Version"]), set())
            # A part of a module can have a licence of its own.
            folder, top = pathlib.Path(listed["Dir"]), pathlib.Path(module["Dir"])
            for parent in [folder, *folder.parents]:
                files.update(f for f in parent.iterdir() if f.is_file() and LICENCE_FILE.match(f.name) and f.suffix != ".go")
                if parent == top:
                    break
    return found


def notices(directory: str, package: str, systems: list[str], files: list, intro: str) -> str:
    parts = [(name, url, [(ROOT / f).read_text("utf-8") for f in texts]) for name, url, texts in files]
    goroot = pathlib.Path(go(directory, "linux", "env", "GOROOT").strip())
    parts.append(("The Go standard library", "https://go.dev", [(goroot / "LICENSE").read_text("utf-8")]))
    for (path, version), found in sorted(modules(directory, package, systems).items()):
        if not found:
            sys.exit(f"{path} {version} has no licence file")
        parts.append((f"{path} {version}", f"https://pkg.go.dev/{path}@{version}", [f.read_text("utf-8", "replace") for f in sorted(found)]))
    out = [intro.strip()]
    for name, url, texts in parts:
        out.append(f"{RULE}\n{name}\n{url}\n{RULE}")
        out += [t.replace("\r\n", "\n").strip() for t in texts]
    return "\n\n".join(re.sub(r"[ \t]+$", "", part, flags=re.MULTILINE) for part in out) + "\n"


def main() -> None:
    wanted = {
        "THIRD_PARTY_NOTICES.txt": notices(".", "./cmd/wirelog", ["linux"], SERVER_FILES, """
The WireLog server contains the software below, under the licences given here.
The map's coastline comes from Natural Earth, which is in the public domain.

The container image also contains:
- ClickHouse, under the Apache License 2.0, unchanged and as a separate program.
  Its licence is below. Those of its parts are in the image, in
  /usr/share/doc/wirelog/CLICKHOUSE_NOTICES.txt. Its source is at
  https://github.com/ClickHouse/ClickHouse, under the version's tag.
- Debian packages, whose licences are in the image, in /usr/share/doc.
"""),
        "tools/cli/THIRD_PARTY_NOTICES.txt": notices("tools/cli", ".", ["linux", "darwin", "windows"], CLI_FILES, """
The wl program contains the software below, under the licences given here.
"""),
    }
    for path, text in wanted.items():
        if sys.argv[1:] != ["--check"]:
            (ROOT / path).write_text(text, "utf-8")
        elif not (ROOT / path).exists() or (ROOT / path).read_text("utf-8") != text:
            sys.exit(f"{path} is out of date: run scripts/notices.py")


main()
