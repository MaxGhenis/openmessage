package tools

import (
	"context"
	"encoding/json"
	"errors"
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
//
// SentAs, with a legacy thread, adds a message they sent there under that
// name, as before the address book renamed them. TitleOnlyInV2 gives the v2
// thread their name as its title and no one but the owner as a member, as
// migration leaves a thread whose legacy participant list was empty.
type routeFixturePerson struct {
	Name           string
	Number         string
	LegacyThreadID string
	RemoteThreadID string
	InAddressBook  bool
	NamelessInV2   bool
	SentAs         string
	TitleOnlyInV2  bool
}

// seedRouteFixture writes people into the legacy store and the v2 store and
// returns each v2 thread's conversation ID by name. It writes legacy rows in
// order, so a later person under the same thread number overwrites an
// earlier one, as the 2026-09-03 re-numbering overwrote legacy rows.
func seedRouteFixture(t *testing.T, legacy *db.Store, store *sqlite.Store, people []routeFixturePerson) map[string]string {
	t.Helper()
	now := time.Now().UnixMilli()
	seedV2Account(t, store, routeFixtureAccount, "google_messages")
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
		if person.LegacyThreadID != "" && person.SentAs != "" {
			if err := legacy.UpsertMessage(&db.Message{
				MessageID: "sent-as-" + person.LegacyThreadID, ConversationID: person.LegacyThreadID,
				SenderName: person.SentAs, SenderNumber: person.Number, Body: "fixture",
				TimestampMS: lastMS, Status: "delivered", SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("seed legacy message from %q: %v", person.SentAs, err)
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
		// v2 conversation IDs outlive a re-numbering; only the remote ID
		// moves. Derive the ID from the person, not the thread number.
		thread := v2FixtureThread{
			AccountID: routeFixtureAccount, RemoteID: person.RemoteThreadID,
			ConversationID: v2keys.DeriveID("conversation", routeFixtureAccount, "fixture:"+person.Name),
			Kind:           sqlite.ConversationKindDirect, LastMS: lastMS,
			Members: []string{self.IdentityID},
		}
		if person.TitleOnlyInV2 {
			thread.Title = person.Name
		} else {
			displayName := person.Name
			if person.NamelessInV2 {
				displayName = ""
			}
			thread.Members = append(thread.Members, seedV2Identity(t, store, routeFixtureAccount, person.Number, displayName))
		}
		threads[person.Name] = seedV2Thread(t, store, thread)
	}
	return threads
}

// seedV2Account adds a v2 account for one platform bridge.
func seedV2Account(t *testing.T, store *sqlite.Store, accountID, bridgeKey string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: accountID, BridgeKey: bridgeKey, DisplayName: accountID,
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertAccount(%s): %v", accountID, err)
	}
}

// seedV2Identity adds someone known by an E.164 number to a v2 account and
// returns their identity ID.
func seedV2Identity(t *testing.T, store *sqlite.Store, accountID, number, name string) string {
	t.Helper()
	now := time.Now().UnixMilli()
	identityID := v2keys.DeriveID("identity", accountID, "fixture:"+number)
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID: identityID, AccountID: accountID, Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: number, RawValue: number, DisplayName: name,
		MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertIdentity(%s): %v", number, err)
	}
	return identityID
}

// v2FixtureThread is one v2 conversation. Members are identity IDs that
// already exist.
type v2FixtureThread struct {
	AccountID      string
	ConversationID string
	RemoteID       string
	Title          string
	Kind           sqlite.ConversationKind
	LastMS         int64
	Members        []string
}

// seedV2Thread writes a v2 conversation and its members and returns its ID.
func seedV2Thread(t *testing.T, store *sqlite.Store, thread v2FixtureThread) string {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: thread.ConversationID, AccountID: thread.AccountID,
		RemoteConversationID: thread.RemoteID, Kind: thread.Kind, Title: thread.Title,
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: thread.LastMS, CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertConversation(%s): %v", thread.ConversationID, err)
	}
	members := make([]sqlite.ConversationParticipant, 0, len(thread.Members))
	for _, identityID := range thread.Members {
		members = append(members, sqlite.ConversationParticipant{
			AccountID: thread.AccountID, ConversationID: thread.ConversationID, IdentityID: identityID,
			Role: sqlite.ParticipantRoleMember, IsActive: true,
		})
	}
	if err := store.ReplaceConversationParticipants(thread.ConversationID, members); err != nil {
		t.Fatalf("ReplaceConversationParticipants(%s): %v", thread.ConversationID, err)
	}
	return thread.ConversationID
}

// v2PrimaryClientOptions wires the tools the way `serve --mcp-stdio` does on a
// v2-primary install: reads from the v2 store, and every send through the
// running app's real local API, backed here by the harness's outbox and fake
// transport.
func v2PrimaryClientOptions(t *testing.T, h *v2ToolHarness) Options {
	t.Helper()
	return v2PrimaryClientOptionsWithStatus(t, h, nil)
}

// v2PrimaryClientOptionsWithStatus is v2PrimaryClientOptions with the app's
// /api/status document passed through edit first.
func v2PrimaryClientOptionsWithStatus(t *testing.T, h *v2ToolHarness, edit func(status map[string]any)) Options {
	t.Helper()
	var handler http.Handler = web.APIHandlerWithOptions(h.app.Store, nil, zerolog.Nop(), nil, web.APIOptions{
		V2Primary: true,
		V2: &web.V2Options{
			Service:  h.deps.Service,
			V2Store:  h.deps.V2Store,
			Registry: h.deps.Registry,
		},
	})
	if edit != nil {
		api := handler
		mux := http.NewServeMux()
		mux.Handle("/", api)
		mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
			recorder := httptest.NewRecorder()
			api.ServeHTTP(recorder, r)
			status := map[string]any{}
			if err := json.Unmarshal(recorder.Body.Bytes(), &status); err != nil {
				t.Errorf("decode the app's status: %v", err)
			}
			edit(status)
			_ = json.NewEncoder(w).Encode(status)
		})
		handler = mux
	}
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

// routeMatchFor returns the match whose routes include conversationID.
func routeMatchFor(t *testing.T, matches []resolvedRouteMatch, conversationID string) resolvedRouteMatch {
	t.Helper()
	for _, match := range matches {
		for _, route := range match.Routes {
			if route.Conversation.ConversationID == conversationID {
				return match
			}
		}
	}
	t.Fatalf("no route match holds %q; matches=%+v", conversationID, matches)
	return resolvedRouteMatch{}
}

// requireOnlySendableRoute checks that match has exactly one route, to
// conversationID, and prefers it.
func requireOnlySendableRoute(t *testing.T, match resolvedRouteMatch, conversationID string) {
	t.Helper()
	if match.RouteCount != 1 || len(match.Routes) != 1 {
		t.Fatalf("route_count = %d, routes = %+v, want one route to %q", match.RouteCount, match.Routes, conversationID)
	}
	route := match.Routes[0]
	if route.Conversation.ConversationID != conversationID || !route.Sendable {
		t.Fatalf("route = %+v, want a sendable route to %q", route, conversationID)
	}
	if match.PreferredReplyConversationID != conversationID {
		t.Fatalf("preferred_reply_conversation_id = %q, want %q", match.PreferredReplyConversationID, conversationID)
	}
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
	requireOnlySendableRoute(t, match, threads["Alice Example"])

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
// A thread number is not a conversation ID either. v2 reads accept one as an
// alias (issue #155), and the stale 2957 names Bob's thread. Bob's number
// ends in 2957 too, so a search that read the thread number as part of a
// phone number would also find Bob.
func TestResolveContactRoutesNeverRoutesByAReusedGoogleThreadNumber(t *testing.T) {
	h := newV2ToolHarness(t)
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Alice Example", Number: "+15555550123", LegacyThreadID: "2957", RemoteThreadID: "3100", InAddressBook: true},
		{Name: "Bob Example", Number: "+15555552957", RemoteThreadID: "2957"},
	})
	tools := routeTools(h.app, v2PrimaryClientOptions(t, h))

	for _, query := range []string{"Alice", "+15555550123", "5555550123"} {
		t.Run(query, func(t *testing.T) {
			match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": query}))
			requireOnlySendableRoute(t, match, threads["Alice Example"])
		})
	}
	t.Run("Bob's phone number", func(t *testing.T) {
		match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "+15555552957"}))
		requireOnlySendableRoute(t, match, threads["Bob Example"])
	})

	for _, query := range []string{"2957", "3100"} {
		t.Run("thread number "+query, func(t *testing.T) {
			result := callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": query})
			if !result.IsError || !strings.Contains(resultText(t, result), "thread number") {
				t.Fatalf("resolve_contact_routes(%s) = %q, want a refusal naming it a thread number (Alice's thread is %q, Bob's %q)",
					query, resultText(t, result), threads["Alice Example"], threads["Bob Example"])
			}
		})
	}

	// The send tools refuse the thread number too, before anything reaches
	// the phone.
	for name, arguments := range map[string]map[string]any{
		"send_to_conversation":       {"conversation_id": "2957", "message": "for Alice", "idempotency_key": "reused-thread-text"},
		"send_media_to_conversation": {"conversation_id": "2957", "file_path": writeRouteTestImage(t), "idempotency_key": "reused-thread-media"},
	} {
		if refused := callRouteTool(t, h.ctx, tools, name, arguments); !refused.IsError {
			t.Fatalf("%s(2957) = %q, want a refusal", name, resultText(t, refused))
		}
	}
	if texts, media := h.sender.snapshotRequests(), h.media.snapshotRequests(); len(texts) != 0 || len(media) != 0 {
		t.Fatalf("requests after sends to 2957: texts %+v, media %+v, want none", texts, media)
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

// The tool finds a person by each place their name is on record, and each
// path alone must find them, so each person here is named in one place only.
// It never routes by a legacy thread number: Carol's legacy thread 3101 is
// Bob's thread now.
//
//   - Vera is named only in the v2 store.
//   - Abe is named only in the address book; their v2 thread has their number.
//   - Carol is named only in her legacy thread's participant list. A v2 group
//     titled "Caroling Club" also matches "Carol" and must not hide her.
//   - Margaret sent a message as Peggy before the address book renamed them.
//   - A v2 conversation ID names its own conversation.
func TestResolveContactRoutesFindsAPersonByEachPlaceTheirNameIsOnRecord(t *testing.T) {
	h := newV2ToolHarness(t)
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Vera Example", Number: "+15555550141", RemoteThreadID: "3001"},
		{Name: "Abe Example", Number: "+15555550142", RemoteThreadID: "3002", InAddressBook: true, NamelessInV2: true},
		{Name: "Carol Example", Number: "+15555550177", LegacyThreadID: "3101", RemoteThreadID: "3102", NamelessInV2: true},
		{Name: "Bob Example", Number: "+15555550199", RemoteThreadID: "3101"},
		{Name: "Margaret Example", Number: "+15555550144", LegacyThreadID: "3201", RemoteThreadID: "3202", InAddressBook: true, SentAs: "Peggy"},
	})
	group := seedV2Thread(t, h.deps.V2Store, v2FixtureThread{
		AccountID: routeFixtureAccount, ConversationID: v2keys.DeriveID("conversation", routeFixtureAccount, "fixture:Caroling Club"),
		RemoteID: "3301", Title: "Caroling Club", Kind: sqlite.ConversationKindGroup, LastMS: time.Now().UnixMilli() + 1000,
		Members: []string{"identity-self", seedV2Identity(t, h.deps.V2Store, routeFixtureAccount, "+15555550141", "Vera Example")},
	})
	tools := routeTools(h.app, v2PrimaryClientOptions(t, h))
	resolve := func(t *testing.T, query string) []resolvedRouteMatch {
		t.Helper()
		return routeMatches(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": query}))
	}

	for _, tc := range []struct{ query, person string }{
		{"Abe", "Abe Example"},
		{"Peggy", "Margaret Example"},
		{threads["Abe Example"], "Abe Example"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			matches := resolve(t, tc.query)
			if len(matches) != 1 {
				t.Fatalf("matches = %+v, want only %s", matches, tc.person)
			}
			requireOnlySendableRoute(t, matches[0], threads[tc.person])
		})
	}
	// Vera is also in the Caroling Club, so a search for her finds the
	// group's route as well as her own thread.
	t.Run("Vera", func(t *testing.T) {
		matches := resolve(t, "Vera")
		if len(matches) != 2 {
			t.Fatalf("matches = %+v, want Vera's thread and the Caroling Club", matches)
		}
		requireOnlySendableRoute(t, routeMatchFor(t, matches, threads["Vera Example"]), threads["Vera Example"])
		requireOnlySendableRoute(t, routeMatchFor(t, matches, group), group)
	})
	t.Run("Carol", func(t *testing.T) {
		matches := resolve(t, "Carol")
		if len(matches) != 2 {
			t.Fatalf("matches = %+v, want Carol and the Caroling Club", matches)
		}
		requireOnlySendableRoute(t, routeMatchFor(t, matches, threads["Carol Example"]), threads["Carol Example"])
		requireOnlySendableRoute(t, routeMatchFor(t, matches, group), group)
	})
}

// In-process serving (the app's own MCP endpoint, or `serve --transports`)
// takes the same IDs as client mode. send_media_to_conversation looked the ID
// up in the legacy store before it reached the v2 outbox, so on a v2-primary
// install it refused every ID the read tools return ("failed to load
// conversation"), while send_to_conversation took them. Neither may take a
// Google thread number: 2957 is Alice's legacy thread and Bob's thread now.
//
// Production passes V2Primary in Options only, and RegisterWithOptions copies
// it into the send tools' dependencies, so the harness's dependencies here
// leave it unset.
func TestInProcessSendsTakeTheIDsResolveContactRoutesReturns(t *testing.T) {
	h := newV2ToolHarness(t)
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

// send_media_to_conversation reads the target's platform from the store whose
// IDs it takes. WhatsApp takes an animated GIF only after ffmpeg converts it,
// so with no ffmpeg the tool must refuse a GIF to a v2 WhatsApp thread before
// it queues anything.
func TestInProcessMediaSendChecksTheV2ThreadsPlatform(t *testing.T) {
	h := newV2ToolHarness(t)
	seedV2Account(t, h.deps.V2Store, "whatsapp-primary", "whatsmeow")
	thread := seedV2Thread(t, h.deps.V2Store, v2FixtureThread{
		AccountID: "whatsapp-primary", ConversationID: v2keys.DeriveID("conversation", "whatsapp-primary", "fixture:Alice"),
		RemoteID: "15555550123@s.whatsapp.net", Kind: sqlite.ConversationKindDirect, LastMS: time.Now().UnixMilli(),
		Members: []string{seedV2Identity(t, h.deps.V2Store, "whatsapp-primary", "+15555550123", "Alice Example")},
	})
	t.Setenv("OPENMESSAGE_FFMPEG_PATH", filepath.Join(t.TempDir(), "no-ffmpeg"))
	gif := filepath.Join(t.TempDir(), "wave.gif")
	if err := os.WriteFile(gif, []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), 0o600); err != nil {
		t.Fatal(err)
	}
	tools := routeTools(h.app, Options{Reads: v2read.New(h.deps.V2Store), V2Primary: true, V2: &h.deps})

	sent := callRouteTool(t, h.ctx, tools, "send_media_to_conversation", map[string]any{
		"conversation_id": thread, "file_path": gif, "idempotency_key": "whatsapp-gif",
	})
	if !sent.IsError || !strings.Contains(resultText(t, sent), "ffmpeg is required") {
		t.Fatalf("send_media_to_conversation(GIF to WhatsApp) = %q, want the ffmpeg refusal", resultText(t, sent))
	}
	if requests := h.media.snapshotRequests(); len(requests) != 0 {
		t.Fatalf("media requests = %+v, want none", requests)
	}
}

// A route can lead the wrong way even when its ID is valid, and the tool
// must not recommend it.
//
//   - Dana's v2 thread has a title and no member but the owner, as
//     migration leaves a thread whose legacy participant list was empty.
//     Before a Google send, the dispatcher checks the thread's members
//     against the phone, but it lets a thread with none through. Thread
//     2957 is Bob's now, so a send there would reach Bob.
//   - Erin's old thread lost its thread number to another conversation
//     (displaced), and the outbox refuses it. Erin's new thread is the route.
func TestResolveContactRoutesWithholdsRoutesThatCannotReachThePerson(t *testing.T) {
	h := newV2ToolHarness(t)
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Dana Example", Number: "+15555550155", RemoteThreadID: "2957", TitleOnlyInV2: true},
		{Name: "Erin Example", Number: "+15555550166", RemoteThreadID: "3301"},
	})
	now := time.Now().UnixMilli()
	oldErin := seedV2Thread(t, h.deps.V2Store, v2FixtureThread{
		AccountID: routeFixtureAccount, ConversationID: v2keys.DeriveID("conversation", routeFixtureAccount, "fixture:Erin's old thread"),
		RemoteID: "3300", Kind: sqlite.ConversationKindDirect, LastMS: now + 1000,
		Members: []string{"identity-self", seedV2Identity(t, h.deps.V2Store, routeFixtureAccount, "+15555550166", "Erin Example")},
	})
	if displaced, err := h.deps.V2Store.DisplaceConversationRemoteID(routeFixtureAccount, "3300", now); err != nil || !displaced {
		t.Fatalf("DisplaceConversationRemoteID(3300) = %t, %v; want Erin's old thread displaced", displaced, err)
	}
	tools := routeTools(h.app, v2PrimaryClientOptions(t, h))

	dana := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Dana"}))
	if len(dana.Routes) != 1 || dana.Routes[0].Conversation.ConversationID != threads["Dana Example"] {
		t.Fatalf("Dana's routes = %+v, want their one thread", dana.Routes)
	}
	if route := dana.Routes[0]; route.Sendable || route.NotSendableBecause == "" || dana.PreferredReplyConversationID != "" {
		t.Fatalf("Dana's route = %+v, preferred %q; want it unsendable, with a reason, and not preferred", route, dana.PreferredReplyConversationID)
	}

	erin := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Erin"}))
	if erin.RouteCount != 2 || len(erin.Routes) != 2 {
		t.Fatalf("Erin's routes = %+v, want the old and the new thread", erin.Routes)
	}
	for _, route := range erin.Routes {
		switch route.Conversation.ConversationID {
		case oldErin:
			if route.Sendable || route.NotSendableBecause == "" {
				t.Fatalf("Erin's displaced thread = %+v, want it unsendable, with a reason", route)
			}
		case threads["Erin Example"]:
			if !route.Sendable {
				t.Fatalf("Erin's new thread = %+v, want it sendable", route)
			}
		default:
			t.Fatalf("Erin's routes = %+v, want only Erin's threads", erin.Routes)
		}
	}
	if erin.PreferredReplyConversationID != threads["Erin Example"] {
		t.Fatalf("Erin's preferred route = %q, want the new thread %q (old %q)", erin.PreferredReplyConversationID, threads["Erin Example"], oldErin)
	}

	// The send tools refuse the IDs the route tool withholds, in client mode
	// and in-process alike.
	inProcess := routeTools(h.app, Options{Reads: v2read.New(h.deps.V2Store), V2Primary: true, V2: &h.deps})
	for shape, sendTools := range map[string]*server.MCPServer{"client": tools, "in-process": inProcess} {
		for who, conversationID := range map[string]string{
			"Dana":              threads["Dana Example"],
			"Dana, padded":      " " + threads["Dana Example"] + "\n",
			"Erin's old thread": oldErin,
		} {
			for name, arguments := range map[string]map[string]any{
				"send_to_conversation":       {"conversation_id": conversationID, "message": "hello", "idempotency_key": shape + who + "text"},
				"send_media_to_conversation": {"conversation_id": conversationID, "file_path": writeRouteTestImage(t), "idempotency_key": shape + who + "media"},
			} {
				refused := callRouteTool(t, h.ctx, sendTools, name, arguments)
				if !refused.IsError || !strings.Contains(resultText(t, refused), "Won't send to conversation "+strings.TrimSpace(conversationID)) {
					t.Fatalf("%s %s to %s = %q, want a refusal", shape, name, who, resultText(t, refused))
				}
			}
		}
	}
	if texts, media := h.sender.snapshotRequests(), h.media.snapshotRequests(); len(texts) != 0 || len(media) != 0 {
		t.Fatalf("requests = texts %+v, media %+v, want none", texts, media)
	}
}

// A client pinned to another data directory reads another store, while
// its sends go to the running app. Migrated stores derive a Google
// conversation's ID from its thread number, so an ID read here can name
// someone else's thread in the app's store. The tool must not call any
// route sendable, and the conversation send tools must refuse before they
// submit. A client that reads the legacy store while the app reads v2
// gets IDs the app refuses, so its routes aren't sendable either.
func TestClientModeRefusesAnAppThatServesAnotherStore(t *testing.T) {
	h := newV2ToolHarness(t)
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Alice Example", Number: "+15555550123", RemoteThreadID: "2957", InAddressBook: true},
	})
	appDataDir := t.TempDir()
	options := v2PrimaryClientOptionsWithStatus(t, h, func(status map[string]any) {
		status["auth"] = map[string]any{"data_dir": appDataDir}
	})
	options.DataDir = t.TempDir()
	tools := routeTools(h.app, options)

	resolved := callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Alice"})
	match := onlyRouteMatch(t, resolved)
	if len(match.Routes) != 1 || match.Routes[0].Sendable || match.PreferredReplyConversationID != "" {
		t.Fatalf("routes = %+v, preferred %q; want Alice's thread listed but not sendable", match.Routes, match.PreferredReplyConversationID)
	}
	if reason, _ := structuredMap(t, resolved)["send_blocked_reason"].(string); !strings.Contains(reason, appDataDir) {
		t.Fatalf("send_blocked_reason = %q, want it to name the app's data directory %s", reason, appDataDir)
	}
	for name, arguments := range map[string]map[string]any{
		"send_to_conversation":       {"conversation_id": threads["Alice Example"], "message": "for Alice", "idempotency_key": "other-store-text"},
		"send_media_to_conversation": {"conversation_id": threads["Alice Example"], "file_path": writeRouteTestImage(t), "idempotency_key": "other-store-media"},
	} {
		refused := callRouteTool(t, h.ctx, tools, name, arguments)
		if !refused.IsError || !strings.Contains(resultText(t, refused), appDataDir) {
			t.Fatalf("%s = %q, want a refusal naming the app's data directory", name, resultText(t, refused))
		}
	}
	if texts, media := h.sender.snapshotRequests(), h.media.snapshotRequests(); len(texts) != 0 || len(media) != 0 {
		t.Fatalf("requests = texts %+v, media %+v, want none", texts, media)
	}

	legacyReads := v2PrimaryClientOptions(t, h)
	legacyReads.Reads, legacyReads.V2Primary = h.app.Store, false
	if err := h.app.Store.UpsertConversation(&db.Conversation{
		ConversationID: "2957", Name: "Alice Example", LastMessageTS: time.Now().UnixMilli(), SourcePlatform: "sms",
		Participants: `[{"name":"Alice Example","number":"+15555550123"}]`,
	}); err != nil {
		t.Fatal(err)
	}
	resolved = callRouteTool(t, h.ctx, routeTools(h.app, legacyReads), "resolve_contact_routes", map[string]any{"query": "Alice"})
	match = onlyRouteMatch(t, resolved)
	if len(match.Routes) != 1 || match.Routes[0].Sendable || match.PreferredReplyConversationID != "" {
		t.Fatalf("legacy reads against a v2 app: routes = %+v, preferred %q; want none sendable", match.Routes, match.PreferredReplyConversationID)
	}
	if reason, _ := structuredMap(t, resolved)["send_blocked_reason"].(string); !strings.Contains(reason, "this MCP server reads the legacy store") {
		t.Fatalf("send_blocked_reason = %q, want it to say this server reads the legacy store", reason)
	}
	for name, arguments := range map[string]map[string]any{
		"send_to_conversation":       {"conversation_id": "2957", "message": "for Alice", "idempotency_key": "other-mode-text"},
		"send_media_to_conversation": {"conversation_id": "2957", "file_path": writeRouteTestImage(t), "idempotency_key": "other-mode-media"},
	} {
		refused := callRouteTool(t, h.ctx, routeTools(h.app, legacyReads), name, arguments)
		if !refused.IsError || !strings.Contains(resultText(t, refused), "this MCP server reads the legacy store") {
			t.Fatalf("%s from legacy reads to a v2 app = %q, want a refusal that names the store mismatch", name, resultText(t, refused))
		}
	}
	if texts, media := h.sender.snapshotRequests(), h.media.snapshotRequests(); len(texts) != 0 || len(media) != 0 {
		t.Fatalf("requests after the store-mismatch sends = texts %+v, media %+v, want none", texts, media)
	}

	v2Reads := v2PrimaryClientOptionsWithStatus(t, h, func(status map[string]any) {
		status["v2_primary"] = false
	})
	resolved = callRouteTool(t, h.ctx, routeTools(h.app, v2Reads), "resolve_contact_routes", map[string]any{"query": "Alice"})
	match = onlyRouteMatch(t, resolved)
	if len(match.Routes) != 1 || match.Routes[0].Sendable || match.PreferredReplyConversationID != "" {
		t.Fatalf("v2 reads against a legacy app: routes = %+v, preferred %q; want none sendable", match.Routes, match.PreferredReplyConversationID)
	}
	if reason, _ := structuredMap(t, resolved)["send_blocked_reason"].(string); !strings.Contains(reason, "this MCP server reads the v2 store") {
		t.Fatalf("send_blocked_reason = %q, want it to say this server reads the v2 store", reason)
	}
}

// In mirror mode the app reads the legacy store and sends through the v2
// outbox, which takes legacy IDs. The routes must carry Alice's legacy ID,
// not her v2 conversation's.
func TestResolveContactRoutesInMirrorModeReturnsLegacyIDs(t *testing.T) {
	h := newV2ToolHarness(t)
	threads := seedRouteFixture(t, h.app.Store, h.deps.V2Store, []routeFixturePerson{
		{Name: "Alice Example", Number: "+15555550123", LegacyThreadID: "3100", RemoteThreadID: "3100", InAddressBook: true},
	})
	tools := routeTools(h.app, Options{Reads: h.app.Store, V2: &h.deps})

	match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Alice"}))
	if match.PreferredReplyConversationID != "3100" {
		t.Fatalf("preferred_reply_conversation_id = %q, want Alice's legacy ID 3100 (v2 ID %q)", match.PreferredReplyConversationID, threads["Alice Example"])
	}
	requireOnlySendableRoute(t, match, "3100")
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

	for _, tc := range []struct {
		name             string
		whatsApp, signal bool
		wantPreferred    string
	}{
		{"WhatsApp connected", true, false, "whatsapp:15551230000@s.whatsapp.net"},
		{"Signal connected", false, true, "signal:+15551230000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := routeTools(a, Options{Reads: a.Store, Daemon: daemonClientFor(t, platformStatus(tc.whatsApp, tc.signal, false))})
			match := onlyRouteMatch(t, callRouteTool(t, context.Background(), tools, "resolve_contact_routes", map[string]any{"query": "Leigh"}))
			requirePlatformSendability(t, match, tc.whatsApp, tc.signal)
			if match.PreferredReplyConversationID != tc.wantPreferred {
				t.Fatalf("preferred_reply_conversation_id = %q, want %q", match.PreferredReplyConversationID, tc.wantPreferred)
			}
		})
	}

	t.Run("app down", func(t *testing.T) {
		tools := routeTools(a, Options{Reads: a.Store, Daemon: deadDaemonClient()})
		match := onlyRouteMatch(t, callRouteTool(t, context.Background(), tools, "resolve_contact_routes", map[string]any{"query": "Leigh"}))
		requirePlatformSendability(t, match, false, false)
		if match.PreferredReplyConversationID != "" {
			t.Fatalf("preferred_reply_conversation_id = %q, want none with the app down", match.PreferredReplyConversationID)
		}
	})
}

// A v2-primary client asks the app the same way, for routes read from the v2
// store.
func TestResolveContactRoutesV2ClientAsksTheAppWhichPlatformsCanSend(t *testing.T) {
	h := newV2ToolHarness(t)
	now := time.Now().UnixMilli()
	for _, account := range []struct{ id, bridgeKey, remoteID string }{
		{"whatsapp-primary", "whatsmeow", "15551230000@s.whatsapp.net"},
		{"signal-primary", "signal_cli", "+15551230000"},
	} {
		seedV2Account(t, h.deps.V2Store, account.id, account.bridgeKey)
		seedV2Thread(t, h.deps.V2Store, v2FixtureThread{
			AccountID: account.id, ConversationID: v2keys.DeriveID("conversation", account.id, "fixture:Leigh"),
			RemoteID: account.remoteID, Kind: sqlite.ConversationKindDirect, LastMS: now,
			Members: []string{seedV2Identity(t, h.deps.V2Store, account.id, "+15551230000", "Leigh Gibson")},
		})
	}
	for _, tc := range []struct {
		name             string
		whatsApp, signal bool
	}{
		{"WhatsApp connected", true, false},
		{"Signal connected", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := routeTools(h.app, Options{
				Reads:     v2read.New(h.deps.V2Store),
				V2Primary: true,
				Daemon:    daemonClientFor(t, platformStatus(tc.whatsApp, tc.signal, true)),
			})
			match := onlyRouteMatch(t, callRouteTool(t, h.ctx, tools, "resolve_contact_routes", map[string]any{"query": "Leigh"}))
			requirePlatformSendability(t, match, tc.whatsApp, tc.signal)
		})
	}
}

// platformStatus is an app's /api/status document with the given platforms
// connected.
func platformStatus(whatsApp, signal, v2Primary bool) http.Handler {
	status := http.NewServeMux()
	status.HandleFunc("/api/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"connected":  true,
			"v2_primary": v2Primary,
			"whatsapp":   map[string]any{"connected": whatsApp, "paired": true},
			"signal":     map[string]any{"connected": signal, "paired": true},
		})
	})
	return status
}

// requirePlatformSendability checks that match has exactly one WhatsApp and
// one Signal route, each sendable as wanted.
func requirePlatformSendability(t *testing.T, match resolvedRouteMatch, whatsApp, signal bool) {
	t.Helper()
	byPlatform := map[string]bool{}
	for _, route := range match.Routes {
		if _, twice := byPlatform[route.Conversation.SourcePlatform]; twice {
			t.Fatalf("routes = %+v, want one per platform", match.Routes)
		}
		byPlatform[route.Conversation.SourcePlatform] = route.Sendable
	}
	sendable, hasWhatsApp := byPlatform["whatsapp"]
	if !hasWhatsApp || sendable != whatsApp {
		t.Fatalf("routes = %+v, want a WhatsApp route with sendable %t", match.Routes, whatsApp)
	}
	sendable, hasSignal := byPlatform["signal"]
	if !hasSignal || sendable != signal {
		t.Fatalf("routes = %+v, want a Signal route with sendable %t", match.Routes, signal)
	}
	if len(byPlatform) != 2 {
		t.Fatalf("routes = %+v, want only WhatsApp and Signal", match.Routes)
	}
}

func TestSendMediaToConversationRefusesSimultaneousGoogleRosterSwapAfterPreflight(t *testing.T) {
	h := newV2ToolHarness(t)
	const legacyID = "google-mcp-media-swap-group"
	groupV2ID := v2keys.DeriveID("conversation", routeFixtureAccount, legacyID)
	const ts = int64(1_700_000_000_000)

	seedV2Account(t, h.deps.V2Store, routeFixtureAccount, "google_messages")
	aliceID := seedV2Identity(t, h.deps.V2Store, routeFixtureAccount, "+15550001111", "Alice")
	bobID := seedV2Identity(t, h.deps.V2Store, routeFixtureAccount, "+15550002222", "Bob")
	carolID := seedV2Identity(t, h.deps.V2Store, routeFixtureAccount, "+15550003333", "Carol")
	seedV2Thread(t, h.deps.V2Store, v2FixtureThread{
		AccountID:      routeFixtureAccount,
		ConversationID: groupV2ID,
		RemoteID:       legacyID,
		Kind:           sqlite.ConversationKindGroup,
		Title:          "Alice and Carol",
		LastMS:         ts,
		Members:        []string{aliceID, carolID},
	})
	if err := h.app.Store.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Alice and Carol",
		IsGroup:        true,
		Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"}]`,
		LastMessageTS:  ts,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	swapped := false
	afterMCPMediaPreflightHook = func(convID string) {
		if convID != legacyID || swapped {
			return
		}
		swapped = true
		if err := h.app.Store.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice and Bob",
			IsGroup:        true,
			Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Bob","number":"+15550002222"}]`,
			LastMessageTS:  ts + 1_000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Errorf("hook legacy.UpsertConversation(swap): %v", err)
		}
		if err := h.deps.V2Store.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
			{AccountID: routeFixtureAccount, ConversationID: groupV2ID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: routeFixtureAccount, ConversationID: groupV2ID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
		}); err != nil {
			t.Errorf("hook v2.ReplaceConversationParticipants(swap): %v", err)
		}
	}
	t.Cleanup(func() { afterMCPMediaPreflightHook = nil })

	tools := routeTools(h.app, Options{V2: &h.deps})
	sent := callRouteTool(t, h.ctx, tools, "send_media_to_conversation", map[string]any{
		"conversation_id": legacyID,
		"file_path":       writeRouteTestImage(t),
		"idempotency_key": "mcp-media-preflight-swap-key",
	})
	if !sent.IsError || !strings.Contains(resultText(t, sent), sqlite.ErrConversationIdentityConflict.Error()) {
		t.Fatalf("send_media_to_conversation(swap after preflight) = %q, want identity conflict %q", resultText(t, sent), sqlite.ErrConversationIdentityConflict.Error())
	}
	if !swapped {
		t.Fatal("afterMCPMediaPreflightHook did not fire")
	}
	if requests := h.media.snapshotRequests(); len(requests) != 0 {
		t.Fatalf("media requests = %+v, want none", requests)
	}
	outboxRepo, err := sqlite.NewOutboxRepository(h.deps.V2Store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), routeFixtureAccount, "mcp-media-preflight-swap-key"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("FindByIdempotencyKey error = %v, want ErrNotFound", err)
	}
}

func TestDaemonSendMessageRefusesSimultaneousGoogleRosterSwapBetweenEnsureAndSubmit(t *testing.T) {
	h := newV2ToolHarness(t)
	const (
		legacyID = "google-daemon-direct-to-group-swap"
		ts       = int64(1_700_000_000_000)
	)
	threadV2ID := v2keys.DeriveID("conversation", routeFixtureAccount, legacyID)

	seedV2Account(t, h.deps.V2Store, routeFixtureAccount, "google_messages")
	aliceID := seedV2Identity(t, h.deps.V2Store, routeFixtureAccount, "+15550001111", "Alice")
	bobID := seedV2Identity(t, h.deps.V2Store, routeFixtureAccount, "+15550002222", "Bob")
	seedV2Thread(t, h.deps.V2Store, v2FixtureThread{
		AccountID:      routeFixtureAccount,
		ConversationID: threadV2ID,
		RemoteID:       legacyID,
		Kind:           sqlite.ConversationKindDirect,
		Title:          "Alice",
		LastMS:         ts,
		Members:        []string{aliceID},
	})
	if err := h.app.Store.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Alice",
		IsGroup:        false,
		Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS:  ts,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	api := web.APIHandlerWithOptions(h.app.Store, nil, zerolog.Nop(), nil, web.APIOptions{
		V2Primary: false,
		V2: &web.V2Options{
			Service:  h.deps.Service,
			V2Store:  h.deps.V2Store,
			Registry: h.deps.Registry,
		},
	})
	mux := http.NewServeMux()
	mux.Handle("/", api)
	mux.HandleFunc("POST /api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"conversation_id": legacyID,
			"name":            "Alice",
			"source_platform": "sms",
			"is_group":        false,
			"expected_peers":  []string{"+15550001111"},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	swapped := false
	afterDaemonEnsureConversationHook = func(convID string) {
		if convID != legacyID || swapped {
			return
		}
		swapped = true
		if err := h.app.Store.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice and Bob",
			IsGroup:        true,
			Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Bob","number":"+15550002222"}]`,
			LastMessageTS:  ts + 1_000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Errorf("hook legacy.UpsertConversation(swap): %v", err)
		}
		if err := h.deps.V2Store.UpsertConversation(sqlite.Conversation{
			ConversationID:       threadV2ID,
			AccountID:            routeFixtureAccount,
			RemoteConversationID: legacyID,
			Kind:                 sqlite.ConversationKindGroup,
			Title:                "Alice and Bob",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts,
			UpdatedAtMS:          ts + 1_000,
		}); err != nil {
			t.Errorf("hook v2.UpsertConversation(swap): %v", err)
		}
		if err := h.deps.V2Store.ReplaceConversationParticipants(threadV2ID, []sqlite.ConversationParticipant{
			{AccountID: routeFixtureAccount, ConversationID: threadV2ID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: routeFixtureAccount, ConversationID: threadV2ID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
		}); err != nil {
			t.Errorf("hook v2.ReplaceConversationParticipants(swap): %v", err)
		}
	}
	t.Cleanup(func() { afterDaemonEnsureConversationHook = nil })

	daemonClient := &localapi.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	handler := daemonSendMessageHandler(Options{Reads: h.app.Store, Daemon: daemonClient})
	result, err := handler(h.ctx, v2ToolCall(map[string]any{
		"recipient":       "+15550001111",
		"platform":        "sms",
		"message":         "must not reach Bob after daemon ensure swap",
		"idempotency_key": "daemon-sms-ensure-swap-key",
	}))
	if err != nil {
		t.Fatalf("daemonSendMessageHandler() error = %v", err)
	}
	if !result.IsError || !strings.Contains(resultText(t, result), sqlite.ErrConversationIdentityConflict.Error()) {
		t.Fatalf("daemon send_message(swap after ensure) = %q, want identity conflict %q", resultText(t, result), sqlite.ErrConversationIdentityConflict.Error())
	}
	if !swapped {
		t.Fatal("afterDaemonEnsureConversationHook did not fire")
	}
	if requests := h.sender.snapshotRequests(); len(requests) != 0 {
		t.Fatalf("text dispatch requests = %#v, want none", requests)
	}
	outboxRepo, err := sqlite.NewOutboxRepository(h.deps.V2Store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), routeFixtureAccount, "daemon-sms-ensure-swap-key"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("FindByIdempotencyKey error = %v, want ErrNotFound", err)
	}
}

func TestDaemonSendMessageNoteToSelfSucceedsOnLegacyPrimaryOutboxAndRejectsHijack(t *testing.T) {
	h := newV2ToolHarness(t)
	const (
		selfLegacyID = "google-note-to-self-thread"
		selfPhone    = "+15550000000"
		ts           = int64(1_700_000_000_000)
	)
	seedV2Account(t, h.deps.V2Store, routeFixtureAccount, "google_messages")
	selfIdentityID := v2keys.DeriveID("identity", routeFixtureAccount, "e164\x1f"+selfPhone)
	if err := h.deps.V2Store.UpsertIdentity(sqlite.Identity{
		IdentityID:     selfIdentityID,
		AccountID:      routeFixtureAccount,
		Kind:           sqlite.IdentityKind("e164"),
		CanonicalValue: selfPhone,
		RawValue:       selfPhone,
		DisplayName:    "Me",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    ts,
		UpdatedAtMS:    ts,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.app.Store.UpsertConversation(&db.Conversation{
		ConversationID: selfLegacyID,
		Name:           "Me",
		IsGroup:        false,
		Participants:   `[{"name":"Me","number":"` + selfPhone + `","is_me":true}]`,
		LastMessageTS:  ts,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	api := web.APIHandlerWithOptions(h.app.Store, nil, zerolog.Nop(), nil, web.APIOptions{
		V2Primary: false,
		V2: &web.V2Options{
			Service:  h.deps.Service,
			V2Store:  h.deps.V2Store,
			Registry: h.deps.Registry,
		},
	})
	mux := http.NewServeMux()
	mux.Handle("/", api)
	mux.HandleFunc("POST /api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"conversation_id": selfLegacyID,
			"name":            "Me",
			"source_platform": "sms",
			"is_group":        false,
			"expected_peers":  []string{selfPhone},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	daemonClient := &localapi.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	handler := daemonSendMessageHandler(Options{Reads: h.app.Store, Daemon: daemonClient})

	// Unchanged note-to-self thread must succeed through the real verifier + outbox.
	okRes, err := handler(h.ctx, v2ToolCall(map[string]any{
		"recipient":       selfPhone,
		"platform":        "sms",
		"message":         "remember milk",
		"idempotency_key": "daemon-note-to-self-ok",
	}))
	if err != nil {
		t.Fatalf("daemonSendMessageHandler(note-to-self) error = %v", err)
	}
	if okRes.IsError {
		t.Fatalf("daemon send_message(note-to-self) failed: %s", resultText(t, okRes))
	}
	if reqs := h.sender.snapshotRequests(); len(reqs) != 1 || reqs[0].Conversation.RemoteID != selfLegacyID {
		t.Fatalf("note-to-self dispatches = %#v, want 1 to %q", reqs, selfLegacyID)
	}

	// If the conversation now belongs to another person (Alice), a note-to-self
	// submission must still be rejected with identity conflict and zero extra dispatches.
	if err := h.app.Store.UpsertConversation(&db.Conversation{
		ConversationID: selfLegacyID,
		Name:           "Alice",
		IsGroup:        false,
		Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS:  ts + 1_000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	badRes, err := handler(h.ctx, v2ToolCall(map[string]any{
		"recipient":       selfPhone,
		"platform":        "sms",
		"message":         "must not reach Alice",
		"idempotency_key": "daemon-note-to-self-hijacked",
	}))
	if err != nil {
		t.Fatalf("daemonSendMessageHandler(hijacked note-to-self) error = %v", err)
	}
	if !badRes.IsError || !strings.Contains(resultText(t, badRes), sqlite.ErrConversationIdentityConflict.Error()) {
		t.Fatalf("daemon send_message(hijacked note-to-self) = %q, want identity conflict %q", resultText(t, badRes), sqlite.ErrConversationIdentityConflict.Error())
	}
	if reqs := h.sender.snapshotRequests(); len(reqs) != 1 {
		t.Fatalf("dispatches after hijacked note-to-self = %#v, want still 1", reqs)
	}
	outboxRepo, err := sqlite.NewOutboxRepository(h.deps.V2Store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), routeFixtureAccount, "daemon-note-to-self-hijacked"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("FindByIdempotencyKey(hijacked) error = %v, want ErrNotFound", err)
	}
}
