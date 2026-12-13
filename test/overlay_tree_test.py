"""The overlay tree must equal pristine plus the overlay after every sync."""

import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(
    os.environ.get(
        "ALBEDO_OVERLAY_TREE",
        Path(__file__).resolve().parents[1] / "scripts/overlay-tree.sh",
    )
)


class SyncTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.checkout = self.root / "suite"
        self.pristine = self.root / "pristine"
        self.tree = self.root / "tree"
        self.state = self.root / "state"
        for path in (
            self.checkout / "scripts",
            self.checkout / "src/server",
            self.pristine,
            self.tree,
            self.state,
        ):
            path.mkdir(parents=True)
        shutil.copyfile(SCRIPT, self.checkout / "scripts/overlay-tree.sh")
        # unpackPhase leaves the pristine sources in the build tree.
        for name, content in (("a.txt", "pristine a\n"), ("sub/b.txt", "pristine b\n")):
            self.write(self.pristine, name, content)
            self.write(self.tree, name, content)
        (self.state / ".root").write_text(f"{self.tree}\n")
        (self.state / ".src").write_text(f"{self.pristine}\n")
        (self.state / ".tree").write_text(f"{self.tree}\n")

    def write(self, root: Path, name: str, content: str) -> Path:
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content)
        return path

    def overlay(self, name: str, content: str) -> Path:
        return self.write(self.checkout / "src/server", name, content)

    def sync(self, component: str = "server") -> None:
        result = subprocess.run(  # noqa: S603  # the script under test
            [  # noqa: S607  # bash from the check's PATH
                "bash",
                str(self.checkout / "scripts/overlay-tree.sh"),
                "sync",
                component,
                str(self.state),
            ],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)

    def contents(self) -> dict[str, str]:
        return {
            path.relative_to(self.tree).as_posix(): path.read_text()
            for path in self.tree.rglob("*")
            if path.is_file()
        }

    def test_sync_copies_the_overlay_onto_pristine(self) -> None:
        self.overlay("a.txt", "overlay a\n")
        self.overlay("sub/b.txt", "overlay b\n")
        self.sync()
        self.assertEqual(
            self.contents(), {"a.txt": "overlay a\n", "sub/b.txt": "overlay b\n"}
        )

    def test_sync_restores_pristine_for_a_retired_replacement(self) -> None:
        self.overlay("sub/b.txt", "overlay b\n")
        self.sync()
        (self.checkout / "src/server/sub/b.txt").unlink()
        self.sync()
        self.assertEqual(self.contents()["sub/b.txt"], "pristine b\n")

    def test_sync_removes_a_retired_suite_only_file(self) -> None:
        self.overlay("added.txt", "suite only\n")
        self.sync()
        self.assertEqual(self.contents()["added.txt"], "suite only\n")
        (self.checkout / "src/server/added.txt").unlink()
        self.sync()
        self.assertNotIn("added.txt", self.contents())

    def test_sync_keeps_unrelated_build_output(self) -> None:
        self.overlay("a.txt", "overlay a\n")
        self.write(self.tree, "build/out.o", "object\n")
        self.sync()
        self.assertEqual(self.contents()["build/out.o"], "object\n")


if __name__ == "__main__":
    unittest.main()
