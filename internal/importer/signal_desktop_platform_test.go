//go:build unix

package importer

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/pbkdf2"

	"github.com/maxghenis/openmessage/internal/db"
)

// linuxSignalHome makes the importer act as on Linux, with an empty home.
func linuxSignalHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	original := signalDesktopGOOS
	t.Cleanup(func() { signalDesktopGOOS = original })
	signalDesktopGOOS = "linux"
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", "")
	return home
}

func resolvedLinuxSignalHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(linuxSignalHome(t))
	if err != nil {
		t.Fatal(err)
	}
	// Keep profile discovery and the expected paths on the same spelling.
	t.Setenv("HOME", home)
	return home
}

func writeSignalTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestSignalDesktopLinuxFindsProfile(t *testing.T) {
	// The helper stands in for node and writes down which database it got.
	run := func(t *testing.T) (opened string, err error) {
		out := filepath.Join(t.TempDir(), "opened")
		importer, store := newSignalDesktopHelperRun(t, `printf '%s' "$1" > '`+out+"'\nprintf '{}'\n")
		importer.SupportDir = ""
		_, err = importer.ImportFromDB(store)
		got, _ := os.ReadFile(out)
		return string(got), err
	}

	for _, profile := range []string{
		"xdg/Signal",
		".config/Signal",
		".config/Signal Beta",
		".config/Signal AppImage",
		".var/app/org.signal.Signal/config/Signal",
		".var/app/org.signal.SignalBeta/config/Signal Beta",
		"snap/signal-desktop/current/.config/Signal",
		"snap/signal-desktop_work/current/.config/Signal",
	} {
		t.Run(profile, func(t *testing.T) {
			home := resolvedLinuxSignalHome(t)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
			want := filepath.Join(home, profile, "sql", "db.sqlite")
			writeSignalTestFile(t, want, "stub", 0o600)
			if got, err := run(t); err != nil || got != want {
				t.Fatalf("import opened %q, %v; want %q", got, err, want)
			}
		})
	}

	for _, second := range []string{".config/Signal Work", "snap/signal-desktop_work/current/.config/Signal", ".var/app/org.signal.Signal/config/Signal"} {
		t.Run("personal and "+second, func(t *testing.T) {
			home := resolvedLinuxSignalHome(t)
			personal, work := filepath.Join(home, ".config/Signal"), filepath.Join(home, second)
			for _, dir := range []string{personal, work} {
				writeSignalTestFile(t, filepath.Join(dir, "sql", "db.sqlite"), "stub", 0o600)
			}
			// An unreadable second profile still counts.
			if strings.HasPrefix(second, ".var/") {
				if err := os.Chmod(work, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(work, 0o700) })
			}
			if got, err := run(t); got != "" || err == nil || !strings.Contains(err.Error(), personal) || !strings.Contains(err.Error(), work) {
				t.Fatalf("import opened %q, %v, want a choice between personal and work profiles", got, err)
			}
		})
	}

	for _, broken := range []string{"xdg/Signal/sql/db.sqlite", "snap"} {
		t.Run("unavailable "+broken, func(t *testing.T) {
			home := resolvedLinuxSignalHome(t)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
			writeSignalTestFile(t, filepath.Join(home, ".var/app/org.signal.Signal/config/Signal/sql/db.sqlite"), "old", 0o600)
			// A symlink loop fails even for root and is distinct from a missing file.
			path := filepath.Join(home, broken)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path, path); err != nil {
				t.Fatal(err)
			}
			if got, err := run(t); got != "" || err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "as the path") {
				t.Fatalf("import opened %q, %v, want discovery failure asking for an explicit path", got, err)
			}
		})
	}

	t.Run("deduplicates symlinked XDG_CONFIG_HOME", func(t *testing.T) {
		home := resolvedLinuxSignalHome(t)
		want := filepath.Join(home, ".config/Signal/sql/db.sqlite")
		writeSignalTestFile(t, want, "stub", 0o600)
		xdgLink := filepath.Join(home, "xdg-link")
		if err := os.Symlink(filepath.Join(home, ".config"), xdgLink); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", xdgLink)
		if got, err := run(t); err != nil || got != want {
			t.Fatalf("import opened %q, %v; want %q", got, err, want)
		}
	})

	t.Run("cleans XDG_CONFIG_HOME lexically with dot-dot after symlink", func(t *testing.T) {
		home := resolvedLinuxSignalHome(t)
		archive := filepath.Join(home, "archive")
		if err := os.MkdirAll(filepath.Join(archive, "work"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(archive, "work"), filepath.Join(home, "link")); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(home, "cfg/Signal/sql/db.sqlite")
		writeSignalTestFile(t, want, "stub", 0o600)
		// Path cleaning is lexical, so a profile under the symlink target's parent
		// is not chosen over the lexically cleaned path that os.ReadDir lists.
		writeSignalTestFile(t, filepath.Join(archive, "cfg/Signal/sql/db.sqlite"), "decoy", 0o600)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "link")+"/../cfg")
		if got, err := run(t); err != nil || got != want {
			t.Fatalf("import opened %q, %v; want %q", got, err, want)
		}
	})

	t.Run("keeps snap current symlink across revision refresh", func(t *testing.T) {
		home := resolvedLinuxSignalHome(t)
		snapDir := filepath.Join(home, "snap/signal-desktop")
		rev42 := filepath.Join(snapDir, "42/.config/Signal")
		writeSignalTestFile(t, filepath.Join(rev42, "sql/db.sqlite"), "stub", 0o600)
		writeSignalTestFile(t, filepath.Join(rev42, "attachments.noindex/ab/photo.png"), "png-v1", 0o600)
		current := filepath.Join(snapDir, "current")
		if err := os.Symlink("42", current); err != nil {
			t.Fatal(err)
		}

		exportJSON, err := json.Marshal(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID:              "ann",
				Type:            "private",
				ProfileFullName: "Ann",
				E164:            "+15551230001",
			}},
			Messages: []signalDesktopMessageRow{{
				ID:             "1",
				ConversationID: "ann",
				Type:           "incoming",
				SentAt:         1000,
				ContentType:    "image/png",
				AttachmentPath: "ab/photo.png",
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(t.TempDir(), "opened")
		importer, store := newSignalDesktopHelperRun(t,
			fmt.Sprintf("printf '%%s' \"$1\" > '%s'\nprintf '%%s' '%s'\n", out, string(exportJSON)))
		importer.SupportDir = ""
		if _, err := importer.ImportFromDB(store); err != nil {
			t.Fatal(err)
		}

		wantDB := filepath.Join(current, ".config/Signal/sql/db.sqlite")
		if opened, _ := os.ReadFile(out); string(opened) != wantDB {
			t.Fatalf("import opened %q, want %q", opened, wantDB)
		}
		msgs, err := store.GetMessagesByConversation("signal:+15551230001", 10)
		if err != nil || len(msgs) != 1 || !strings.HasPrefix(msgs[0].MediaID, signalAttachmentPrefix) {
			t.Fatalf("stored messages = %+v, %v; want 1 message with %s MediaID", msgs, err, signalAttachmentPrefix)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(msgs[0].MediaID, signalAttachmentPrefix))
		if err != nil {
			t.Fatalf("decode MediaID %q: %v", msgs[0].MediaID, err)
		}
		wantAttachment := filepath.Join(current, ".config/Signal/attachments.noindex/ab/photo.png")
		if string(decoded) != wantAttachment {
			t.Fatalf("decoded MediaID path = %q, want %q", decoded, wantAttachment)
		}

		// Simulate Snap refreshing to revision 43 and removing revision 42.
		rev43 := filepath.Join(snapDir, "43/.config/Signal")
		writeSignalTestFile(t, filepath.Join(rev43, "sql/db.sqlite"), "stub", 0o600)
		writeSignalTestFile(t, filepath.Join(rev43, "attachments.noindex/ab/photo.png"), "png-v2", 0o600)
		if err := os.Remove(current); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("43", current); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(snapDir, "42")); err != nil {
			t.Fatal(err)
		}

		if got, err := os.ReadFile(string(decoded)); err != nil || string(got) != "png-v2" {
			t.Fatalf("reading stored MediaID path %q after snap refresh = %q, %v; want %q", decoded, got, err, "png-v2")
		}
	})

	t.Run("continues past a regular file at snap or XDG_CONFIG_HOME", func(t *testing.T) {
		home := resolvedLinuxSignalHome(t)
		writeSignalTestFile(t, filepath.Join(home, "snap"), "not a directory", 0o600)
		writeSignalTestFile(t, filepath.Join(home, "file"), "not a directory", 0o600)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "file", "cfg"))
		want := filepath.Join(home, ".config/Signal/sql/db.sqlite")
		writeSignalTestFile(t, want, "stub", 0o600)
		if got, err := run(t); err != nil || got != want {
			t.Fatalf("import opened %q, %v; want %q", got, err, want)
		}
	})
}

func TestSignalDesktopLinuxAddonPath(t *testing.T) {
	prebuild := filepath.Join("app.asar.unpacked", "node_modules", "@signalapp", "sqlcipher", "prebuilds")

	for _, layout := range []string{
		"opt/Signal/resources",
		"opt/Signal Beta/resources",
		"usr/lib/signal-desktop/resources",
		"usr/lib64/signal-desktop/resources",
		"usr/share/signal-desktop/resources",
		"usr/local/lib/signal-desktop/resources",
		"usr/lib/signal-desktop",
		"usr/share/signal-desktop",
		"snap/signal-desktop/current/opt/Signal/resources",
		"snap/signal-desktop/current/usr/lib/signal-desktop/resources",
		"var/lib/flatpak/app/org.signal.Signal/current/active/files/extra/Signal/resources",
		"var/lib/flatpak/app/org.signal.Signal/current/active/files/Signal/resources",
		"home/.local/share/Signal/resources",
		"home/.local/share/flatpak/app/org.signal.Signal/current/active/files/extra/Signal/resources",
		"home/.local/share/flatpak/app/org.signal.Signal/current/active/files/Signal/resources",
	} {
		t.Run(layout, func(t *testing.T) {
			root := resolvedLinuxSignalHome(t)
			addon := func(arch string) string {
				return filepath.Join(root, layout, prebuild, arch, "@signalapp+sqlcipher.node")
			}
			for _, arch := range []string{"linux-x64", "linux-arm64"} {
				writeSignalTestFile(t, addon(arch), "addon", 0o600)
			}
			for goarch, arch := range map[string]string{"amd64": "linux-x64", "arm64": "linux-arm64"} {
				got, err := findSignalDesktopLinuxAddon(root, filepath.Join(root, "home"), goarch)
				if err != nil || got != addon(arch) {
					t.Fatalf("addon for %s = %q, %v, want %q", goarch, got, err, addon(arch))
				}
			}
		})
	}

	t.Run("makes a relative override absolute", func(t *testing.T) {
		// node would look a bare name up in /tmp/node_modules, next to the helper.
		home := resolvedLinuxSignalHome(t)
		writeSignalTestFile(t, filepath.Join(home, "addon.node"), "addon", 0o600)
		t.Chdir(home)
		t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", "addon.node")
		got, err := signalDesktopAddonPath()
		if err != nil || !filepath.IsAbs(got) || filepath.Base(got) != "addon.node" {
			t.Fatalf("signalDesktopAddonPath() = %q, %v; want an absolute path", got, err)
		}
	})

	for name, loosen := range map[string]struct {
		paths []string
		mode  os.FileMode
	}{
		"file":                   {[]string{"a/b/addon.node"}, 0o666},
		"folder":                 {[]string{"a/b"}, 0o777},
		"sticky folder":          {[]string{"a/b"}, 0o777 | os.ModeSticky},
		"folder above":           {[]string{"a"}, 0o777},
		"multiple folders above": {[]string{"a/b", "a"}, 0o777},
	} {
		t.Run("refuses when others can write to the "+name, func(t *testing.T) {
			home := resolvedLinuxSignalHome(t)
			addon := filepath.Join(home, "a", "b", "addon.node")
			writeSignalTestFile(t, addon, "addon", 0o600)
			link := filepath.Join(home, "link.node")
			if err := os.Symlink(addon, link); err != nil {
				t.Fatal(err)
			}
			t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", link)
			if _, err := signalDesktopAddonPath(); err != nil {
				t.Fatalf("private addon refused: %v", err)
			}
			for _, rel := range loosen.paths {
				target := filepath.Join(home, rel)
				if err := os.Chmod(target, loosen.mode); err != nil {
					t.Fatal(err)
				}
			}
			got, err := signalDesktopAddonPath()
			if err == nil {
				t.Fatalf("signalDesktopAddonPath() = %q, want a refusal", got)
			}
			_, listed, ok := strings.Cut(err.Error(), ": other users can write to ")
			if !ok {
				t.Fatalf("signalDesktopAddonPath() error = %q, want writable-path list", err.Error())
			}
			listed, _, _ = strings.Cut(listed, " (run chmod ")
			listedParts := strings.Split(listed, ", ")
			for _, rel := range loosen.paths {
				target := filepath.Join(home, rel)
				if !slices.Contains(listedParts, target) {
					t.Fatalf("signalDesktopAddonPath() listed %v, want it to include %q", listedParts, target)
				}
			}
		})
	}

	t.Run("lists all group-writable folders in one shell-safe chmod command", func(t *testing.T) {
		home := resolvedLinuxSignalHome(t)
		addon := filepath.Join(home, "Signal$Beta", "O'Reilly", "addon.node")
		writeSignalTestFile(t, addon, "addon", 0o600)
		dirA := filepath.Join(home, "Signal$Beta")
		dirB := filepath.Join(dirA, "O'Reilly")
		for _, dir := range []string{dirA, dirB} {
			if err := os.Chmod(dir, 0o775); err != nil {
				t.Fatal(err)
			}
		}
		const uid = 1000
		got, err := trustedSignalAddonWithOwner(addon, uid, func(os.FileInfo) (int, bool) {
			return uid, true
		})
		if err == nil {
			t.Fatalf("trustedSignalAddonWithOwner() = %q, want a refusal", got)
		}
		if !strings.Contains(home, "'") {
			wantCmd := "run chmod g-w '" + filepath.Join(dirA, `O'\''Reilly`) + "' '" + dirA + "'"
			if !strings.Contains(err.Error(), wantCmd) {
				t.Fatalf("error = %q, want %q", err.Error(), wantCmd)
			}
		} else {
			wantCmd := "run chmod g-w " + shellSingleQuote(dirB) + " " + shellSingleQuote(dirA)
			if !strings.Contains(err.Error(), wantCmd) {
				t.Fatalf("error = %q, want %q", err.Error(), wantCmd)
			}
		}
		if strings.Contains(err.Error(), `"`+dirA+`"`) || strings.Contains(err.Error(), `"`+dirB+`"`) {
			t.Fatalf("error = %q, must not double-quote paths containing $", err.Error())
		}
		if !strings.Contains(err.Error(), `O'\''Reilly`) || !strings.Contains(err.Error(), `'`) {
			t.Fatalf("error = %q, want single-quoted shell escape for apostrophe", err.Error())
		}
	})

	t.Run("shellSingleQuote preserves dollar signs and escapes apostrophes literally", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"/d/Signal$Beta", `'/d/Signal$Beta'`},
			{"/d/O'Reilly", `'/d/O'\''Reilly'`},
			{"/d/Signal Beta", `'/d/Signal Beta'`},
			{"/d/a`b", `'/d/a` + "`" + `b'`},
			{"/plain", `'/plain'`},
		}
		for _, tc := range cases {
			if got := shellSingleQuote(tc.in); got != tc.want {
				t.Errorf("shellSingleQuote(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("allows sticky folder above", func(t *testing.T) {
		home := resolvedLinuxSignalHome(t)
		addon := filepath.Join(home, "a", "b", "addon.node")
		writeSignalTestFile(t, addon, "addon", 0o600)
		if err := os.Chmod(filepath.Join(home, "a"), 0o777|os.ModeSticky); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", addon)
		if got, err := signalDesktopAddonPath(); err != nil || got != addon {
			t.Fatalf("signalDesktopAddonPath() = %q, %v; want %q", got, err, addon)
		}
	})

	t.Run("refuses a directory target", func(t *testing.T) {
		home := resolvedLinuxSignalHome(t)
		dir := filepath.Join(home, "addon-dir")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", dir)
		if got, err := signalDesktopAddonPath(); err == nil {
			t.Fatalf("signalDesktopAddonPath() = %q for a directory, want a refusal", got)
		}
	})
}

// The attachment folder is trusted wherever it lives, including through a
// link out of the profile; references must stay inside it.
func TestSignalDesktopLocalMediaIDStaysInAttachmentFolder(t *testing.T) {
	profile := t.TempDir()
	attachmentDir := filepath.Join(profile, "attachments.noindex")
	valid := filepath.Join(attachmentDir, "ab", "photo.png")
	outside := filepath.Join(profile, "fixture.txt")
	writeSignalTestFile(t, valid, "photo", 0o600)
	writeSignalTestFile(t, outside, "fixture", 0o600)
	if err := os.Symlink(outside, filepath.Join(attachmentDir, "outside")); err != nil {
		t.Fatal(err)
	}
	// album is a link to nested/subdir. The kernel reads album/../photo.png as
	// nested/photo.png, but the stored path is cleaned to photo.png, which
	// doesn't exist, so the reference must be refused.
	writeSignalTestFile(t, filepath.Join(attachmentDir, "nested", "photo.png"), "photo", 0o600)
	if err := os.MkdirAll(filepath.Join(attachmentDir, "nested", "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("nested", "subdir"), filepath.Join(attachmentDir, "album")); err != nil {
		t.Fatal(err)
	}

	attachments, err := openSignalDesktopAttachments(profile)
	if err != nil {
		t.Fatal(err)
	}
	defer attachments.Close()

	if got := signalDesktopLocalMediaID(attachments, "ab/photo.png"); got != encodeSignalDesktopLocalAttachment(valid) {
		t.Fatal("attachment inside the profile was not imported")
	}
	for _, name := range []string{filepath.Join("..", "fixture.txt"), outside, "outside", "ab", filepath.Join("album", "..", "photo.png")} {
		if signalDesktopLocalMediaID(attachments, name) != "" {
			t.Errorf("unexpected attachment reference for %q", name)
		}
	}
}

func TestSignalAddonEntryTrusted(t *testing.T) {
	const uid = 1000
	tests := []struct {
		name              string
		mode              os.FileMode
		owner             int
		uid               int
		allowSticky       bool
		wantTrusted       bool
		wantGroupWritable bool
	}{
		{
			name:        "root owned 0755 dir",
			mode:        0o755,
			owner:       0,
			uid:         uid,
			allowSticky: true,
			wantTrusted: true,
		},
		{
			name:        "user owned private 0600 file",
			mode:        0o600,
			owner:       uid,
			uid:         uid,
			allowSticky: false,
			wantTrusted: true,
		},
		{
			name:              "group-writable directory is refused",
			mode:              0o775,
			owner:             uid,
			uid:               uid,
			allowSticky:       true,
			wantTrusted:       false,
			wantGroupWritable: true,
		},
		{
			name:              "group-writable addon file is refused",
			mode:              0o660,
			owner:             uid,
			uid:               uid,
			allowSticky:       false,
			wantTrusted:       false,
			wantGroupWritable: true,
		},
		{
			name:              "even a root-owned group-writable directory is refused",
			mode:              0o775,
			owner:             0,
			uid:               uid,
			allowSticky:       true,
			wantTrusted:       false,
			wantGroupWritable: true,
		},
		{
			name:        "another owner is refused without chmod g-w",
			mode:        0o600,
			owner:       uid + 1,
			uid:         uid,
			allowSticky: false,
			wantTrusted: false,
		},
		{
			name:        "world-writable without sticky is refused without chmod g-w",
			mode:        0o777,
			owner:       uid,
			uid:         uid,
			allowSticky: true,
			wantTrusted: false,
		},
		{
			name:        "sticky world-writable ancestor is allowed",
			mode:        0o777 | os.ModeSticky,
			owner:       0,
			uid:         uid,
			allowSticky: true,
			wantTrusted: true,
		},
		{
			name:        "sticky world-writable parent or file is refused",
			mode:        0o777 | os.ModeSticky,
			owner:       0,
			uid:         uid,
			allowSticky: false,
			wantTrusted: false,
		},
		{
			name:              "sticky group-writable parent is refused with chmod g-w",
			mode:              0o775 | os.ModeSticky,
			owner:             uid,
			uid:               uid,
			allowSticky:       false,
			wantTrusted:       false,
			wantGroupWritable: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trusted, groupWritable := signalAddonEntryTrusted(tt.mode, tt.owner, tt.uid, tt.allowSticky)
			if trusted != tt.wantTrusted || groupWritable != tt.wantGroupWritable {
				t.Fatalf("signalAddonEntryTrusted(%#o, %d, %d, %v) = (%v, %v), want (%v, %v)",
					tt.mode, tt.owner, tt.uid, tt.allowSticky,
					trusted, groupWritable, tt.wantTrusted, tt.wantGroupWritable)
			}
		})
	}
}

func TestImporterDoesNotImportOSUser(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, name, err)
			}
			if path == "os/user" {
				t.Fatalf("%s imports %q; private-group host lookups must not be restored", name, path)
			}
		}
	}
}

func TestSignalDesktopAddonRefusesAnotherUsersFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root's files are trusted")
	}
	addon := filepath.Join(resolvedLinuxSignalHome(t), "addon.node")
	writeSignalTestFile(t, addon, "addon", 0o600)
	got, err := trustedSignalAddon(addon, os.Getuid()+1)
	if err == nil {
		t.Fatalf("trustedSignalAddon() = %q for a user who doesn't own the file, want a refusal", got)
	}
	want := "other users can write to " + addon
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("trustedSignalAddon() error = %q, want it to name %q", err.Error(), want)
	}
}

const signalTestKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func encryptSignalTestKey(t *testing.T, prefix, secret string) string {
	t.Helper()
	block, err := aes.NewCipher(pbkdf2.Key([]byte(secret), []byte("saltysalt"), 1, 16, sha1.New))
	if err != nil {
		t.Fatal(err)
	}
	// The key is a whole number of blocks, so PKCS7 adds one full block.
	data := append([]byte(signalTestKey), bytes.Repeat([]byte{aes.BlockSize}, aes.BlockSize)...)
	cipher.NewCBCEncrypter(block, bytes.Repeat([]byte(" "), aes.BlockSize)).CryptBlocks(data, data)
	return hex.EncodeToString(append([]byte(prefix), data...))
}

func TestSignalDesktopLinuxSQLKey(t *testing.T) {
	const search = `[ "$#" = 7 ] && [ "$1" = search ] && [ "$2" = --all ] && [ "$3" = --unlock ] &&
		[ "$4" = xdg:schema ] && [ "$5" = chrome_libsecret_os_crypt_password_v2 ] &&
		[ "$6" = application ] && [ "$7" = Signal ] && `
	wallet := func(app string) string {
		return `[ "$#" = 5 ] && [ "$1" = --folder ] && [ "$2" = "` + app + ` Keys" ] &&
			[ "$3" = --read-password ] && [ "$4" = "` + app + ` Safe Storage" ] &&
			[ "$5" = "My Vault" ] && printf '%s\n' keyring-secret`
	}
	v11 := encryptSignalTestKey(t, "v11", "keyring-secret")
	// About one wrong secret in 256 leaves valid padding. Find one that does.
	encrypted, _ := hex.DecodeString(v11)
	wrong := "wrong-secret"
	for {
		if _, err := decryptSignalEncryptedKey(encrypted, []byte(wrong), 1); err == nil {
			break
		}
		wrong += "x"
	}
	for name, tc := range map[string]struct {
		config     string // SECRET: the key encrypted as v11 with the keyring's secret
		secretTool string
		kwallet    string
		wantErr    bool
	}{
		"plain key": {config: `{"key":"` + signalTestKey + `"}`},
		"v10":       {config: `{"encryptedKey":"` + encryptSignalTestKey(t, "v10", "peanuts") + `"}`},
		"v11 from secret-tool": {
			config:     `{"encryptedKey":"SECRET","safeStorageBackend":"gnome_libsecret"}`,
			secretTool: search + `printf '%s\n' 'secret = keyring-secret'`,
		},
		"v11 with two matching Signal entries": {
			config:     `{"encryptedKey":"SECRET","safeStorageBackend":"gnome_libsecret"}`,
			secretTool: search + `printf '%s\n' '[/login/1]' 'label = Signal' 'secret = ` + wrong + `' '[/login/2]' 'label = Signal' 'secret = keyring-secret'`,
		},
		"v11 from KWallet's default wallet": {
			config:  `{"encryptedKey":"SECRET","safeStorageBackend":"kwallet6"}`,
			kwallet: wallet("Signal"),
		},
		"v11 from KWallet as older versions stored it": {
			config:  `{"encryptedKey":"SECRET"}`,
			kwallet: wallet("Chromium"),
		},
		"v11 with another app's secret": {
			config:     `{"encryptedKey":"SECRET"}`,
			secretTool: search + `printf '%s\n' 'secret = ` + wrong + `'`,
			wantErr:    true,
		},
		"v11 without a keyring": {config: `{"encryptedKey":"SECRET"}`, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			home := linuxSignalHome(t)
			writeSignalTestFile(t, filepath.Join(home, ".config", "kwalletrc"), "[Wallet]\nDefault Wallet=My Vault\n", 0o600)
			bin := filepath.Join(home, "bin")
			t.Setenv("PATH", bin)
			for tool, script := range map[string]string{"secret-tool": tc.secretTool, "kwallet-query": tc.kwallet} {
				if script != "" {
					writeSignalTestFile(t, filepath.Join(bin, tool), "#!/bin/sh\n"+script+"\n", 0o700)
				}
			}
			config := filepath.Join(home, "config.json")
			writeSignalTestFile(t, config, strings.Replace(tc.config, "SECRET", v11, 1), 0o600)

			key, err := signalDesktopSQLKey(config)
			if tc.wantErr {
				if err == nil || key != "" || strings.Contains(err.Error(), "wrong-secret") || !strings.Contains(err.Error(), "unlock the keyring") {
					t.Fatalf("signalDesktopSQLKey() = %q, %v; want an error about the keyring", key, err)
				}
				return
			}
			if err != nil || key != signalTestKey {
				t.Fatalf("signalDesktopSQLKey() = %q, %v", key, err)
			}
		})
	}
}

func TestSignalDesktopLinuxRejectsMalformedKeyBeforeKeyring(t *testing.T) {
	home := linuxSignalHome(t)
	t.Setenv("PATH", home)
	for _, tool := range []string{"secret-tool", "kwallet-query"} {
		writeSignalTestFile(t, filepath.Join(home, tool), "#!/bin/sh\necho \"$0\" >> \"$HOME/calls\"\n", 0o700)
	}
	for _, n := range []int{0, 1, aes.BlockSize, 2 * aes.BlockSize, 5*aes.BlockSize - 1} {
		config := `{"encryptedKey":"` + hex.EncodeToString([]byte("v11")) + strings.Repeat("00", n) + `"}`
		if key, err := signalDesktopLinuxSQLKey([]byte(config)); err == nil || key != "" {
			t.Errorf("accepted %d ciphertext bytes", n)
		}
	}
	if calls, err := os.ReadFile(filepath.Join(home, "calls")); !os.IsNotExist(err) {
		t.Fatalf("keyring calls = %q, %v, want none", calls, err)
	}
}

// A locked keyring asks the person for a password. Lookups share one deadline,
// so an unanswered dialog isn't followed by more, and a KDE user isn't asked
// about GNOME's keyring.
func TestSignalDesktopLinuxKeyringLookupsShareOneDeadline(t *testing.T) {
	original := signalDesktopKeyringTimeout
	t.Cleanup(func() { signalDesktopKeyringTimeout = original })
	signalDesktopKeyringTimeout = 2 * time.Second

	home := linuxSignalHome(t)
	bin, calls := filepath.Join(home, "bin"), filepath.Join(home, "calls")
	t.Setenv("PATH", bin)
	for _, tool := range []string{"secret-tool", "kwallet-query"} {
		// The child keeps the output pipe open after the shell is killed.
		writeSignalTestFile(t, filepath.Join(bin, tool), "#!/bin/sh\necho "+tool+" >> '"+calls+"'\n/bin/sleep 20\n", 0o700)
	}
	config := filepath.Join(home, "config.json")
	writeSignalTestFile(t, config, `{"safeStorageBackend":"kwallet6","encryptedKey":"`+encryptSignalTestKey(t, "v11", "keyring-secret")+`"}`, 0o600)

	start := time.Now()
	if _, err := signalDesktopSQLKey(config); err == nil {
		t.Fatal("signalDesktopSQLKey succeeded with a keyring that never answers")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("gave up after %v, want about 2.5 seconds", elapsed)
	}
	if got, _ := os.ReadFile(calls); string(got) != "kwallet-query\n" {
		t.Fatalf("keyring calls = %q, want one to KWallet", got)
	}
}

// Any local user can read another process's arguments.
func TestSignalDesktopHelperReadsKeyFromStdin(t *testing.T) {
	out := t.TempDir()
	importer, store := newSignalDesktopHelperRun(t,
		`printf '%s' "$*" > '`+out+"/args'\ncat > '"+out+"/stdin'\nprintf '{}'\n")
	if _, err := importer.ImportFromDB(store); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(out, "args"))
	stdin, _ := os.ReadFile(filepath.Join(out, "stdin"))
	if strings.Contains(string(args), "deadbeef") || string(stdin) != "deadbeef" {
		t.Fatalf("helper got args %q and stdin %q, want the key on stdin only", args, stdin)
	}
}

// signalTestAddon answers the helper's addon calls with node's own SQLite.
const signalTestAddon = `
const { DatabaseSync } = require('node:sqlite');
const assert = require('node:assert/strict');
let closed = false;
const write = process.stdout.write.bind(process.stdout);
process.stdout.write = (...args) => {
  assert.ok(closed, 'database still open during export');
  setTimeout(() => write(...args), 25);
};
module.exports = {
  databaseOpen(path) {
    const copied = process.env.OPENMESSAGE_TEST_EXPECT_SNAPSHOT === '1';
    assert.equal(path === process.argv[2], !copied, copied ? 'opened the original' : 'copied the database');
    return new DatabaseSync(path);
  },
  databaseInitTokenizer(db) {
    assert.equal(db.prepare('PRAGMA query_only').get().query_only, 1);
  },
  databaseClose(db) {
    db.close();
    closed = true;
  },
  statementNew(db, query, persistent, pluck, bigint, params) {
    if (query.startsWith('PRAGMA key')) {
      if (query !== "PRAGMA key = \"x'` + signalTestKey + `'\"") throw new Error('wrong key');
      query = 'PRAGMA user_version';
    }
    if (query.includes('?')) params.push(null);
    return { statement: db.prepare(query) };
  },
  statementStep(native, params) {
    native.rows ??= native.statement.iterate(...(params ?? []));
    const { done, value } = native.rows.next();
    return done ? undefined : [...Object.keys(value), ...Object.values(value)];
  },
};
`

const signalTestSchema = `
	CREATE TABLE conversations (id TEXT, type TEXT, name TEXT, profileName TEXT, profileFamilyName TEXT,
		profileFullName TEXT, e164 TEXT, serviceId TEXT, groupId TEXT, members TEXT, active_at INTEGER);
	CREATE TABLE message_attachments (messageId TEXT, contentType TEXT, path TEXT, fileName TEXT, caption TEXT);
	INSERT INTO conversations (id, type, profileFullName, e164, active_at) VALUES ('ann', 'private', 'Ann', '+15551230001', 4000);`

const signalTestMessagesTable = `
	CREATE TABLE messages (id TEXT, conversationId TEXT, type TEXT, body TEXT, sent_at INTEGER, received_at INTEGER,
		source TEXT, sourceServiceId TEXT, json TEXT, mentionsMe INTEGER);`

const signalTestMessages = signalTestMessagesTable + `
	INSERT INTO messages (id, conversationId, type, body, sent_at, json) VALUES
		('1', 'ann', 'text', 'old row with a nonstandard type', 1000, '{"quote":false}'),
		('2', 'ann', 'incoming', 'malformed json', 2000, '{broken'),
		('3', 'ann', 'incoming', 'scalar reactions', 3000, '{"reactions":false}'),
		('4', 'ann', 'outgoing', 'newest', 4000, '{"reactions":[{"emoji":"x","fromId":"ann"}]}');
	UPDATE messages SET sent_at = 'bad', received_at = 1000 WHERE id = '1';
	UPDATE messages SET received_at = 'bad' WHERE id = '4';`

// The last rows of a running or interrupted Desktop are still in the WAL.
func newSignalDesktopLinuxProfile(t *testing.T, state, schema string) (dbPath string, store *db.Store) {
	t.Helper()
	if err := exec.Command("node", "-e", "require('node:sqlite')").Run(); err != nil {
		t.Skipf("needs node with node:sqlite: %v", err)
	}
	home := linuxSignalHome(t)
	addon := filepath.Join(home, "addon.cjs")
	writeSignalTestFile(t, addon, signalTestAddon, 0o600)
	t.Setenv("OPENMESSAGES_SIGNAL_ADDON_PATH", addon)
	t.Setenv("OPENMESSAGE_TEST_EXPECT_SNAPSHOT", "1")

	profile := filepath.Join(home, ".config", "Signal")
	dbPath = filepath.Join(profile, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	live := dbPath
	if state == "interrupted" {
		live = filepath.Join(home, "live.sqlite")
	}
	desktop, err := sql.Open("sqlite", live)
	if err != nil {
		t.Fatal(err)
	}
	if state == "running" {
		t.Cleanup(func() { desktop.Close() })
	} else {
		defer desktop.Close()
	}
	desktop.SetMaxOpenConns(1)
	if _, err := desktop.Exec("PRAGMA journal_mode = WAL; PRAGMA wal_autocheckpoint = 0;" + schema); err != nil {
		t.Fatal(err)
	}
	if state == "interrupted" {
		for _, suffix := range []string{"", "-wal"} {
			content, err := os.ReadFile(live + suffix)
			if err != nil || len(content) == 0 {
				t.Fatalf("fixture %q: %d bytes, %v", suffix, len(content), err)
			}
			writeSignalTestFile(t, dbPath+suffix, string(content), 0o600)
		}
	}
	writeSignalTestFile(t, filepath.Join(profile, "config.json"), `{"key":"`+signalTestKey+`"}`, 0o600)

	store, err = db.New(filepath.Join(home, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return dbPath, store
}

// The whole path on Linux: find the profile and the addon, read the key, run
// the embedded helper in node and store the rows.
func TestSignalDesktopLinuxImportsHistory(t *testing.T) {
	_, store := newSignalDesktopLinuxProfile(t, "interrupted", signalTestSchema+signalTestMessages)
	// A newer live message must not narrow the import: no poll on Linux
	// brings in what it leaves out.
	if err := store.UpsertMessage(&db.Message{MessageID: "signal:live", ConversationID: "signal:+15551230002",
		Body: "live", TimestampMS: 9_000_000, SourcePlatform: "signal"}); err != nil {
		t.Fatal(err)
	}

	result, err := (&SignalDesktop{}).ImportFromDB(store)
	if err != nil {
		t.Fatal(err)
	}
	if result.ConversationsCreated != 1 || result.MessagesImported != 3 {
		t.Errorf("result = %+v, want 1 conversation and 3 messages", result)
	}
	if len(result.Errors) != 1 || !strings.HasPrefix(result.Errors[0], "message 3:") {
		t.Errorf("errors = %q, want only message 3", result.Errors)
	}
	messages, err := store.GetMessagesByConversation("signal:+15551230001", 10)
	if err != nil || len(messages) != 3 || messages[0].Body != "newest" || messages[0].Reactions == "" {
		t.Errorf("stored messages = %+v, %v; want three, the newest with its reaction", messages, err)
	} else if messages[2].TimestampMS != 1000 {
		t.Errorf("invalid sent time should fall back to received time, got %d", messages[2].TimestampMS)
	}
}

// SQLite resolves symlinks to keep -wal beside the target file. Snapshotting a
// symlinked db.sqlite must therefore resolve the target before checking for -wal.
func TestSignalDesktopLinuxSymlinkedDatabaseSnapshotsWAL(t *testing.T) {
	initial := signalTestSchema + signalTestMessagesTable + `
		INSERT INTO messages (id, conversationId, type, body, sent_at, json) VALUES
			('1', 'ann', 'incoming', 'checkpointed', 1000, '{}');
		PRAGMA wal_checkpoint(TRUNCATE);
		INSERT INTO messages (id, conversationId, type, body, sent_at, json) VALUES
			('2', 'ann', 'outgoing', 'only in target wal', 2000, '{}');`

	moveWithWAL := func(t *testing.T, src, dst string) {
		t.Helper()
		for _, suffix := range []string{"", "-wal"} {
			if err := os.Rename(src+suffix, dst+suffix); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertWALImported := func(t *testing.T, store *db.Store, dirs ...string) {
		t.Helper()
		before := make([]map[string]signalTestDirEntry, len(dirs))
		for i, dir := range dirs {
			before[i] = signalTestDirEntries(t, dir)
		}
		result, err := (&SignalDesktop{}).ImportFromDB(store)
		for i, dir := range dirs {
			if !maps.EqualFunc(before[i], signalTestDirEntries(t, dir), signalTestDirEntryEqual) {
				t.Errorf("import changed entries or contents in %s", dir)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		if result.MessagesImported != 2 {
			t.Fatalf("MessagesImported = %d, want 2 (must include message in symlink target's -wal)", result.MessagesImported)
		}
		messages, err := store.GetMessagesByConversation("signal:+15551230001", 10)
		if err != nil || len(messages) != 2 || messages[0].Body != "only in target wal" {
			t.Fatalf("stored messages = %+v, %v; want newest message from target -wal", messages, err)
		}
	}

	t.Run("direct symlink", func(t *testing.T) {
		dbPath, store := newSignalDesktopLinuxProfile(t, "interrupted", initial)

		archiveDir := filepath.Join(t.TempDir(), "archive")
		if err := os.MkdirAll(archiveDir, 0o700); err != nil {
			t.Fatal(err)
		}
		archiveDB := filepath.Join(archiveDir, "db.sqlite")
		moveWithWAL(t, dbPath, archiveDB)
		if err := os.Symlink(archiveDB, dbPath); err != nil {
			t.Fatal(err)
		}
		assertWALImported(t, store, archiveDir, filepath.Dir(dbPath))
	})

	t.Run("dot-dot after symlinked directory", func(t *testing.T) {
		dbPath, store := newSignalDesktopLinuxProfile(t, "interrupted", initial)

		archiveDir := filepath.Join(t.TempDir(), "archive")
		if err := os.MkdirAll(filepath.Join(archiveDir, "subdir"), 0o700); err != nil {
			t.Fatal(err)
		}
		moveWithWAL(t, dbPath, filepath.Join(archiveDir, "history.sqlite"))
		// Put a decoy database beside db.sqlite; JS realpathSync drops "via/.."
		// lexically and would snapshot this stale copy instead of archive/history.sqlite.
		decoyDB, err := sql.Open("sqlite", filepath.Join(filepath.Dir(dbPath), "history.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decoyDB.Exec(signalTestSchema + signalTestMessagesTable + `
			INSERT INTO messages (id, conversationId, type, body, sent_at, json) VALUES
				('decoy', 'ann', 'incoming', 'stale decoy', 500, '{}');`); err != nil {
			decoyDB.Close()
			t.Fatal(err)
		}
		decoyDB.Close()

		if err := os.Symlink(filepath.Join(archiveDir, "subdir"), filepath.Join(filepath.Dir(dbPath), "via")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("via/../history.sqlite", dbPath); err != nil {
			t.Fatal(err)
		}
		assertWALImported(t, store, archiveDir, filepath.Dir(dbPath))
	})
}

// macOS polls a running Signal Desktop every 30 seconds and reads its
// database in place, as main does, instead of copying it each time.
func TestSignalDesktopHelperReadsTheDatabaseInPlaceOnDarwin(t *testing.T) {
	dbPath, store := newSignalDesktopLinuxProfile(t, "running", signalTestSchema+signalTestMessages)
	addon := os.Getenv("OPENMESSAGES_SIGNAL_ADDON_PATH")
	goos, addonFn, keyFn := signalDesktopGOOS, signalDesktopAddonPathFn, signalDesktopSQLKeyFn
	t.Cleanup(func() { signalDesktopGOOS, signalDesktopAddonPathFn, signalDesktopSQLKeyFn = goos, addonFn, keyFn })
	signalDesktopGOOS = "darwin"
	signalDesktopAddonPathFn = func() (string, error) { return addon, nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return signalTestKey, nil }
	t.Setenv("OPENMESSAGE_TEST_EXPECT_SNAPSHOT", "0")
	// Inherited snapshot=1 from the parent must not trigger copying on Darwin.
	t.Setenv("OPENMESSAGE_SIGNAL_DB_SNAPSHOT", "1")

	result, err := (&SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: -1}).ImportFromDB(store)
	if err != nil || result.MessagesImported == 0 {
		t.Fatalf("ImportFromDB = %+v, %v, want messages read from the original file", result, err)
	}

	// Verify sinceMS > 0 filters out older incoming/outgoing rows (OR/AND precedence).
	store2, err := db.New(filepath.Join(t.TempDir(), "filtered.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	filtered, err := (&SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: 2500}).ImportFromDB(store2)
	if err != nil {
		t.Fatal(err)
	}
	if filtered.MessagesImported != 1 {
		t.Fatalf("filtered MessagesImported = %d, want 1 (only sent_at >= 2500)", filtered.MessagesImported)
	}
}

func TestSignalDesktopDarwinFullImportIncludesOlderProfile(t *testing.T) {
	dbPath, store := newSignalDesktopLinuxProfile(t, "running", signalTestSchema+signalTestMessages)
	addon := os.Getenv("OPENMESSAGES_SIGNAL_ADDON_PATH")
	goos, addonFn, keyFn := signalDesktopGOOS, signalDesktopAddonPathFn, signalDesktopSQLKeyFn
	t.Cleanup(func() { signalDesktopGOOS, signalDesktopAddonPathFn, signalDesktopSQLKeyFn = goos, addonFn, keyFn })
	signalDesktopGOOS = "darwin"
	signalDesktopAddonPathFn = func() (string, error) { return addon, nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return signalTestKey, nil }
	t.Setenv("OPENMESSAGE_TEST_EXPECT_SNAPSHOT", "0")

	// A newer received Signal message in the store anchors the incremental window
	// past an older profile; manual full import (SinceMS: -1) must still read it.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:live-newer",
		ConversationID: "signal:+15551230002",
		Body:           "newer live",
		TimestampMS:    9_000_000,
		IsFromMe:       false,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	supportDir := filepath.Dir(filepath.Dir(dbPath))
	incremental, err := (&SignalDesktop{SupportDir: supportDir, SinceMS: 0}).ImportFromDB(store)
	if err != nil {
		t.Fatalf("incremental ImportFromDB: %v", err)
	}
	if incremental.MessagesImported != 0 {
		t.Fatalf("incremental MessagesImported = %d, want 0", incremental.MessagesImported)
	}

	full, err := (&SignalDesktop{SupportDir: supportDir, SinceMS: -1}).ImportFromDB(store)
	if err != nil {
		t.Fatalf("full ImportFromDB: %v", err)
	}
	if full.MessagesImported != 3 {
		t.Fatalf("full MessagesImported = %d, want 3 from older profile", full.MessagesImported)
	}
}

// Signal Desktop declares messages.source as STRING, which SQLite treats as a
// number, so the sender's "+15551230001" comes back as 15551230001.
func TestSignalDesktopImportsASenderStoredAsANumber(t *testing.T) {
	table := strings.Replace(signalTestMessagesTable, "source TEXT", "source STRING", 1)
	dbPath, store := newSignalDesktopLinuxProfile(t, "closed", signalTestSchema+table+`
		INSERT INTO conversations (id, type, name, groupId) VALUES ('club', 'group', 'Book club', 'Z3JvdXA=');
		INSERT INTO messages (id, conversationId, type, body, sent_at, source, sourceServiceId) VALUES
			('1', 'club', 'incoming', 'number', 1000, '+15551230001', NULL),
			('2', 'club', 'incoming', 'service ID', 2000, NULL, 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee');`)
	desktop, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	err = desktop.QueryRow("SELECT typeof(source) FROM messages WHERE id = '1'").Scan(&stored)
	desktop.Close()
	if err != nil || stored != "integer" {
		t.Fatalf("the test's sender is stored as %q (%v), want integer", stored, err)
	}

	if _, err := (&SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: -1}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}
	messages, err := store.GetMessagesByConversation("signal-group:Z3JvdXA=", 10)
	if err != nil {
		t.Fatal(err)
	}
	senders := map[string]string{}
	for _, message := range messages {
		senders[message.Body] = message.SenderName + " " + message.SenderNumber
	}
	if len(senders) != 2 || senders["number"] != "Ann +15551230001" ||
		!strings.HasSuffix(senders["service ID"], " aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee") {
		t.Fatalf("senders = %v, want Ann's number and the service ID", senders)
	}
}

func TestSignalDesktopFractionalSentAtConsistentAcrossImportModes(t *testing.T) {
	const fractionalSchema = signalTestSchema + `
		CREATE TABLE messages (id TEXT, conversationId TEXT, type TEXT, body TEXT, sent_at REAL, received_at INTEGER,
			source TEXT, sourceServiceId TEXT, json TEXT, mentionsMe INTEGER);
		INSERT INTO messages (id, conversationId, type, body, sent_at, received_at, json) VALUES
			('frac', 'ann', 'incoming', 'fractional sent_at', 0.5, 3000, '{}');`

	dbPath, fullStore := newSignalDesktopLinuxProfile(t, "closed", fractionalSchema)
	supportDir := filepath.Dir(filepath.Dir(dbPath))

	full, err := (&SignalDesktop{SupportDir: supportDir, SinceMS: -1}).ImportFromDB(fullStore)
	if err != nil {
		t.Fatalf("full ImportFromDB: %v", err)
	}
	if full.MessagesImported != 1 {
		t.Fatalf("full MessagesImported = %d, want 1", full.MessagesImported)
	}
	fullMsgs, err := fullStore.GetMessagesByConversation("signal:+15551230001", 10)
	if err != nil || len(fullMsgs) != 1 || fullMsgs[0].TimestampMS != 3000 {
		t.Fatalf("full stored messages = %+v, %v; want 1 message with TimestampMS 3000", fullMsgs, err)
	}

	incStore, err := db.New(filepath.Join(t.TempDir(), "inc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer incStore.Close()
	inc, err := (&SignalDesktop{SupportDir: supportDir, SinceMS: 2500}).ImportFromDB(incStore)
	if err != nil {
		t.Fatalf("incremental ImportFromDB: %v", err)
	}
	if inc.MessagesImported != 1 {
		t.Fatalf("incremental MessagesImported = %d, want 1", inc.MessagesImported)
	}
	incMsgs, err := incStore.GetMessagesByConversation("signal:+15551230001", 10)
	if err != nil || len(incMsgs) != 1 || incMsgs[0].TimestampMS != 3000 {
		t.Fatalf("incremental stored messages = %+v, %v; want 1 message with TimestampMS 3000", incMsgs, err)
	}
}

type signalTestDirEntry struct {
	kind    string
	content []byte
}

func signalTestDirEntryEqual(a, b signalTestDirEntry) bool {
	return a.kind == b.kind && bytes.Equal(a.content, b.content)
}

func signalTestDirEntries(t *testing.T, dir string) map[string]signalTestDirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	data := make(map[string]signalTestDirEntry, len(entries))
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		switch {
		case entry.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				t.Fatal(err)
			}
			data[entry.Name()] = signalTestDirEntry{kind: "symlink", content: []byte(target)}
		case entry.IsDir():
			data[entry.Name()] = signalTestDirEntry{kind: "dir"}
		default:
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			data[entry.Name()] = signalTestDirEntry{kind: "file", content: content}
		}
	}
	return data
}

func TestSignalDesktopHelperLeavesDatabaseUnchanged(t *testing.T) {
	for _, tc := range []struct {
		state          string
		wal, shm, fail bool
	}{
		{"closed", false, false, false},
		{"running", true, true, false},
		{"interrupted", true, false, false},
		{"interrupted", true, false, true},
	} {
		t.Run(tc.state, func(t *testing.T) {
			schema := signalTestSchema
			if !tc.fail {
				schema += signalTestMessages
			}
			dbPath, store := newSignalDesktopLinuxProfile(t, tc.state, schema)
			dir := filepath.Dir(dbPath)
			before := signalTestDirEntries(t, dir)
			_, wal := before["db.sqlite-wal"]
			_, shm := before["db.sqlite-shm"]
			if len(before["db.sqlite"].content) == 0 || wal != tc.wal || shm != tc.shm {
				t.Fatalf("unexpected fixture: WAL %t, SHM %t", wal, shm)
			}
			result, err := (&SignalDesktop{}).ImportFromDB(store)
			if !maps.EqualFunc(before, signalTestDirEntries(t, dir), signalTestDirEntryEqual) {
				t.Error("import changed the files or their contents in the profile's sql directory")
			}
			if tc.fail && (err == nil || !strings.Contains(err.Error(), "no such table: messages")) {
				t.Fatalf("ImportFromDB: %v, want SQLite's reason", err)
			}
			if !tc.fail && (err != nil || result.MessagesImported == 0) {
				t.Fatalf("ImportFromDB = %+v, %v, want messages", result, err)
			}
		})
	}

	t.Run("removed during key lookup", func(t *testing.T) {
		dbPath, store := newSignalDesktopLinuxProfile(t, "closed", signalTestSchema)
		original := signalDesktopSQLKeyFn
		t.Cleanup(func() { signalDesktopSQLKeyFn = original })
		signalDesktopSQLKeyFn = func(string) (string, error) {
			return signalTestKey, os.Remove(dbPath)
		}
		if _, err := (&SignalDesktop{}).ImportFromDB(store); err == nil || len(signalTestDirEntries(t, filepath.Dir(dbPath))) != 0 {
			t.Fatalf("import must fail without recreating the database: %v", err)
		}
	})
}

// How far Desktop has got comes from every message row, not only the rows the
// export returns: here the newest server time is on a group change, which the
// export leaves out. A live reaction older than it must give way to Desktop's.
func TestSignalDesktopCaughtUpCountsRowsTheExportLeavesOut(t *testing.T) {
	table := strings.Replace(signalTestMessagesTable, "mentionsMe INTEGER", "mentionsMe INTEGER, serverTimestamp INTEGER", 1)
	dbPath, store := newSignalDesktopLinuxProfile(t, "closed", signalTestSchema+table+`
		INSERT INTO messages (id, conversationId, type, body, sent_at, serverTimestamp, json) VALUES
			('1', 'ann', 'incoming', 'hello', 1000, 1100, '{"reactions":[{"emoji":"x","fromId":"ann"}]}'),
			('2', 'ann', 'group-v2-change', '', 2000, 9000, '{}');`)
	importer := &SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: -1}
	if _, err := importer.ImportFromDB(store); err != nil {
		t.Fatalf("first ImportFromDB: %v", err)
	}
	messages, err := store.GetMessagesByConversation("signal:+15551230001", 10)
	if err != nil || len(messages) != 1 || messages[0].Reactions == "" {
		t.Fatalf("stored messages = %+v, %v; want one, with Desktop's reaction", messages, err)
	}
	id, desktopReactions := messages[0].MessageID, messages[0].Reactions

	const live = `[{"emoji":"y","count":1,"actors":["+15551230001"]}]`
	if _, err := store.UpdateMessageReactionsWithServerTS(id, 5000, func(string) (string, bool, error) {
		return live, true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := importer.ImportFromDB(store); err != nil {
		t.Fatalf("second ImportFromDB: %v", err)
	}
	got, err := store.GetMessageByID(id)
	if err != nil || got.Reactions != desktopReactions {
		t.Fatalf("reactions = %q, %v; want Desktop's %q, since Desktop reached 9000 after the live change at 5000", got.Reactions, err, desktopReactions)
	}
}
