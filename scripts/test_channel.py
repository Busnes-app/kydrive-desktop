"""scripts/check-channel.py against real OSTree repositories. Needs ostree:

    python3 scripts/test_channel.py"""

import json
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
APPS = json.loads((ROOT / "linux/packaging/apps.json").read_text())
KY, KROTRI = APPS["ky"]["id"], APPS["krotri"]["id"]


class Channel(unittest.TestCase):
    def repo(self, *apps, window=None, core=None):
        """An OSTree repository with these (app ID, name) builds, and the debug ref a build also exports.
        window and core name the app whose program is inside, the build's own by default."""
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(tmp.name) / "repo"
        subprocess.run(["ostree", f"--repo={path}", "init", "--mode=archive"], check=True)
        for i, (app_id, name) in enumerate(apps):
            tree = Path(tmp.name) / f"tree{i}"
            entry = tree / f"export/share/applications/{app_id}.desktop"
            entry.parent.mkdir(parents=True)
            entry.write_text(f"[Desktop Entry]\nName={name}\n")
            own = "krotri" if app_id == KROTRI else "ky"
            (tree / "files/bin").mkdir(parents=True)
            (tree / "files/bin" / APPS[own]["app"]).write_bytes(b"\x7fELF" + APPS[window or own]["id"].encode("utf-16-le"))
            (tree / "files/bin" / APPS[own]["core"]).write_text(f"\x7fELFanother {APPS[core or own]['core']} is already running")
            for ref in (f"app/{app_id}/x86_64/master", f"runtime/{app_id}.Debug/x86_64/master"):
                subprocess.run(["ostree", f"--repo={path}", "commit", f"--branch={ref}", f"--tree=dir={tree}"],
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

    def test_krotri_under_kydrives_id(self):  # what version 0.7.3 was
        self.refused("Krotri Drive", "ky", self.repo((KY, "Krotri Drive")))

    def test_krotri_beside_kydrive(self):
        self.refused("is not", "ky", self.repo((KY, "KyDrive"), (KROTRI, "Krotri Drive")))

    def test_the_other_apps_window_inside(self):
        self.refused("kydrive-desktop is not", "ky", self.repo((KY, "KyDrive"), window="krotri"))
        self.refused("krotri-drive is not", "krotri", self.repo((KROTRI, "Krotri Drive"), window="ky"))

    def test_the_other_apps_core_inside(self):
        self.refused("kydrive-sync is not", "ky", self.repo((KY, "KyDrive"), core="krotri"))
        self.refused("krotri-drive-sync is not", "krotri", self.repo((KROTRI, "Krotri Drive"), core="ky"))

    def test_nothing_to_publish(self):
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
