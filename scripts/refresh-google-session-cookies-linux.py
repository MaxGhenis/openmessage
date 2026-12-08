#!/usr/bin/env python3
"""Refresh OpenMessage Google account cookies from a local Chromium-family profile on Linux.

Supports GNOME Keyring / libsecret (`secret-tool`), KDE KWallet
(`kwallet-query`), and Chromium's built-in v10 `"peanuts"` fallback (used on
XFCE, headless systems, containers, or when no keyring is unlocked), as well as
`OPENMESSAGE_CHROME_BROWSER` allowlist selection (`chrome`, `chromium`, `brave`,
`edge`, `vivaldi`). Updates only auth_data.cookies in OpenMessage's session.json
and never prints secrets or cookie values.
"""

from __future__ import annotations

import argparse
import configparser
import hashlib
import json
import os
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time
from dataclasses import dataclass
from pathlib import Path
from typing import Callable

try:
    from cryptography.hazmat.backends import default_backend
    from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

    _HAS_CRYPTOGRAPHY = True
except ImportError:  # pragma: no cover - exercised when python3-cryptography is absent
    _HAS_CRYPTOGRAPHY = False


CHROME_BROWSER_ENV = "OPENMESSAGE_CHROME_BROWSER"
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


@dataclass(frozen=True)
class BrowserSpec:
    id: str
    kwallet_folder: str
    kwallet_entry: str
    linux_profile_parts: tuple[str, ...]
    libsecret_apps: tuple[str, ...]


SUPPORTED_BROWSERS: dict[str, BrowserSpec] = {
    "chrome": BrowserSpec(
        id="chrome",
        kwallet_folder="Chrome Keys",
        kwallet_entry="Chrome Safe Storage",
        linux_profile_parts=(".config", "google-chrome", "Default"),
        libsecret_apps=("chrome",),
    ),
    "chromium": BrowserSpec(
        id="chromium",
        kwallet_folder="Chromium Keys",
        kwallet_entry="Chromium Safe Storage",
        linux_profile_parts=(".config", "chromium", "Default"),
        libsecret_apps=("chromium",),
    ),
    "brave": BrowserSpec(
        id="brave",
        kwallet_folder="Brave Keys",
        kwallet_entry="Brave Safe Storage",
        linux_profile_parts=(".config", "BraveSoftware", "Brave-Browser", "Default"),
        libsecret_apps=("brave",),
    ),
    "arc": BrowserSpec(
        id="arc",
        kwallet_folder="Arc Keys",
        kwallet_entry="Arc Safe Storage",
        linux_profile_parts=(),
        libsecret_apps=(),
    ),
    "edge": BrowserSpec(
        id="edge",
        kwallet_folder="Microsoft Edge Keys",
        kwallet_entry="Microsoft Edge Safe Storage",
        linux_profile_parts=(".config", "microsoft-edge", "Default"),
        libsecret_apps=("msedge", "microsoft-edge"),
    ),
    "vivaldi": BrowserSpec(
        id="vivaldi",
        kwallet_folder="Vivaldi Keys",
        kwallet_entry="Vivaldi Safe Storage",
        linux_profile_parts=(".config", "vivaldi", "Default"),
        libsecret_apps=("vivaldi", "chromium"),
    ),
}


def resolve_linux_browser(raw: str | None = None) -> tuple[BrowserSpec, bool]:
    if raw is None:
        raw = os.environ.get(CHROME_BROWSER_ENV, "")
    trimmed = raw.strip()
    explicit = trimmed != ""
    browser_id = trimmed.lower() if explicit else "chrome"
    spec = SUPPORTED_BROWSERS.get(browser_id)
    if spec is None:
        supported = ", ".join(sorted(SUPPORTED_BROWSERS))
        raise ValueError(f"unsupported {CHROME_BROWSER_ENV} {trimmed!r} (supported: {supported})")
    if explicit and not spec.linux_profile_parts:
        raise ValueError(f"browser {spec.id!r} is not supported on linux")
    return spec, explicit


# Standard AES S-Box (FIPS 197) for in-process pure-Python AES-128-CBC fallback
# when python3-cryptography is not installed, avoiding subprocess key exposure.
_AES_SBOX = (
    0x63, 0x7C, 0x77, 0x7B, 0xF2, 0x6B, 0x6F, 0xC5, 0x30, 0x01, 0x67, 0x2B, 0xFE, 0xD7, 0xAB, 0x76,
    0xCA, 0x82, 0xC9, 0x7D, 0xFA, 0x59, 0x47, 0xF0, 0xAD, 0xD4, 0xA2, 0xAF, 0x9C, 0xA4, 0x72, 0xC0,
    0xB7, 0xFD, 0x93, 0x26, 0x36, 0x3F, 0xF7, 0xCC, 0x34, 0xA5, 0xE5, 0xF1, 0x71, 0xD8, 0x31, 0x15,
    0x04, 0xC7, 0x23, 0xC3, 0x18, 0x96, 0x05, 0x9A, 0x07, 0x12, 0x80, 0xE2, 0xEB, 0x27, 0xB2, 0x75,
    0x09, 0x83, 0x2C, 0x1A, 0x1B, 0x6E, 0x5A, 0xA0, 0x52, 0x3B, 0xD6, 0xB3, 0x29, 0xE3, 0x2F, 0x84,
    0x53, 0xD1, 0x00, 0xED, 0x20, 0xFC, 0xB1, 0x5B, 0x6A, 0xCB, 0xBE, 0x39, 0x4A, 0x4C, 0x58, 0xCF,
    0xD0, 0xEF, 0xAA, 0xFB, 0x43, 0x4D, 0x33, 0x85, 0x45, 0xF9, 0x02, 0x7F, 0x50, 0x3C, 0x9F, 0xA8,
    0x51, 0xA3, 0x40, 0x8F, 0x92, 0x9D, 0x38, 0xF5, 0xBC, 0xB6, 0xDA, 0x21, 0x10, 0xFF, 0xF3, 0xD2,
    0xCD, 0x0C, 0x13, 0xEC, 0x5F, 0x97, 0x44, 0x17, 0xC4, 0xA7, 0x7E, 0x3D, 0x64, 0x5D, 0x19, 0x73,
    0x60, 0x81, 0x4F, 0xDC, 0x22, 0x2A, 0x90, 0x88, 0x46, 0xEE, 0xB8, 0x14, 0xDE, 0x5E, 0x0B, 0xDB,
    0xE0, 0x32, 0x3A, 0x0A, 0x49, 0x06, 0x24, 0x5C, 0xC2, 0xD3, 0xAC, 0x62, 0x91, 0x95, 0xE4, 0x79,
    0xE7, 0xC8, 0x37, 0x6D, 0x8D, 0xD5, 0x4E, 0xA9, 0x6C, 0x56, 0xF4, 0xEA, 0x65, 0x7A, 0xAE, 0x08,
    0xBA, 0x78, 0x25, 0x2E, 0x1C, 0xA6, 0xB4, 0xC6, 0xE8, 0xDD, 0x74, 0x1F, 0x4B, 0xBD, 0x8B, 0x8A,
    0x70, 0x3E, 0xB5, 0x66, 0x48, 0x03, 0xF6, 0x0E, 0x61, 0x35, 0x57, 0xB9, 0x86, 0xC1, 0x1D, 0x9E,
    0xE1, 0xF8, 0x98, 0x11, 0x69, 0xD9, 0x8E, 0x94, 0x9B, 0x1E, 0x87, 0xE9, 0xCE, 0x55, 0x28, 0xDF,
    0x8C, 0xA1, 0x89, 0x0D, 0xBF, 0xE6, 0x42, 0x68, 0x41, 0x99, 0x2D, 0x0F, 0xB0, 0x54, 0xBB, 0x16,
)
_AES_INV_SBOX = [0] * 256
for _idx, _val in enumerate(_AES_SBOX):
    _AES_INV_SBOX[_val] = _idx
_AES_INV_SBOX_T = tuple(_AES_INV_SBOX)
_AES_RCON = (0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80, 0x1B, 0x36)


def _gf_mul(a: int, b: int) -> int:
    res = 0
    for _ in range(8):
        if b & 1:
            res ^= a
        hi = a & 0x80
        a = (a << 1) & 0xFF
        if hi:
            a ^= 0x1B
        b >>= 1
    return res


_MUL9 = tuple(_gf_mul(i, 9) for i in range(256))
_MUL11 = tuple(_gf_mul(i, 11) for i in range(256))
_MUL13 = tuple(_gf_mul(i, 13) for i in range(256))
_MUL14 = tuple(_gf_mul(i, 14) for i in range(256))


def _expand_aes128_key(key: bytes) -> list[list[int]]:
    expanded = list(key)
    for rnd in range(10):
        t0, t1, t2, t3 = expanded[-4], expanded[-3], expanded[-2], expanded[-1]
        t0, t1, t2, t3 = (
            _AES_SBOX[t1] ^ _AES_RCON[rnd],
            _AES_SBOX[t2],
            _AES_SBOX[t3],
            _AES_SBOX[t0],
        )
        base = len(expanded) - 16
        expanded.extend(
            (
                expanded[base] ^ t0,
                expanded[base + 1] ^ t1,
                expanded[base + 2] ^ t2,
                expanded[base + 3] ^ t3,
            )
        )
        for _ in range(3):
            prev = len(expanded) - 4
            base = len(expanded) - 16
            expanded.extend(
                (
                    expanded[base] ^ expanded[prev],
                    expanded[base + 1] ^ expanded[prev + 1],
                    expanded[base + 2] ^ expanded[prev + 2],
                    expanded[base + 3] ^ expanded[prev + 3],
                )
            )
    return [expanded[i : i + 16] for i in range(0, 176, 16)]


def _aes128_decrypt_block(block: bytes, round_keys: list[list[int]]) -> list[int]:
    rk10 = round_keys[10]
    s = [block[i] ^ rk10[i] for i in range(16)]
    for rnd in range(9, 0, -1):
        # InvShiftRows + InvSubBytes
        s = [
            _AES_INV_SBOX_T[s[0]],
            _AES_INV_SBOX_T[s[13]],
            _AES_INV_SBOX_T[s[10]],
            _AES_INV_SBOX_T[s[7]],
            _AES_INV_SBOX_T[s[4]],
            _AES_INV_SBOX_T[s[1]],
            _AES_INV_SBOX_T[s[14]],
            _AES_INV_SBOX_T[s[11]],
            _AES_INV_SBOX_T[s[8]],
            _AES_INV_SBOX_T[s[5]],
            _AES_INV_SBOX_T[s[2]],
            _AES_INV_SBOX_T[s[15]],
            _AES_INV_SBOX_T[s[12]],
            _AES_INV_SBOX_T[s[9]],
            _AES_INV_SBOX_T[s[6]],
            _AES_INV_SBOX_T[s[3]],
        ]
        rk = round_keys[rnd]
        for i in range(16):
            s[i] ^= rk[i]
        # InvMixColumns
        for col in range(0, 16, 4):
            a0, a1, a2, a3 = s[col], s[col + 1], s[col + 2], s[col + 3]
            s[col] = _MUL14[a0] ^ _MUL11[a1] ^ _MUL13[a2] ^ _MUL9[a3]
            s[col + 1] = _MUL9[a0] ^ _MUL14[a1] ^ _MUL11[a2] ^ _MUL13[a3]
            s[col + 2] = _MUL13[a0] ^ _MUL9[a1] ^ _MUL14[a2] ^ _MUL11[a3]
            s[col + 3] = _MUL11[a0] ^ _MUL13[a1] ^ _MUL9[a2] ^ _MUL14[a3]

    s = [
        _AES_INV_SBOX_T[s[0]],
        _AES_INV_SBOX_T[s[13]],
        _AES_INV_SBOX_T[s[10]],
        _AES_INV_SBOX_T[s[7]],
        _AES_INV_SBOX_T[s[4]],
        _AES_INV_SBOX_T[s[1]],
        _AES_INV_SBOX_T[s[14]],
        _AES_INV_SBOX_T[s[11]],
        _AES_INV_SBOX_T[s[8]],
        _AES_INV_SBOX_T[s[5]],
        _AES_INV_SBOX_T[s[2]],
        _AES_INV_SBOX_T[s[15]],
        _AES_INV_SBOX_T[s[12]],
        _AES_INV_SBOX_T[s[9]],
        _AES_INV_SBOX_T[s[6]],
        _AES_INV_SBOX_T[s[3]],
    ]
    rk0 = round_keys[0]
    return [s[i] ^ rk0[i] for i in range(16)]


def _aes128_cbc_decrypt_pure(ciphertext: bytes, key: bytes, iv: bytes = b" " * 16) -> bytes:
    if len(key) != 16:
        raise ValueError("AES-128 key must be 16 bytes")
    if len(iv) != 16:
        raise ValueError("AES-CBC IV must be 16 bytes")
    if not ciphertext or len(ciphertext) % 16 != 0:
        raise ValueError("invalid ciphertext block length")
    round_keys = _expand_aes128_key(key)
    out = bytearray()
    prev = iv
    for off in range(0, len(ciphertext), 16):
        blk = ciphertext[off : off + 16]
        dec = _aes128_decrypt_block(blk, round_keys)
        out.extend(dec[i] ^ prev[i] for i in range(16))
        prev = blk
    return bytes(out)


def _xdg_config_dir(home: Path | None = None) -> Path:
    base = home if home is not None else Path.home()
    xdg_config = os.environ.get("XDG_CONFIG_HOME", "").strip()
    return Path(xdg_config) if xdg_config and Path(xdg_config).is_absolute() else (base / ".config")


def _user_data_dir_from_parts(home: Path, config_dir: Path, parts: tuple[str, ...]) -> Path | None:
    if len(parts) < 2:
        return None
    if parts[0] == ".config":
        return config_dir.joinpath(*parts[1:-1])
    return home.joinpath(*parts[:-1])


def linux_browser_user_data_dirs(home: Path | None = None) -> list[Path]:
    spec, explicit = resolve_linux_browser()
    base = home if home is not None else Path.home()
    config_dir = _xdg_config_dir(base)

    if explicit:
        dirs: list[Path] = []
        primary = _user_data_dir_from_parts(base, config_dir, spec.linux_profile_parts)
        if primary is not None:
            dirs.append(primary)
        if spec.id == "chrome":
            dirs.extend(
                [
                    config_dir / "google-chrome-beta",
                    config_dir / "google-chrome-unstable",
                    base / ".var" / "app" / "com.google.Chrome" / "config" / "google-chrome",
                ]
            )
        elif spec.id == "chromium":
            dirs.extend(
                [
                    base / "snap" / "chromium" / "common" / "chromium",
                    base / ".var" / "app" / "org.chromium.Chromium" / "config" / "chromium",
                ]
            )
        return dirs

    return [
        config_dir / "google-chrome",
        config_dir / "chromium",
        config_dir / "google-chrome-beta",
        config_dir / "google-chrome-unstable",
        base / "snap" / "chromium" / "common" / "chromium",
        base / ".var" / "app" / "com.google.Chrome" / "config" / "google-chrome",
        base / ".var" / "app" / "org.chromium.Chromium" / "config" / "chromium",
    ]


def _is_real_dir(path: Path) -> bool:
    try:
        st = os.lstat(path)
    except OSError:
        return False
    return stat.S_ISDIR(st.st_mode)


def default_chrome_profile(home: Path | None = None) -> Path:
    bases = linux_browser_user_data_dirs(home)
    for base in bases:
        if not _is_real_dir(base):
            continue
        candidate = base / "Default"
        if _is_real_dir(candidate) and find_cookie_db(candidate) is not None:
            return candidate
    for base in bases:
        if not _is_real_dir(base):
            continue
        for candidate in sorted(base.glob("Profile *")):
            if _is_real_dir(candidate) and find_cookie_db(candidate) is not None:
                return candidate
    for base in bases:
        if _is_real_dir(base):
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
        try:
            default_profile = str(default_chrome_profile(home))
        except ValueError:
            default_profile = ""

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
        default=None,
        help="KWallet wallet name (default resolves KDE's configured network wallet)",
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


def _open_regular_rel_fd(profile_fd: int, rel: Path) -> int:
    dir_flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    file_flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    parts = rel.parts
    if not parts or len(parts) > 2:
        raise ValueError(f"invalid relative cookie path: {rel}")
    parent_fd = profile_fd
    opened_subdir = False
    if len(parts) == 2:
        parent_fd = os.open(parts[0], dir_flags, dir_fd=profile_fd)
        opened_subdir = True
    try:
        fd = os.open(parts[-1], file_flags, dir_fd=parent_fd)
    finally:
        if opened_subdir:
            os.close(parent_fd)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise ValueError(f"cookie path is not a regular file: {rel}")
    except Exception:
        os.close(fd)
        raise
    return fd


def find_cookie_db_rel(profile: Path) -> Path | None:
    try:
        profile_fd = os.open(profile, os.O_RDONLY | os.O_DIRECTORY)
    except OSError:
        return None
    try:
        for rel in (Path("Network/Cookies"), Path("Cookies")):
            try:
                fd = _open_regular_rel_fd(profile_fd, rel)
            except (OSError, ValueError):
                continue
            os.close(fd)
            return rel
        return None
    finally:
        os.close(profile_fd)


def find_cookie_db(profile: Path) -> Path | None:
    rel = find_cookie_db_rel(profile)
    return (profile / rel) if rel is not None else None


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


def read_kwalletrc_default_wallet(home: Path | None = None) -> str | None:
    rc_path = _xdg_config_dir(home) / "kwalletrc"
    if not rc_path.is_file():
        return None
    parser = configparser.ConfigParser(interpolation=None)
    parser.optionxform = str  # preserve case for "Default Wallet"
    try:
        parser.read(rc_path, encoding="utf-8")
    except (OSError, configparser.Error):
        return None
    val = parser.get("Wallet", "Default Wallet", fallback="").strip()
    return val or None


def _parse_dbus_wallet_output(raw: bytes) -> str | None:
    text = raw.decode("utf-8", errors="ignore").strip()
    if not text:
        return None
    if text.startswith("(") and text.endswith(")"):
        inner = text[1:-1].strip().rstrip(",").strip()
        if len(inner) >= 2 and inner[0] == inner[-1] and inner[0] in ("'", '"'):
            val = inner[1:-1].strip()
            return val or None
        return None
    if "\n" in text or "\r" in text:
        return None
    return text


def resolve_kwallet_name(explicit_wallet: str | None = None, home: Path | None = None) -> str:
    cli_or_env = (explicit_wallet or "").strip() or os.environ.get("OPENMESSAGE_KWALLET", "").strip()
    if cli_or_env:
        return cli_or_env

    if rc_wallet := read_kwalletrc_default_wallet(home):
        return rc_wallet

    import shutil

    if shutil.which("gdbus"):
        for dest, obj in (
            ("org.kde.kwalletd6", "/modules/kwalletd6"),
            ("org.kde.kwalletd5", "/modules/kwalletd5"),
        ):
            out = _run_secret_lookup(
                [
                    "gdbus",
                    "call",
                    "--session",
                    "--dest",
                    dest,
                    "--object-path",
                    obj,
                    "--method",
                    "org.kde.KWallet.networkWallet",
                ]
            )
            if out and (parsed := _parse_dbus_wallet_output(out)):
                return parsed

    for qdbus_bin in ("qdbus6", "qdbus"):
        if not shutil.which(qdbus_bin):
            continue
        for dest, obj in (
            ("org.kde.kwalletd6", "/modules/kwalletd6"),
            ("org.kde.kwalletd5", "/modules/kwalletd5"),
        ):
            out = _run_secret_lookup([qdbus_bin, dest, obj, "org.kde.KWallet.networkWallet"])
            if out and (parsed := _parse_dbus_wallet_output(out)):
                return parsed

    return "kdewallet"


def kwallet_targets(args: argparse.Namespace) -> list[tuple[str, str]]:
    spec, explicit = resolve_linux_browser()
    folder = (args.wallet_folder or "").strip() or os.environ.get("OPENMESSAGE_KWALLET_FOLDER", "").strip()
    entry = (args.wallet_entry or "").strip() or os.environ.get("OPENMESSAGE_KWALLET_ENTRY", "").strip()
    if folder or entry:
        return [(folder or "Chrome Keys", entry or "Chrome Safe Storage")]
    if explicit:
        return [(spec.kwallet_folder, spec.kwallet_entry)]
    return [
        ("Chrome Keys", "Chrome Safe Storage"),
        ("Chromium Keys", "Chromium Safe Storage"),
    ]


def candidate_secrets(args: argparse.Namespace) -> list[tuple[str, bytes]]:
    import shutil

    spec, explicit = resolve_linux_browser()
    apps = spec.libsecret_apps if explicit else ("chrome", "chromium")

    candidates: list[tuple[str, bytes]] = []
    if shutil.which("secret-tool"):
        for app in apps:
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
        wallet = resolve_kwallet_name(args.wallet)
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
    return _aes128_cbc_decrypt_pure(ciphertext, key)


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


def _rel_file_stamp(profile_fd: int, rel: Path) -> tuple[bool, int, int]:
    parts = rel.parts
    if not parts or len(parts) > 2:
        return (False, 0, 0)
    parent_fd = profile_fd
    opened_subdir = False
    try:
        if len(parts) == 2:
            parent_fd = os.open(parts[0], os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=profile_fd)
            opened_subdir = True
        st = os.stat(parts[-1], dir_fd=parent_fd, follow_symlinks=False)
    except OSError:
        return (False, 0, 0)
    finally:
        if opened_subdir:
            os.close(parent_fd)
    if not stat.S_ISREG(st.st_mode):
        return (False, 0, 0)
    return (True, st.st_size, st.st_mtime_ns)


def _copy_regular_rel(profile_fd: int, rel: Path, dst: Path) -> None:
    src_fd = _open_regular_rel_fd(profile_fd, rel)
    try:
        dst_fd = os.open(dst, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        try:
            with os.fdopen(src_fd, "rb", closefd=False) as src_fh, os.fdopen(dst_fd, "wb") as dst_fh:
                while chunk := src_fh.read(65536):
                    dst_fh.write(chunk)
        except Exception:
            dst.unlink(missing_ok=True)
            raise
    finally:
        os.close(src_fd)


def snapshot_cookie_db(profile: Path) -> tuple[Path, tempfile.TemporaryDirectory]:
    """Copy the cookie DB (+WAL/SHM/journal) safely relative to profile without
    following escaping symlinks or blocking on FIFOs."""
    try:
        profile_fd = os.open(profile, os.O_RDONLY | os.O_DIRECTORY)
    except OSError as exc:
        raise FileNotFoundError(f"Chrome cookie DB directory unavailable: {profile}") from exc

    try:
        rel: Path | None = None
        for candidate_rel in (Path("Network/Cookies"), Path("Cookies")):
            try:
                fd = _open_regular_rel_fd(profile_fd, candidate_rel)
            except FileNotFoundError:
                continue
            except (OSError, ValueError) as exc:
                raise RuntimeError(f"invalid Chrome cookie DB under {profile}: {exc}") from exc
            os.close(fd)
            rel = candidate_rel
            break

        if rel is None:
            raise FileNotFoundError(f"Chrome cookie DB not found under: {profile}")

        wal_rel = Path(str(rel) + "-wal")
        for _ in range(3):
            before_db = _rel_file_stamp(profile_fd, rel)
            before_wal = _rel_file_stamp(profile_fd, wal_rel)

            tmpdir = tempfile.TemporaryDirectory(prefix="om-cookie-refresh-")
            try:
                dst = Path(tmpdir.name) / "Cookies"
                _copy_regular_rel(profile_fd, rel, dst)
                for suffix in ("-wal", "-shm", "-journal"):
                    side_rel = Path(str(rel) + suffix)
                    side_dst = Path(str(dst) + suffix)
                    try:
                        _copy_regular_rel(profile_fd, side_rel, side_dst)
                    except FileNotFoundError:
                        continue
            except Exception:
                tmpdir.cleanup()
                raise

            if _rel_file_stamp(profile_fd, rel) == before_db and _rel_file_stamp(profile_fd, wal_rel) == before_wal:
                return dst, tmpdir
            tmpdir.cleanup()

        raise RuntimeError(f"Chrome cookie DB changed repeatedly during snapshot: {profile}")
    finally:
        os.close(profile_fd)


def read_cookie_rows(profile: Path) -> list[tuple[str, str, bytes, str]]:
    cookie_db, tmpdir = snapshot_cookie_db(profile)
    try:
        conn: sqlite3.Connection | None = None
        try:
            conn = sqlite3.connect(str(cookie_db))
            conn.text_factory = bytes
            raw_rows = conn.execute(
                """
                select coalesce(host_key, ''), coalesce(name, ''), encrypted_value, coalesce(value, '')
                from cookies
                where host_key in ('.google.com','messages.google.com','accounts.google.com')
                   or host_key like '%.google.com'
                order by host_key, name
                """
            ).fetchall()
        except sqlite3.Error as exc:
            # Never propagate raw SQLite error strings, which can include raw cookie column text.
            raise RuntimeError(f"failed to read Chrome cookie database ({type(exc).__name__})") from None
        finally:
            if conn is not None:
                try:
                    conn.close()
                except sqlite3.Error:
                    pass
    finally:
        tmpdir.cleanup()

    rows: list[tuple[str, str, bytes, str]] = []
    for host_raw, name_raw, encrypted_raw, plain_raw in raw_rows:
        try:
            host = host_raw.decode("utf-8") if isinstance(host_raw, (bytes, bytearray)) else str(host_raw)
            name = name_raw.decode("utf-8") if isinstance(name_raw, (bytes, bytearray)) else str(name_raw)
        except UnicodeDecodeError:
            continue
        plain_value = ""
        if plain_raw:
            try:
                plain_value = plain_raw.decode("utf-8") if isinstance(plain_raw, (bytes, bytearray)) else str(plain_raw)
            except UnicodeDecodeError:
                plain_value = ""
        encrypted_bytes = bytes(encrypted_raw) if encrypted_raw else b""
        rows.append((host, name, encrypted_bytes, plain_value))
    return rows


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
    try:
        resolve_linux_browser()
        args = parse_args(argv)
        if not args.profile:
            raise FileNotFoundError("no Chrome/Chromium profile directory found")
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
