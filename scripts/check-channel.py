#!/usr/bin/env python3
"""Fails unless a Flatpak repository holds exactly the app that belongs in a channel, by ID and name.

    check-channel.py ky build-flatpak/repo

An update replaces the app a person already has, so KyDrive's channel may hold nothing but KyDrive.
The IDs are in linux/packaging/apps.json; one that is still a placeholder is refused, because an ID
can never change after a release. Needs ostree."""

import json
import subprocess
import sys
from pathlib import Path

root = Path(__file__).resolve().parents[1]


def ostree(repo, *args):
    return subprocess.run(["ostree", f"--repo={repo}", *args], check=True, stdout=subprocess.PIPE, text=True).stdout


def main(app, repo):
    app_id = json.loads((root / "linux/packaging/apps.json").read_text())[app]["id"]
    if "placeholder" in app_id:
        sys.exit(f"{app_id} is a placeholder. The owner chooses the ID in linux/packaging/apps.json before any release.")
    build = {"ky": "brand-build-ky.json", "krotri": "brand-build.json"}[app]
    want = json.loads((root / "assets" / build).read_text())["products"]["kydrive"]["native"]["name"]
    names = []
    for ref in ostree(repo, "refs").split():
        kind, _, rest = ref.partition("/")
        owner = rest.split("/")[0]
        if kind == "app" and owner == app_id:
            entry = ostree(repo, "cat", ref, f"/export/share/applications/{app_id}.desktop")
            names += [line[5:] for line in entry.splitlines() if line.startswith("Name=")]
        elif not (kind in ("appstream", "appstream2") or kind == "runtime" and owner.startswith(app_id + ".")):
            sys.exit(f"{repo}: {ref} is not {app_id}")
    if names != [want]:
        sys.exit(f"{repo}: holds {names or 'no app'}, not {want}")
    print(f"{repo}: {want}, {app_id}")


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] not in ("ky", "krotri"):
        sys.exit(__doc__)
    main(*sys.argv[1:])
