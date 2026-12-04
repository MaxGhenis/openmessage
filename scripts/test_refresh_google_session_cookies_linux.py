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
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest import mock


SCRIPT_PATH = Path(__file__).resolve().parent / "refresh-google-session-cookies-linux.py"
SPEC = importlib.util.spec_from_file_location("refresh_google_session_cookies_linux", SCRIPT_PATH)
assert SPEC and SPEC.loader
MOD = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = MOD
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


def _write_cookie_db(
    db_path: Path,
    rows: list[tuple[str, str, bytes, str | bytes]],
    wal: bool = False,
) -> sqlite3.Connection | None:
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

    def test_rejects_symlink_escapes_and_fifos(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            outside_file = root / "outside-secret"
            outside_file.write_bytes(b"secret")
            outside_dir = root / "outside-dir"
            outside_dir.mkdir()
            (outside_dir / "Cookies").write_bytes(b"secret")

            # Symlinked cookie file outside profile
            p1 = root / "prof-sym-file"
            (p1 / "Network").mkdir(parents=True)
            (p1 / "Network" / "Cookies").symlink_to(outside_file)
            self.assertIsNone(MOD.find_cookie_db(p1))
            with self.assertRaises(RuntimeError):
                MOD.snapshot_cookie_db(p1)

            # Symlinked Network dir outside profile
            p2 = root / "prof-sym-dir"
            p2.mkdir()
            (p2 / "Network").symlink_to(outside_dir)
            self.assertIsNone(MOD.find_cookie_db(p2))
            with self.assertRaises(RuntimeError):
                MOD.snapshot_cookie_db(p2)

            # FIFO cookie DB and FIFO sidecar
            p3 = root / "prof-fifo"
            (p3 / "Network").mkdir(parents=True)
            os.mkfifo(p3 / "Network" / "Cookies")
            self.assertIsNone(MOD.find_cookie_db(p3))
            with self.assertRaises(RuntimeError):
                MOD.snapshot_cookie_db(p3)

            p4 = root / "prof-fifo-wal"
            (p4 / "Network").mkdir(parents=True)
            (p4 / "Network" / "Cookies").write_bytes(b"db")
            os.mkfifo(p4 / "Network" / "Cookies-wal")
            with self.assertRaises(ValueError):
                MOD.snapshot_cookie_db(p4)

            # Symlinked Default / Profile 1 directories skipped in auto-discovery
            home = root / "home"
            chrome_base = home / ".config" / "google-chrome"
            chrome_base.mkdir(parents=True)
            outside_prof = root / "outside-profile"
            (outside_prof / "Network").mkdir(parents=True)
            (outside_prof / "Network" / "Cookies").write_bytes(b"db")
            (chrome_base / "Default").symlink_to(outside_prof)
            (chrome_base / "Profile 1").symlink_to(outside_prof)
            chromium_db = home / ".config" / "chromium" / "Default" / "Network" / "Cookies"
            chromium_db.parent.mkdir(parents=True)
            chromium_db.write_bytes(b"db")
            with mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": "", MOD.CHROME_BROWSER_ENV: ""}, clear=False):
                self.assertEqual(MOD.default_chrome_profile(home), home / ".config" / "chromium" / "Default")

    def test_default_chrome_profile_falls_back_to_chromium_xdg_and_snap(self) -> None:
        with tempfile.TemporaryDirectory() as td, mock.patch.dict(
            os.environ, {"XDG_CONFIG_HOME": "", MOD.CHROME_BROWSER_ENV: ""}, clear=False
        ):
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
            with mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": str(xdg), MOD.CHROME_BROWSER_ENV: ""}, clear=False):
                self.assertEqual(MOD.default_chrome_profile(Path(td)), xdg / "chromium" / "Default")

        with tempfile.TemporaryDirectory() as td:
            home = Path(td)
            p1_db = home / ".config" / "chromium" / "Profile 1" / "Network" / "Cookies"
            p1_db.parent.mkdir(parents=True, exist_ok=True)
            p1_db.write_bytes(b"")
            with mock.patch.dict(
                os.environ, {"XDG_CONFIG_HOME": "relative/ignored", MOD.CHROME_BROWSER_ENV: ""}, clear=False
            ):
                self.assertEqual(
                    MOD.default_chrome_profile(home),
                    home / ".config" / "chromium" / "Profile 1",
                )

    def test_openmessage_chrome_browser_allowlist(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            home = Path(td)
            chrome_db = home / ".config" / "google-chrome" / "Default" / "Network" / "Cookies"
            chrome_db.parent.mkdir(parents=True)
            chrome_db.write_bytes(b"")
            brave_db = home / ".config" / "BraveSoftware" / "Brave-Browser" / "Default" / "Network" / "Cookies"
            brave_db.parent.mkdir(parents=True)
            brave_db.write_bytes(b"")

            with mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": "", MOD.CHROME_BROWSER_ENV: "brave"}, clear=False):
                self.assertEqual(
                    MOD.default_chrome_profile(home),
                    home / ".config" / "BraveSoftware" / "Brave-Browser" / "Default",
                )
                with mock.patch("shutil.which", return_value="/usr/bin/fake"), mock.patch.object(
                    MOD, "_run_secret_lookup", side_effect=[b"brave-gnome", b"brave-kwallet"]
                ) as lookup_mock:
                    secrets = MOD.candidate_secrets(MOD.parse_args(["--wallet", "kdewallet"]))
                self.assertEqual(secrets, [("libsecret:brave", b"brave-gnome"), ("kwallet", b"brave-kwallet"), ("peanuts", b"peanuts")])
                cmds = [c.args[0] for c in lookup_mock.call_args_list]
                self.assertIn("brave", cmds[0])
                self.assertIn("Brave Keys", cmds[1])

            for bad_browser in ("arc", "untrusted-service"):
                with mock.patch.dict(os.environ, {MOD.CHROME_BROWSER_ENV: bad_browser}, clear=False):
                    err_buf = io.StringIO()
                    with redirect_stderr(err_buf):
                        rc = MOD.main(["--profile", str(chrome_db.parent.parent), "--session", str(home / "session.json")])
                    self.assertEqual(rc, 1)
                    self.assertIn("refresh_google_session_cookies:", err_buf.getvalue())

    def test_resolve_kwallet_name_kwalletrc_dbus_and_overrides(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            home = Path(td)
            rc = home / ".config" / "kwalletrc"
            rc.parent.mkdir(parents=True)
            rc.write_text("[Wallet]\nEnabled=true\nDefault Wallet=custom-rc-wallet\n", encoding="utf-8")

            with mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": "", "OPENMESSAGE_KWALLET": ""}, clear=False):
                self.assertEqual(MOD.resolve_kwallet_name(None, home), "custom-rc-wallet")
                self.assertEqual(MOD.resolve_kwallet_name("cli-wallet", home), "cli-wallet")

            with mock.patch.dict(os.environ, {"OPENMESSAGE_KWALLET": "env-wallet"}, clear=False):
                self.assertEqual(MOD.resolve_kwallet_name(None, home), "env-wallet")

            rc.unlink()
            with mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": "", "OPENMESSAGE_KWALLET": ""}, clear=False):
                with mock.patch("shutil.which", side_effect=lambda b: "/usr/bin/gdbus" if b == "gdbus" else None), mock.patch.object(
                    MOD, "_run_secret_lookup", return_value=b"('dbus-net-wallet',)\n"
                ):
                    self.assertEqual(MOD.resolve_kwallet_name(None, home), "dbus-net-wallet")

                with mock.patch("shutil.which", return_value=None):
                    self.assertEqual(MOD.resolve_kwallet_name(None, home), "kdewallet")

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
                os.environ, {"XDG_CONFIG_HOME": "", MOD.CHROME_BROWSER_ENV: ""}, clear=False
            ):
                home = Path(td)
                db_path = home / rel_path / "Network" / "Cookies"
                db_path.parent.mkdir(parents=True, exist_ok=True)
                db_path.write_bytes(b"")
                self.assertEqual(MOD.default_chrome_profile(home), home / rel_path)

    def test_kwallet_cli_and_env_overrides(self) -> None:
        with mock.patch.dict(
            os.environ,
            {"OPENMESSAGE_KWALLET_FOLDER": "EnvFolder", "OPENMESSAGE_KWALLET_ENTRY": "", MOD.CHROME_BROWSER_ENV: ""},
            clear=False,
        ):
            args = MOD.parse_args(["--wallet", "mywallet", "--wallet-folder", "   "])
            self.assertEqual(args.wallet, "mywallet")
            self.assertEqual(MOD.kwallet_targets(args), [("EnvFolder", "Chrome Safe Storage")])

        with mock.patch.dict(
            os.environ,
            {"OPENMESSAGE_KWALLET_FOLDER": "", "OPENMESSAGE_KWALLET_ENTRY": "OnlyEntry", MOD.CHROME_BROWSER_ENV: ""},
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
        with mock.patch.dict(
            os.environ,
            {"OPENMESSAGE_KWALLET_FOLDER": "", "OPENMESSAGE_KWALLET_ENTRY": "", "OPENMESSAGE_KWALLET": "kdewallet", MOD.CHROME_BROWSER_ENV: ""},
            clear=False,
        ):
            args = MOD.parse_args([])
            with mock.patch("shutil.which", return_value="/usr/bin/fake"), mock.patch.object(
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
        with mock.patch.dict(os.environ, {MOD.CHROME_BROWSER_ENV: ""}, clear=False):
            args = MOD.parse_args([])
            with mock.patch("shutil.which", return_value=None):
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

    def test_sqlite_malformed_utf8_and_errors_are_sanitized(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            profile = Path(td) / "Default"
            db_path = profile / "Network" / "Cookies"
            key = MOD.derive_key(b"peanuts", 1)
            rows: list[tuple[str, str, bytes, str | bytes]] = [
                (host, name, _encrypt_v10(f"val-{name}", host, key), "")
                for host, name in sorted(MOD.REQUIRED_COOKIES)
            ]
            # Malformed UTF-8 bytes in plaintext value column must not crash or leak raw bytes.
            rows.append(("accounts.google.com", "MALFORMED", b"", b"\xff\xfeRAW_COOKIE_SECRET_LEAK"))
            _write_cookie_db(db_path, rows)

            cookies, _label, _iters, _ok, _failed = MOD.load_chrome_cookies(profile, [("peanuts", b"peanuts")])
            self.assertNotIn("MALFORMED", cookies)
            self.assertEqual(cookies["SID"], "val-SID")

            # Corrupt DB should raise sanitized sqlite error without leaking file/column text.
            db_path.write_bytes(b"not a sqlite file \xff\xfeRAW_SECRET_PAYLOAD")
            with self.assertRaises(RuntimeError) as ctx:
                MOD.read_cookie_rows(profile)
            self.assertIn("failed to read Chrome cookie database", str(ctx.exception))
            self.assertNotIn("RAW_SECRET_PAYLOAD", str(ctx.exception))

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

            orig_copy = MOD._copy_regular_rel
            mutated = False

            def mutate_once(profile_fd, rel, dst):
                nonlocal mutated
                res = orig_copy(profile_fd, rel, dst)
                if not mutated and rel == Path("Network/Cookies-wal"):
                    mutated = True
                    wal_path.write_bytes(b"wal-v2-changed")
                return res

            with mock.patch.object(MOD, "_copy_regular_rel", side_effect=mutate_once):
                snap, tmpdir = MOD.snapshot_cookie_db(profile)
                try:
                    self.assertEqual(Path(str(snap) + "-wal").read_bytes(), b"wal-v2-changed")
                finally:
                    tmpdir.cleanup()

            count = 0

            def mutate_always(profile_fd, rel, dst):
                nonlocal count
                res = orig_copy(profile_fd, rel, dst)
                if rel == Path("Network/Cookies"):
                    count += 1
                    db_path.write_bytes(b"db-" + b"x" * count)
                return res

            with mock.patch.object(MOD, "_copy_regular_rel", side_effect=mutate_always):
                with self.assertRaises(RuntimeError):
                    MOD.snapshot_cookie_db(profile)

            def sidecar_errors(profile_fd, rel, dst):
                if str(rel).endswith("-journal"):
                    raise FileNotFoundError("vanished")
                if str(rel).endswith("-shm"):
                    raise PermissionError("blocked")
                return orig_copy(profile_fd, rel, dst)

            with mock.patch.object(MOD, "_copy_regular_rel", side_effect=sidecar_errors):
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
            with mock.patch.dict(os.environ, {MOD.CHROME_BROWSER_ENV: ""}, clear=False), mock.patch.object(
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

    def test_pure_python_aes128_fips197_vector(self) -> None:
        # Official FIPS-197 Appendix B test vector.
        key = bytes.fromhex("2b7e151628aed2a6abf7158809cf4f3c")
        ct = bytes.fromhex("3925841d02dc09fbdc118597196a0b32")
        want_pt = bytes.fromhex("3243f6a8885a308d313198a2e0370734")
        got = MOD._aes128_cbc_decrypt_pure(ct, key, iv=b"\x00" * 16)
        self.assertEqual(got, want_pt)

        with self.assertRaises(ValueError):
            MOD._aes128_cbc_decrypt_pure(ct, b"short-key")
        with self.assertRaises(ValueError):
            MOD._aes128_cbc_decrypt_pure(b"not-16-bytes", key)

    def test_pure_python_fallback_decodes_without_spawning_subprocess(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            profile = Path(td) / "Default"
            secret = b"my-local-keyring-secret"
            key = MOD.derive_key(secret, 1)
            long_val = "very-long-multi-block-google-cookie-value-0123456789abcdef"
            rows = [
                (host, name, _encrypt_v10(f"{long_val}-{name}", host, key, prefix=b"v11"), "")
                for host, name in sorted(MOD.REQUIRED_COOKIES)
            ]
            _write_cookie_db(profile / "Network" / "Cookies", rows)

            def forbid_subprocess(*args, **kwargs):
                raise AssertionError(f"subprocess must never be called during AES decryption: {args}")

            with mock.patch.object(MOD, "_HAS_CRYPTOGRAPHY", False), mock.patch.object(
                MOD.subprocess, "run", side_effect=forbid_subprocess
            ), mock.patch.object(MOD.subprocess, "Popen", side_effect=forbid_subprocess):
                cookies, _label, _iters, ok, failed = MOD.load_chrome_cookies(profile, [("libsecret:chrome", secret)])
            self.assertEqual(ok, 5)
            self.assertEqual(failed, 0)
            self.assertEqual(cookies["SID"], f"{long_val}-SID")


if __name__ == "__main__":
    unittest.main()
