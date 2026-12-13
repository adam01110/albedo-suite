"""Live tool and message notices become history entries with durable image metadata."""

import base64
import struct
import unittest
import zlib
from typing import Any

from harness import Albedo, Provider, operation_id, python, text


def image_bytes(pixels: bytes = b"\x00\xff\x00\x00\x00\xff\x00") -> bytes:
    def chunk(kind: bytes, data: bytes) -> bytes:
        return (
            struct.pack(">I", len(data))
            + kind
            + data
            + struct.pack(">I", zlib.crc32(kind + data))
        )

    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", struct.pack(">IIBBBBB", 2, 1, 8, 2, 0, 0, 0))
        + chunk(b"IDAT", zlib.compress(pixels))
        + chunk(b"IEND", b"")
    )


class ToolImagesTests(unittest.TestCase):
    def test_live_notices_lead_to_history_image_metadata_for_tools_and_pastes(
        self,
    ) -> None:
        # Upstream refuses to attach the same bytes twice in one cell.
        shown = [image_bytes(), image_bytes(b"\x00\x00\xff\x00\xff\x00\x00")]
        pasted = image_bytes(b"\xff\x00\x00\x00\x00\xff\x00")
        first, second = (base64.b64encode(image).decode() for image in shown)
        pending = [True]

        def script(_request: dict[str, Any]) -> Any:
            if pending and pending.pop():
                return python(
                    "import base64\n"
                    f"show_image(base64.b64decode({first!r}))\n"
                    f"show_image(base64.b64decode({second!r}))"
                )
            return text("I see both images")

        provider = Provider(script)
        self.addCleanup(provider.release)
        with Albedo(provider, protocol="responses") as app:
            session = app.session()
            cursor = app.stream_page(session)
            app.prompt(session, "Show two test images").close()
            app.idle(session)
            streamed = app.stream_page(session, cursor)
            # Protocol 5's live tool event is a notice naming the durable entry.
            live = [
                event["data"] for event in streamed["events"] if event["type"] == "tool"
            ]
            self.assertTrue(live, streamed)
            notice = live[-1]
            self.assertEqual(notice["status"], "completed", notice)
            self.assertNotIn("images", notice)
            entries = {entry["id"]: entry for entry in app.history(session)["items"]}
            result = entries[notice["entry_id"]]
            self.assertEqual(result["kind"], "tool", result)
            self.assertEqual(result["position"], notice["position"])
            self.assertEqual(result["tool"]["tool_call_id"], notice["tool_call_id"])
            images = [
                part["image"] for part in result["content"] if part["kind"] == "image"
            ]
            self.assert_durable(app, images, shown)
            # A pasted input's live notice leads to the durable image part.
            cursor = app.stream_page(session)
            with app.api(
                f"/sessions/{session}/inputs/{operation_id()}",
                {
                    "kind": "message",
                    "text": "Inspect this [Image #1]",
                    "images": [
                        {
                            "mime_type": "image/png",
                            "data": base64.b64encode(pasted).decode(),
                        }
                    ],
                },
                method="PUT",
            ):
                pass
            app.idle(session)
            streamed = app.stream_page(session, cursor)
            sent = [
                event["data"]
                for event in streamed["events"]
                if event["type"] == "message" and event["data"]["kind"] == "user"
            ]
            self.assertEqual(len(sent), 1, streamed)
            entries = {entry["id"]: entry for entry in app.history(session)["items"]}
            entry = entries[sent[0]["entry_id"]]
            self.assertEqual(entry["kind"], "user", entry)
            pasted_images = [
                part["image"] for part in entry["content"] if part["kind"] == "image"
            ]
            self.assert_durable(app, pasted_images, [pasted])

    def assert_durable(
        self, app: Albedo, images: list[dict[str, Any]], expected_bytes: list[bytes]
    ) -> None:
        self.assertEqual(len(images), len(expected_bytes), images)
        for image, expected in zip(images, expected_bytes, strict=True):
            self.assertEqual(image["original_bytes"], len(expected))
            self.assertEqual((image["width"], image["height"]), (2, 1))
            self.assertNotIn("data", image)
            with app.api(image["reference"]["url"]) as response:
                self.assertEqual(response.headers["Content-Type"], "image/png")
                self.assertEqual(response.read(), expected)
