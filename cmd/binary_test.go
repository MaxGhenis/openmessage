package cmd_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// buildTestBinary compiles the openmessage binary into a temp directory and
// returns the binary path and a clean data directory for OPENMESSAGES_DATA_DIR.
func buildTestBinary(t *testing.T) (binary, dataDir string) {
	t.Helper()
	tmpDir := t.TempDir()
	binary = filepath.Join(tmpDir, "openmessage")
	if runtime.GOOS == "windows" {
		// Windows runs only files with an executable extension.
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, "..")
	build.Dir = filepath.Join(".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	dataDir = filepath.Join(tmpDir, "data")
	os.MkdirAll(dataDir, 0700)
	return binary, dataDir
}

// TestBuiltBinaryPairExplainsAccountSetup verifies that the former QR default
// exits promptly with an account-pairing command, preserving an existing session.
func TestBuiltBinaryPairExplainsAccountSetup(t *testing.T) {
	binary, dataDir := buildTestBinary(t)
	sessionPath := filepath.Join(dataDir, "session.json")
	const session = `{"test-only":"existing session"}`
	if err := os.WriteFile(sessionPath, []byte(session), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "pair")
	command.Env = append(os.Environ(), "OPENMESSAGES_DATA_DIR="+dataDir)
	out, err := command.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("pair waited instead of showing setup instructions: %v", ctx.Err())
	}
	if err == nil {
		t.Fatal("pair without a method should exit nonzero with instructions")
	}
	for _, want := range []string{"QR", "Google Account", "openmessage pair --google", "emoji"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("pair output missing %q: %s", want, out)
		}
	}
	after, err := os.ReadFile(sessionPath)
	if err != nil || string(after) != session {
		t.Fatalf("pair changed the existing session: %v", err)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("pair created extra files: %v, %v", entries, err)
	}
}

// TestBuiltBinaryRejectsSendGroupNoArgs verifies that running "send-group"
// with no additional arguments exits non-zero and prints usage information.
func TestBuiltBinaryRejectsSendGroupNoArgs(t *testing.T) {
	binary, dataDir := buildTestBinary(t)

	cmd := exec.Command(binary, "send-group")
	cmd.Env = append(os.Environ(), "OPENMESSAGES_DATA_DIR="+dataDir)

	out, err := cmd.CombinedOutput()
	output := string(out)

	if err == nil {
		t.Fatal("expected non-zero exit code, but command succeeded")
	}

	if !strings.Contains(output, "Usage") && !strings.Contains(output, "send-group") {
		t.Errorf("expected output to contain 'Usage' or 'send-group', got:\n%s", output)
	}
}

func TestBuiltBinaryBackupUsesPreflightExitCode(t *testing.T) {
	binary, dataDir := buildTestBinary(t)

	command := exec.Command(binary, "backup")
	command.Env = append(os.Environ(), "OPENMESSAGES_DATA_DIR="+dataDir)
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatal("backup succeeded without messages.db")
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("backup error type = %T, want *exec.ExitError: %v", err, err)
	}
	if exitErr.ExitCode() != 3 {
		t.Fatalf("backup exit code = %d, want 3\n%s", exitErr.ExitCode(), output)
	}
	if !strings.Contains(string(output), "legacy database not found") {
		t.Fatalf("backup error is not actionable:\n%s", output)
	}
}

func TestBuiltBinaryDemoServesSeededDataWithoutTouchingConfiguredDataDir(t *testing.T) {
	binary, dataDir := buildTestBinary(t)
	port := reserveTCPPort(t)

	cmd := exec.Command(binary, "demo")
	cmd.Env = append(
		os.Environ(),
		"OPENMESSAGES_DATA_DIR="+dataDir,
		"OPENMESSAGES_HOST=127.0.0.1",
		"OPENMESSAGES_PORT="+port,
	)

	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out

	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start demo binary: %v", err)
	}
	defer stopProcess(t, cmd)

	baseURL := "http://127.0.0.1:" + port
	if err := waitForHTTP(baseURL+"/healthz", 5*time.Second); err != nil {
		t.Fatalf("demo server did not become ready: %v\n%s", err, out.String())
	}

	// The API refuses a client without the control token...
	unauthenticated, err := http.Get(baseURL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	unauthenticated.Body.Close()
	if unauthenticated.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/status = %d, want 401", unauthenticated.StatusCode)
	}
	// ...and the single-use link the server prints authorizes a browser.
	bootstrapURL := waitForBootstrapURL(t, out, 5*time.Second)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	bootstrap, err := client.Get(bootstrapURL)
	if err != nil {
		t.Fatalf("GET bootstrap link: %v", err)
	}
	bootstrap.Body.Close()
	if bootstrap.StatusCode != http.StatusOK || bootstrap.Request.URL.Path != "/" {
		t.Fatalf("bootstrap link = %d at %s, want the UI", bootstrap.StatusCode, bootstrap.Request.URL)
	}

	resp, err := client.Get(baseURL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status status = %d, want 200\n%s", resp.StatusCode, out.String())
	}

	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	if connected, _ := status["connected"].(bool); !connected {
		t.Fatalf("status.connected = %v, want true", status["connected"])
	}

	resp, err = client.Get(baseURL + "/api/conversations?limit=50")
	if err != nil {
		t.Fatalf("GET /api/conversations: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/conversations status = %d, want 200\n%s", resp.StatusCode, out.String())
	}

	var conversations []struct {
		Name           string `json:"Name"`
		SourcePlatform string `json:"source_platform"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&conversations); err != nil {
		t.Fatalf("decode /api/conversations: %v", err)
	}
	if len(conversations) == 0 {
		t.Fatal("expected seeded demo conversations")
	}
	if !containsConversation(conversations, "Sarah Chen", "sms") {
		t.Fatalf("seeded SMS demo conversation missing: %+v", conversations)
	}
	if !containsConversation(conversations, "Jordan Rivera", "whatsapp") {
		t.Fatalf("seeded WhatsApp demo conversation missing: %+v", conversations)
	}

	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dataDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("configured data dir should stay untouched in demo mode, found %d entries", len(entries))
	}
}

func TestBuiltBinaryV2FlagOffDoesNotCreateV2Directory(t *testing.T) {
	binary, dataDir := buildTestBinary(t)

	cmd := exec.Command(binary, "serve", "--mcp-stdio")
	cmd.Env = append(
		os.Environ(),
		"OPENMESSAGES_DATA_DIR="+dataDir,
		"OPENMESSAGES_V2_SEND=0",
		"OPENMESSAGES_V2_INGEST=0",
		"OPENMESSAGES_DEMO=0",
		"OPENMESSAGES_APP_SANDBOX=1",
		"OPENMESSAGES_MACOS_NOTIFICATIONS=0",
		"OPENMESSAGES_LOG_LEVEL=info",
		"OPENMESSAGE_TELEMETRY=0",
		// Hermetic daemon probe for the MCP client shape: never reach a
		// real daemon that may be running on the test machine.
		"OPENMESSAGES_PORT=0",
	)
	cmd.Stdin = strings.NewReader("")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("serve --mcp-stdio: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "Starting MCP stdio transport") {
		t.Fatalf("serve did not reach MCP stdio startup:\n%s", output)
	}

	if _, err := os.Stat(filepath.Join(dataDir, "v2")); !os.IsNotExist(err) {
		t.Fatalf("flag OFF created v2 directory or returned unexpected error: %v", err)
	}
}

// v0.2.9's instructions start an MCP server with plain "serve".
func TestBuiltBinaryPlainServeAnswersMCP(t *testing.T) {
	binary, dataDir := buildTestBinary(t)
	cmd := exec.Command(binary, "serve", "--demo")
	cmd.Env = append(os.Environ(),
		"OPENMESSAGES_DATA_DIR="+dataDir,
		"OPENMESSAGES_PORT="+reserveTCPPort(t),
		"OPENMESSAGES_MACOS_NOTIFICATIONS=0",
		"OPENMESSAGE_TELEMETRY=0",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopProcess(t, cmd)
	if _, err := stdin.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		answer <- line
	}()
	select {
	case line := <-answer:
		if !strings.Contains(line, `"serverInfo"`) {
			t.Fatalf("plain serve answered %q, want an MCP reply", line)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("plain serve didn't answer MCP")
	}
}

// TestBuiltBinaryMCPStdioClientShapeStartsNoTransports is the end-to-end
// regression test for the MCP fratricide bug: the per-session `serve
// --mcp-stdio` spawn must not initialize any transport state — a second
// process reusing the daemon's WhatsApp device credentials or signal-cli
// account logs the daemon out.
func TestBuiltBinaryMCPStdioClientShapeStartsNoTransports(t *testing.T) {
	binary, dataDir := buildTestBinary(t)

	cmd := exec.Command(binary, "serve", "--mcp-stdio")
	cmd.Env = append(
		os.Environ(),
		"OPENMESSAGES_DATA_DIR="+dataDir,
		"OPENMESSAGES_DEMO=0",
		"OPENMESSAGES_APP_SANDBOX=1",
		"OPENMESSAGES_MACOS_NOTIFICATIONS=0",
		"OPENMESSAGES_LOG_LEVEL=info",
		"OPENMESSAGE_TELEMETRY=0",
		"OPENMESSAGES_PORT=0",
	)
	cmd.Stdin = strings.NewReader("")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("serve --mcp-stdio: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "MCP client mode") {
		t.Fatalf("client mode was not engaged:\n%s", output)
	}
	for _, forbidden := range []string{"whatsapp-session.db", "signal-cli", "v2"} {
		if _, err := os.Stat(filepath.Join(dataDir, forbidden)); !os.IsNotExist(err) {
			t.Errorf("client shape created transport state %q (stat err = %v)\n%s", forbidden, err, output)
		}
	}
}

func TestBuiltBinaryV2IngestFlagCreatesV2Directory(t *testing.T) {
	binary, dataDir := buildTestBinary(t)

	// --transports keeps this the daemon shape: the MCP-stdio-only client
	// shape intentionally never provisions the v2 stack.
	cmd := exec.Command(binary, "serve", "--mcp-stdio", "--transports")
	cmd.Env = append(
		os.Environ(),
		"OPENMESSAGES_DATA_DIR="+dataDir,
		"OPENMESSAGES_V2_SEND=0",
		"OPENMESSAGES_V2_INGEST=1",
		"OPENMESSAGES_DEMO=0",
		"OPENMESSAGES_APP_SANDBOX=1",
		"OPENMESSAGES_MACOS_NOTIFICATIONS=0",
		"OPENMESSAGES_LOG_LEVEL=info",
		"OPENMESSAGE_TELEMETRY=0",
	)
	cmd.Stdin = strings.NewReader("")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("serve --mcp-stdio --transports: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "Starting MCP stdio transport") {
		t.Fatalf("serve did not reach MCP stdio startup:\n%s", output)
	}

	if _, err := os.Stat(filepath.Join(dataDir, "v2", "store.sqlite3")); err != nil {
		t.Fatalf("ingest flag did not create the v2 store: %v", err)
	}
}

func TestBuiltBinaryDemoSkipsV2StackWhenFlagOn(t *testing.T) {
	binary, dataDir := buildTestBinary(t)

	cmd := exec.Command(binary, "serve", "--demo", "--mcp-stdio")
	cmd.Env = append(
		os.Environ(),
		"OPENMESSAGES_DATA_DIR="+dataDir,
		"OPENMESSAGES_V2_SEND=1",
		"OPENMESSAGES_V2_INGEST=1",
		"OPENMESSAGES_APP_SANDBOX=1",
		"OPENMESSAGES_MACOS_NOTIFICATIONS=0",
		"OPENMESSAGES_LOG_LEVEL=info",
		"OPENMESSAGE_TELEMETRY=0",
	)
	cmd.Stdin = strings.NewReader("")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("serve --demo --mcp-stdio: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "Starting MCP stdio transport") {
		t.Fatalf("demo serve did not reach MCP stdio startup:\n%s", output)
	}

	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dataDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("flag ON created %d entries in configured data dir during demo", len(entries))
	}
}

func reserveTCPPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	defer ln.Close()

	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected addr type %T", ln.Addr())
	}
	return strconv.Itoa(addr.Port)
}

// lockedBuffer collects a child process's output while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var bootstrapURLPattern = regexp.MustCompile(`http://127\.0\.0\.1:\d+/auth/bootstrap\?t=[0-9a-f]{64}`)

func waitForBootstrapURL(t *testing.T, out *lockedBuffer, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if url := bootstrapURLPattern.FindString(out.String()); url != "" {
			return url
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server printed no bootstrap link:\n%s", out.String())
	return ""
}

func waitForHTTP(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return lastErr
}

func stopProcess(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(os.Interrupt)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	case <-done:
	}
}

func containsConversation(conversations []struct {
	Name           string `json:"Name"`
	SourcePlatform string `json:"source_platform"`
}, name, platform string) bool {
	for _, convo := range conversations {
		if convo.Name == name && convo.SourcePlatform == platform {
			return true
		}
	}
	return false
}
