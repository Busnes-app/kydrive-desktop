"""scripts/check-channel.py against real OSTree repositories. Needs ostree:

    python3 scripts/test_channel.py"""

import gzip
import json
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
APPS = json.loads((ROOT / "linux/packaging/apps.json").read_text())
KY, KROTRI = APPS["ky"]["id"], APPS["krotri"]["id"]


NAMES = {"ky": "KyDrive", "krotri": "Krotri Drive"}


def tree(brand, name=None):
    """The files of a right build: what check-channel.py reads in a real one. CI runs it on the real ones."""
    a = APPS[brand]
    i, home = a["id"], a["folder"]

    def made(template):
        text = (ROOT / "linux/packaging" / template).read_text()
        for key, value in {"NAME": name or NAMES[brand], "PROGRAM": a["app"], "APP_ID": i, "FOLDER": home}.items():
            text = text.replace(f"@KY_{key}@", value)
        return text.encode()

    icon = "icons/hicolor/256x256/apps"
    tags = {"ky": "httpsonly", "krotri": "krotri,httpsonly"}[brand]
    return {
        f"export/share/applications/{i}.desktop": made("app.desktop.in"),
        f"export/share/metainfo/{i}.metainfo.xml": made("app.metainfo.xml.in"),
        f"export/share/{icon}/{i}.png": (ROOT / f"linux/packaging/icons/{brand}/hicolor/256x256/apps/{KY}.png").read_bytes(),
        f"files/bin/{a['app']}": b"\x7fELF" + i.encode("utf-16-le"),
        f"files/bin/{a['core']}": f"\x7fELFanother {a['core']} is already running\0build\t-tags={tags}\nbuild\t-trimpath=true\n".encode(),
        "metadata": f"""[Application]
name={i}
runtime=org.kde.Platform/x86_64/6.11
sdk=org.kde.Sdk/x86_64/6.11
command={a['app']}

[Context]
shared=ipc;network;
sockets=fallback-x11;wayland;
devices=dri;
filesystems=xdg-config/kdeglobals:ro;~/{home} Accounts:create;~/{home}:create;

[Session Bus Policy]
com.canonical.AppMenu.Registrar=talk
org.kde.kconfig.notify=talk
org.kde.KGlobalSettings=talk
org.kde.StatusNotifierWatcher=talk
org.freedesktop.Notifications=talk
org.freedesktop.secrets=talk
{i}=own

[Extension {i}.Debug]
directory=lib/debug
autodelete=true
no-autodownload=true

[Build]
built-extensions={i}.Debug;
""".encode()}


class Channel(unittest.TestCase):
    def repo(self, *apps, change=None):
        """An OSTree repository with these (app ID, name) builds, and the debug ref a build also exports.
        change edits the files of each."""
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(tmp.name) / "repo"
        subprocess.run(["ostree", f"--repo={path}", "init", "--mode=archive"], check=True)
        for i, (app_id, name) in enumerate(apps):
            held = tree("krotri" if app_id == KROTRI else "ky", name)
            if app_id not in (KY, KROTRI):
                held = {p.replace(KY, app_id): b for p, b in held.items()}
            if change:
                change(held)
            at = Path(tmp.name) / f"tree{i}"
            for p, data in held.items():
                (at / p).parent.mkdir(parents=True, exist_ok=True)
                if isinstance(data, str):  # where a link leads
                    (at / p).symlink_to(data)
                else:
                    (at / p).write_bytes(data)
            for ref in (f"app/{app_id}/x86_64/master", f"runtime/{app_id}.Debug/x86_64/master"):
                subprocess.run(["ostree", f"--repo={path}", "commit", f"--branch={ref}", f"--tree=dir={at}"],
                               check=True, stdout=subprocess.DEVNULL)
        return path

    def check(self, app, repo):
        r = subprocess.run([ROOT / "scripts/check-channel.py", app, repo], capture_output=True, text=True)
        return r.returncode, r.stdout + r.stderr

    def refused(self, why, app, repo):
        code, out = self.check(app, repo)
        self.assertEqual(code, 1, out)
        self.assertIn(why, out)

    def test_kydrive_passes(self):
        code, out = self.check("ky", self.repo((KY, "KyDrive")))
        self.assertEqual(code, 0, out)

    def test_what_flatpak_1_14_writes(self):
        """GitHub's Ubuntu 24.04 has 1.14.6: other order, and x11 beside fallback-x11."""
        def older(held):
            text = held["metadata"].decode()
            self.assertIn("sockets=fallback-x11;wayland;", text)
            held["metadata"] = text.replace("sockets=fallback-x11;wayland;", "sockets=x11;wayland;fallback-x11;").encode()
        code, out = self.check("ky", self.repo((KY, "KyDrive"), change=older))
        self.assertEqual(code, 0, out)

    def test_krotri_under_kydrives_id(self):  # what version 0.7.3 was
        self.refused("Krotri Drive", "ky", self.repo((KY, "Krotri Drive")))

    def test_krotri_beside_kydrive(self):
        self.refused("is not", "ky", self.repo((KY, "KyDrive"), (KROTRI, "Krotri Drive")))

    def test_what_does_not_belong_inside(self):
        """Each is refused, and for its own reason: a refusal for another one proves nothing."""
        for brand, other in (("ky", "krotri"), ("krotri", "ky")):
            a, b, theirs = APPS[brand], APPS[other], tree(other)
            meta, icon = f"export/share/metainfo/{a['id']}.metainfo.xml", f"export/share/icons/hicolor/256x256/apps/{a['id']}.png"
            window, core, entry = f"files/bin/{a['app']}", f"files/bin/{a['core']}", f"export/share/applications/{a['id']}.desktop"

            def put(p, data):
                return lambda held: held.__setitem__(p, data)

            def edit(p, old, new):
                def change(held):
                    self.assertIn(old.encode(), held[p])
                    held[p] = held[p].replace(old.encode(), new.encode())
                return change

            for what, change, why in [
                ("the other window", put(window, theirs[f"files/bin/{b['app']}"]), f"{a['app']} uses its own ID"),
                ("the other core", put(core, theirs[f"files/bin/{b['core']}"]), "the core is"),
                # What counts is the program that is started, not a file beside it that says the right thing.
                ("a window that says so only beside it", lambda held: held.update({"files/lib/right": held[window], window: b"\x7fELF"}), f"{a['app']} uses its own ID"),
                ("a core that says so only beside it", lambda held: held.update({"files/lib/right": held[core], core: b"\x7fELF"}), "the core is"),
                ("a link for the window", lambda held: held.update({"files/lib/right": held[window], window: "../lib/right"}), f"{a['app']} uses its own ID"),
                ("a link for the core", lambda held: held.update({"files/lib/right": held[core], core: "../lib/right"}), "the core is"),
                ("a core for plain http", edit(core, "httpsonly", ""), "the core was built with"),
                ("a core that does not say", edit(core, "build\t-tags=", "x"), "the core was built with"),
                ("another program", put("files/bin/helper", b""), "its programs"),
                ("a library with the other ID", put("files/lib/libx.so", b["id"].encode()), f"names {b['id']}"),
                ("the same as Qt keeps it", put("files/lib/libx.so", b["id"].encode("utf-16-le")), f"names {b['id']}"),
                ("the same, packed", put("files/share/x.xml.gz", gzip.compress(b["id"].encode())), f"names {b['id']}"),
                ("a file named after it", put(f"files/share/{b['id']}/x", b""), f"names {b['id']}"),
                ("an export of another app", put("export/share/applications/org.other.desktop", b""), "its exported files"),
                ("a second launcher", put(f"export/share/applications/{a['id']}.extra.desktop", b""), "its exported files"),
                ("a bus service", put(f"export/share/dbus-1/services/{a['id']}.service", b""), "its exported files"),
                ("no launcher", lambda held: held.pop(entry), "its exported files"),
                ("a launcher for something else", edit(entry, f"Exec={a['app']}", "Exec=sh"), f"{entry} is not the one made here: it has [b'Exec=sh']"),
                ("an action of its own", edit(entry, "Mobile;\n", "Mobile;\n[Desktop Action a]\nName=a\nExec=sh\n"), f"{entry} is not the one made here: it has [b'[Desktop Action a]'"),
                ("its lines in another order", lambda held: held.__setitem__(entry, b"\n".join(reversed(held[entry].splitlines())) + b"\n"), f"{entry} is not the one made here: it has []"),
                ("another shop entry", edit(meta, "Busnes.app", "Someone"), f"{meta} is not the one made here"),
                ("the other icon", put(icon, theirs[icon.replace(a["id"], b["id"])]), f"{icon} is not the one made here"),
                ("a link for a launcher", put(entry, "../../../files/x"), "links where only files belong"),
                ("a link to a folder", put("export/share/more", "../../files"), "links where only files belong"),
                ("a link for the metadata", put("metadata", "files/x"), "links where only files belong"),
                ("X11 beside Wayland", edit("metadata", "sockets=fallback-x11;", "sockets=x11;"), "[Context] sockets: ['wayland', 'x11'], not"),
                ("X11 alone", edit("metadata", "sockets=fallback-x11;wayland;", "sockets=x11;"), "[Context] sockets: ['x11'], not"),
                ("X11 twice over, without the fallback", edit("metadata", "sockets=fallback-x11;wayland;", "sockets=x11;wayland;pulseaudio;"), "[Context] sockets"),
                ("another command", edit("metadata", f"command={a['app']}", "command=sh"), "[Application] command"),
                ("another runtime", edit("metadata", "Platform/x86_64/6.11", "Platform/x86_64/6.9"), "[Application] runtime"),
                ("all files", edit("metadata", "filesystems=", "filesystems=host;"), "[Context] filesystems"),
                ("the other folder", edit("metadata", f"~/{a['folder']}:create", f"~/{b['folder']}:create"), "[Context] filesystems"),
                ("all devices", edit("metadata", "devices=dri;", "devices=all;"), "[Context] devices"),
                ("a feature", edit("metadata", "devices=dri;", "devices=dri;\nfeatures=devel;"), "[Context] features"),
                ("another bus name", edit("metadata", "org.freedesktop.secrets=talk", "org.freedesktop.secrets=talk\norg.freedesktop.Flatpak=talk"),
                 "[Session Bus Policy] org.freedesktop.Flatpak"),
                ("the system bus", edit("metadata", "[Build]", "[System Bus Policy]\norg.x=talk\n[Build]"), "[System Bus Policy] org.x"),
                ("no keyring", edit("metadata", "org.freedesktop.secrets=talk\n", ""), "[Session Bus Policy] org.freedesktop.secrets"),
                ("an environment", edit("metadata", "[Build]", "[Environment]\nLD_PRELOAD=/x\n[Build]"), "[Environment] LD_PRELOAD"),
                ("debug files elsewhere", edit("metadata", "directory=lib/debug", "directory=bin"), "Debug] directory"),
                ("a section twice", edit("metadata", "[Build]", "[Context]\nfilesystems=host;\n[Build]"), "metadata cannot be read"),
                ("no metadata", put("metadata", b""), "[Application] name"),
            ]:
                with self.subTest(brand=brand, what=what):
                    self.refused(why, brand, self.repo((a["id"], NAMES[brand]), change=change))

    def test_the_finished_bundle(self):
        with tempfile.TemporaryDirectory() as tmp:
            bundle = Path(tmp, "x.flatpak")
            for change, code in ((None, 0), (lambda held: held.__setitem__("files/x", KROTRI.encode()), 1)):
                subprocess.run(["flatpak", "build-bundle", self.repo((KY, "KyDrive"), change=change), bundle, KY], check=True)
                got, out = self.check("ky", bundle)
                self.assertEqual(got, code, out)

    def test_an_extension(self):  # flatpak installs it with the app
        repo, extra = self.repo((KY, "KyDrive")), f"runtime/{KY}.Extra/x86_64/master"
        subprocess.run(["ostree", f"--repo={repo}", "refs", f"--create={extra}", f"app/{KY}/x86_64/master"], check=True)
        self.refused(f"{extra} is not {KY}", "ky", repo)

    def test_nothing_to_publish(self):
        self.refused("could not be read", "ky", "/nothing/there.flatpak")
        self.refused("could not be read", "ky", ROOT / "LICENSE")
        self.refused("no app", "ky", self.repo())

    def test_the_ids_are_permanent(self):
        self.assertEqual((KY, KROTRI), ("com.kysecurity.drive", "com.krotri.drive"))

    def test_krotri_drive_passes(self):
        code, out = self.check("krotri", self.repo((KROTRI, "Krotri Drive")))
        self.assertEqual(code, 0, out)

    def test_kydrive_under_krotris_id(self):
        self.refused("KyDrive", "krotri", self.repo((KROTRI, "KyDrive")))

    def test_another_id_in_the_list(self):
        with tempfile.TemporaryDirectory() as tmp:
            for part in ("scripts", "linux/packaging", "assets"):
                (Path(tmp) / part).mkdir(parents=True)
            for f in ("scripts/check-channel.py", "assets/brand-build.json", "assets/brand-build-ky.json"):
                shutil.copy(ROOT / f, Path(tmp) / f)
            moved = {**APPS, "krotri": {**APPS["krotri"], "id": "com.krotri.files"}}
            (Path(tmp) / "linux/packaging/apps.json").write_text(json.dumps(moved))
            r = subprocess.run([Path(tmp) / "scripts/check-channel.py", "krotri", self.repo(("com.krotri.files", "Krotri Drive"))],
                               capture_output=True, text=True)
            self.assertEqual(r.returncode, 1, r.stdout)
            self.assertIn("not com.krotri.drive", r.stderr)


if __name__ == "__main__":
    unittest.main()
