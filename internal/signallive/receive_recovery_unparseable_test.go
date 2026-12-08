package signallive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/rs/zerolog"
)

// Valid JSON that is not a receive payload may parse after a decoder fix, so
// it stays queued as unmarshal_failed.
func TestHandleReceiveOutputQueuesJSONThatIsNotAReceivePayload(t *testing.T) {
	bridge := &Bridge{logger: zerolog.Nop(), configDir: t.TempDir()}
	originalNow := now
	defer func() { now = originalNow }()
	now = func() time.Time { return time.UnixMilli(1700000000123) }
	// lastReceiveRecoveryAt is now: the recovery sync stays inside its window
	// and never runs signal-cli.
	bridge.lastReceiveRecoveryAt = now().UnixMilli()

	if err := bridge.handleReceiveOutput("+15551230000", []byte(`{"envelope":"not an object"}`+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}
	status := bridge.receiveRecoveryStatus()
	if status == nil || status.PendingCount != 1 || status.FragmentCount != 0 || status.TruncatedCount != 0 || status.LastIssueReason != "unmarshal_failed" {
		t.Fatalf("receive recovery status = %+v, want 1 pending unmarshal_failed", status)
	}
}

// The six records in the live queue (2026-11-06 and 2026-11-16) are bare "{"
// lines queued as unmarshal_failed by earlier versions. They count as
// fragments, not pending, so the watchdog's pending_count >= 5 alert stops;
// the next replay drops them and keeps the count; a real record stays.
func TestRecoveryQueueTreatsQueuedLoneBraceRecordsAsFragments(t *testing.T) {
	bridge := &Bridge{logger: zerolog.Nop(), configDir: t.TempDir()}
	var lines []string
	for _, ts := range []int64{1794024497148, 1794024497148, 1794024500344, 1794024500344, 1794866014779, 1794866014779} {
		encoded, err := json.Marshal(signalReceiveRecoveryRecord{TimestampMS: ts, Account: "+15551230000", Reason: "unmarshal_failed", Error: "unexpected end of JSON input", Raw: "{"})
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(encoded))
	}
	genuine, err := json.Marshal(signalReceiveRecoveryRecord{TimestampMS: 1794000000000, Account: "+15551230000", Reason: "unmarshal_failed", Raw: `{"envelope":"not an object"}`})
	if err != nil {
		t.Fatal(err)
	}
	lines = append(lines, string(genuine))
	if err := os.WriteFile(bridge.receiveRecoveryPath(), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	check := func(stage string) {
		t.Helper()
		status := bridge.receiveRecoveryStatus()
		if status == nil || status.PendingCount != 1 || status.LastIssueAt != 1794000000000 || status.LastIssueReason != "unmarshal_failed" ||
			status.FragmentCount != 6 || status.LastFragmentAt != 1794866014779 || status.TruncatedCount != 0 {
			t.Fatalf("%s: receive recovery status = %+v, want 1 pending and 6 fragments", stage, status)
		}
	}
	check("before replay")

	bridge.replayReceiveRecoveryQueue("+15551230000")
	remaining, err := os.ReadFile(bridge.receiveRecoveryPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(remaining)); got != string(genuine) {
		t.Fatalf("queue after replay = %q, want only the replayable record", got)
	}
	check("after replay")

	// Replaying again changes nothing.
	bridge.replayReceiveRecoveryQueue("+15551230000")
	check("after a second replay")
}

func TestReceiveOutputHasEnvelopesIgnoresFragments(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output string
		want   bool
	}{
		{name: "envelope", output: "INFO starting\n" + `{"envelope":{"timestamp":1}}` + "\n", want: true},
		{name: "log lines only", output: "INFO starting\nWARN slow\n"},
		{name: "pretty-printed object", output: "{\n  \"error\" : \"synthetic\"\n}\n"},
		{name: "lone brace", output: "{\n"},
		{name: "indented brace", output: "  {\n"},
		{name: "cut-off envelope", output: `{"envelope":{"timest` + "\n", want: true},
		{name: "multi-line cut-off envelope", output: "{\n\"envelope\":{\"timest\n", want: true},
		{name: "multi-line cut-off envelope after blank line", output: "{\n\n  \"envelope\": {\"timestamp\": 1700\n", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := receiveOutputHasEnvelopes([]byte(tc.output)); got != tc.want {
				t.Fatalf("receiveOutputHasEnvelopes() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReceiveLineShapeNamesLinesWithoutText(t *testing.T) {
	for line, want := range map[string]string{
		"WARN  ReceiveHelper - synthetic text":                 "log:WARN",
		"ERROR SignalWebSocket - synthetic text":               "log:ERROR",
		"at org.example.Synthetic.method(Synthetic.java:1)":    "stack",
		"at SenderBodyMarker":                                  "stack",
		"Caused by: org.example.SyntheticException: some text": "stack",
		"Caused by: SenderSecretClass: body":                   "stack",
		`{"envelope":{}}`:                                      "json",
		"synthetic free text +15551230000":                     "text",
	} {
		if got := receiveLineShape([]byte(line)); got != want {
			t.Errorf("receiveLineShape(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestReceiveStderrShapesAndFragmentLogNeverEchoStdoutText(t *testing.T) {
	var logBuf bytes.Buffer
	bridge := &Bridge{logger: zerolog.New(&logBuf), configDir: t.TempDir()}
	originalNow := now
	defer func() { now = originalNow }()
	now = func() time.Time { return time.UnixMilli(1700000000123) }

	stdout := []byte("{\nat SenderBodyMarker\n")
	stderr := []byte("WARN  ReceiveHelper - synthetic\nat org.example.Synthetic.run(Synthetic.java:1)\nat PlainMarker\n")
	if err := bridge.handleReceiveOutputWithStderr("+15551230000", stdout, stderr); err != nil {
		t.Fatalf("handleReceiveOutputWithStderr(): %v", err)
	}
	logged := logBuf.String()
	if strings.Contains(logged, "SenderBodyMarker") || strings.Contains(logged, "PlainMarker") {
		t.Fatalf("fragment warning leaked arbitrary text: %s", logged)
	}
	var entry struct {
		Before       string   `json:"before"`
		After        string   `json:"after"`
		StderrShapes []string `json:"stderr_shapes"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("json.Unmarshal(log): %v (%s)", err, logged)
	}
	wantStderr := []string{"WARN ReceiveHelper", "at org.example.Synthetic.run", "stack"}
	if entry.Before != "start" || entry.After != "stack" || !reflect.DeepEqual(entry.StderrShapes, wantStderr) {
		t.Fatalf("fragment log entry = %+v, want before=start after=stack stderr_shapes=%v", entry, wantStderr)
	}
}

func TestMultilineCutOffAndInvalidEnvelopes(t *testing.T) {
	t.Run("cut-off envelope after opening brace is kept as truncated evidence", func(t *testing.T) {
		bridge := &Bridge{logger: zerolog.Nop(), configDir: t.TempDir()}
		originalRun := runSignalCLI
		originalNow := now
		defer func() {
			runSignalCLI = originalRun
			now = originalNow
		}()
		var syncCalls atomic.Int32
		runSignalCLI = func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
			syncCalls.Add(1)
			return []byte("ok"), nil
		}
		now = func() time.Time { return time.UnixMilli(1700000000456) }

		output := "{\n\"envelope\":{\"timestamp\":17000000\n"
		if err := bridge.handleReceiveOutput("+15551230000", []byte(output)); err != nil {
			t.Fatalf("handleReceiveOutput(): %v", err)
		}
		waitForCondition(t, 2*time.Second, func() bool { return syncCalls.Load() == 1 })
		status := bridge.receiveRecoveryStatus()
		if status == nil || status.PendingCount != 0 || status.FragmentCount != 0 || status.TruncatedCount != 1 || status.LastTruncatedAt != 1700000000456 {
			t.Fatalf("receive recovery status = %+v, want 0 pending, 0 fragments, 1 truncated", status)
		}
	})

	t.Run("valid multi-line JSON that fails typed decoding stays pending", func(t *testing.T) {
		bridge := &Bridge{logger: zerolog.Nop(), configDir: t.TempDir()}
		originalNow := now
		defer func() { now = originalNow }()
		now = func() time.Time { return time.UnixMilli(1700000000789) }
		bridge.lastReceiveRecoveryAt = now().UnixMilli()

		output := "{\n\n  \"envelope\": \"not an object\"\n}\n"
		if err := bridge.handleReceiveOutput("+15551230000", []byte(output)); err != nil {
			t.Fatalf("handleReceiveOutput(): %v", err)
		}
		status := bridge.receiveRecoveryStatus()
		if status == nil || status.PendingCount != 1 || status.FragmentCount != 0 || status.TruncatedCount != 0 || status.LastIssueReason != "unmarshal_failed" {
			t.Fatalf("receive recovery status = %+v, want 1 pending unmarshal_failed", status)
		}
	})
	t.Run("cut-off multiline envelope ending inside a string does not swallow the next complete envelope", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()
		bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
		originalNow := now
		defer func() { now = originalNow }()
		now = func() time.Time { return time.UnixMilli(1700000000900) }
		bridge.lastReceiveRecoveryAt = now().UnixMilli()

		var seen int
		bridge.ObserveIngress(func(string, []byte, string, string) { seen++ })

		output := "{\n\"envelope\":{\"dataMessage\":{\"message\":\"cut off mid string\n" +
			`{"envelope":{"source":"+15551234567","timestamp":1700000000901,"dataMessage":{"message":"next complete"}}}` + "\n"
		if err := bridge.handleReceiveOutput("+15551230000", []byte(output)); err != nil {
			t.Fatalf("handleReceiveOutput(): %v", err)
		}
		if seen != 1 {
			t.Fatalf("observed %d complete envelopes, want 1", seen)
		}
		status := bridge.receiveRecoveryStatus()
		if status == nil || status.TruncatedCount != 1 || status.PendingCount != 0 || status.FragmentCount != 0 {
			t.Fatalf("receive recovery status = %+v, want 1 truncated, 0 pending, 0 fragments", status)
		}
	})

	t.Run("valid multiline envelope with nested lone brace and filename result is not split", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()
		bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
		var seen int
		bridge.ObserveIngress(func(string, []byte, string, string) { seen++ })

		output := "{\n  \"envelope\": {\n    \"source\": \"+15551234567\",\n    \"timestamp\": 1700000000902,\n    \"dataMessage\": {\n      \"attachments\": [\n        {\n          \"id\": \"att-1\",\n          \"contentType\": \"image/jpeg\"\n        },\n        {\"id\":\"att-2\",\"filename\":\"result\"}\n      ]\n    }\n  }\n}\n"
		if err := bridge.handleReceiveOutput("+15551230000", []byte(output)); err != nil {
			t.Fatalf("handleReceiveOutput(): %v", err)
		}
		if seen != 1 {
			t.Fatalf("observed %d envelopes, want 1", seen)
		}
		if status := bridge.receiveRecoveryStatus(); status != nil {
			t.Fatalf("receive recovery status = %+v, want nil", status)
		}
	})

	t.Run("live batch uses per-batch WAL and preserves prior startup WAL", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()
		bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
		prior := `{"envelope":{"source":"+15551234567","timestamp":1700000000930,"dataMessage":{"message":"from prior process"}}}`
		if err := appendReceiveWAL(bridge.receiveWALPath(), "+15551230000", []byte(prior+"\n")); err != nil {
			t.Fatalf("appendReceiveWAL(prior): %v", err)
		}
		live := `{"envelope":{"source":"+15551234567","timestamp":1700000000931,"dataMessage":{"message":"from live batch"}}}`
		if err := bridge.handleReceiveOutput("+15551230000", []byte(live+"\n")); err != nil {
			t.Fatalf("handleReceiveOutput(live): %v", err)
		}
		// Prior startup WAL must still exist untouched until drainReceiveWAL runs.
		if _, err := os.Stat(bridge.receiveWALPath()); err != nil {
			t.Fatalf("live batch deleted prior startup WAL: %v", err)
		}
		var seen int
		bridge.ObserveIngress(func(string, []byte, string, string) { seen++ })
		bridge.drainReceiveWAL("+15551230000")
		if seen != 1 {
			t.Fatalf("drainReceiveWAL replayed %d envelopes, want 1", seen)
		}
	})

	t.Run("cut-off multiline envelope outside string does not swallow unknown-first-key or multiline next envelope", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()
		bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
		originalNow := now
		defer func() { now = originalNow }()
		now = func() time.Time { return time.UnixMilli(1700000000905) }
		bridge.lastReceiveRecoveryAt = now().UnixMilli()

		var seen int
		bridge.ObserveIngress(func(string, []byte, string, string) { seen++ })

		output := "{\n\"envelope\": {\n" +
			`{"extra":true,"envelope":{"source":"+15551234567","timestamp":1700000000906,"dataMessage":{"message":"extra first key"}}}` + "\n" +
			"{\n  \"extra\": true,\n  \"envelope\":{\"source\":\"+15551234567\",\"timestamp\":1700000000907,\"dataMessage\":{\"message\":\"next multiline extra\"}}\n}\n"
		if err := bridge.handleReceiveOutput("+15551230000", []byte(output)); err != nil {
			t.Fatalf("handleReceiveOutput(): %v", err)
		}
		if seen != 2 {
			t.Fatalf("observed %d complete envelopes, want 2", seen)
		}
		status := bridge.receiveRecoveryStatus()
		if status == nil || status.TruncatedCount != 1 || status.PendingCount != 0 || status.FragmentCount != 0 {
			t.Fatalf("receive recovery status = %+v, want 1 truncated, 0 pending, 0 fragments", status)
		}
	})

	t.Run("cut-off first key after opening brace is retained as truncated evidence", func(t *testing.T) {
		bridge := &Bridge{logger: zerolog.Nop(), configDir: t.TempDir()}
		originalNow := now
		defer func() { now = originalNow }()
		now = func() time.Time { return time.UnixMilli(1700000000908) }
		bridge.lastReceiveRecoveryAt = now().UnixMilli()

		for _, output := range []string{"{\n\"enve\n", "{\n\"\n"} {
			if !receiveOutputHasEnvelopes([]byte(output)) {
				t.Fatalf("receiveOutputHasEnvelopes(%q) = false, want true for cut-off first key", output)
			}
			if err := bridge.handleReceiveOutput("+15551230000", []byte(output)); err != nil {
				t.Fatalf("handleReceiveOutput(%q): %v", output, err)
			}
		}
		status := bridge.receiveRecoveryStatus()
		if status == nil || status.TruncatedCount != 2 || status.PendingCount != 0 || status.FragmentCount != 0 {
			t.Fatalf("receive recovery status = %+v, want 2 truncated, 0 pending, 0 fragments", status)
		}
		extraCutoff := "{\n  \"extra\": true,\n  \"envelope\": {\"timestamp\": 1700000000\n"
		if !receiveOutputHasEnvelopes([]byte(extraCutoff)) {
			t.Fatal("receiveOutputHasEnvelopes() = false, want true for cut-off multiline envelope with extra key first")
		}
		if err := bridge.handleReceiveOutput("+15551230000", []byte(extraCutoff)); err != nil {
			t.Fatalf("handleReceiveOutput(extra-key cutoff): %v", err)
		}
		status = bridge.receiveRecoveryStatus()
		if status == nil || status.TruncatedCount != 3 || status.PendingCount != 0 || status.FragmentCount != 0 {
			t.Fatalf("receive recovery status after extra-key cutoff = %+v, want 3 truncated, 0 pending, 0 fragments", status)
		}
	})

	t.Run("oversized recovery queue record does not hide later records in status or replay", func(t *testing.T) {
		bridge := &Bridge{logger: zerolog.Nop(), configDir: t.TempDir()}
		originalNow := now
		defer func() { now = originalNow }()
		now = func() time.Time { return time.UnixMilli(1700000000920) }
		bridge.lastReceiveRecoveryAt = now().UnixMilli()

		hugeTruncated := `{"envelope":{"dataMessage":{"message":"` + strings.Repeat("y", 2*1024*1024+1024)
		laterPending := `{"envelope":"not an object"}`
		if err := bridge.handleReceiveOutput("+15551230000", []byte(hugeTruncated+"\n"+laterPending+"\n")); err != nil {
			t.Fatalf("handleReceiveOutput(): %v", err)
		}
		status := bridge.receiveRecoveryStatus()
		if status == nil || status.TruncatedCount != 1 || status.PendingCount != 1 {
			t.Fatalf("receive recovery status = %+v, want 1 truncated and 1 pending past >2 MiB record", status)
		}
		bridge.replayReceiveRecoveryQueue("+15551230000")
		status = bridge.receiveRecoveryStatus()
		if status == nil || status.TruncatedCount != 1 || status.PendingCount != 1 {
			t.Fatalf("receive recovery status after replay = %+v, want 1 truncated and 1 pending preserved", status)
		}
	})

	t.Run("drainReceiveWAL replays envelopes past an oversized entry", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()
		bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
		var seen int
		bridge.ObserveIngress(func(string, []byte, string, string) { seen++ })

		hugePayload := `{"envelope":{"source":"+15551234567","timestamp":1700000000910,"dataMessage":{"message":"` + strings.Repeat("x", 2*1024*1024+1024) + `"}}}`
		nextPayload := `{"envelope":{"source":"+15551234567","timestamp":1700000000911,"dataMessage":{"message":"after huge"}}}`
		if err := appendReceiveWAL(bridge.receiveWALPath(), "+15551230000", []byte(hugePayload+"\n"+nextPayload+"\n")); err != nil {
			t.Fatalf("appendReceiveWAL(): %v", err)
		}
		bridge.drainReceiveWAL("+15551230000")
		if seen != 2 {
			t.Fatalf("drainReceiveWAL replayed %d envelopes, want 2", seen)
		}
	})
}

func TestFailedAndTimedOutReceiveWithLoneBraceCountsFragmentAndStaysIdle(t *testing.T) {
	if !isSignalIdleReceiveTimeout(context.DeadlineExceeded, true, []byte("{\n")) {
		t.Fatal("lone brace on deadline timeout should classify as idle")
	}
	if !isSignalIdleReceiveTimeout(context.DeadlineExceeded, true, []byte("{\n[SIGTERM handler] INFO  Shutdown - Received SIGTERM signal, shutting down ...\n")) {
		t.Fatal("lone brace with routine SIGTERM shutdown notice on deadline timeout should classify as idle")
	}
	if isSignalIdleReceiveTimeout(context.DeadlineExceeded, true, []byte("{\nERROR disconnected\n")) {
		t.Fatal("deadline timeout with stderr error text must not classify as idle")
	}

	var logBuf lockedBuffer
	bridge := &Bridge{
		logger:    zerolog.New(&logBuf),
		configDir: t.TempDir(),
		account:   "+15551230000",
		connected: true,
	}
	originalReceive := runSignalCLIReceive
	originalRun := runSignalCLI
	originalDeadline := receiveCallDeadline
	defer func() {
		runSignalCLIReceive = originalReceive
		runSignalCLI = originalRun
		receiveCallDeadline = originalDeadline
	}()
	receiveCallDeadline = 200 * time.Millisecond
	runSignalCLI = func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "listAccounts") {
			return []byte(`[{"number":"+15551230000"}]`), nil
		}
		return []byte("signal-cli 0.14.5"), nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var polls atomic.Int32
	runSignalCLIReceive = func(callCtx context.Context, configDir string, args ...string) ([]byte, []byte, error) {
		n := polls.Add(1)
		if n <= 4 {
			// Four consecutive timed-out polls returning only "{" + routine
			// SIGTERM shutdown notice would exceed receiveFailureLimit (3) if
			// not classified as idle.
			return []byte("{\n"), []byte("[SIGTERM handler] INFO  Shutdown - Received SIGTERM signal, shutting down ...\n"), context.DeadlineExceeded
		}
		if n == 5 {
			// Failed (non-canceled) receive with lone brace + stderr warning must
			// count fragment and include stderr_shapes.
			return []byte("{\n"), []byte("WARN  ReceiveHelper - synthetic\n"), errors.New("exit status 1")
		}
		if n == 6 {
			// Canceled receive with lone brace must also count the fragment.
			cancel()
			return []byte("{\n"), nil, context.Canceled
		}
		return nil, nil, context.Canceled
	}

	exit := bridge.runReceiveLoop(ctx, "+15551230000", false, nil)
	// Join background startup goroutines (e.g. refreshContacts) before
	// inspecting logBuf or restoring package-level stubs.
	bridge.Close()
	if exit.Kind != "" || !errors.Is(exit.Err, context.Canceled) {
		t.Fatalf("runReceiveLoop exit = %+v, want clean cancel (no forced reconnect on idle lone-brace timeouts)", exit)
	}
	status := bridge.receiveRecoveryStatus()
	if status == nil || status.FragmentCount != 6 || status.PendingCount != 0 || status.TruncatedCount != 0 {
		t.Fatalf("receive recovery status = %+v, want 6 fragments and 0 pending/truncated", status)
	}
	if !strings.Contains(logBuf.String(), `"stderr_shapes":["WARN ReceiveHelper"]`) {
		t.Fatalf("expected stderr_shapes in fragment warning log, got: %s", logBuf.String())
	}
}

func TestCoalesceReceiveOutputHandlesSameLineExtraKeyAndEnvelope(t *testing.T) {
	// Complete multi-line object with an extra key and "envelope" on the same line.
	complete := "{\n  \"extra\": true, \"envelope\": {\"sourceNumber\": \"+15551230001\", \"timestamp\": 1700000000123, \"dataMessage\": {\"message\": \"hello\"}}\n}\n"
	entries := coalesceReceiveOutput([]byte(complete))
	var found bool
	for _, entry := range entries {
		trimmed := bytes.TrimSpace(entry)
		if len(trimmed) == 0 {
			continue
		}
		if bytes.HasPrefix(trimmed, []byte("{")) && bytes.Contains(trimmed, []byte(`"envelope"`)) && bytes.HasSuffix(trimmed, []byte("}")) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected coalesced complete multi-line envelope with same-line extra key, got %q", entries)
	}

	// Truncated multi-line object with an extra key and "envelope" on the same line.
	truncated := "{\n  \"extra\": true, \"envelope\": {\"sourceNumber\": \"+15551230001\", \"timestamp\": 1700"
	truncEntries := coalesceReceiveOutput([]byte(truncated))
	if len(truncEntries) != 1 || !bytes.Contains(truncEntries[0], []byte(`"envelope"`)) {
		t.Fatalf("expected coalesced truncated multi-line envelope with same-line extra key, got %q", truncEntries)
	}

	// Non-envelope object with nested "envelope" field must still NOT coalesce.
	nonEnvelope := "{\n  \"nested\": {\"envelope\": true}\n}\n"
	nonEntries := coalesceReceiveOutput([]byte(nonEnvelope))
	if len(nonEntries) < 3 {
		t.Fatalf("nested non-envelope object should not coalesce, got %q", nonEntries)
	}

	// Cutoff followed by a valid multiline envelope whose extra array contains
	// `{"result": 1}` on its own line must NOT swallow the next message's `{`.
	cutoffThenNested := "{\n\"envelope\": {\n{\n  \"extra\": [\n    {\"result\": 1}\n  ],\n  \"envelope\": {\"sourceNumber\": \"+15551230001\", \"timestamp\": 1700000000456, \"dataMessage\": {\"message\": \"preserved\"}}\n}\n"
	nestedEntries := coalesceReceiveOutput([]byte(cutoffThenNested))
	var sawTruncated, sawComplete bool
	for _, entry := range nestedEntries {
		trimmed := bytes.TrimSpace(entry)
		if bytes.Contains(trimmed, []byte(`"preserved"`)) && bytes.HasPrefix(trimmed, []byte("{")) && bytes.HasSuffix(trimmed, []byte("}")) {
			sawComplete = true
		} else if bytes.HasPrefix(trimmed, []byte("{")) && bytes.Contains(trimmed, []byte(`"envelope"`)) && !bytes.Contains(trimmed, []byte(`"preserved"`)) {
			sawTruncated = true
		}
	}
	if !sawTruncated || !sawComplete {
		t.Fatalf("expected truncated cutoff AND complete nested-array envelope, got %q", nestedEntries)
	}

	// Cutoff stopping right before the colon followed by another multiline
	// envelope must still preserve the truncated envelope record as one entry
	// starting with its opening brace.
	preColonCutoff := "{\n\"envelope\"\n{\n  \"envelope\": {\"sourceNumber\": \"+15551230001\", \"timestamp\": 1700000000789, \"dataMessage\": {\"message\": \"after-colon\"}}\n}\n"
	preColonEntries := coalesceReceiveOutput([]byte(preColonCutoff))
	var sawPreColon, sawAfterColon bool
	for _, entry := range preColonEntries {
		trimmed := bytes.TrimSpace(entry)
		if bytes.HasPrefix(trimmed, []byte("{")) && bytes.Contains(trimmed, []byte(`"after-colon"`)) && bytes.HasSuffix(trimmed, []byte("}")) {
			sawAfterColon = true
		} else if bytes.HasPrefix(trimmed, []byte("{")) && bytes.Contains(trimmed, []byte(`"envelope"`)) && !bytes.Contains(trimmed, []byte(`"after-colon"`)) {
			sawPreColon = true
		}
	}
	if !sawPreColon || !sawAfterColon {
		t.Fatalf("expected pre-colon cutoff (with opening '{') AND complete following envelope, got %q", preColonEntries)
	}

	// Cutoff with a nested `{"result":1}` object inside an extra array before
	// the outer `"envelope"` key must retain the outer cutoff as one entry.
	nestedBeforeCutoff := "{\n\"extra\":[\n{\n\"result\":1\n}\n],\n\"envelope\":{\"timestamp\":1700"
	nestedCutoffEntries := coalesceReceiveOutput([]byte(nestedBeforeCutoff))
	if len(nestedCutoffEntries) != 1 || !bytes.HasPrefix(bytes.TrimSpace(nestedCutoffEntries[0]), []byte("{")) || !bytes.Contains(nestedCutoffEntries[0], []byte(`"envelope"`)) {
		t.Fatalf("expected outer cutoff with nested array object to coalesce as 1 entry, got %q", nestedCutoffEntries)
	}
}

func TestHandleSentEditMessageNilDataMessageDoesNotPanic(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()
	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
		account:   "+15551230000",
	}
	env := &signalEnvelope{
		SourceNumber: "+15551230000",
		Timestamp:    1700000005000,
		SyncMessage: &signalSyncMessage{
			SentMessage: &signalSentMessage{
				DestinationNumber: "+15551230001",
				Timestamp:         1700000005000,
				EditMessage: &signalEditMessage{
					TargetSentTimestamp: 1700000000000,
					DataMessage:         nil,
				},
			},
		},
	}
	if err := bridge.handleSentEditMessage("+15551230000", env, false); err != nil {
		t.Fatalf("handleSentEditMessage(nil DataMessage) = %v, want nil", err)
	}
}

func TestConcurrentDrainReceiveWALDoesNotDuplicateAbandonedBatch(t *testing.T) {
	configDir := t.TempDir()
	bridge := &Bridge{
		logger:                zerolog.Nop(),
		configDir:             configDir,
		account:               "+15551230000",
		lastReceiveRecoveryAt: now().UnixMilli(),
	}
	batchPath := filepath.Join(configDir, "signal-receive-wal.1700000000000000000.1.ndjson")
	rec := signalReceiveRecoveryRecord{
		Account: "+15551230000",
		Raw:     `{"envelope":{"sourceNumber":"+15551230001","timestamp":1700000000123`,
	}
	encoded, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	if err := os.WriteFile(batchPath, append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("write batch WAL: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bridge.drainReceiveWAL("+15551230000")
		}()
	}
	wg.Wait()

	status := bridge.receiveRecoveryStatus()
	if status == nil || status.TruncatedCount != 1 {
		t.Fatalf("concurrent drainReceiveWAL recorded TruncatedCount = %+v, want exactly 1", status)
	}
	if _, err := os.Stat(batchPath); !os.IsNotExist(err) {
		t.Fatalf("expected batch WAL to be removed after drain, stat err = %v", err)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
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

func TestApplySignalEditIgnoresOlderReplayAfterNewerLiveEdit(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551230001",
		Name:           "Alice",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "sig-1",
		ConversationID: "signal:+15551230001",
		SenderNumber:   "+15551230001",
		Body:           "original",
		TimestampMS:    1700000000000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
		account:   "+15551230000",
	}
	// Apply newer live edit first (timestamp 1700000002000).
	if err := bridge.applySignalEdit("signal:+15551230001", 1700000000000, 1700000002000, "+15551230001", &signalDataMessage{Message: "newer live edit"}, "+15551230000"); err != nil {
		t.Fatalf("newer edit: %v", err)
	}
	// Replay older abandoned-WAL edit (timestamp 1700000001000); must not overwrite.
	if err := bridge.applySignalEdit("signal:+15551230001", 1700000000000, 1700000001000, "+15551230001", &signalDataMessage{Message: "older replayed edit"}, "+15551230000"); err != nil {
		t.Fatalf("older edit: %v", err)
	}
	msg, err := store.GetMessageByID("sig-1")
	if err != nil {
		t.Fatalf("GetMessageByID: %v", err)
	}
	if msg == nil || msg.Body != "newer live edit" {
		t.Fatalf("message body = %+v, want 'newer live edit'", msg)
	}
}
