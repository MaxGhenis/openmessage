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
from typing import Callable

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
OPENSSL_TIMEOUT_SECS = 5


def linux_browser_user_data_dirs(home: Path | None = None) -> list[Path]:
    base = home if home is not None else Path.home()
    xdg_config = os.environ.get("XDG_CONFIG_HOME", "").strip()
    config_dir = Path(xdg_config) if xdg_config and Path(xdg_config).is_absolute() else (base / ".config")
    return [
        config_dir / "google-chrome",
        config_dir / "chromium",
        config_dir / "google-chrome-beta",
        config_dir / "google-chrome-unstable",
        base / "snap" / "chromium" / "common" / "chromium",
        base / ".var" / "app" / "com.google.Chrome" / "config" / "google-chrome",
        base / ".var" / "app" / "org.chromium.Chromium" / "config" / "chromium",
    ]


def default_chrome_profile(home: Path | None = None) -> Path:
    bases = linux_browser_user_data_dirs(home)
    for base in bases:
        candidate = base / "Default"
        if find_cookie_db(candidate) is not None:
            return candidate
    for base in bases:
        if not base.is_dir():
            continue
        for candidate in sorted(base.glob("Profile *")):
            if find_cookie_db(candidate) is not None:
                return candidate
    for base in bases:
        if base.is_dir():
            return base / "Default"
    return bases[0] / "Default"


def default_session_path(home: Path | None = None) -> Path:
    if session_env := os.environ.get("OPENMESSAGE_SESSION_PATH", "").strip():
        return Path(session_env)
    if data_dir := os.environ.get("OPENMESSAGES_DATA_DIR", "").strip():
        return Path(data_dir) / "session.json"
    base = home if home is not None else Path.home()
    return base / ".local" / "share" / "openmessage" / "session.json"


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
        default=str(default_session_path(home)),
        help="OpenMessage session.json path",
    )
    parser.add_argument(
        "--wallet",
        default=os.environ.get("OPENMESSAGE_KWALLET", "").strip() or "kdewallet",
        help="KWallet wallet name",
    )
    parser.add_argument(
        "--wallet-folder",
        default=None,
        help="KWallet folder containing Chrome Safe Storage (default tries Chrome and Chromium)",
    )
    parser.add_argument(
        "--wallet-entry",
        default=None,
        help="KWallet password entry name (default tries Chrome and Chromium)",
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


def kwallet_targets(args: argparse.Namespace) -> list[tuple[str, str]]:
    folder = (args.wallet_folder or "").strip() or os.environ.get("OPENMESSAGE_KWALLET_FOLDER", "").strip()
    entry = (args.wallet_entry or "").strip() or os.environ.get("OPENMESSAGE_KWALLET_ENTRY", "").strip()
    if folder or entry:
        return [(folder or "Chrome Keys", entry or "Chrome Safe Storage")]
    return [
        ("Chrome Keys", "Chrome Safe Storage"),
        ("Chromium Keys", "Chromium Safe Storage"),
    ]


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
        wallet = (args.wallet or "").strip() or "kdewallet"
        for folder, entry in kwallet_targets(args):
            val = _run_secret_lookup(
                [
                    "kwallet-query",
                    "--folder",
                    folder,
                    "--read-password",
                    entry,
                    wallet,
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

    try:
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
            timeout=OPENSSL_TIMEOUT_SECS,
            check=True,
        )
        return result.stdout
    except subprocess.SubprocessError:
        # Never propagate subprocess exceptions directly: cmd contains key.hex().
        raise ValueError("openssl decryption failed") from None


def decrypt_cookie(encrypted_value: bytes, host: str, key: bytes) -> str | None:
    if not encrypted_value:
        return None
    encrypted_value = bytes(encrypted_value)
    if not (encrypted_value.startswith(b"v10") or encrypted_value.startswith(b"v11")):
        return None

    ciphertext = encrypted_value[3:]
    if not ciphertext or len(ciphertext) % 16 != 0:
        raise ValueError("invalid ciphertext block length")

    padded = aes_cbc_decrypt(ciphertext, key)
    if not padded:
        raise ValueError("empty decryption result")
    pad_len = padded[-1]
    if pad_len < 1 or pad_len > 16 or pad_len > len(padded):
        raise ValueError("invalid cookie padding")
    if any(b != pad_len for b in padded[-pad_len:]):
        raise ValueError("invalid cookie padding")

    plain = padded[:-pad_len]
    host_hash = hashlib.sha256(host.encode()).digest()
    if plain.startswith(host_hash):
        plain = plain[32:]
    return plain.decode("utf-8")


def _file_stamp(path: Path) -> tuple[bool, int, int]:
    try:
        st = path.stat()
    except FileNotFoundError:
        return (False, 0, 0)
    return (True, st.st_size, st.st_mtime_ns)


def snapshot_cookie_db(profile: Path) -> tuple[Path, tempfile.TemporaryDirectory]:
    """Copy the cookie DB (+WAL/SHM/journal) so we read the freshest values
    even while Chrome holds the live file."""
    src = find_cookie_db(profile)
    if src is None:
        raise FileNotFoundError(f"Chrome cookie DB not found under: {profile}")

    wal_src = Path(str(src) + "-wal")
    for _ in range(3):
        before_db = _file_stamp(src)
        before_wal = _file_stamp(wal_src)

        tmpdir = tempfile.TemporaryDirectory(prefix="om-cookie-refresh-")
        try:
            dst = Path(tmpdir.name) / "Cookies"
            shutil.copy2(src, dst)
            os.chmod(dst, 0o600)
            for suffix in ("-wal", "-shm", "-journal"):
                side = Path(str(src) + suffix)
                side_dst = Path(str(dst) + suffix)
                try:
                    shutil.copy2(side, side_dst)
                except FileNotFoundError:
                    continue
                os.chmod(side_dst, 0o600)
        except Exception:
            tmpdir.cleanup()
            raise

        if _file_stamp(src) == before_db and _file_stamp(wal_src) == before_wal:
            return dst, tmpdir
        tmpdir.cleanup()

    raise RuntimeError(f"Chrome cookie DB changed repeatedly during snapshot: {src}")


def read_cookie_rows(profile: Path) -> list[tuple[str, str, bytes, str]]:
    cookie_db, tmpdir = snapshot_cookie_db(profile)
    try:
        conn = sqlite3.connect(str(cookie_db))
        try:
            return conn.execute(
                """
                select coalesce(host_key, ''), coalesce(name, ''), encrypted_value, coalesce(value, '')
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


def _evaluate_rows(
    rows: list[tuple[str, str, bytes, str]],
    key_for_prefix: Callable[[bytes], bytes],
) -> tuple[tuple[int, int, int], dict[str, tuple[str, str]], int, int, set[tuple[str, str]]]:
    values: dict[str, tuple[str, str]] = {}
    ok = 0
    failed = 0
    for host, name, encrypted_value, plain_value in rows:
        value = plain_value or None
        if not value and encrypted_value:
            raw = bytes(encrypted_value)
            try:
                value = decrypt_cookie(raw, host, key_for_prefix(raw[:3]))
            except (ValueError, UnicodeDecodeError):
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
    return score, values, ok, failed, present


def load_chrome_cookies(
    profile: Path,
    secrets: list[tuple[str, bytes]],
) -> tuple[dict[str, str], str, int, int, int]:
    if not secrets:
        raise RuntimeError("no Chrome Safe Storage secrets available")
    rows = read_cookie_rows(profile)
    if not rows:
        raise RuntimeError(f"no Google cookies found in Chrome profile: {profile}")

    deduped: list[tuple[str, bytes]] = []
    seen: set[bytes] = set()
    for label, secret in secrets:
        if secret in seen:
            continue
        seen.add(secret)
        deduped.append((label, secret))

    best: (
        tuple[tuple[int, int, int], str, int, dict[str, tuple[str, str]], int, int, set[tuple[str, str]]]
        | None
    ) = None
    for label, secret in deduped:
        for iterations in (1, 1003):
            key = derive_key(secret, iterations)
            score, values, ok, failed, present = _evaluate_rows(rows, lambda _prefix, k=key: k)
            if best is None or score > best[0]:
                best = (score, label, iterations, values, ok, failed, present)

    # On Linux, a single Chrome profile can mix legacy/no-keyring v10 cookies
    # ("peanuts", 1 iter) with keyring-backed v11 cookies (1 iter).
    if any(secret == b"peanuts" for _label, secret in deduped) and len(deduped) > 1:
        peanuts_key = derive_key(b"peanuts", 1)
        for label, secret in deduped:
            if secret == b"peanuts":
                continue
            keyring_key = derive_key(secret, 1)
            score, values, ok, failed, present = _evaluate_rows(
                rows,
                lambda prefix, pk=peanuts_key, kk=keyring_key: pk if prefix == b"v10" else kk,
            )
            if best is None or score > best[0]:
                best = (score, f"{label}+peanuts", 1, values, ok, failed, present)

    assert best is not None
    _score, label, iterations, values, ok, failed, present = best
    missing = sorted(REQUIRED_COOKIES - present)
    if missing:
        missing_text = ", ".join(f"{host}:{name}" for host, name in missing)
        raise RuntimeError(f"missing required cookies: {missing_text}")

    return {name: value for name, (_host, value) in values.items()}, label, iterations, ok, failed


def _write_backup(session_path: Path, raw_bytes: bytes) -> Path:
    base = f"{session_path.name}.bak-{time.strftime('%Y%m%d-%H%M%S')}"
    for idx in range(1, 101):
        name = base if idx == 1 else f"{base}-{idx}"
        candidate = session_path.with_name(name)
        try:
            fd = os.open(candidate, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        except FileExistsError:
            continue
        try:
            with os.fdopen(fd, "wb") as fh:
                fh.write(raw_bytes)
                fh.flush()
                os.fsync(fh.fileno())
            return candidate
        except Exception:
            candidate.unlink(missing_ok=True)
            raise
    raise RuntimeError(f"no free backup name for {session_path.with_name(base)}")


def update_session(session_path: Path, cookies: dict[str, str], backup: bool) -> Path | None:
    if not session_path.exists():
        raise FileNotFoundError(f"OpenMessage session not found: {session_path}")

    raw_bytes = session_path.read_bytes()
    data = json.loads(raw_bytes.decode("utf-8"))
    if not isinstance(data, dict):
        raise ValueError(f"invalid session JSON object in {session_path}")
    auth_data = data.get("auth_data")
    if auth_data is None:
        auth_data = {}
        data["auth_data"] = auth_data
    elif not isinstance(auth_data, dict):
        raise ValueError(f"invalid auth_data JSON object in {session_path}")
    auth_data["cookies"] = cookies

    backup_path = _write_backup(session_path, raw_bytes) if backup else None

    encoded = json.dumps(data, separators=(",", ":")) + "\n"
    tmp_path: Path | None = None
    try:
        with tempfile.NamedTemporaryFile(
            mode="w",
            encoding="utf-8",
            dir=session_path.parent,
            prefix=f".{session_path.name}.",
            suffix=".tmp",
            delete=False,
        ) as fh:
            tmp_path = Path(fh.name)
            os.chmod(tmp_path, 0o600)
            fh.write(encoded)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp_path, session_path)
        tmp_path = None
    finally:
        if tmp_path is not None:
            tmp_path.unlink(missing_ok=True)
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
