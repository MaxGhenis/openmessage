#!/usr/bin/env python3
"""Unit tests for scripts/refresh-google-session-cookies-linux.py."""

from __future__ import annotations

import hashlib
import importlib.util
import io
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest import mock


SCRIPT_PATH = Path(__file__).resolve().parent / "refresh-google-session-cookies-linux.py"
SPEC = importlib.util.spec_from_file_location("refresh_google_session_cookies_linux", SCRIPT_PATH)
assert SPEC and SPEC.loader
MOD = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MOD)


def _encrypt_v10(value: str, host: str, key: bytes, prefix: bytes = b"v10", with_host_hash: bool = True) -> bytes:
    plain = value.encode("utf-8")
    if with_host_hash:
        plain = hashlib.sha256(host.encode("utf-8")).digest() + plain
    pad_len = 16 - (len(plain) % 16)
    padded = plain + bytes([pad_len]) * pad_len

    if MOD._HAS_CRYPTOGRAPHY:
        from cryptography.hazmat.backends import default_backend
        from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

        enc = Cipher(
            algorithms.AES(key),
            modes.CBC(b" " * 16),
            backend=default_backend(),
        ).encryptor()
        ct = enc.update(padded) + enc.finalize()
    else:
        res = subprocess.run(
            [
                "openssl",
                "enc",
                "-e",
                "-aes-128-cbc",
                "-nopad",
                "-K",
                key.hex(),
                "-iv",
                (b" " * 16).hex(),
            ],
            input=padded,
            capture_output=True,
            check=True,
        )
        ct = res.stdout
    return prefix + ct


def _write_cookie_db(db_path: Path, rows: list[tuple[str, str, bytes, str]], wal: bool = False) -> sqlite3.Connection | None:
    db_path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(db_path))
    if wal:
        conn.execute("pragma journal_mode=WAL")
    conn.execute("create table cookies (host_key text, name text, encrypted_value blob, value text)")
    conn.executemany(
        "insert into cookies (host_key, name, encrypted_value, value) values (?, ?, ?, ?)",
        rows,
    )
    conn.commit()
    if wal:
        return conn
    conn.close()
    return None


class RefreshLinuxCookiesTest(unittest.TestCase):
    def test_find_cookie_db_checks_network_and_root(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            profile = Path(td)
            self.assertIsNone(MOD.find_cookie_db(profile))

            root_db = profile / "Cookies"
            root_db.write_bytes(b"")
            self.assertEqual(MOD.find_cookie_db(profile), root_db)

            net_db = profile / "Network" / "Cookies"
            net_db.parent.mkdir(parents=True, exist_ok=True)
            net_db.write_bytes(b"")
            self.assertEqual(MOD.find_cookie_db(profile), net_db)

    def test_default_chrome_profile_falls_back_to_chromium(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            home = Path(td)
            self.assertEqual(
                MOD.default_chrome_profile(home),
                home / ".config" / "google-chrome" / "Default",
            )
            chromium_db = home / ".config" / "chromium" / "Default" / "Network" / "Cookies"
            chromium_db.parent.mkdir(parents=True, exist_ok=True)
            chromium_db.write_bytes(b"")
            self.assertEqual(
                MOD.default_chrome_profile(home),
                home / ".config" / "chromium" / "Default",
            )

    def test_candidate_secrets_collects_and_deduplicates(self) -> None:
        args = MOD.parse_args([])
        with mock.patch.object(MOD.shutil, "which", return_value="/usr/bin/fake"), mock.patch.object(
            MOD,
            "_run_secret_lookup",
            side_effect=[b"gnome-secret", b"gnome-secret", b"kwallet-secret"],
        ):
            got = MOD.candidate_secrets(args)
        self.assertEqual(
            got,
            [
                ("libsecret:chrome", b"gnome-secret"),
                ("kwallet", b"kwallet-secret"),
                ("peanuts", b"peanuts"),
            ],
        )

    def test_candidate_secrets_falls_back_to_peanuts_when_no_keyring_tools(self) -> None:
        args = MOD.parse_args([])
        with mock.patch.object(MOD.shutil, "which", return_value=None):
            got = MOD.candidate_secrets(args)
        self.assertEqual(got, [("peanuts", b"peanuts")])

    def test_load_chrome_cookies_scores_candidates_and_replays_wal(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            profile = Path(td) / "Default"
            db_path = profile / "Cookies"
            key = MOD.derive_key(b"peanuts", 1)
            rows = [
                (host, name, _encrypt_v10(f"old-{name}", host, key, prefix=b"v10"), "")
                for host, name in sorted(MOD.REQUIRED_COOKIES)
            ]
            rows.append(("messages.google.com", "OSID", _encrypt_v10("osid-secret-val", "messages.google.com", key), ""))
            conn = _write_cookie_db(db_path, rows, wal=True)
            assert conn is not None
            try:
                conn.execute("pragma wal_checkpoint(TRUNCATE)")
                conn.execute(
                    "update cookies set encrypted_value = ? where host_key = '.google.com' and name = 'SID'",
                    (_encrypt_v10("fresh-wal-sid", ".google.com", key),),
                )
                conn.commit()

                cookies, label, iterations, ok, failed = MOD.load_chrome_cookies(
                    profile,
                    [("libsecret:chrome", b"wrong-secret"), ("peanuts", b"peanuts")],
                )
            finally:
                conn.close()

            self.assertEqual(label, "peanuts")
            self.assertEqual(iterations, 1)
            self.assertEqual(ok, 6)
            self.assertEqual(failed, 0)
            self.assertEqual(cookies["SID"], "fresh-wal-sid")
            self.assertEqual(cookies["OSID"], "osid-secret-val")

    def test_main_updates_session_without_leaking_values(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            profile = root / "Default"
            session_path = root / "session.json"
            session_path.write_text(json.dumps({"phone_id": "keep", "auth_data": {"cookies": {"SID": "old"}}}))

            secret_val = b"keyring-test-secret"
            key = MOD.derive_key(secret_val, 1)
            rows = [
                (host, name, _encrypt_v10(f"COOKIE_VAL_{name}", host, key, prefix=b"v11"), "")
                for host, name in sorted(MOD.REQUIRED_COOKIES)
            ]
            _write_cookie_db(profile / "Network" / "Cookies", rows)

            buf = io.StringIO()
            with mock.patch.object(
                MOD,
                "candidate_secrets",
                return_value=[("libsecret:chrome", secret_val), ("peanuts", b"peanuts")],
            ), redirect_stdout(buf):
                rc = MOD.main(["--profile", str(profile), "--session", str(session_path)])

            self.assertEqual(rc, 0)
            out = buf.getvalue()
            self.assertIn("session_cookie_refresh_ok", out)
            self.assertIn("key_source: libsecret:chrome", out)
            self.assertNotIn("COOKIE_VAL_", out)
            self.assertNotIn("keyring-test-secret", out)

            saved = json.loads(session_path.read_text())
            self.assertEqual(saved["phone_id"], "keep")
            self.assertEqual(saved["auth_data"]["cookies"]["SID"], "COOKIE_VAL_SID")
            self.assertEqual(os.stat(session_path).st_mode & 0o777, 0o600)
            backups = list(root.glob("session.json.bak-*"))
            self.assertEqual(len(backups), 1)
            self.assertEqual(os.stat(backups[0]).st_mode & 0o777, 0o600)

    @unittest.skipUnless(shutil.which("openssl"), "openssl CLI not installed")
    def test_openssl_fallback_decrypt(self) -> None:
        key = MOD.derive_key(b"peanuts", 1)
        encrypted = _encrypt_v10("fallback-cookie", ".google.com", key, prefix=b"v10")
        with mock.patch.object(MOD, "_HAS_CRYPTOGRAPHY", False):
            got = MOD.decrypt_cookie(encrypted, ".google.com", key)
        self.assertEqual(got, "fallback-cookie")


if __name__ == "__main__":
    unittest.main()
