package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/localapi"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/web"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

// routeFixtureAccount is the Google Messages account a migrated install files
// its v2 threads under. The v2 tool harness's registry serves it.
const routeFixtureAccount = "google-primary"

// routeFixtureOwnerNumber is the account owner's number. Both stores list the
// owner in every fixture thread, as a live install's stores do.
const routeFixtureOwnerNumber = "+15550009999"

// routeFixturePerson is one person in a route fixture. LegacyThreadID is the
// Google thread number the legacy store files them under; RemoteThreadID is
// the number their v2 thread carries now. A phone change re-numbers Google
// threads (issue #177), so the two can differ, and either may be empty.
// NamelessInV2 leaves the v2 thread with the number only, as for someone
// missing from the phone's contacts, so only the legacy store knows the name.
type routeFixturePerson struct {
	Name           string
	Number         string
	LegacyThreadID string
	RemoteThreadID string
	InAddressBook  bool
	NamelessInV2   bool
}

// seedRouteFixture writes people into the legacy store and the v2 store and
// returns each v2 thread's conversation ID by name. It writes legacy rows in
// order, so a later person under the same thread number overwrites an
// earlier one, as the 2026-09-03 re-numbering overwrote legacy rows.
func seedRouteFixture(t *testing.T, legacy *db.Store, store *sqlite.Store, people []routeFixturePerson) map[string]string {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: routeFixtureAccount, BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	self := sqlite.Identity{
		IdentityID: "identity-self", AccountID: routeFixtureAccount, Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: routeFixtureOwnerNumber, RawValue: routeFixtureOwnerNumber, DisplayName: "Me", IsSelf: true,
		MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now,
	}
	if err := store.UpsertIdentity(self); err != nil {
		t.Fatalf("UpsertIdentity(self): %v", err)
	}

	threads := map[string]string{}
	for index, person := range people {
		lastMS := now - int64(index)
		if person.LegacyThreadID != "" {
			participants, err := json.Marshal([]map[string]any{
				{"name": person.Name, "number": person.Number},
				{"name": "Me", "number": routeFixtureOwnerNumber, "is_me": true},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: person.LegacyThreadID,
				Name:           person.Name,
				Participants:   string(participants),
				LastMessageTS:  lastMS,
				SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("seed legacy conversation %q: %v", person.LegacyThreadID, err)
			}
		}
		if person.InAddressBook {
			if err := legacy.UpsertContact(&db.Contact{
				ContactID: "contact-" + person.Name, Name: person.Name, Number: person.Number,
			}); err != nil {
				t.Fatalf("seed contact %q: %v", person.Name, err)
			}
		}
		if person.RemoteThreadID == "" {
			continue
		}
		identityID := "identity-" + strings.ReplaceAll(strings.ToLower(person.Name), " ", "-")
		displayName := person.Name
		if person.NamelessInV2 {
			displayName = ""
		}
		if err := store.UpsertIdentity(sqlite.Identity{
			IdentityID: identityID, AccountID: routeFixtureAccount, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: person.Number, RawValue: person.Number, DisplayName: displayName,
			MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now,
		}); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", identityID, err)
		}
		// v2 conversation IDs outlive a re-numbering; only the remote ID
		// moves. Derive the ID from the person, not the thread number.
		conversationID := v2keys.DeriveID("conversation", routeFixtureAccount, "fixture:"+person.Name)
		if err := store.UpsertConversation(sqlite.Conversation{
			ConversationID: conversationID, AccountID: routeFixtureAccount,
			RemoteConversationID: person.RemoteThreadID, Kind: sqlite.ConversationKindDirect,
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			LastMessageAtMS: lastMS, CreatedAtMS: now, UpdatedAtMS: now,
		}); err != nil {
			t.Fatalf("UpsertConversation(%s): %v", person.Name, err)
		}
		if err := store.ReplaceConversationParticipants(conversationID, []sqlite.ConversationParticipant{
			{AccountID: routeFixtureAccount, ConversationID: conversationID, IdentityID: self.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
			{AccountID: routeFixtureAccount, ConversationID: conversationID, IdentityID: identityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(%s): %v", person.Name, err)
		}
		threads[person.Name] = conversationID
	}
	return threads
}

// v2PrimaryClientOptions wires the tools the way `serve --mcp-stdio` does on a
// v2-primary install: reads from the v2 store, and every send through the
// running app's real local API, backed here by the harness's outbox and fake
// transport.
func v2PrimaryClientOptions(t *testing.T, h *v2ToolHarness) Options {
	t.Helper()
	handler := web.APIHandlerWithOptions(h.app.Store, nil, zerolog.Nop(), nil, web.APIOptions{
		V2Primary: true,
		V2: &web.V2Options{
			Service:  h.deps.Service,
			V2Store:  h.deps.V2Store,
			Registry: h.deps.Registry,
		},
	})
	daemon := httptest.NewServer(handler)
	t.Cleanup(daemon.Close)
	return Options{
		Reads:     v2read.New(h.deps.V2Store),
		V2Primary: true,
		Daemon:    localapi.NewClient(daemon.URL, ""),
	}
}

// routeTools registers the MCP surface as production does, so the tests
// reach each handler through RegisterWithOptions and see its wiring.
func routeTools(a *app.App, options Options) *server.MCPServer {
	s := server.NewMCPServer("route-tests", "test")
	RegisterWithOptions(s, a, options)
	return s
}

func callRouteTool(t *testing.T, ctx context.Context, s *server.MCPServer, name string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()
	registered := s.GetTool(name)
	if registered == nil {
		t.Fatalf("tool %q is not registered", name)
	}
	result, err := registered.Handler(ctx, toolRequest(arguments))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return result
}

func routeMatches(t *testing.T, result *mcp.CallToolResult) []resolvedRouteMatch {
	t.Helper()
	if result.IsError {
		t.Fatalf("resolve_contact_routes failed: %s", resultText(t, result))
	}
	matches, ok := structuredMap(t, result)["matches"].([]resolvedRouteMatch)
	if !ok {
		t.Fatalf("matches = %T, want []resolvedRouteMatch", structuredMap(t, result)["matches"])
	}
	return matches
}

func onlyRouteMatch(t *testing.T, result *mcp.CallToolResult) resolvedRouteMatch {
	t.Helper()
	matches := routeMatches(t, result)
	if len(matches) != 1 {
		t.Fatalf("route matches = %+v, want exactly one", matches)
	}
	return matches[0]
}

func writeRouteTestImage(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "link.png")
	if err := os.WriteFile(file, []byte("\x89PNG\r\n\x1a\nroute fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// Replays the 2026-11-03 failure in client mode against the real outbox. An
// agent asked resolve_contact_routes for a contact and sent to the preferred
// route. The tool read the legacy store and handed out Google thread number
// 2957, which a v2-primary app's outbox does not know as a conversation ID
// (HTTP 404), while send_message by phone number, which reads the v2 store,
// worked. The route must carry the v2 conversation ID, and both conversation
// send tools must reach thread 2957 with it.
func TestClientModeSendsToTheRouteResolveContactRoutesPrefers(t *testing.T) {
	h := newV2ToolHarness(t)
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Alice Example", Number: "+15555550123", LegacyThreadID: "2957", RemoteThreadID: "2957", InAddressBook: true},
	})
	tools := routeTools(h.app, v2PrimaryClientOptions(t, h))

	match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Alice"}))
	if match.PreferredReplyConversationID != threads["Alice Example"] {
		t.Fatalf("preferred_reply_conversation_id = %q, want the v2 conversation %q", match.PreferredReplyConversationID, threads["Alice Example"])
	}
	for _, route := range match.Routes {
		if route.Conversation.ConversationID != threads["Alice Example"] {
			t.Fatalf("route conversation_id = %q, want only %q; routes=%+v", route.Conversation.ConversationID, threads["Alice Example"], match.Routes)
		}
	}

	sent := callRouteTool(t, h.ctx, tools, "send_to_conversation", map[string]any{
		"conversation_id": match.PreferredReplyConversationID,
		"message":         "Here is the link",
		"idempotency_key": "route-send-text",
	})
	if sent.IsError {
		t.Fatalf("send_to_conversation(preferred route) failed: %s", resultText(t, sent))
	}
	if payload := structuredMap(t, sent); payload["ok"] != true || payload["state"] != "confirmed" {
		t.Fatalf("send_to_conversation payload = %v, want a confirmed delivery", payload)
	}
	sentMedia := callRouteTool(t, h.ctx, tools, "send_media_to_conversation", map[string]any{
		"conversation_id": match.PreferredReplyConversationID,
		"file_path":       writeRouteTestImage(t),
		"idempotency_key": "route-send-media",
	})
	if sentMedia.IsError {
		t.Fatalf("send_media_to_conversation(preferred route) failed: %s", resultText(t, sentMedia))
	}
	if payload := structuredMap(t, sentMedia); payload["ok"] != true || payload["state"] != "confirmed" {
		t.Fatalf("send_media_to_conversation payload = %v, want a confirmed delivery", payload)
	}

	if requests := h.sender.snapshotRequests(); len(requests) != 1 || requests[0].Conversation.RemoteID != "2957" || requests[0].Body != "Here is the link" {
		t.Fatalf("text requests = %+v, want one text to Google thread 2957", requests)
	}
	if requests := h.media.snapshotRequests(); len(requests) != 1 || requests[0].ConversationID != "2957" {
		t.Fatalf("media requests = %+v, want one attachment to Google thread 2957", requests)
	}
}

// After a phone change re-numbers Google threads (2026-09-03, issue #177),
// the legacy store still files Alice under thread 2957, while 2957 now names
// Bob's thread and Alice's thread is 3100. Routing Alice by their legacy
// thread number would text Bob, so routes must come from the serving store.
// A thread number is not a conversation ID either: v2 reads accept one as an
// alias (issue #155), and the stale 2957 would name Bob's thread.
func TestResolveContactRoutesNeverRoutesByAReusedGoogleThreadNumber(t *testing.T) {
	h := newV2ToolHarness(t)
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Alice Example", Number: "+15555550123", LegacyThreadID: "2957", RemoteThreadID: "3100", InAddressBook: true},
		{Name: "Bob Example", Number: "+15555550199", RemoteThreadID: "2957"},
	})
	tools := routeTools(h.app, v2PrimaryClientOptions(t, h))

	for _, query := range []string{"Alice", "+15555550123", "5555550123"} {
		t.Run(query, func(t *testing.T) {
			match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": query}))
			if match.PreferredReplyConversationID != threads["Alice Example"] {
				t.Fatalf("preferred_reply_conversation_id = %q, want Alice's thread %q (Bob's is %q)",
					match.PreferredReplyConversationID, threads["Alice Example"], threads["Bob Example"])
			}
			for _, route := range match.Routes {
				if route.Conversation.ConversationID != threads["Alice Example"] {
					t.Fatalf("routes = %+v, want only Alice's thread", match.Routes)
				}
			}
		})
	}

	for _, query := range []string{"2957", "3100"} {
		t.Run("thread number "+query, func(t *testing.T) {
			matches := routeMatches(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": query}))
			if len(matches) != 0 {
				t.Fatalf("routes for thread number %s = %+v, want none (Alice's thread is %q, Bob's %q)",
					query, matches, threads["Alice Example"], threads["Bob Example"])
			}
		})
	}

	match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Alice"}))
	sent := callRouteTool(t, h.ctx, tools, "send_to_conversation", map[string]any{
		"conversation_id": match.PreferredReplyConversationID,
		"message":         "for Alice",
		"idempotency_key": "reused-thread-1",
	})
	if sent.IsError {
		t.Fatalf("send_to_conversation failed: %s", resultText(t, sent))
	}
	if requests := h.sender.snapshotRequests(); len(requests) != 1 || requests[0].Conversation.RemoteID != "3100" {
		t.Fatalf("text requests = %+v, want one text to Alice's thread 3100", requests)
	}
}

// A person missing from the address book and named in no v2 thread is still
// named in their legacy thread. The tool reads their number there and finds
// their v2 thread by it, so the route is one the outbox accepts, not the
// legacy thread number.
func TestResolveContactRoutesFindsAPersonNamedOnlyInALegacyThread(t *testing.T) {
	h := newV2ToolHarness(t)
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Carol Example", Number: "+15555550177", LegacyThreadID: "3101", RemoteThreadID: "3102", NamelessInV2: true},
		{Name: "Bob Example", Number: "+15555550199", RemoteThreadID: "3101"},
	})
	tools := routeTools(h.app, v2PrimaryClientOptions(t, h))

	match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Carol"}))
	if match.PreferredReplyConversationID != threads["Carol Example"] {
		t.Fatalf("preferred_reply_conversation_id = %q, want Carol's v2 thread %q (Bob's is %q)",
			match.PreferredReplyConversationID, threads["Carol Example"], threads["Bob Example"])
	}
	for _, route := range match.Routes {
		if route.Conversation.ConversationID != threads["Carol Example"] {
			t.Fatalf("routes = %+v, want only Carol's thread", match.Routes)
		}
	}
}

// In-process serving (the app's own MCP endpoint, or `serve --transports`)
// takes the same IDs as client mode. send_media_to_conversation looked the ID
// up in the legacy store before it reached the v2 outbox, so on a v2-primary
// install it refused every ID the read tools return ("failed to load
// conversation"), while send_to_conversation took them. Neither may take a
// Google thread number: 2957 is Alice's legacy thread and Bob's thread now.
func TestInProcessSendsTakeTheIDsResolveContactRoutesReturns(t *testing.T) {
	h := newV2ToolHarness(t)
	h.deps.V2Primary = true
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Alice Example", Number: "+15555550123", LegacyThreadID: "2957", RemoteThreadID: "3100", InAddressBook: true},
		{Name: "Bob Example", Number: "+15555550199", RemoteThreadID: "2957"},
	})
	tools := routeTools(h.app, Options{Reads: v2read.New(h.deps.V2Store), V2Primary: true, V2: &h.deps})

	match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Alice"}))
	if match.PreferredReplyConversationID != threads["Alice Example"] {
		t.Fatalf("preferred_reply_conversation_id = %q, want Alice's thread %q", match.PreferredReplyConversationID, threads["Alice Example"])
	}
	file := writeRouteTestImage(t)
	sends := map[string]func(conversationID, key string) *mcp.CallToolResult{
		"send_to_conversation": func(conversationID, key string) *mcp.CallToolResult {
			return callRouteTool(t, h.ctx, tools, "send_to_conversation", map[string]any{
				"conversation_id": conversationID, "message": "for Alice", "idempotency_key": key,
			})
		},
		"send_media_to_conversation": func(conversationID, key string) *mcp.CallToolResult {
			return callRouteTool(t, h.ctx, tools, "send_media_to_conversation", map[string]any{
				"conversation_id": conversationID, "file_path": file, "idempotency_key": key,
			})
		},
	}
	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			sent := send(match.PreferredReplyConversationID, "in-process-"+name)
			if sent.IsError {
				t.Fatalf("%s(preferred route) failed: %s", name, resultText(t, sent))
			}
			if payload := v2ToolPayload(t, sent); payload["ok"] != true || payload["state"] != "confirmed" {
				t.Fatalf("%s payload = %v, want a confirmed delivery", name, payload)
			}
			if refused := send("2957", "in-process-2957-"+name); !refused.IsError {
				t.Fatalf("%s(2957) = %v, want a refusal", name, v2ToolPayload(t, refused))
			}
		})
	}
	if requests := h.sender.snapshotRequests(); len(requests) != 1 || requests[0].Conversation.RemoteID != "3100" {
		t.Fatalf("text requests = %+v, want one to Alice's thread 3100", requests)
	}
	if requests := h.media.snapshotRequests(); len(requests) != 1 || requests[0].ConversationID != "3100" {
		t.Fatalf("media requests = %+v, want one to Alice's thread 3100", requests)
	}
}

// In client mode this process holds no transports, so whether WhatsApp or
// Signal can send is the running app's answer. This process's own bridges
// always answer "not connected".
func TestResolveContactRoutesClientModeAsksTheAppWhichPlatformsCanSend(t *testing.T) {
	a := testApp(t)
	now := time.Now().UnixMilli()
	for _, conversation := range []*db.Conversation{
		{ConversationID: "whatsapp:15551230000@s.whatsapp.net", Name: "Leigh Gibson", Participants: `[{"name":"Leigh Gibson","number":"+15551230000"}]`, LastMessageTS: now, SourcePlatform: "whatsapp"},
		{ConversationID: "signal:+15551230000", Name: "Leigh Gibson", Participants: `[{"name":"Leigh Gibson","number":"+15551230000"}]`, LastMessageTS: now + 1, SourcePlatform: "signal"},
	} {
		if err := a.Store.UpsertConversation(conversation); err != nil {
			t.Fatalf("seed %s: %v", conversation.ConversationID, err)
		}
	}
	originalWhatsAppStatus, originalSignalStatus := whatsAppStatus, signalStatus
	whatsAppStatus = func(*app.App) whatsapplive.StatusSnapshot {
		t.Error("client mode asked this process's WhatsApp bridge for its status")
		return whatsapplive.StatusSnapshot{}
	}
	signalStatus = func(*app.App) signallive.StatusSnapshot {
		t.Error("client mode asked this process's Signal bridge for its status")
		return signallive.StatusSnapshot{}
	}
	t.Cleanup(func() { whatsAppStatus, signalStatus = originalWhatsAppStatus, originalSignalStatus })

	sendable := func(match resolvedRouteMatch) map[string]bool {
		byPlatform := map[string]bool{}
		for _, route := range match.Routes {
			byPlatform[route.Conversation.SourcePlatform] = route.Sendable
		}
		return byPlatform
	}

	status := http.NewServeMux()
	status.HandleFunc("/api/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"connected": true,
			"whatsapp":  map[string]any{"connected": true, "paired": true},
			"signal":    map[string]any{"connected": false, "paired": true},
		})
	})
	tools := routeTools(a, Options{Reads: a.Store, Daemon: daemonClientFor(t, status)})
	match := onlyRouteMatch(t, callRouteTool(t, context.Background(), tools, "resolve_contact_routes", map[string]any{"query": "Leigh"}))
	if got := sendable(match); !got["whatsapp"] || got["signal"] {
		t.Fatalf("sendable by platform = %v, want the app's answer (whatsapp yes, signal no)", got)
	}
	if match.PreferredReplyConversationID != "whatsapp:15551230000@s.whatsapp.net" {
		t.Fatalf("preferred_reply_conversation_id = %q, want the connected WhatsApp thread", match.PreferredReplyConversationID)
	}

	// With the app down nothing can send through it.
	tools = routeTools(a, Options{Reads: a.Store, Daemon: deadDaemonClient()})
	match = onlyRouteMatch(t, callRouteTool(t, context.Background(), tools, "resolve_contact_routes", map[string]any{"query": "Leigh"}))
	if got := sendable(match); got["whatsapp"] || got["signal"] || match.PreferredReplyConversationID != "" {
		t.Fatalf("app down: sendable = %v, preferred = %q, want no sendable WhatsApp or Signal route", got, match.PreferredReplyConversationID)
	}
}
