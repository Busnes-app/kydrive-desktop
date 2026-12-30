#!/usr/bin/env python3
"""KyDrive and Krotri Drive as people get them, both in one home, on one bus and with one keyring.

    two-apps.py KyDrive-linux.flatpak KrotriDrive-linux-unreleased.flatpak

Installs both bundles, runs them side by side and removes them again. Refuses to start where one of the
two is installed already. Needs flatpak with org.kde.Platform in the same installation, dbus-daemon and
python3-gi. Bus, runtime folder, home and keyring are its own; the person's are never used, and neither
app reaches a server. Every step has to pass: nothing is skipped."""

import json
import os
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from gi.repository import Gio, GLib

ROOT = Path(__file__).resolve().parents[2]
# Written out on purpose: these are permanent once an app is released.
APPS = {
    "com.kysecurity.drive": {"window": "kydrive-desktop", "core": "kydrive-sync", "state": "kydrive", "folder": "KyDrive", "keyring": "KyDrive"},
    "com.krotri.drive": {"window": "krotri-drive", "core": "krotri-drive-sync", "state": "krotri-drive", "folder": "Krotri Drive", "keyring": "Krotri Drive"},
}
SERVER = "https://127.0.0.1:9"  # nobody answers. The same for both, so only the app's own name keeps the two apart
S, SECRETS = "org.freedesktop.Secret.", "/org/freedesktop/secrets"
LOGIN = SECRETS + "/collection/login"


def keyring():
    """A Secret Service in memory, as far as go-keyring asks. Prints whose item each request is about."""
    method = lambda name, args, out: f'<method name="{name}">' + "".join(
        f'<arg type="{t}" direction="{way}"/>' for way, types in (("in", args), ("out", out)) for t in types) + "</method>"
    xml = {
        "Service": method("OpenSession", ["s", "v"], ["v", "o"]) + method("Unlock", ["ao"], ["ao", "o"]) + '<property name="Collections" type="ao" access="read"/>',
        "Collection": method("SearchItems", ["a{ss}"], ["ao"]) + method("CreateItem", ["a{sv}", "(oayays)", "b"], ["o", "o"]),
        "Item": method("GetSecret", ["o"], ["(oayays)"]) + method("Delete", [], ["o"]),
        "Session": method("Close", [], []),
    }
    info = {i.name: i for i in Gio.DBusNodeInfo.new_for_xml(
        "<node>" + "".join(f'<interface name="{S}{k}">{v}</interface>' for k, v in xml.items()) + "</node>").interfaces}
    items, ids = {}, iter(range(1, 10**6))

    def call(bus, _sender, path, _iface, name, args, answer):
        a = args.unpack()
        wanted = a[0] if name == "SearchItems" else a[0][S + "Item.Attributes"] if name == "CreateItem" else items[path][0] if path in items else None
        if wanted:
            print(name, json.dumps(wanted.get("service")), flush=True)
        if name == "OpenSession":
            out = GLib.Variant("(vo)", (GLib.Variant("s", ""), SECRETS + "/session/1"))
        elif name == "Unlock":
            out = GLib.Variant("(aoo)", (a[0], "/"))
        elif name == "SearchItems":
            out = GLib.Variant("(ao)", ([p for p, i in items.items() if wanted.items() <= i[0].items()],))
        elif name == "CreateItem":
            item = next((p for p, i in items.items() if i[0] == wanted), None)
            if not item:
                item = f"{LOGIN}/{next(ids)}"
                items[item] = [wanted, b"", bus.register_object(item, info[S + "Item"], call, None, None)]
            items[item][1] = bytes(a[1][2])
            out = GLib.Variant("(oo)", (item, "/"))
        elif name == "GetSecret":
            out = GLib.Variant("((oayays))", ((a[0], b"", items[path][1], "text/plain"),))
        elif name == "Delete":
            bus.unregister_object(items.pop(path)[2])
            out = GLib.Variant("(o)", ("/",))
        else:  # Close
            out = None
        answer.return_value(out)

    def ready(bus, _name):
        bus.register_object(SECRETS, info[S + "Service"], call, lambda *_: GLib.Variant("ao", [LOGIN]), None)
        bus.register_object(LOGIN, info[S + "Collection"], call, None, None)
        bus.register_object(SECRETS + "/session/1", info[S + "Session"], call, None, None)

    Gio.bus_own_name(Gio.BusType.SESSION, "org.freedesktop.secrets", 0, ready, lambda *_: print("ready", flush=True), lambda *_: os._exit(1))
    GLib.MainLoop().run()


def check(what, true, *more):
    if not true:
        raise SystemExit(f"FAILED: {what} {' '.join(map(str, more))}")
    print("ok:", what, flush=True)


def until(what, true, seconds=60):
    end = time.monotonic() + seconds
    while not (got := true()):
        if time.monotonic() > end:
            raise SystemExit(f"FAILED: {what}")
        time.sleep(0.1)
    return got


class Session:
    def __init__(self, tmp, short):
        self.home, self.asked, self.running = tmp / "home", tmp / "asked", {}
        self.home.mkdir()
        self.env = {
            **{k: v for k, v in os.environ.items() if k not in ("DISPLAY", "WAYLAND_DISPLAY") and not k.startswith("XDG_")},
            "HOME": str(self.home), "XDG_RUNTIME_DIR": str(short), "DBUS_SESSION_BUS_ADDRESS": f"unix:path={short}/bus",
            "FLATPAK_USER_DIR": os.environ.get("FLATPAK_USER_DIR", str(Path.home() / ".local/share/flatpak"))}
        # Without service folders nothing on this bus can start a real keyring or portal.
        conf = tmp / "bus.conf"
        conf.write_text(f'<busconfig><type>session</type><listen>unix:path={short}/bus</listen><policy context="default">'
                        '<allow send_destination="*"/><allow receive_sender="*"/><allow own="*"/></policy></busconfig>')
        self.helpers = [subprocess.Popen(["dbus-daemon", f"--config-file={conf}", "--nofork"], env=self.env)]
        until("the private bus starts", (short / "bus").exists)
        with self.asked.open("w") as out:
            self.helpers.append(subprocess.Popen([sys.executable, __file__, "--keyring"], env=self.env, stdout=out))
        until("the private keyring starts", lambda: "ready" in self.asked.read_text())
        self.bus = Gio.DBusConnection.new_for_address_sync(
            self.env["DBUS_SESSION_BUS_ADDRESS"], Gio.DBusConnectionFlags.AUTHENTICATION_CLIENT | Gio.DBusConnectionFlags.MESSAGE_BUS_CONNECTION, None, None)

    def end(self):
        for p in (*self.running.values(), *reversed(self.helpers)):
            if p.poll() is None:
                (os.killpg if p in self.running.values() else os.kill)(p.pid, signal.SIGTERM)
                p.wait(20)

    def flatpak(self, *args, **more):
        return subprocess.run(["flatpak", *args], env=self.env, text=True, capture_output=True, timeout=300, **more)

    def call(self, name, path, interface, method, args):
        return self.bus.call_sync(name, path, interface, method, args, None, 0, 10000, None).unpack()

    def owner(self, app):
        try:
            return self.call("org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "GetNameOwner", GLib.Variant("(s)", (app,)))[0]
        except GLib.Error:
            return None

    def items(self, app):
        """This app's keyring items and what is in them."""
        found = self.call("org.freedesktop.secrets", LOGIN, S + "Collection", "SearchItems", GLib.Variant("(a{ss})", ({"service": APPS[app]["keyring"]},)))[0]
        return [bytes(self.call("org.freedesktop.secrets", p, S + "Item", "GetSecret", GLib.Variant("(o)", (SECRETS + "/session/1",)))[0][2]).decode() for p in found]

    def about(self, since):
        """Whose items the keyring was asked for since then."""
        return {json.loads(line.split(" ", 1)[1]) for line in self.asked.read_text()[since:].splitlines() if " " in line}

    def start(self, app, *args):
        return subprocess.Popen(["flatpak", "run", "--user", "--env=QT_QPA_PLATFORM=offscreen", "--env=QT_QUICK_BACKEND=software", app, *args],
                                env=self.env, start_new_session=True)

    def run(self, app):
        self.running[app] = self.start(app)
        until(f"{app} is on the bus under its own ID", lambda: self.owner(app) or self.running[app].poll() is not None and check(f"{app} runs", False))
        until(f"the core of {app} answers", lambda: self.ctl(app, "Status").returncode == 0)

    def stop(self, app):
        self.flatpak("kill", app)
        self.running.pop(app).wait(20)
        until(f"{app} ended", lambda: self.owner(app) is None and app not in self.flatpak("ps", "--columns=application").stdout.split())

    def ctl(self, app, *args):
        return self.flatpak("run", "--user", f"--command={APPS[app]['core']}", app, "ctl", *args)

    def status(self, app):
        r = self.ctl(app, "Status")
        check(f"the core of {app} answers its own window", r.returncode == 0, r.stderr)
        return json.loads(r.stdout)

    def state(self, app):
        return self.home / ".var/app" / app / "config" / APPS[app]["state"] / "state.db"

    def files(self, app):
        """What this app keeps: its state and its sync folder."""
        out = {}
        for top in (self.home / ".var/app" / app, self.home / APPS[app]["folder"]):
            check(f"{app} has {top.name}", top.is_dir())
            out.update({str(p): p.read_bytes() for p in top.rglob("*") if p.is_file() and "/cache/" not in str(p)})
        return out

    def link(self, app):
        """As if linked: the state names the server, the keyring has the credential."""
        with sqlite3.connect(self.state(app)) as db:
            db.executemany("INSERT OR REPLACE INTO config VALUES(?,?)", {"server": SERVER, "device": "test", "user": app}.items())
        db.close()
        attributes = {"service": APPS[app]["keyring"], "username": SERVER}
        self.call("org.freedesktop.secrets", LOGIN, S + "Collection", "CreateItem", GLib.Variant("(a{sv}(oayays)b)", (
            {S + "Item.Attributes": GLib.Variant("a{ss}", attributes)}, (SECRETS + "/session/1", b"", f"kyd_{app}".encode(), "text/plain"), True)))
        kept = self.home / APPS[app]["folder"] / "Docs" / "mine.txt"
        kept.parent.mkdir(parents=True, exist_ok=True)
        kept.write_text(app)


def steps(s):
    apps = list(APPS)
    for app in apps:
        s.run(app)
    owners = {app: s.owner(app) for app in apps}
    check("both run at the same time", len(set(owners.values())) == 2, owners)
    for app in apps:
        check(f"a second start of {app} hands over and ends", s.start(app).wait(60) == 0)
        check("both first ones still run", {a: s.owner(a) for a in apps} == owners and all(p.poll() is None for p in s.running.values()))
        check(f"{app} is not linked, and syncs its own folder", (lambda t: not t["Linked"] and Path(t["Root"]).name == APPS[app]["folder"])(s.status(app)))
    for app in apps:
        s.stop(app)
        s.link(app)
    for app, other in (apps, apps[::-1]):
        s.link(app)
        s.link(other)
        before, since = (s.files(other), s.items(other)), len(s.asked.read_text())
        check(f"{other} has files and a credential to lose", str(s.state(other)) in before[0] and before[1] == [f"kyd_{other}"])
        s.run(app)
        got = s.status(app)
        check(f"{app} found its own credential", got["Linked"] and got["User"] == app, got)
        check(f"{app} asks the keyring only for its own", s.about(since) == {APPS[app]["keyring"]}, s.about(since))
        r = s.ctl(app, "Unlink", '{"RemoveFiles":false}')
        check(f"{app} is unlinked without its server, and says so", r.returncode != 0 and "still lists this" in r.stdout + r.stderr, r.stdout, r.stderr)
        check(f"the credential of {app} is gone", s.items(app) == [])
        s.stop(app)
        check(f"files and credential of {other} are as they were", (s.files(other), s.items(other)) == before)
        check(f"the synced files of {app} stay", (s.home / APPS[app]["folder"] / "Docs/mine.txt").read_text() == app)
    s.link(apps[0])
    for app in apps:
        s.run(app)
    check("one is linked beside the other, which is not", [s.status(app)["Linked"] for app in apps] == [True, False])
    s.stop(apps[0])
    check(f"{apps[1]} runs on without {apps[0]}", s.owner(apps[1]) and s.running[apps[1]].poll() is None)
    s.stop(apps[1])
    check("no other app folder", sorted(p.name for p in (s.home / ".var/app").iterdir()) == sorted(apps))


def main(bundles):
    made = {b: json.loads((ROOT / "linux/packaging/apps.json").read_text())[b] for b in ("ky", "krotri")}
    check("the IDs are the permanent ones", [a["id"] for a in made.values()] == list(APPS))
    # The bus takes no socket with a path over 107 characters, and a checkout's can be long.
    short, tmp = Path(tempfile.mkdtemp(prefix="kd.", dir="/tmp")), Path(tempfile.mkdtemp(prefix="two-apps-"))
    s, installed = None, []
    try:
        s = Session(tmp, short)
        there = s.flatpak("list", "--user", "--app", "--columns=application", check=True).stdout.split()
        check("neither app is installed here already", not set(APPS) & set(there), "Set FLATPAK_USER_DIR to another installation.")
        for app, bundle in zip(APPS, bundles, strict=True):
            installed.append(app)
            r = s.flatpak("install", "--user", "-y", "--noninteractive", "--bundle", str(Path(bundle).resolve()))
            check(f"{bundle} installs", r.returncode == 0, r.stdout, r.stderr)
        steps(s)
        print("ALL STEPS PASSED")
    finally:
        if s:
            s.end()
            for app in installed:
                s.flatpak("kill", app)
                s.flatpak("uninstall", "--user", "-y", "--noninteractive", app)
        shutil.rmtree(short, ignore_errors=True)
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    if sys.argv[1:] == ["--keyring"]:
        keyring()
    elif len(sys.argv) == 3:
        main(sys.argv[1:])
    else:
        sys.exit(__doc__)
