#!/usr/bin/env python3
"""Refresh OpenMessage Google account cookies from a local Chrome/Chromium profile on Linux.

Supports GNOME Keyring / libsecret (`secret-tool`), KDE KWallet
(`kwallet-query`), and Chrome's built-in v10 `"peanuts"` fallback (used on
XFCE, headless systems, containers, or when no keyring is unlocked). It
updates only auth_data.cookies in OpenMessage's session.json and never prints
secrets or cookie values.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
from pathlib import Path

try:
    from cryptography.hazmat.backends import default_backend
    from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

    _HAS_CRYPTOGRAPHY = True
except ImportError:  # pragma: no cover - exercised when python3-cryptography is absent
    _HAS_CRYPTOGRAPHY = False


REQUIRED_COOKIES = {
    (".google.com", "SID"),
    (".google.com", "HSID"),
    (".google.com", "SSID"),
    (".google.com", "APISID"),
    (".google.com", "SAPISID"),
}
HOST_PRIORITY = {
    "messages.google.com": 0,
    ".google.com": 1,
    "accounts.google.com": 2,
}
KEYRING_LOOKUP_TIMEOUT_SECS = 3


def default_chrome_profile(home: Path | None = None) -> Path:
    base = home if home is not None else Path.home()
    candidates = [
        base / ".config" / "google-chrome" / "Default",
        base / ".config" / "chromium" / "Default",
        base / ".config" / "google-chrome-beta" / "Default",
        base / ".config" / "google-chrome-unstable" / "Default",
    ]
    for candidate in candidates:
        if find_cookie_db(candidate) is not None:
            return candidate
    return candidates[0]


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    home = Path.home()
    default_profile = os.environ.get("OPENMESSAGE_CHROME_PROFILE", "").strip()
    if not default_profile:
        default_profile = str(default_chrome_profile(home))

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--profile",
        default=default_profile,
        help="Chrome/Chromium profile directory containing Network/Cookies or Cookies",
    )
    parser.add_argument(
        "--session",
        default=os.environ.get(
            "OPENMESSAGE_SESSION_PATH",
            str(home / ".local/share/openmessage/session.json"),
        ),
        help="OpenMessage session.json path",
    )
    parser.add_argument(
        "--wallet",
        default=os.environ.get("OPENMESSAGE_KWALLET", "kdewallet"),
        help="KWallet wallet name",
    )
    parser.add_argument(
        "--wallet-folder",
        default=os.environ.get("OPENMESSAGE_KWALLET_FOLDER", "Chrome Keys"),
        help="KWallet folder containing Chrome Safe Storage",
    )
    parser.add_argument(
        "--wallet-entry",
        default=os.environ.get("OPENMESSAGE_KWALLET_ENTRY", "Chrome Safe Storage"),
        help="KWallet password entry name",
    )
    parser.add_argument("--quiet", action="store_true", help="only print errors")
    parser.add_argument("--no-backup", action="store_true", help="do not write a session backup")
    return parser.parse_args(argv)


def find_cookie_db(profile: Path) -> Path | None:
    for rel in (Path("Network/Cookies"), Path("Cookies")):
        candidate = profile / rel
        if candidate.is_file():
            return candidate
    return None


def _run_secret_lookup(cmd: list[str]) -> bytes | None:
    try:
        res = subprocess.run(
            cmd,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            timeout=KEYRING_LOOKUP_TIMEOUT_SECS,
            check=True,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    val = res.stdout.rstrip(b"\r\n")
    return val if val else None


def candidate_secrets(args: argparse.Namespace) -> list[tuple[str, bytes]]:
    candidates: list[tuple[str, bytes]] = []
    if shutil.which("secret-tool"):
        for app in ("chrome", "chromium"):
            val = _run_secret_lookup(
                [
                    "secret-tool",
                    "lookup",
                    "xdg:schema",
                    "chrome_libsecret_os_crypt_password_v2",
                    "application",
                    app,
                ]
            )
            if val:
                candidates.append((f"libsecret:{app}", val))

    if shutil.which("kwallet-query"):
        val = _run_secret_lookup(
            [
                "kwallet-query",
                "--folder",
                args.wallet_folder,
                "--read-password",
                args.wallet_entry,
                args.wallet,
            ]
        )
        if val:
            candidates.append(("kwallet", val))

    candidates.append(("peanuts", b"peanuts"))

    deduped: list[tuple[str, bytes]] = []
    seen: set[bytes] = set()
    for label, secret in candidates:
        if secret in seen:
            continue
        seen.add(secret)
        deduped.append((label, secret))
    return deduped


def derive_key(secret: bytes, iterations: int) -> bytes:
    return hashlib.pbkdf2_hmac("sha1", secret, b"saltysalt", iterations, 16)


def aes_cbc_decrypt(ciphertext: bytes, key: bytes) -> bytes:
    if _HAS_CRYPTOGRAPHY:
        decryptor = Cipher(
            algorithms.AES(key),
            modes.CBC(b" " * 16),
            backend=default_backend(),
        ).decryptor()
        return decryptor.update(ciphertext) + decryptor.finalize()

    result = subprocess.run(
        [
            "openssl",
            "enc",
            "-d",
            "-aes-128-cbc",
            "-nopad",
            "-K",
            key.hex(),
            "-iv",
            (b" " * 16).hex(),
        ],
        input=ciphertext,
        capture_output=True,
        check=True,
    )
    return result.stdout


def decrypt_cookie(encrypted_value: bytes, host: str, key: bytes) -> str | None:
    if not encrypted_value:
        return None
    encrypted_value = bytes(encrypted_value)
    if not (encrypted_value.startswith(b"v10") or encrypted_value.startswith(b"v11")):
        return None

    padded = aes_cbc_decrypt(encrypted_value[3:], key)
    if not padded:
        raise ValueError("empty decryption result")
    pad_len = padded[-1]
    if pad_len < 1 or pad_len > 16 or pad_len > len(padded):
        raise ValueError("invalid cookie padding")

    plain = padded[:-pad_len]
    host_hash = hashlib.sha256(host.encode()).digest()
    if plain.startswith(host_hash):
        plain = plain[32:]
    return plain.decode("utf-8")


def snapshot_cookie_db(profile: Path) -> tuple[Path, tempfile.TemporaryDirectory]:
    """Copy the cookie DB (+WAL/SHM/journal) so we read the freshest values
    even while Chrome holds the live file."""
    src = find_cookie_db(profile)
    if src is None:
        raise FileNotFoundError(f"Chrome cookie DB not found under: {profile}")

    tmpdir = tempfile.TemporaryDirectory(prefix="om-cookie-refresh-")
    try:
        dst = Path(tmpdir.name) / "Cookies"
        shutil.copy2(src, dst)
        os.chmod(dst, 0o600)
        for suffix in ("-wal", "-shm", "-journal"):
            side = Path(str(src) + suffix)
            if side.is_file():
                side_dst = Path(str(dst) + suffix)
                shutil.copy2(side, side_dst)
                os.chmod(side_dst, 0o600)
    except Exception:
        tmpdir.cleanup()
        raise
    return dst, tmpdir


def read_cookie_rows(profile: Path) -> list[tuple[str, str, bytes, str]]:
    cookie_db, tmpdir = snapshot_cookie_db(profile)
    try:
        conn = sqlite3.connect(str(cookie_db))
        try:
            return conn.execute(
                """
                select host_key, name, encrypted_value, value
                from cookies
                where host_key in ('.google.com','messages.google.com','accounts.google.com')
                   or host_key like '%.google.com'
                order by host_key, name
                """
            ).fetchall()
        finally:
            conn.close()
    finally:
        tmpdir.cleanup()


def load_chrome_cookies(
    profile: Path,
    secrets: list[tuple[str, bytes]],
) -> tuple[dict[str, str], str, int, int, int]:
    if not secrets:
        raise RuntimeError("no Chrome Safe Storage secrets available")
    rows = read_cookie_rows(profile)
    if not rows:
        raise RuntimeError(f"no Google cookies found in Chrome profile: {profile}")

    best: (
        tuple[tuple[int, int, int], str, int, dict[str, tuple[str, str]], int, int, set[tuple[str, str]]]
        | None
    ) = None
    for label, secret in secrets:
        for iterations in (1, 1003):
            key = derive_key(secret, iterations)
            values: dict[str, tuple[str, str]] = {}
            ok = 0
            failed = 0
            for host, name, encrypted_value, plain_value in rows:
                value = plain_value or None
                if not value and encrypted_value:
                    try:
                        value = decrypt_cookie(encrypted_value, host, key)
                    except Exception:
                        failed += 1
                        continue
                if not value:
                    continue
                ok += 1
                previous = values.get(name)
                if previous is None or HOST_PRIORITY.get(host, 10) < HOST_PRIORITY.get(previous[0], 10):
                    values[name] = (host, value)

            present = {
                (host, name)
                for name, (host, _value) in values.items()
                if (host, name) in REQUIRED_COOKIES
            }
            score = (len(present), ok, -failed)
            if best is None or score > best[0]:
                best = (score, label, iterations, values, ok, failed, present)

    assert best is not None
    _score, label, iterations, values, ok, failed, present = best
    missing = sorted(REQUIRED_COOKIES - present)
    if missing:
        missing_text = ", ".join(f"{host}:{name}" for host, name in missing)
        raise RuntimeError(f"missing required cookies: {missing_text}")

    return {name: value for name, (_host, value) in values.items()}, label, iterations, ok, failed


def update_session(session_path: Path, cookies: dict[str, str], backup: bool) -> Path | None:
    if not session_path.exists():
        raise FileNotFoundError(f"OpenMessage session not found: {session_path}")

    backup_path = None
    if backup:
        backup_path = session_path.with_name(f"session.json.bak-{time.strftime('%Y%m%d-%H%M%S')}")
        shutil.copy2(session_path, backup_path)
        os.chmod(backup_path, 0o600)

    data = json.loads(session_path.read_text())
    data.setdefault("auth_data", {})["cookies"] = cookies

    tmp = session_path.with_suffix(".json.tmp")
    tmp.write_text(json.dumps(data, separators=(",", ":")) + "\n")
    os.chmod(tmp, 0o600)
    tmp.replace(session_path)
    return backup_path


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    try:
        secrets = candidate_secrets(args)
        cookies, label, iterations, decrypted, failed = load_chrome_cookies(Path(args.profile), secrets)
        backup_path = update_session(Path(args.session), cookies, backup=not args.no_backup)
    except Exception as exc:
        print(f"refresh_google_session_cookies: {exc}", file=sys.stderr)
        return 1

    if not args.quiet:
        print("session_cookie_refresh_ok")
        if backup_path:
            print(f"backup: {backup_path}")
        print(f"key_source: {label}")
        print(f"cookies_written: {len(cookies)}")
        print(f"decrypt_iterations: {iterations}")
        print(f"decrypted_cookies: {decrypted}")
        print(f"decrypt_failures: {failed}")
        print("required_present: APISID,HSID,SAPISID,SID,SSID")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
