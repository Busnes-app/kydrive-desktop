#!/usr/bin/env python3
"""Fails unless a Flatpak repository holds exactly the app that belongs in a channel, by ID, name
and what its two programs say of themselves.

    check-channel.py ky build-flatpak/repo

An update replaces the app a person already has, so KyDrive's channel may hold nothing but KyDrive.
The IDs are in linux/packaging/apps.json. One can never change after a release, so this check also
holds that file to the IDs the owner chose. Needs ostree."""

import json
import subprocess
import sys
from pathlib import Path

root = Path(__file__).resolve().parents[1]
IDS = {"ky": "com.kysecurity.drive", "krotri": "com.krotri.drive"}


def cat(repo, *args):
    return subprocess.run(["ostree", f"--repo={repo}", *args], check=True, stdout=subprocess.PIPE).stdout


def ostree(repo, *args):
    return cat(repo, *args).decode()


def programs(repo, ref, apps, app):
    """The names around a program say nothing about it: the window holds its own ID (as Qt's UTF-16)
    and not the other app's, and the core its own name in the message for a second start."""
    window = cat(repo, "cat", ref, f"/files/bin/{apps[app]['app']}")
    for name, a in apps.items():
        if (a["id"].encode("utf-16-le") in window) != (name == app):
            sys.exit(f"{repo}: the program {apps[app]['app']} is not {IDS[app]}'s")
    if f"another {apps[app]['core']} is already running".encode() not in cat(repo, "cat", ref, f"/files/bin/{apps[app]['core']}"):
        sys.exit(f"{repo}: the program {apps[app]['core']} is not {IDS[app]}'s")


def main(app, repo):
    apps = json.loads((root / "linux/packaging/apps.json").read_text())
    app_id = apps[app]["id"]
    if app_id != IDS[app]:
        sys.exit(f"linux/packaging/apps.json says {app_id}, not {IDS[app]}: installed copies would get no more updates.")
    build = {"ky": "brand-build-ky.json", "krotri": "brand-build.json"}[app]
    want = json.loads((root / "assets" / build).read_text())["products"]["kydrive"]["native"]["name"]
    names = []
    for ref in ostree(repo, "refs").split():
        kind, _, rest = ref.partition("/")
        owner = rest.split("/")[0]
        if kind == "app" and owner == app_id:
            entry = ostree(repo, "cat", ref, f"/export/share/applications/{app_id}.desktop")
            names += [line[5:] for line in entry.splitlines() if line.startswith("Name=")]
            programs(repo, ref, apps, app)
        elif not (kind in ("appstream", "appstream2") or kind == "runtime" and owner.startswith(app_id + ".")):
            sys.exit(f"{repo}: {ref} is not {app_id}")
    if names != [want]:
        sys.exit(f"{repo}: holds {names or 'no app'}, not {want}")
    print(f"{repo}: {want}, {app_id}")


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] not in ("ky", "krotri"):
        sys.exit(__doc__)
    main(*sys.argv[1:])
