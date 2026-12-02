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

    def test_default_chrome_profile_falls_back_to_chromium_xdg_and_snap(self) -> None:
        with tempfile.TemporaryDirectory() as td, mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": ""}, clear=False):
            home = Path(td)
            self.assertEqual(
                MOD.default_chrome_profile(home),
                home / ".config" / "google-chrome" / "Default",
            )
            snap_db = home / "snap" / "chromium" / "common" / "chromium" / "Default" / "Network" / "Cookies"
            snap_db.parent.mkdir(parents=True, exist_ok=True)
            snap_db.write_bytes(b"")
            self.assertEqual(
                MOD.default_chrome_profile(home),
                home / "snap" / "chromium" / "common" / "chromium" / "Default",
            )

            chromium_db = home / ".config" / "chromium" / "Default" / "Network" / "Cookies"
            chromium_db.parent.mkdir(parents=True, exist_ok=True)
            chromium_db.write_bytes(b"")
            self.assertEqual(
                MOD.default_chrome_profile(home),
                home / ".config" / "chromium" / "Default",
            )

        with tempfile.TemporaryDirectory() as td:
            xdg = Path(td) / "xdg"
            xdg_db = xdg / "chromium" / "Default" / "Cookies"
            xdg_db.parent.mkdir(parents=True, exist_ok=True)
            xdg_db.write_bytes(b"")
            with mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": str(xdg)}, clear=False):
                self.assertEqual(MOD.default_chrome_profile(Path(td)), xdg / "chromium" / "Default")

        with tempfile.TemporaryDirectory() as td:
            home = Path(td)
            p1_db = home / ".config" / "chromium" / "Profile 1" / "Network" / "Cookies"
            p1_db.parent.mkdir(parents=True, exist_ok=True)
            p1_db.write_bytes(b"")
            with mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": "relative/ignored"}, clear=False):
                self.assertEqual(
                    MOD.default_chrome_profile(home),
                    home / ".config" / "chromium" / "Profile 1",
                )

    def test_blank_kwallet_env_defaults_to_kdewallet(self) -> None:
        with mock.patch.dict(os.environ, {"OPENMESSAGE_KWALLET": "   "}, clear=False):
            args = MOD.parse_args([])
        self.assertEqual(args.wallet, "kdewallet")

    def test_profile_scan_across_beta_unstable_snap_and_flatpak(self) -> None:
        cases = [
            (".config/google-chrome-beta/Profile 2",),
            (".config/google-chrome-unstable/Profile 3",),
            ("snap/chromium/common/chromium/Profile 4",),
            (".var/app/com.google.Chrome/config/google-chrome/Profile 5",),
            (".var/app/org.chromium.Chromium/config/chromium/Profile 6",),
        ]
        for (rel_path,) in cases:
            with self.subTest(rel_path=rel_path), tempfile.TemporaryDirectory() as td, mock.patch.dict(
                os.environ, {"XDG_CONFIG_HOME": ""}, clear=False
            ):
                home = Path(td)
                db_path = home / rel_path / "Network" / "Cookies"
                db_path.parent.mkdir(parents=True, exist_ok=True)
                db_path.write_bytes(b"")
                self.assertEqual(MOD.default_chrome_profile(home), home / rel_path)

    def test_kwallet_cli_and_env_overrides(self) -> None:
        with mock.patch.dict(
            os.environ,
            {"OPENMESSAGE_KWALLET_FOLDER": "EnvFolder", "OPENMESSAGE_KWALLET_ENTRY": ""},
            clear=False,
        ):
            args = MOD.parse_args(["--wallet", "mywallet", "--wallet-folder", "   "])
            self.assertEqual(args.wallet, "mywallet")
            self.assertEqual(MOD.kwallet_targets(args), [("EnvFolder", "Chrome Safe Storage")])

        with mock.patch.dict(
            os.environ,
            {"OPENMESSAGE_KWALLET_FOLDER": "", "OPENMESSAGE_KWALLET_ENTRY": "OnlyEntry"},
            clear=False,
        ):
            args = MOD.parse_args([])
            self.assertEqual(MOD.kwallet_targets(args), [("Chrome Keys", "OnlyEntry")])

        args = MOD.parse_args(["--wallet-folder", "CliFolder", "--wallet-entry", "CliEntry"])
        self.assertEqual(MOD.kwallet_targets(args), [("CliFolder", "CliEntry")])

    def test_default_session_path_respects_openmessages_data_dir(self) -> None:
        with mock.patch.dict(
            os.environ,
            {"OPENMESSAGE_SESSION_PATH": "", "OPENMESSAGES_DATA_DIR": "/var/lib/openmessage-custom"},
            clear=False,
        ):
            self.assertEqual(MOD.default_session_path(Path("/tmp/home")), Path("/var/lib/openmessage-custom/session.json"))

    def test_candidate_secrets_collects_chrome_chromium_kwallet_and_deduplicates(self) -> None:
        with mock.patch.dict(os.environ, {"OPENMESSAGE_KWALLET_FOLDER": "", "OPENMESSAGE_KWALLET_ENTRY": ""}, clear=False):
            args = MOD.parse_args([])
            with mock.patch.object(MOD.shutil, "which", return_value="/usr/bin/fake"), mock.patch.object(
                MOD,
                "_run_secret_lookup",
                side_effect=[b"gnome-secret", b"gnome-secret", None, b"kwallet-chromium-secret"],
            ) as lookup_mock:
                got = MOD.candidate_secrets(args)
        self.assertEqual(
            got,
            [
                ("libsecret:chrome", b"gnome-secret"),
                ("kwallet", b"kwallet-chromium-secret"),
                ("peanuts", b"peanuts"),
            ],
        )
        called_cmds = [call.args[0] for call in lookup_mock.call_args_list]
        self.assertIn("Chromium Keys", called_cmds[-1])
        self.assertIn("Chromium Safe Storage", called_cmds[-1])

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

    def test_load_chrome_cookies_supports_mixed_v10_peanuts_and_v11_keyring(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            profile = Path(td) / "Default"
            peanuts_key = MOD.derive_key(b"peanuts", 1)
            keyring_key = MOD.derive_key(b"keyring-secret", 1)
            rows = [
                (".google.com", "SID", _encrypt_v10("v11-SID", ".google.com", keyring_key, prefix=b"v11"), ""),
                (".google.com", "HSID", _encrypt_v10("v11-HSID", ".google.com", keyring_key, prefix=b"v11"), ""),
                (".google.com", "SSID", _encrypt_v10("v10-SSID", ".google.com", peanuts_key, prefix=b"v10"), ""),
                (".google.com", "APISID", _encrypt_v10("v10-APISID", ".google.com", peanuts_key, prefix=b"v10"), ""),
                (".google.com", "SAPISID", _encrypt_v10("v11-SAPISID", ".google.com", keyring_key, prefix=b"v11"), ""),
                ("messages.google.com", "OSID", _encrypt_v10("v10-OSID", "messages.google.com", peanuts_key, prefix=b"v10"), ""),
            ]
            _write_cookie_db(profile / "Network" / "Cookies", rows)

            cookies, label, _iterations, ok, failed = MOD.load_chrome_cookies(
                profile,
                [("libsecret:chrome", b"keyring-secret"), ("peanuts", b"peanuts")],
            )
            self.assertEqual(label, "libsecret:chrome+peanuts")
            self.assertEqual(ok, 6)
            self.assertEqual(failed, 0)
            self.assertEqual(cookies["SID"], "v11-SID")
            self.assertEqual(cookies["SSID"], "v10-SSID")
            self.assertEqual(cookies["OSID"], "v10-OSID")

    def test_update_session_handles_null_auth_data_and_backup_collisions(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            session_path = root / "custom-session.json"
            session_path.write_text(json.dumps({"phone_id": "keep", "auth_data": None}))

            old_umask = os.umask(0o022)
            try:
                with mock.patch.object(MOD.time, "strftime", return_value="20261202-120000"):
                    b1 = MOD.update_session(session_path, {"SID": "one"}, backup=True)
                    b2 = MOD.update_session(session_path, {"SID": "two"}, backup=True)
            finally:
                os.umask(old_umask)

            assert b1 is not None and b2 is not None
            self.assertNotEqual(b1, b2)
            self.assertTrue(b2.name.endswith("-2"))
            self.assertEqual(os.stat(b1).st_mode & 0o777, 0o600)
            self.assertEqual(os.stat(b2).st_mode & 0o777, 0o600)
            self.assertEqual(os.stat(session_path).st_mode & 0o777, 0o600)
            saved = json.loads(session_path.read_text())
            self.assertEqual(saved["auth_data"]["cookies"], {"SID": "two"})

            for bad_name, bad_payload in [
                ("null.json", "null"),
                ("array.json", "[]"),
                ("trailing.json", '{"auth_data":{}}{"extra":1}'),
                ("bad_auth_data.json", '{"auth_data":[]}'),
            ]:
                bad_session = root / bad_name
                bad_session.write_text(bad_payload)
                with self.assertRaises(ValueError):
                    MOD.update_session(bad_session, {"SID": "x"}, backup=False)
                self.assertEqual(bad_session.read_text(), bad_payload)

            with self.assertRaises(FileNotFoundError):
                MOD.update_session(root / "missing.json", {"SID": "x"}, backup=False)

    def test_snapshot_cookie_db_retry_and_sidecar_errors(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            profile = Path(td) / "Default"
            net = profile / "Network"
            net.mkdir(parents=True)
            db_path = net / "Cookies"
            wal_path = net / "Cookies-wal"
            db_path.write_bytes(b"db-v1")
            wal_path.write_bytes(b"wal-v1")

            orig_copy2 = MOD.shutil.copy2
            mutated = False

            def mutate_once(src, dst, *args, **kwargs):
                nonlocal mutated
                res = orig_copy2(src, dst, *args, **kwargs)
                if not mutated and Path(src) == wal_path:
                    mutated = True
                    wal_path.write_bytes(b"wal-v2-changed")
                return res

            with mock.patch.object(MOD.shutil, "copy2", side_effect=mutate_once):
                snap, tmpdir = MOD.snapshot_cookie_db(profile)
                try:
                    self.assertEqual(Path(str(snap) + "-wal").read_bytes(), b"wal-v2-changed")
                finally:
                    tmpdir.cleanup()

            count = 0

            def mutate_always(src, dst, *args, **kwargs):
                nonlocal count
                res = orig_copy2(src, dst, *args, **kwargs)
                if Path(src) == db_path:
                    count += 1
                    db_path.write_bytes(b"db-" + b"x" * count)
                return res

            with mock.patch.object(MOD.shutil, "copy2", side_effect=mutate_always):
                with self.assertRaises(RuntimeError):
                    MOD.snapshot_cookie_db(profile)

            def sidecar_errors(src, dst, *args, **kwargs):
                if str(src).endswith("-journal"):
                    raise FileNotFoundError("vanished")
                if str(src).endswith("-shm"):
                    raise PermissionError("blocked")
                return orig_copy2(src, dst, *args, **kwargs)

            with mock.patch.object(MOD.shutil, "copy2", side_effect=sidecar_errors):
                with self.assertRaises(PermissionError):
                    MOD.snapshot_cookie_db(profile)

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

    def test_decrypt_cookie_rejects_malformed_pkcs7_padding(self) -> None:
        key = MOD.derive_key(b"peanuts", 1)
        plain = bytearray(16)
        plain[:3] = b"abc"
        plain[15] = 4  # invalid: earlier padding bytes are 0
        if MOD._HAS_CRYPTOGRAPHY:
            from cryptography.hazmat.backends import default_backend
            from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

            enc = Cipher(algorithms.AES(key), modes.CBC(b" " * 16), backend=default_backend()).encryptor()
            ct = enc.update(bytes(plain)) + enc.finalize()
        else:
            ct = subprocess.run(
                ["openssl", "enc", "-e", "-aes-128-cbc", "-nopad", "-K", key.hex(), "-iv", (b" " * 16).hex()],
                input=bytes(plain),
                capture_output=True,
                check=True,
            ).stdout
        with self.assertRaises(ValueError):
            MOD.decrypt_cookie(b"v10" + ct, ".google.com", key)

    def test_missing_crypto_backend_is_not_swallowed(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            profile = Path(td) / "Default"
            key = MOD.derive_key(b"peanuts", 1)
            rows = [
                (host, name, _encrypt_v10(f"val-{name}", host, key), "")
                for host, name in sorted(MOD.REQUIRED_COOKIES)
            ]
            _write_cookie_db(profile / "Cookies", rows)
            with mock.patch.object(MOD, "_HAS_CRYPTOGRAPHY", False), mock.patch.object(
                MOD.subprocess, "run", side_effect=FileNotFoundError("openssl not found")
            ):
                with self.assertRaises(FileNotFoundError):
                    MOD.load_chrome_cookies(profile, [("peanuts", b"peanuts")])

    def test_openssl_failure_sanitizes_key_from_error(self) -> None:
        key = MOD.derive_key(b"peanuts", 1)
        encrypted = _encrypt_v10("val", ".google.com", key)
        err = subprocess.CalledProcessError(1, ["openssl", "-K", key.hex()])
        with mock.patch.object(MOD, "_HAS_CRYPTOGRAPHY", False), mock.patch.object(
            MOD.subprocess, "run", side_effect=err
        ):
            with self.assertRaises(ValueError) as ctx:
                MOD.decrypt_cookie(encrypted, ".google.com", key)
        self.assertNotIn(key.hex(), str(ctx.exception))

    @unittest.skipUnless(shutil.which("openssl"), "openssl CLI not installed")
    def test_openssl_fallback_decrypt(self) -> None:
        key = MOD.derive_key(b"peanuts", 1)
        encrypted = _encrypt_v10("fallback-cookie", ".google.com", key, prefix=b"v10")
        with mock.patch.object(MOD, "_HAS_CRYPTOGRAPHY", False):
            got = MOD.decrypt_cookie(encrypted, ".google.com", key)
        self.assertEqual(got, "fallback-cookie")


if __name__ == "__main__":
    unittest.main()
