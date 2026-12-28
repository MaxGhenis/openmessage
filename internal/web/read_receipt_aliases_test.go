package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func seedV2ConversationForAliasTest(t *testing.T, v2Store *sqlite.Store, accountID, bridgeKey, convID, remoteID string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   bridgeKey,
		DisplayName: accountID,
		Mode:        sqlite.AccountModeLive,
		ConfigJSON:  "{}",
		CreatedAtMS: now,
		UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertAccount(%s): %v", accountID, err)
	}
	if err := v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID:       convID,
		AccountID:            accountID,
		RemoteConversationID: remoteID,
		Kind:                 sqlite.ConversationKindDirect,
		NotificationMode:     sqlite.NotificationModeAll,
		Title:                convID,
		MetadataJSON:         "{}",
		CreatedAtMS:          now,
		UpdatedAtMS:          now,
	}); err != nil {
		t.Fatalf("UpsertConversation(%s): %v", convID, err)
	}
}

func seedSignalBridgeAliasForTest(t *testing.T, v2Store *sqlite.Store, accountID, personID string, provenance sqlite.IdentityProvenance, values ...string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := v2Store.CreatePerson(sqlite.Person{
		PersonID:    personID,
		DisplayName: personID,
		CreatedAtMS: now,
		UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("CreatePerson(%s): %v", personID, err)
	}
	for _, val := range values {
		key, err := v2keys.IdentityKey(accountID, "signal", val)
		if err != nil {
			t.Fatalf("IdentityKey(%q): %v", val, err)
		}
		id := v2keys.DeriveID("identity", accountID, key.Kind+"\x1f"+key.Canonical)
		if err := v2Store.UpsertIdentity(sqlite.Identity{
			IdentityID:     id,
			AccountID:      accountID,
			Kind:           sqlite.IdentityKind(key.Kind),
			CanonicalValue: key.Canonical,
			RawValue:       val,
			MetadataJSON:   "{}",
			CreatedAtMS:    now,
			UpdatedAtMS:    now,
		}); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", val, err)
		}
		if err := v2Store.LinkIdentityToPerson(sqlite.PersonIdentity{
			IdentityID: id,
			PersonID:   personID,
			Provenance: provenance,
			Confidence: 1.0,
			LinkedAtMS: now,
		}); err != nil {
			t.Fatalf("LinkIdentityToPerson(%s): %v", val, err)
		}
	}
}

func TestReadReceiptWhatsAppLIDAliasLookupAndImmutability(t *testing.T) {
	dataDir := t.TempDir()
	sessDB, err := sql.Open("sqlite", filepath.Join(dataDir, "whatsapp-session.db"))
	if err != nil {
		t.Fatalf("open whatsapp-session.db: %v", err)
	}
	defer func() { _ = sessDB.Close() }()
	if _, err := sessDB.Exec(`CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT NOT NULL);
		INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('999000111', '15551234567');`); err != nil {
		t.Fatalf("seed whatsmeow_lid_map: %v", err)
	}

	v2Store, err := sqlite.Open(filepath.Join(dataDir, "v2.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	const (
		pnRemote  = "whatsapp:15551234567@s.whatsapp.net"
		lidRemote = "whatsapp:999000111@lid"
		grpRemote = "whatsapp:120363019999999999@g.us"
	)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-pn", pnRemote)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-lid", lidRemote)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-grp", grpRemote)

	settings, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore: %v", err)
	}
	defer func() { _ = settings.Close() }()

	tracker := NewReadReceiptTracker()
	client := &struct{ id string }{id: "wa-client"}
	var sentTo []string
	handler := APIHandlerWithOptions(nil, nil, zerolog.Nop(), nil, APIOptions{
		DataDir:             dataDir,
		V2Primary:           true,
		V2:                  &V2Options{V2Store: v2Store},
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		SendWhatsAppReadReceipt: func(_ context.Context, _ any, conversationID string, _ []string, _ string, _ time.Time) error {
			sentTo = append(sentTo, conversationID)
			return nil
		},
	})

	// 1. Set Always On on PN JID while global default is false.
	if err := settings.SetConversationOverride("whatsapp", pnRemote, ReadReceiptModeOn); err != nil {
		t.Fatalf("SetConversationOverride(pn, on): %v", err)
	}

	// Stored rows must remain strictly on pnRemote (never mutated/copied to lidRemote).
	wantRaw := map[ReadReceiptOverrideKey]string{
		{Platform: "whatsapp", RemoteConversationID: pnRemote}: ReadReceiptModeOn,
	}
	if got := settings.Overrides(); !reflect.DeepEqual(got, wantRaw) {
		t.Fatalf("stored Overrides() = %+v, want %+v", got, wantRaw)
	}

	// GET /api/settings projects 'on' onto both v2-wa-pn and v2-wa-lid (and not v2-wa-grp).
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/settings", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings = %d", rec.Code)
	}
	var settingsResp struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&settingsResp); err != nil {
		t.Fatalf("decode /api/settings: %v", err)
	}
	wantProjected := map[string]string{"v2-wa-pn": ReadReceiptModeOn, "v2-wa-lid": ReadReceiptModeOn}
	if !reflect.DeepEqual(settingsResp.ReadReceipts.Overrides, wantProjected) {
		t.Fatalf("projected overrides = %+v, want %+v", settingsResp.ReadReceipts.Overrides, wantProjected)
	}

	// Dispatching a read receipt on the LID thread succeeds because PN peer is 'on'.
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: lidRemote,
		RemoteMessageID:      "wa-lid-1",
		SenderID:             "999000111@lid",
		TimestampMS:          1000,
		Client:               client,
	})
	body, _ := json.Marshal(map[string]any{
		"conversation_id": "v2-wa-lid",
		"messages":        []map[string]any{{"message_id": "m1", "source_id": "wa-lid-1", "timestamp_ms": 1000}},
	})
	postReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", bytes.NewReader(body))
	postReq.Host = "127.0.0.1"
	postReq.Header.Set("Origin", "http://127.0.0.1")
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK || !reflect.DeepEqual(sentTo, []string{lidRemote}) {
		t.Fatalf("LID dispatch code=%d sentTo=%v, want 200 [%s]", postRec.Code, sentTo, lidRemote)
	}

	// 2. Fail-closed precedence: set LID thread to 'off' while PN thread remains 'on'.
	// 'off' must win over 'on' for BOTH threads, while stored rows remain untouched on each key.
	if err := settings.SetConversationOverride("whatsapp", lidRemote, ReadReceiptModeOff); err != nil {
		t.Fatalf("SetConversationOverride(lid, off): %v", err)
	}
	wantRaw[ReadReceiptOverrideKey{Platform: "whatsapp", RemoteConversationID: lidRemote}] = ReadReceiptModeOff
	if got := settings.Overrides(); !reflect.DeepEqual(got, wantRaw) {
		t.Fatalf("stored Overrides() = %+v, want %+v", got, wantRaw)
	}

	req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/settings", nil)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	var settingsResp2 struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
	}
	if err := json.NewDecoder(rec2.Body).Decode(&settingsResp2); err != nil {
		t.Fatalf("decode /api/settings: %v", err)
	}
	wantProjectedOff := map[string]string{"v2-wa-pn": ReadReceiptModeOff, "v2-wa-lid": ReadReceiptModeOff}
	if !reflect.DeepEqual(settingsResp2.ReadReceipts.Overrides, wantProjectedOff) {
		t.Fatalf("projected overrides with off+on = %+v, want %+v", settingsResp2.ReadReceipts.Overrides, wantProjectedOff)
	}

	// Dispatch on PN thread is now blocked.
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: pnRemote,
		RemoteMessageID:      "wa-pn-1",
		SenderID:             "15551234567@s.whatsapp.net",
		TimestampMS:          2000,
		Client:               client,
	})
	body2, _ := json.Marshal(map[string]any{
		"conversation_id": "v2-wa-pn",
		"messages":        []map[string]any{{"message_id": "m2", "source_id": "wa-pn-1", "timestamp_ms": 2000}},
	})
	postReq2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", bytes.NewReader(body2))
	postReq2.Host = "127.0.0.1"
	postReq2.Header.Set("Origin", "http://127.0.0.1")
	postRec2 := httptest.NewRecorder()
	handler.ServeHTTP(postRec2, postReq2)
	var out2 map[string]any
	_ = json.NewDecoder(postRec2.Body).Decode(&out2)
	if out2["disabled"] != true || len(sentTo) != 1 {
		t.Fatalf("PN dispatch with LID=off got %v sentTo=%v, want disabled=true", out2, sentTo)
	}
}

func TestReadReceiptSignalPeerLookupAccountAndMultiNumberSafety(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	const (
		aci1  = "11111111-2222-3333-4444-555555555555"
		e164A = "+15550001111"
		e164B = "+15550002222"
	)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-aci", "signal:"+aci1)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-numA", "signal:"+e164A)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-numB", "signal:"+e164B)
	seedV2ConversationForAliasTest(t, v2Store, "sig-secondary", "signal_cli", "v2-sig2-aci", "signal:"+aci1)
	seedV2ConversationForAliasTest(t, v2Store, "sig-secondary", "signal_cli", "v2-sig2-numA", "signal:"+e164A)

	// Person 1 on sig-primary has verified bridge_alias aci1 <-> e164A, plus a second number e164B
	// linked via address_book (must NEVER be conflated with aci1 or e164A).
	seedSignalBridgeAliasForTest(t, v2Store, "sig-primary", "person-1", sqlite.IdentityProvenanceBridgeAlias, aci1, e164A)
	now := time.Now().UnixMilli()
	keyB, _ := v2keys.IdentityKey("sig-primary", "signal", e164B)
	idB := v2keys.DeriveID("identity", "sig-primary", keyB.Kind+"\x1f"+keyB.Canonical)
	_ = v2Store.UpsertIdentity(sqlite.Identity{
		IdentityID: idB, AccountID: "sig-primary", Kind: sqlite.IdentityKind(keyB.Kind),
		CanonicalValue: keyB.Canonical, RawValue: e164B, MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now,
	})
	_ = v2Store.LinkIdentityToPerson(sqlite.PersonIdentity{
		IdentityID: idB, PersonID: "person-1", Provenance: sqlite.IdentityProvenanceAddressBook, Confidence: 1.0, LinkedAtMS: now,
	})

	settings, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore: %v", err)
	}
	defer func() { _ = settings.Close() }()
	if _, err := settings.SetGlobalDefault(true); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}
	if err := settings.SetConversationOverride("signal", "signal:"+e164A, ReadReceiptModeOff); err != nil {
		t.Fatalf("SetConversationOverride: %v", err)
	}

	var mu sync.Mutex
	var sentTo []string
	tracker := NewReadReceiptTracker()
	client := &struct{ id string }{id: "sig-client"}
	handler := APIHandlerWithOptions(nil, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary:           true,
		V2:                  &V2Options{V2Store: v2Store},
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		SendSignalReadReceipt: func(_ context.Context, _ any, conversationID string, _ []signallive.ReadReceiptTarget) error {
			mu.Lock()
			sentTo = append(sentTo, conversationID)
			mu.Unlock()
			return nil
		},
	})

	// UI projection: sig-primary's ACI and e164A get 'off'; multi-number e164B and sig-secondary's ACI do NOT.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/settings", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var resp struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode /api/settings: %v", err)
	}
	want := map[string]string{
		"v2-sig-numA":  ReadReceiptModeOff,
		"v2-sig-aci":   ReadReceiptModeOff,
		"v2-sig2-numA": ReadReceiptModeOff, // exact remoteID match on sig-secondary, but NOT v2-sig2-aci!
	}
	if !reflect.DeepEqual(resp.ReadReceipts.Overrides, want) {
		t.Fatalf("projected overrides = %+v, want %+v", resp.ReadReceipts.Overrides, want)
	}

	// Dispatch on v2-sig-numB (distinct number on same person) still sends!
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "signal", RemoteConversationID: "signal:" + e164B,
		RemoteMessageID: "sig-b-1", SenderID: e164B, TimestampMS: 3000, Client: client,
	})
	bodyB, _ := json.Marshal(map[string]any{
		"conversation_id": "v2-sig-numB",
		"messages":        []map[string]any{{"message_id": "mb", "source_id": "sig-b-1", "timestamp_ms": 3000}},
	})
	postB := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", bytes.NewReader(bodyB))
	postB.Host = "127.0.0.1"
	postB.Header.Set("Origin", "http://127.0.0.1")
	recB := httptest.NewRecorder()
	handler.ServeHTTP(recB, postB)
	if recB.Code != http.StatusOK || !reflect.DeepEqual(sentTo, []string{"signal:" + e164B}) {
		t.Fatalf("distinct number dispatch code=%d sentTo=%v, want 200 [%s]", recB.Code, sentTo, "signal:"+e164B)
	}

	// Dispatch on v2-sig2-aci (different account) still sends!
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "signal", RemoteConversationID: "signal:" + aci1,
		RemoteMessageID: "sig2-aci-1", SenderID: aci1, TimestampMS: 4000, Client: client,
	})
	body2, _ := json.Marshal(map[string]any{
		"conversation_id": "v2-sig2-aci",
		"messages":        []map[string]any{{"message_id": "m2", "source_id": "sig2-aci-1", "timestamp_ms": 4000}},
	})
	post2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/read-receipts", bytes.NewReader(body2))
	post2.Host = "127.0.0.1"
	post2.Header.Set("Origin", "http://127.0.0.1")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, post2)
	if rec2.Code != http.StatusOK || len(sentTo) != 2 {
		t.Fatalf("other-account ACI dispatch code=%d sentTo=%v, want 2 sends", rec2.Code, sentTo)
	}
}

func TestReadReceiptInFlightSendCanceledWhenPeerTurnsOff(t *testing.T) {
	settings, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore: %v", err)
	}
	defer func() { _ = settings.Close() }()
	if _, err := settings.SetGlobalDefault(true); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}

	ctx, cancel := settings.ContextForConversationSendPeers(
		context.Background(),
		"whatsapp",
		[]string{"whatsapp:999000111@lid", "whatsapp:15551234567@s.whatsapp.net"},
	)
	defer cancel()
	if ctx.Err() != nil {
		t.Fatalf("expected active context before peer override")
	}

	if err := settings.SetConversationOverride("whatsapp", "whatsapp:15551234567@s.whatsapp.net", ReadReceiptModeOff); err != nil {
		t.Fatalf("SetConversationOverride: %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected in-flight LID context to be canceled when PN peer turned off")
	}

	// Also verify legacy SignalContacts fallback works without v2Store.
	lookup := newReadReceiptPeerLookup(nil, false, "", func() map[string]string {
		return map[string]string{"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee": "+15559998888"}
	}, zerolog.Nop())
	got := lookup.expand("signal", "", "signal:+15559998888")
	want := []string{"signal:+15559998888", "signal:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lookup.expand() = %v, want %v", got, want)
	}
	if grp := lookup.expand("signal", "", "signal-group:abc"); !reflect.DeepEqual(grp, []string{"signal-group:abc"}) {
		t.Fatalf("signal-group should not expand: %v", grp)
	}

	// Symmetric SignalContacts + v2Store guard: ambiguous multi-ACI number or changed number must block both directions.
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = v2Store.Close() }()
	const (
		oldACI = "11111111-2222-3333-4444-555555555555"
		newACI = "22222222-3333-4444-5555-666666666666"
		num1   = "+15550003333"
	)
	seedV2ConversationForAliasTest(t, v2Store, "sig-1", "signal_cli", "c-old", "signal:"+oldACI)
	seedV2ConversationForAliasTest(t, v2Store, "sig-1", "signal_cli", "c-num", "signal:"+num1)
	seedSignalBridgeAliasForTest(t, v2Store, "sig-1", "p-1", sqlite.IdentityProvenanceBridgeAlias, oldACI, num1)

	liveContacts := map[string]string{oldACI: num1, newACI: num1}
	ambiguousLookup := newReadReceiptPeerLookup(&V2Options{V2Store: v2Store}, true, "", func() map[string]string {
		return liveContacts
	}, zerolog.Nop())
	if got := ambiguousLookup.expand("signal", "sig-1", "signal:"+oldACI); !reflect.DeepEqual(got, []string{"signal:" + oldACI}) {
		t.Fatalf("ambiguous ACI->E164 expanded to %v, want [%s]", got, "signal:"+oldACI)
	}
	if got := ambiguousLookup.expand("signal", "sig-1", "signal:"+num1); !reflect.DeepEqual(got, []string{"signal:" + num1}) {
		t.Fatalf("ambiguous E164->ACI expanded to %v, want [%s]", got, "signal:"+num1)
	}

	liveContacts = map[string]string{oldACI: "+15550004444"}
	if got := ambiguousLookup.expand("signal", "sig-1", "signal:"+oldACI); !reflect.DeepEqual(got, []string{"signal:" + oldACI, "signal:+15550004444"}) {
		t.Fatalf("changed-number ACI->E164 expanded to %v, want live number only", got)
	}
	if got := ambiguousLookup.expand("signal", "sig-1", "signal:"+num1); !reflect.DeepEqual(got, []string{"signal:" + num1}) {
		t.Fatalf("stale E164->ACI expanded to %v, want [%s]", got, "signal:"+num1)
	}
}

func TestReadReceiptSecondChatOverridesAndFailedOffCoverAllPeers(t *testing.T) {
	dataDir := t.TempDir()
	sessDB, err := sql.Open("sqlite", filepath.Join(dataDir, "whatsapp-session.db"))
	if err != nil {
		t.Fatalf("open whatsapp-session.db: %v", err)
	}
	defer func() { _ = sessDB.Close() }()
	if _, err := sessDB.Exec(`CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT NOT NULL);
		INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('999000222', '15552223333');`); err != nil {
		t.Fatalf("seed whatsmeow_lid_map: %v", err)
	}

	v2Store, err := sqlite.Open(filepath.Join(dataDir, "v2.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	const (
		pnRemote  = "whatsapp:15552223333@s.whatsapp.net"
		lidRemote = "whatsapp:999000222@lid"
		aciRemote = "signal:22222222-3333-4444-5555-666666666666"
		e164      = "+15554445555"
		e164Rem   = "signal:" + e164
	)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-pn", pnRemote)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-lid", lidRemote)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-aci", aciRemote)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-e164", e164Rem)
	seedSignalBridgeAliasForTest(t, v2Store, "sig-primary", "person-sig", sqlite.IdentityProvenanceBridgeAlias, "22222222-3333-4444-5555-666666666666", e164)

	settings, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore: %v", err)
	}
	defer func() { _ = settings.Close() }()

	tracker := NewReadReceiptTracker()
	waClient := &struct{ id string }{id: "wa"}
	sigClient := &struct{ id string }{id: "sig"}
	var sent []string
	handler := APIHandlerWithOptions(nil, nil, zerolog.Nop(), nil, APIOptions{
		DataDir:             dataDir,
		V2Primary:           true,
		V2:                  &V2Options{V2Store: v2Store},
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		SendWhatsAppReadReceipt: func(_ context.Context, _ any, conversationID string, _ []string, _ string, _ time.Time) error {
			sent = append(sent, conversationID)
			return nil
		},
		SendSignalReadReceipt: func(_ context.Context, _ any, conversationID string, _ []signallive.ReadReceiptTarget) error {
			sent = append(sent, conversationID)
			return nil
		},
	})

	postSettings := func(payload string) int {
		t.Helper()
		req := newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(payload))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	getOverrides := func() map[string]string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/settings", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/settings = %d", rec.Code)
		}
		var resp struct {
			ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode /api/settings: %v", err)
		}
		return resp.ReadReceipts.Overrides
	}

	// Pre-populate first chats with 'off', then switch second chats to 'on' via POST /api/settings.
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-wa-pn","mode":"off"}}`); code != http.StatusOK {
		t.Fatalf("POST wa pn off = %d", code)
	}
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-sig-e164","mode":"off"}}`); code != http.StatusOK {
		t.Fatalf("POST sig e164 off = %d", code)
	}
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-wa-lid","mode":"on"}}`); code != http.StatusOK {
		t.Fatalf("POST wa lid on = %d", code)
	}
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-sig-aci","mode":"on"}}`); code != http.StatusOK {
		t.Fatalf("POST sig aci on = %d", code)
	}
	wantAllOn := map[string]string{
		"v2-wa-pn":    ReadReceiptModeOn,
		"v2-wa-lid":   ReadReceiptModeOn,
		"v2-sig-e164": ReadReceiptModeOn,
		"v2-sig-aci":  ReadReceiptModeOn,
	}
	if got := getOverrides(); !reflect.DeepEqual(got, wantAllOn) {
		t.Fatalf("after second-chat off->on: overrides = %+v, want %+v", got, wantAllOn)
	}

	// Global is off: receipts send on both second chats because 'on' overwrote both peers.
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "whatsapp", RemoteConversationID: lidRemote, RemoteMessageID: "w1",
		SenderID: "999000222@lid", TimestampMS: 1000, Client: waClient,
	})
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "signal", RemoteConversationID: aciRemote, RemoteMessageID: "s1",
		SenderID: "22222222-3333-4444-5555-666666666666", TimestampMS: 1001, Client: sigClient,
	})
	for _, item := range []struct {
		convID, msgID, srcID string
		ts                   int64
	}{
		{"v2-wa-lid", "m-w1", "w1", 1000},
		{"v2-sig-aci", "m-s1", "s1", 1001},
	} {
		b, _ := json.Marshal(map[string]any{
			"conversation_id": item.convID,
			"messages":        []map[string]any{{"message_id": item.msgID, "source_id": item.srcID, "timestamp_ms": item.ts}},
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, newLocalAPIRequest(http.MethodPost, "/api/read-receipts", strings.NewReader(string(b))))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/read-receipts(%s) = %d", item.convID, rec.Code)
		}
	}
	if !reflect.DeepEqual(sent, []string{lidRemote, aciRemote}) {
		t.Fatalf("sent = %v, want [%s %s]", sent, lidRemote, aciRemote)
	}

	// Second-chat on -> default with global off deletes both peer rows.
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-wa-lid","mode":"default"}}`); code != http.StatusOK {
		t.Fatalf("POST wa lid default = %d", code)
	}
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-sig-aci","mode":"default"}}`); code != http.StatusOK {
		t.Fatalf("POST sig aci default = %d", code)
	}
	if got := getOverrides(); len(got) != 0 {
		t.Fatalf("after second-chat on->default: overrides = %+v, want empty", got)
	}
	if len(settings.Overrides()) != 0 {
		t.Fatalf("stored Overrides() = %+v, want empty", settings.Overrides())
	}

	// Second-chat on -> off writes 'off' to both peers.
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-wa-pn","mode":"on"}}`); code != http.StatusOK {
		t.Fatalf("POST wa pn on = %d", code)
	}
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-sig-e164","mode":"on"}}`); code != http.StatusOK {
		t.Fatalf("POST sig e164 on = %d", code)
	}
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-wa-lid","mode":"off"}}`); code != http.StatusOK {
		t.Fatalf("POST wa lid off = %d", code)
	}
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-sig-aci","mode":"off"}}`); code != http.StatusOK {
		t.Fatalf("POST sig aci off = %d", code)
	}
	wantAllOff := map[string]string{
		"v2-wa-pn":    ReadReceiptModeOff,
		"v2-wa-lid":   ReadReceiptModeOff,
		"v2-sig-e164": ReadReceiptModeOff,
		"v2-sig-aci":  ReadReceiptModeOff,
	}
	if got := getOverrides(); !reflect.DeepEqual(got, wantAllOff) {
		t.Fatalf("after second-chat on->off: overrides = %+v, want %+v", got, wantAllOff)
	}

	// Reset WA to 'on', close DB so saving 'off' fails: failedOff must latch on BOTH PN and LID keys.
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-wa-pn","mode":"on"}}`); code != http.StatusOK {
		t.Fatalf("POST wa pn on = %d", code)
	}
	pnCtx, cancelPN := settings.ContextForConversationSend(context.Background(), "whatsapp", pnRemote)
	defer cancelPN()
	if err := settings.db.Close(); err != nil {
		t.Fatalf("close settings db: %v", err)
	}
	if code := postSettings(`{"read_receipts":{"conversation_id":"v2-wa-lid","mode":"off"}}`); code != http.StatusInternalServerError {
		t.Fatalf("POST wa lid off on closed db = %d, want 500", code)
	}
	if settings.EffectiveEnabled("whatsapp", pnRemote) || settings.EffectiveEnabled("whatsapp", lidRemote) {
		t.Fatal("expected both WA peers to fail closed after failed 'off' write")
	}
	if pnCtx.Err() == nil {
		t.Fatal("expected active PN send context to be canceled when LID failed-off latched")
	}
}

func TestWhatsAppPeerLookupLogsErrorWithoutLeakingID(t *testing.T) {
	dataDir := t.TempDir()
	// Create a corrupt whatsapp-session.db so opening/querying fails rather than ErrNotExist.
	if err := os.WriteFile(filepath.Join(dataDir, "whatsapp-session.db"), []byte("not-a-sqlite-db"), 0o600); err != nil {
		t.Fatalf("write corrupt session db: %v", err)
	}

	var logBuf bytes.Buffer
	logger := zerolog.New(&logBuf)
	lookup := newReadReceiptPeerLookup(nil, false, dataDir, nil, logger)

	const secretPN = "15557778888"
	const secretLID = "888777666555"
	if peers := lookup.expand("whatsapp", "", "whatsapp:"+secretPN+"@s.whatsapp.net"); len(peers) != 1 {
		t.Fatalf("peers = %v, want only input", peers)
	}
	if peers := lookup.expand("whatsapp", "", "whatsapp:"+secretLID+"@lid"); len(peers) != 1 {
		t.Fatalf("peers = %v, want only input", peers)
	}
	logged := logBuf.String()
	if logged == "" {
		t.Fatal("expected warning log when session db lookup failed")
	}
	if bytes.Contains(logBuf.Bytes(), []byte(secretPN)) || bytes.Contains(logBuf.Bytes(), []byte(secretLID)) {
		t.Fatalf("log output leaked peer identifier: %s", logged)
	}
}
