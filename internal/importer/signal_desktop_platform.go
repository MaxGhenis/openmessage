package importer

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Where Signal Desktop keeps its profile, SQLCipher addon and database key on
// Linux. The file builds everywhere, so its tests also run on a Mac.

var (
	signalDesktopGOOS = runtime.GOOS
	// signalDesktopKeyringTimeout bounds all keyring lookups together. It
	// leaves time to type the password a locked keyring asks for.
	signalDesktopKeyringTimeout = 30 * time.Second
)

// signalDesktopLinuxSupportDir finds the profile folder. With more than one it
// returns an error that lists them: only the person knows which history to add.
func signalDesktopLinuxSupportDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	roots := []string{filepath.Join(home, ".config")}
	for _, pkg := range []struct{ parent, prefix, config string }{
		{".var/app", "org.signal.", "config"},
		{"snap", "signal-desktop", "current/.config"},
	} {
		dirs, err := signalDesktopSubdirs(filepath.Join(home, pkg.parent), pkg.prefix)
		if err != nil {
			return "", err
		}
		for _, dir := range dirs {
			roots = append(roots, filepath.Join(dir, pkg.config))
		}
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		roots = append(roots, xdg)
	}
	var found []string
	seen := make(map[string]bool)
	var unreadable error
	for _, root := range roots {
		dirs, err := signalDesktopSubdirs(root, "Signal")
		if err != nil {
			return "", err
		}
		for _, dir := range dirs {
			_, err := os.Stat(filepath.Join(dir, "sql", "db.sqlite"))
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}
			if err != nil && unreadable == nil {
				unreadable = err
			}
			resolved, resErr := filepath.EvalSymlinks(dir)
			if resErr != nil {
				resolved = filepath.Clean(dir)
			}
			if !seen[resolved] {
				seen[resolved] = true
				found = append(found, dir)
			}
		}
	}
	if unreadable != nil {
		return "", fmt.Errorf("cannot check all Signal Desktop profiles (%s); give the one to import as the path: %w", strings.Join(found, ", "), unreadable)
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no Signal Desktop profile found under %s; give its folder as the path", strings.Join(roots, ", "))
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("found more than one Signal Desktop profile; give the one to import as the path: %s", strings.Join(found, ", "))
	}
}

func signalDesktopSubdirs(parent, prefix string) ([]string, error) {
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot check Signal Desktop profiles at %s; give the folder to import as the path: %w", parent, err)
	}
	entries, err := os.ReadDir(resolved)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return nil, fmt.Errorf("cannot check Signal Desktop profiles; give the folder to import as the path: %w", err)
	}
	var dirs []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) && (entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
			dirs = append(dirs, filepath.Join(resolved, entry.Name()))
		}
	}
	return dirs, nil
}

// signalDesktopLinuxAddonPath finds the SQLCipher addon in the deb, distro,
// Snap and Flatpak installs. OPENMESSAGES_SIGNAL_ADDON_PATH names any other,
// such as the one in an unpacked AppImage.
func signalDesktopLinuxAddonPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGES_SIGNAL_ADDON_PATH")); override != "" {
		return trustedSignalAddon(override, os.Getuid())
	}
	home, _ := os.UserHomeDir()
	return findSignalDesktopLinuxAddon("/", home, runtime.GOARCH)
}

func findSignalDesktopLinuxAddon(system, home, goarch string) (string, error) {
	arch := "linux-x64"
	if goarch == "arm64" {
		arch = "linux-arm64"
	}
	roots := []string{
		filepath.Join(system, "opt/Signal/resources"),
		filepath.Join(system, "opt/Signal Beta/resources"),
		filepath.Join(system, "usr/lib/signal-desktop/resources"),
		filepath.Join(system, "usr/lib64/signal-desktop/resources"),
		filepath.Join(system, "usr/share/signal-desktop/resources"),
		filepath.Join(system, "usr/local/lib/signal-desktop/resources"),
		filepath.Join(system, "snap/signal-desktop/current/opt/Signal/resources"),
		filepath.Join(system, "snap/signal-desktop/current/usr/lib/signal-desktop/resources"),
		filepath.Join(system, "var/lib/flatpak/app/org.signal.Signal/current/active/files/extra/Signal/resources"),
		filepath.Join(system, "var/lib/flatpak/app/org.signal.Signal/current/active/files/Signal/resources"),
		filepath.Join(system, "var/lib/flatpak/app/org.signal.SignalBeta/current/active/files/extra/Signal Beta/resources"),
		filepath.Join(system, "var/lib/flatpak/app/org.signal.SignalBeta/current/active/files/Signal Beta/resources"),
		filepath.Join(system, "usr/lib/signal-desktop"),
		filepath.Join(system, "usr/share/signal-desktop"),
	}
	if filepath.IsAbs(home) {
		roots = append(roots,
			filepath.Join(home, ".local/share/Signal/resources"),
			filepath.Join(home, ".local/share/flatpak/app/org.signal.Signal/current/active/files/extra/Signal/resources"),
			filepath.Join(home, ".local/share/flatpak/app/org.signal.Signal/current/active/files/Signal/resources"),
			filepath.Join(home, ".local/share/flatpak/app/org.signal.SignalBeta/current/active/files/extra/Signal Beta/resources"),
			filepath.Join(home, ".local/share/flatpak/app/org.signal.SignalBeta/current/active/files/Signal Beta/resources"))
	}
	var refused error
	for _, root := range roots {
		path, err := trustedSignalAddon(filepath.Join(root, "app.asar.unpacked", "node_modules", "@signalapp", "sqlcipher", "prebuilds", arch, "@signalapp+sqlcipher.node"), os.Getuid())
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			refused = err
		}
	}
	if refused != nil {
		return "", refused
	}
	return "", errors.New("Signal Desktop SQLCipher addon not found; set OPENMESSAGES_SIGNAL_ADDON_PATH to its @signalapp+sqlcipher.node file")
}

// trustedSignalAddon resolves path and refuses it if a user other than uid or
// root could replace the file or any folder above it, because node runs the
// addon as uid. A sticky folder such as /tmp may lie further up, but may not
// hold the addon itself.
func trustedSignalAddon(path string, uid int) (string, error) {
	return trustedSignalAddonWithOwner(path, uid, fileOwner)
}

func trustedSignalAddonWithOwner(path string, uid int, ownerFn func(os.FileInfo) (int, int, bool)) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return "", fmt.Errorf("Signal Desktop SQLCipher addon: %w", err)
	}
	var badParts []string
	allGroupWritableOnly := true
	for part := path; ; part = filepath.Dir(part) {
		info, err := os.Lstat(part)
		if err != nil {
			return "", fmt.Errorf("Signal Desktop SQLCipher addon: %w", err)
		}
		if part == path && !info.Mode().IsRegular() {
			return "", fmt.Errorf("Signal Desktop SQLCipher addon %s is not a regular file", path)
		}
		owner, group, ok := ownerFn(info)
		allowSticky := part != path && part != filepath.Dir(path)
		if !ok {
			badParts = append(badParts, part)
			allGroupWritableOnly = false
		} else if trusted, groupWritableOnly := signalAddonEntryTrusted(info.Mode(), owner, group, uid, allowSticky); !trusted {
			badParts = append(badParts, part)
			if !groupWritableOnly {
				allGroupWritableOnly = false
			}
		}
		if part == filepath.Dir(part) {
			break
		}
	}
	if len(badParts) > 0 {
		listed := strings.Join(badParts, ", ")
		if allGroupWritableOnly {
			quoted := make([]string, len(badParts))
			for i, p := range badParts {
				quoted[i] = shellSingleQuote(p)
			}
			return "", fmt.Errorf("won't load Signal Desktop's SQLCipher addon %s: other users can write to %s (run chmod g-w %s)", path, listed, strings.Join(quoted, " "))
		}
		return "", fmt.Errorf("won't load Signal Desktop's SQLCipher addon %s: other users can write to %s", path, listed)
	}
	return path, nil
}

// shellSingleQuote quotes a path for POSIX shells so $, backticks, spaces, and
// single quotes are passed literally to chmod.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// signalAddonEntryTrusted reports whether a single path component is safe from
// tampering by users other than owner or root, and whether a refusal can be
// resolved solely by removing group write permission.
func signalAddonEntryTrusted(mode os.FileMode, owner, group, uid int, allowSticky bool) (trusted, groupWritableOnly bool) {
	if owner != 0 && owner != uid {
		return false, false
	}
	groupWritable := mode.Perm()&0o020 != 0 && group != 0
	worldWritable := mode.Perm()&0o002 != 0
	sticky := allowSticky && mode&os.ModeSticky != 0
	if (worldWritable || groupWritable) && !sticky {
		return false, groupWritable && !worldWritable
	}
	return true, false
}

// signalDesktopLinuxSQLKey reads the database key from Signal's config.json:
// plain, or encrypted with a fixed password (v10) or one that Electron keeps
// in the desktop keyring (v11).
func signalDesktopLinuxSQLKey(rawConfig []byte) (string, error) {
	var cfg struct {
		Key                string `json:"key"`
		EncryptedKey       string `json:"encryptedKey"`
		SafeStorageBackend string `json:"safeStorageBackend"`
	}
	if err := json.Unmarshal(rawConfig, &cfg); err != nil {
		return "", fmt.Errorf("decode Signal config.json: %w", err)
	}
	// Signal also prefers the plain key when both are there and differ.
	if key := strings.TrimSpace(cfg.Key); key != "" {
		return key, nil
	}
	encryptedKey, err := hex.DecodeString(strings.TrimSpace(cfg.EncryptedKey))
	if err != nil {
		return "", fmt.Errorf("decode Signal encrypted key: %w", err)
	}
	switch {
	case bytes.HasPrefix(encryptedKey, []byte("v10")):
		return decryptSignalEncryptedKey(encryptedKey, []byte("peanuts"), 1)
	case bytes.HasPrefix(encryptedKey, []byte("v11")):
		// Allow room for at least 32 hex digits and PKCS#7 padding
		// before prompting to unlock a keyring.
		if n := len(encryptedKey) - 3; n <= 32 || n%aes.BlockSize != 0 {
			return "", errors.New("invalid Signal encrypted key payload")
		}
		return signalDesktopKeyringSQLKey(encryptedKey, cfg.SafeStorageBackend)
	default:
		return "", errors.New("Signal config.json has no key, or one encrypted in an unsupported format")
	}
}

func signalDesktopKeyringSQLKey(encryptedKey []byte, backend string) (string, error) {
	// Electron kept every app's secret under "Chromium" before it used the app's name.
	apps := []string{"Signal", "Signal Beta", "Chromium"}
	var lookups [][]string
	if !strings.HasPrefix(backend, "kwallet") {
		for _, app := range apps {
			// A migration can leave an obsolete entry first. Request all
			// records for this application and try each secret in turn.
			lookups = append(lookups, []string{"secret-tool", "search", "--all", "--unlock", "xdg:schema", "chrome_libsecret_os_crypt_password_v2", "application", app})
		}
	}
	if backend != "gnome_libsecret" {
		wallet := signalDesktopKWalletName()
		for _, app := range apps {
			lookups = append(lookups, []string{"kwallet-query", "--folder", app + " Keys", "--read-password", app + " Safe Storage", wallet})
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), signalDesktopKeyringTimeout)
	defer cancel()
	for _, lookup := range lookups {
		if ctx.Err() != nil {
			break
		}
		cmd := exec.CommandContext(ctx, lookup[0], lookup[1:]...)
		if lookup[0] == "secret-tool" {
			cmd.Env = append(os.Environ(), "LC_ALL=C")
		}
		cmd.WaitDelay = 500 * time.Millisecond // a child may keep the pipe open
		output, err := cmd.Output()
		if err != nil {
			continue
		}
		for line := range bytes.Lines(output) {
			secret := bytes.TrimRight(line, "\r\n")
			if lookup[0] == "secret-tool" {
				var ok bool
				if secret, ok = bytes.CutPrefix(secret, []byte("secret = ")); !ok {
					continue
				}
			}
			if len(secret) == 0 {
				continue
			}
			key, err := decryptSignalEncryptedKey(encryptedKey, secret, 1)
			// A wrong secret can leave valid padding by chance, but not a hex key.
			if _, notHex := hex.DecodeString(key); err == nil && notHex == nil && len(key) >= 32 {
				return key, nil
			}
		}
	}
	return "", errors.New("no password in the desktop keyring opens Signal's database key; unlock the keyring, and install secret-tool (libsecret) or kwallet-query (KDE) if it is missing")
}

// signalDesktopKWalletName returns the wallet KDE uses by default.
func signalDesktopKWalletName() string {
	config := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(config) {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return "kdewallet"
		}
		config = filepath.Join(home, ".config")
	}
	raw, _ := os.ReadFile(filepath.Join(config, "kwalletrc"))
	inWallet := false
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inWallet = strings.TrimSpace(line[1:len(line)-1]) == "Wallet"
			continue
		}
		if !inWallet {
			continue
		}
		if key, name, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "Default Wallet" && strings.TrimSpace(name) != "" {
			return strings.TrimSpace(name)
		}
	}
	return "kdewallet"
}
