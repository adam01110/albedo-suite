"""Remote path mapping: workspace membership is a path boundary, not a string prefix."""

import os
import tempfile
import unittest
from pathlib import Path

from suite_paths import use_python_source

use_python_source()
from albedo_plugins import remote  # noqa: E402  # imports from the tree put on sys.path above


class RemotePathTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name).resolve()
        (self.root / "ws").mkdir()
        self.previous = Path.cwd()
        os.chdir(self.root / "ws")
        self.workspace = Path.cwd()
        self.connection = remote.RemoteConnection(
            {"host": "example.test", "remote_cwd": "/srv/app"}
        )

    def tearDown(self) -> None:
        os.chdir(self.previous)
        self.temp.cleanup()

    def test_workspace_directory_maps_to_remote_cwd(self) -> None:
        self.assertEqual(
            remote._remote_path(self.connection, str(self.workspace)), "/srv/app"
        )

    def test_nested_directory_keeps_its_relative_shape(self) -> None:
        for relative, expected in (
            ("a.txt", "/srv/app/a.txt"),
            ("src/a/b.py", "/srv/app/src/a/b.py"),
        ):
            with self.subTest(relative=relative):
                self.assertEqual(
                    remote._remote_path(
                        self.connection, str(self.workspace / relative)
                    ),
                    expected,
                )

    def test_sibling_with_prefixed_name_passes_through(self) -> None:
        sibling = self.workspace.parent / f"{self.workspace.name}2" / "b.txt"
        self.assertEqual(
            remote._remote_path(self.connection, str(sibling)), str(sibling)
        )

    def test_redundant_segments_inside_the_workspace_normalize(self) -> None:
        noisy = f"{self.workspace}/tmp/../a.txt"
        self.assertEqual(remote._remote_path(self.connection, noisy), "/srv/app/a.txt")

    def test_unrelated_absolute_path_passes_through(self) -> None:
        for path in ("/etc/hostname", "notes/a.txt"):
            with self.subTest(path=path):
                self.assertEqual(remote._remote_path(self.connection, path), path)

    def test_traversal_out_of_the_workspace_passes_through(self) -> None:
        escaped = str(self.workspace / ".." / "outside" / "b.txt")
        self.assertEqual(remote._remote_path(self.connection, escaped), escaped)

    def test_root_workspace_maps_nothing(self) -> None:
        os.chdir("/")
        self.assertEqual(
            remote._remote_path(self.connection, "/etc/hostname"), "/etc/hostname"
        )

    def test_no_remote_cwd_passes_everything_through(self) -> None:
        connection = remote.RemoteConnection(
            {"host": "example.test", "remote_cwd": None}
        )
        path = str(self.workspace / "a.txt")
        self.assertEqual(remote._remote_path(connection, path), path)


if __name__ == "__main__":
    unittest.main()
