import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import requests
import whatsapp


class MediaStagingTests(unittest.TestCase):
    def test_auth_token_symlink_is_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            token = Path(directory, "token")
            token.write_text("test-token-that-is-at-least-thirty-two-characters")
            token.chmod(0o600)
            link = Path(directory, "token-link")
            link.symlink_to(token)
            with patch.dict(os.environ, {"WHATSAPP_AUTH_TOKEN_FILE": str(link)}):
                with self.assertRaisesRegex(RuntimeError, "not a symlink"):
                    whatsapp._bridge_headers()

    def test_stages_media_in_dedicated_root(self) -> None:
        with tempfile.TemporaryDirectory() as source_dir, tempfile.TemporaryDirectory() as root:
            source = Path(source_dir, "voice.ogg")
            source.write_bytes(b"audio")
            with patch.dict(os.environ, {"WHATSAPP_MEDIA_ROOT": root}):
                staged = whatsapp._stage_media(str(source))
            try:
                self.assertEqual(Path(staged).parent, Path(root).resolve())
                self.assertEqual(Path(staged).read_bytes(), b"audio")
            finally:
                Path(staged).unlink(missing_ok=True)

    def test_api_is_loopback_only(self) -> None:
        self.assertTrue(whatsapp.WHATSAPP_API_BASE_URL.startswith("http://127.0.0.1:"))

    def test_read_timeout_is_uncertain(self) -> None:
        with tempfile.NamedTemporaryFile(mode="w", delete=False) as token_file:
            token_file.write("test-token-that-is-at-least-thirty-two-characters")
            token_path = token_file.name
        os.chmod(token_path, 0o600)
        try:
            with patch.dict(os.environ, {"WHATSAPP_AUTH_TOKEN_FILE": token_path}), patch(
                "whatsapp.requests.post", side_effect=requests.ReadTimeout("timed out")
            ):
                success, message = whatsapp.send_message("123", "hello")
            self.assertFalse(success)
            self.assertTrue(message.startswith("UNCERTAIN:"))
        finally:
            Path(token_path).unlink(missing_ok=True)

    def test_bridge_deadline_response_is_uncertain(self) -> None:
        response = requests.Response()
        response.status_code = 500
        response._content = b'{"success":false,"uncertain":true,"message":"deadline"}'
        success, message = whatsapp._send_response(response)
        self.assertFalse(success)
        self.assertEqual(message, "UNCERTAIN: deadline")


if __name__ == "__main__":
    unittest.main()
