"""scripts/check-channel.py against real OSTree repositories. Needs ostree:

    python3 scripts/test_channel.py"""

import json
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
APPS = json.loads((ROOT / "linux/packaging/apps.json").read_text())
KY, KROTRI = APPS["ky"]["id"], APPS["krotri"]["id"]


class Channel(unittest.TestCase):
    def repo(self, *apps):
        """An OSTree repository with these (app ID, name) builds, and the debug ref a build also exports."""
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(tmp.name) / "repo"
        subprocess.run(["ostree", f"--repo={path}", "init", "--mode=archive"], check=True)
        for i, (app_id, name) in enumerate(apps):
            tree = Path(tmp.name) / f"tree{i}"
            entry = tree / f"export/share/applications/{app_id}.desktop"
            entry.parent.mkdir(parents=True)
            entry.write_text(f"[Desktop Entry]\nName={name}\n")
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

    def test_nothing_to_publish(self):
        self.refused("no app", "ky", self.repo())

    @unittest.skipUnless("placeholder" in KROTRI, "the owner has chosen Krotri Drive's ID")
    def test_placeholder(self):
        self.refused("placeholder", "krotri", self.repo((KROTRI, "Krotri Drive")))


if __name__ == "__main__":
    unittest.main()
