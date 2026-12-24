#!/usr/bin/env python3
"""Fails unless a Flatpak repository or a finished bundle holds exactly the app that belongs in a
channel: by its ID and names, by what its two programs were built as, and by all it may reach.

    check-channel.py ky build-flatpak/repo|KyDrive-linux.flatpak ...

An update replaces the app a person already has, so KyDrive's channel may hold nothing but KyDrive.
The IDs are in linux/packaging/apps.json. One can never change after a release, so this check also
holds that file to the IDs the owner chose. Needs ostree, and flatpak for a bundle."""

import configparser
import gzip
import json
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path

root = Path(__file__).resolve().parents[1]
IDS = {"ky": "com.kysecurity.drive", "krotri": "com.krotri.drive"}


def ostree(repo, *args):
    return subprocess.run(["ostree", f"--repo={repo}", *args], check=True, stdout=subprocess.PIPE).stdout.decode()


def files(repo, ref):
    """Every path in the app with its content; a link's is where it leads."""
    with tempfile.TemporaryDirectory() as tmp:
        tree = Path(tmp, "tree")
        ostree(repo, "checkout", "--user-mode", ref, tree)
        out = {}
        for folder, dirs, names in os.walk(tree):
            for path in (Path(folder, n) for n in dirs + names):
                if path.is_symlink():
                    out[str(path.relative_to(tree))] = os.fsencode(os.readlink(path))
                elif path.is_file():
                    data = path.read_bytes()
                    out[str(path.relative_to(tree))] = gzip.decompress(data) if path.suffix == ".gz" else data
        return out


def ini(data):
    parser = configparser.RawConfigParser(strict=True)  # nothing twice: flatpak could read the other one
    parser.optionxform = str
    parser.read_string(data.decode())
    return {(s, k): sorted(filter(None, v.split(";"))) for s in parser.sections() for k, v in parser[s].items()}


def allowed(app, arch):
    """All of the package's metadata: what it is and everything it may reach. Written out, so that a
    new permission has to be allowed here too and not only in the manifest."""
    i, home = app["id"], f"~/{app['folder']}"
    return {
        ("Application", "name"): [i], ("Application", "command"): [app["app"]],
        ("Application", "runtime"): [f"org.kde.Platform/{arch}/6.11"], ("Application", "sdk"): [f"org.kde.Sdk/{arch}/6.11"],
        ("Context", "shared"): ["ipc", "network"], ("Context", "sockets"): ["fallback-x11", "wayland"], ("Context", "devices"): ["dri"],
        ("Context", "filesystems"): sorted([f"{home}:create", f"{home} Accounts:create", "xdg-config/kdeglobals:ro"]),
        **{("Session Bus Policy", n): ["talk"] for n in (
            "org.freedesktop.secrets", "org.freedesktop.Notifications", "org.kde.StatusNotifierWatcher",
            "com.canonical.AppMenu.Registrar", "org.kde.kconfig.notify", "org.kde.KGlobalSettings")},  # the last three: the runtime's
        ("Session Bus Policy", i): ["own"],
        (f"Extension {i}.Debug", "directory"): ["lib/debug"], (f"Extension {i}.Debug", "autodelete"): ["true"],
        (f"Extension {i}.Debug", "no-autodownload"): ["true"], ("Build", "built-extensions"): [f"{i}.Debug"],
    }


def wrong(brand, arch, held):
    """Everything about the files of an app that is not this app's."""
    apps = json.loads((root / "linux/packaging/apps.json").read_text())
    app, out = apps[brand], []

    def same(what, found, want):
        if found != want:
            out.append(f"{what}: {found}, not {want}")

    def read(path):
        try:
            return ini(held.get(path, b""))
        except (configparser.Error, UnicodeDecodeError) as e:
            out.append(f"{path} cannot be read: {type(e).__name__}")
            return {}

    build = {"ky": "brand-build-ky.json", "krotri": "brand-build.json"}[brand]
    name = json.loads((root / "assets" / build).read_text())["products"]["kydrive"]["native"]["name"]
    entry = read(f"export/share/applications/{app['id']}.desktop")
    same("its desktop entry", [entry.get(("Desktop Entry", k)) for k in ("Name", "Exec", "Icon")], [[name], [app["app"]], [app["id"]]])
    same("exported for another app", sorted(p for p in held if p.startswith("export/") and not Path(p).name.startswith(app["id"] + ".")), [])

    # The names around a program say nothing about it: the window holds its own ID (as Qt's UTF-16),
    # the core its own name in the message for a second start and the tags Go built it with.
    same("its programs", sorted(p for p in held if p.startswith("files/bin/")), sorted(f"files/bin/{app[k]}" for k in ("app", "core")))
    window, core = (held.get(f"files/bin/{app[k]}", b"") for k in ("app", "core"))
    same(f"{app['app']} uses its own ID", app["id"].encode("utf-16-le") in window, True)
    said = [a["core"] for a in apps.values() if f"another {a['core']} is already running".encode() in core]
    same("the core is", said, [app["core"]])
    tags = {"ky": "httpsonly", "krotri": "krotri,httpsonly"}[brand]  # without httpsonly it takes plain http to this machine
    same("the core was built with", sorted({t.decode() for t in re.findall(rb"build\t-tags=([\w,]*)\n", core)}), [tags])
    for other in (a["id"] for b, a in apps.items() if b != brand):
        same(f"names {other}", sorted(p for p, b in held.items() if other in p or other.encode() in b or other.encode("utf-16-le") in b), [])

    found, want = read("metadata"), allowed(app, arch)
    for k in sorted(found.keys() | want.keys()):
        same(f"[{k[0]}] {k[1]}", found.get(k), want.get(k))
    return out


def main(brand, repo):
    app_id = json.loads((root / "linux/packaging/apps.json").read_text())[brand]["id"]
    if app_id != IDS[brand]:
        sys.exit(f"linux/packaging/apps.json says {app_id}, not {IDS[brand]}: installed copies would get no more updates.")
    if Path(repo).is_file():  # the finished bundle
        with tempfile.TemporaryDirectory() as tmp:
            ostree(tmp, "init", "--mode=archive")
            subprocess.run(["flatpak", "build-import-bundle", "--no-update-summary", tmp, repo], check=True, stdout=subprocess.DEVNULL)
            return check(brand, app_id, tmp, repo)
    return check(brand, app_id, repo, repo)


def check(brand, app_id, repo, shown):
    faults, found = [], []
    for ref in ostree(repo, "refs").split():
        kind, _, rest = ref.partition("/")
        owner = rest.split("/")[0]
        if kind == "app" and owner == app_id:
            found.append(ref)
            faults += wrong(brand, rest.split("/")[1], files(repo, ref))
        elif not (kind in ("appstream", "appstream2") or kind == "runtime" and owner.startswith(app_id + ".")):
            faults.append(f"{ref} is not {app_id}")
    if len(found) != 1:
        faults.append(f"holds {found or 'no app'}, not one app")
    if faults:
        sys.exit("\n".join(f"{shown}: {f}" for f in faults))
    print(f"{shown}: {app_id}, by its names, its programs and its permissions")


if __name__ == "__main__":
    if len(sys.argv) < 3 or sys.argv[1] not in ("ky", "krotri"):
        sys.exit(__doc__)
    for held in sys.argv[2:]:
        main(sys.argv[1], held)
