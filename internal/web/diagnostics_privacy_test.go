package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func TestDiagnosticsPrivacyLeavesStatusIntact(t *testing.T) {
	const (
		name    = "Test Person"
		push    = "Test Alias"
		account = "+12025550101"
		jid     = "12025550102:3@s.whatsapp.net"
		email   = "test.person+phone@example.org"
	)
	google := app.GoogleStatusSnapshot{
		Connected: true,
		Supervisor: &app.GoogleSupervisorStatus{
			Repair: app.GoogleRepairStatus{Attempts: 2, LastError: "refresh failed for " + email},
		},
	}
	whatsapp := whatsapplive.StatusSnapshot{
		Paired: true, AccountJID: jid, PushName: push, LastError: "link " + push + " at " + jid + " failed",
	}
	signal := signallive.StatusSnapshot{
		Paired: true, Account: account, LastError: "cannot read " + account + " for " + name,
		ReceiveRecovery: &signallive.ReceiveRecoveryStatus{PendingCount: 3, LastIssueAt: 1700000001123},
	}
	backfill := app.BackfillSnapshot{Errors: 1, ErrorDetails: []string{"lookup " + name + " failed"}}
	counters := map[string]ingest.CounterSnapshot{
		account:  {Appended: 9007199254740993},
		jid:      {Appended: 5},
		"hidden": {Appended: 6},
	}
	handler := APIHandlerWithOptions(newStatusTestStore(t), nil, zerolog.Nop(), nil, APIOptions{
		IdentityName:     name,
		IsConnected:      func() bool { return true },
		GoogleStatus:     func() any { return google },
		WhatsAppStatus:   func() any { return whatsapp },
		SignalStatus:     func() any { return signal },
		BackfillStatus:   func() any { return backfill },
		V2IngestCounters: func() map[string]ingest.CounterSnapshot { return counters },
	})
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	diagnostics := get("/api/diagnostics")
	status := get("/api/status")
	for _, private := range []string{name, push, account, jid, email, "12025550101", "12025550102"} {
		if strings.Contains(diagnostics, private) || !strings.Contains(status, private) {
			t.Errorf("expected %q only in status", private)
		}
	}

	check := func(body, identity string, wantCounters map[string]ingest.CounterSnapshot) {
		t.Helper()
		var got struct {
			Connected bool                        `json:"connected"`
			Identity  string                      `json:"identity_name"`
			Google    app.GoogleStatusSnapshot    `json:"google"`
			WhatsApp  whatsapplive.StatusSnapshot `json:"whatsapp"`
			Signal    signallive.StatusSnapshot   `json:"signal"`
			Backfill  app.BackfillSnapshot        `json:"backfill"`
			Ingest    struct {
				PerAccount map[string]ingest.CounterSnapshot `json:"per_account"`
			} `json:"v2_ingest"`
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		if !got.Connected || got.Identity != identity || !reflect.DeepEqual(got.Google, google) ||
			!reflect.DeepEqual(got.WhatsApp, whatsapp) || !reflect.DeepEqual(got.Signal, signal) ||
			!reflect.DeepEqual(got.Backfill, backfill) || !reflect.DeepEqual(got.Ingest.PerAccount, wantCounters) {
			t.Fatalf("unexpected payload: %+v", got)
		}
	}
	check(status, name, counters)
	google.Supervisor.Repair.LastError = "refresh failed for hidden"
	whatsapp.AccountJID, whatsapp.PushName, whatsapp.LastError = "hidden", "hidden", "link hidden at hidden failed"
	signal.Account, signal.LastError = "hidden", "cannot read hidden for hidden"
	backfill.ErrorDetails[0] = "lookup hidden failed"
	check(diagnostics, "hidden", map[string]ingest.CounterSnapshot{
		"hidden":   counters["hidden"],
		"hidden_2": counters[account],
		"hidden_3": counters[jid],
	})
}

func TestRedactDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want any
	}{
		{"names", "Test Person aka Test P. (QA) failed", "hidden aka hidden failed"},
		{"known accounts", "failed for 12025550101 and 12025550102", "failed for hidden and hidden"},
		{"plus", "call +12025550103 failed", "call hidden failed"},
		{"separators", "call +1 (202) 555-0104 or +1.[202].555.0105!", "call hidden or hidden!"},
		{"seven digits", "+1202555", "hidden"},
		{"short", "+120255", "+120255"},
		{"device", "from 12025550106:2@s.whatsapp.net", "from hidden"},
		{"other addresses", "12025550107@lid, 12025550108:4@g.us, 12025550109@c.us", "hidden, hidden, hidden"},
		{"email", "to <test.alias+tag@example.org>.", "to <hidden>."},
		{"overlapping matches", "+12025550101:2@lid and test+12025550101@example.org", "hidden and hidden"},
		{"home", "open /Users/testuser/Library/app: denied", "open /Users/hidden/Library/app: denied"},
		{"contact", "get or create conversation 12025550110: failed", "get or create conversation hidden: failed"},
		{"nested keys", []any{map[string]string{"to:test@example.org": "Test Person", "12025550111@lid": "+12025550112"}},
			[]any{map[string]any{"to:hidden": "hidden", "hidden": "hidden"}}},
		{"time", "2026-12-27T12:34:56.123456789+05:30", "2026-12-27T12:34:56.123456789+05:30"},
		{"version", "v0.0.0-20261227123456-abcdefabcdef", "v0.0.0-20261227123456-abcdefabcdef"},
		{"uuid", "12345678-1234-4321-8765-123456789012", "12345678-1234-4321-8765-123456789012"},
		{"counter", uint64(18446744073709551615), json.Number("18446744073709551615")},
		{"milliseconds", int64(1700000001123), json.Number("1700000001123")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := redactDiagnostics(map[string]any{
				"identity_name": "Test Person",
				"signal":        map[string]string{"account": "+12025550101"},
				"whatsapp":      map[string]string{"account_jid": "12025550102:3@s.whatsapp.net", "push_name": "Test P. (QA)"},
				"sample":        tc.in,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got["identity_name"] != "hidden" || !reflect.DeepEqual(got["sample"], tc.want) {
				t.Fatalf("redacted %v: got %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestDiagnosticsShortNamesAndEmptyFields(t *testing.T) {
	got, err := redactDiagnostics(map[string]any{
		"identity_name": "sig",
		"signal":        map[string]string{"account": "", "last_error": "sig: Té offline"},
		"whatsapp":      map[string]string{"push_name": "Té"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"identity_name": "hidden",
		"signal":        map[string]any{"account": "", "last_error": "hidden: Té offline"},
		"whatsapp":      map[string]any{"push_name": "hidden"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}
