"""scripts/flatpak.sh with stand-ins for the builder, flatpak and the check. Needs flock:

    python3 scripts/test_flatpak.py"""

import os
import shutil
import signal
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
STUBS = {
    # Says what it does in $AT, waits there if $WAIT names it, fails there if $FAIL does. A signal it
    # takes for itself: it needs a moment, and then ends well.
    "step": """#!/bin/bash
echo "$1" >>"$AT/steps"
trap 'sleep 0.2; : >"$AT/ended"; exit 0' INT TERM HUP
if [ "${WAIT:-}" = "$1" ]; then : >"$AT/ready"; until [ -e "$AT/go" ]; do sleep 0.02; done; fi
[ "${FAIL:-}" != "$1" ]
""",
    "flatpak-builder": """#!/bin/bash
trap : INT TERM HUP
step build || exit 1
cp "${@: -1}" "$AT/manifest" || exit 1
mkdir -p "${@: -2:1}"; echo "$SAYS" >"${@: -2:1}/built"
""",
    "flatpak": """#!/bin/bash
trap : INT TERM HUP
[ "$1" = build-bundle ] || exit 9
cp "$(dirname "$3")/app/built" "$4" && step bundle
""",
    "ostree": "#!/bin/bash\n",
}
# The check itself has its own test; here only when it is asked and about which file.
CHECK = """import os, signal, subprocess, sys
for s in signal.SIGINT, signal.SIGTERM, signal.SIGHUP: signal.signal(s, lambda *a: None)
open(os.environ["AT"] + "/checked", "a").write(" ".join(sys.argv[1:]) + "\\n" + open(sys.argv[2]).read())
sys.exit(subprocess.run(["step", "check"]).returncode)
"""


class Build(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.at = Path(tmp.name)
        self.repo, self.out = self.at / "repo", self.at / "out" / "x.flatpak"
        for f in ("scripts/flatpak.sh", "linux/packaging/apps.json", "linux/packaging/flatpak/com.kysecurity.drive.yml"):
            (self.repo / f).parent.mkdir(parents=True, exist_ok=True)
            shutil.copy(ROOT / f, self.repo / f)
        (self.repo / "scripts/check-channel.py").write_text(CHECK)
        (self.at / "bin").mkdir()
        for name, text in STUBS.items():
            (self.at / "bin" / name).write_text(text)
            (self.at / "bin" / name).chmod(0o755)
        self.out.parent.mkdir()

    def start(self, out=None, **env):
        return subprocess.Popen(
            [self.repo / "scripts/flatpak.sh", out or self.out], text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True,
            env={"PATH": f"{self.at / 'bin'}:{os.environ['PATH']}", "HOME": str(self.at), "AT": str(self.at), "SAYS": "new", "KY_BRAND": "ky", **env})

    def build(self, code, out=None, **env):
        p = self.start(out, **env)
        said = p.communicate(timeout=60)[0]
        self.assertEqual(p.returncode, code, said)
        return said

    def waiting(self, step, **env):
        p = self.start(WAIT=step, **env)
        end = time.monotonic() + 30
        while not (self.at / "ready").exists():
            self.assertIsNone(p.poll(), "it ended before the step")
            self.assertLess(time.monotonic(), end)
            time.sleep(0.01)
        return p

    def nothing_left(self, *but):
        self.assertEqual(sorted(p.name for p in self.out.parent.iterdir()), sorted(but))
        self.assertEqual([p.name for p in (self.repo / "linux/packaging/flatpak").iterdir()], ["com.kysecurity.drive.yml"])

    def test_the_checked_file_is_the_one_you_get(self):
        for brand, app in (("ky", "com.kysecurity.drive"), ("krotri", "com.krotri.drive")):
            with self.subTest(brand):
                self.out.write_text("old")
                (self.at / "checked").unlink(missing_ok=True)
                self.build(0, KY_BRAND=brand, SAYS=brand)
                self.assertEqual(self.out.read_text(), f"{brand}\n")
                asked, content = (self.at / "checked").read_text().splitlines()
                self.assertTrue(asked.startswith(f"{brand} {self.out.parent}/.x.flatpak.unchecked-"), asked)
                self.assertEqual(content, brand)
                self.assertIn(f"app-id: {app}\n", (self.at / "manifest").read_text())
                self.nothing_left("x.flatpak")

    def test_a_failure_leaves_no_file(self):
        for step in ("build", "bundle", "check"):
            for brand in ("ky", "krotri"):
                with self.subTest(step=step, brand=brand):
                    self.out.write_text("old")
                    self.build(1, FAIL=step, KY_BRAND=brand)
                    self.nothing_left()

    def test_so_does_a_signal(self):
        for step in ("build", "bundle", "check"):
            for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
                with self.subTest(step=step, sig=sig):
                    self.out.write_text("old")
                    for f in ("ready", "ended"):
                        (self.at / f).unlink(missing_ok=True)
                    p = self.waiting(step, KY_BRAND="krotri")
                    os.killpg(p.pid, sig)
                    p.wait(timeout=30)
                    self.assertEqual(p.returncode, 128 + sig)
                    self.assertTrue((self.at / "ended").exists(), "a program of the build was still at work")
                    p.stdout.close()
                    self.nothing_left()

    def test_a_second_build_is_refused(self):
        """Into the same folder, or with the same work folder; at each step of the first one."""
        for step in ("build", "bundle", "check"):
            for what, env, out in (("folder", {"BUILD_DIR": str(self.at / "work2")}, self.out), ("work folder", {}, self.at / "out2" / "y.flatpak")):
                with self.subTest(step=step, what=what):
                    for f in ("ready", "go"):
                        (self.at / f).unlink(missing_ok=True)
                    first = self.waiting(step, SAYS="first")
                    self.assertIn("Another build is using", self.build(1, out, SAYS="second", **env))
                    (self.at / "go").touch()
                    said = first.communicate(timeout=30)[0]
                    self.assertEqual(first.returncode, 0, said)
                    self.assertEqual(self.out.read_text(), "first\n")
                    self.nothing_left("x.flatpak")

    def test_two_builds_apart(self):
        """Two work folders and two output folders share the checkout: neither takes the other's manifest."""
        first = self.waiting("build", KY_BRAND="krotri")
        self.build(0, self.at / "out2" / "y.flatpak", KY_BRAND="krotri", BUILD_DIR=str(self.at / "work2"))
        (self.at / "go").touch()
        said = first.communicate(timeout=30)[0]
        self.assertEqual(first.returncode, 0, said)
        self.nothing_left("x.flatpak")

    def test_only_an_ordinary_file_is_replaced(self):
        theirs = self.at / "theirs"
        for what in ("link", "dead link", "folder"):
            with self.subTest(what):
                theirs.write_text("theirs")
                if what == "folder":
                    self.out.mkdir()
                else:
                    self.out.symlink_to(theirs if what == "link" else "nowhere")
                self.assertIn("is not an ordinary file", self.build(1))
                self.assertEqual(theirs.read_text(), "theirs")
                self.assertFalse((self.at / "steps").exists())
                self.nothing_left("x.flatpak")
                self.out.rmdir() if what == "folder" else self.out.unlink()

    def test_what_a_killed_build_left_is_not_touched(self):
        left = self.out.parent / ".x.flatpak.unchecked-theirs"
        left.mkdir()
        self.build(0)
        self.nothing_left("x.flatpak", left.name)

    def test_another_brand(self):
        self.out.write_text("old")
        self.assertIn("KY_BRAND must be", self.build(2, KY_BRAND="other"))
        self.nothing_left("x.flatpak")


if __name__ == "__main__":
    unittest.main()
