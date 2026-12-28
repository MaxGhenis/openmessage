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
	keyB, err := v2keys.IdentityKey("sig-primary", "signal", e164B)
	if err != nil {
		t.Fatalf("IdentityKey(%q): %v", e164B, err)
	}
	idB := v2keys.DeriveID("identity", "sig-primary", keyB.Kind+"\x1f"+keyB.Canonical)
	if err := v2Store.UpsertIdentity(sqlite.Identity{
		IdentityID: idB, AccountID: "sig-primary", Kind: sqlite.IdentityKind(keyB.Kind),
		CanonicalValue: keyB.Canonical, RawValue: e164B, MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertIdentity(%s): %v", e164B, err)
	}
	if err := v2Store.LinkIdentityToPerson(sqlite.PersonIdentity{
		IdentityID: idB, PersonID: "person-1", Provenance: sqlite.IdentityProvenanceAddressBook, Confidence: 1.0, LinkedAtMS: now,
	}); err != nil {
		t.Fatalf("LinkIdentityToPerson(%s): %v", e164B, err)
	}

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
	got, err := lookup.expand("signal", "", "signal:+15559998888")
	if err != nil {
		t.Fatalf("lookup.expand() error = %v", err)
	}
	want := []string{"signal:+15559998888", "signal:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lookup.expand() = %v, want %v", got, want)
	}
	if grp, err := lookup.expand("signal", "", "signal-group:abc"); err != nil || !reflect.DeepEqual(grp, []string{"signal-group:abc"}) {
		t.Fatalf("signal-group should not expand: %v (err=%v)", grp, err)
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
	if got, err := ambiguousLookup.expand("signal", "sig-1", "signal:"+oldACI); err != nil || !reflect.DeepEqual(got, []string{"signal:" + oldACI}) {
		t.Fatalf("ambiguous ACI->E164 expanded to %v (err=%v), want [%s]", got, err, "signal:"+oldACI)
	}
	if got, err := ambiguousLookup.expand("signal", "sig-1", "signal:"+num1); err != nil || !reflect.DeepEqual(got, []string{"signal:" + num1}) {
		t.Fatalf("ambiguous E164->ACI expanded to %v (err=%v), want [%s]", got, err, "signal:"+num1)
	}

	liveContacts = map[string]string{oldACI: "+15550004444"}
	if got, err := ambiguousLookup.expand("signal", "sig-1", "signal:"+oldACI); err != nil || !reflect.DeepEqual(got, []string{"signal:" + oldACI, "signal:+15550004444"}) {
		t.Fatalf("changed-number ACI->E164 expanded to %v (err=%v), want live number only", got, err)
	}
	if got, err := ambiguousLookup.expand("signal", "sig-1", "signal:"+num1); err != nil || !reflect.DeepEqual(got, []string{"signal:" + num1}) {
		t.Fatalf("stale E164->ACI expanded to %v (err=%v), want [%s]", got, err, "signal:"+num1)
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
	wantStoredOn := map[ReadReceiptOverrideKey]string{
		{Platform: "whatsapp", RemoteConversationID: lidRemote}: ReadReceiptModeOn,
		{Platform: "signal", RemoteConversationID: aciRemote}:   ReadReceiptModeOn,
	}
	if got := settings.Overrides(); !reflect.DeepEqual(got, wantStoredOn) {
		t.Fatalf("stored Overrides() after off->on = %+v, want %+v", got, wantStoredOn)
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
	if peers, err := lookup.expand("whatsapp", "", "whatsapp:"+secretPN+"@s.whatsapp.net"); err == nil || len(peers) != 0 {
		t.Fatalf("peers = %v err=%v, want error", peers, err)
	}
	if peers, err := lookup.expand("whatsapp", "", "whatsapp:"+secretLID+"@lid"); err == nil || len(peers) != 0 {
		t.Fatalf("peers = %v err=%v, want error", peers, err)
	}
	logged := logBuf.String()
	if logged == "" {
		t.Fatal("expected warning log when session db lookup failed")
	}
	if bytes.Contains(logBuf.Bytes(), []byte(secretPN)) || bytes.Contains(logBuf.Bytes(), []byte(secretLID)) {
		t.Fatalf("log output leaked peer identifier: %s", logged)
	}
}

func TestReadReceiptAlwaysOnDoesNotStayOnUnlinkedPeer(t *testing.T) {
	dataDir := t.TempDir()
	sessDB, err := sql.Open("sqlite", filepath.Join(dataDir, "whatsapp-session.db"))
	if err != nil {
		t.Fatalf("open whatsapp-session.db: %v", err)
	}
	defer func() { _ = sessDB.Close() }()
	if _, err := sessDB.Exec(`CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT NOT NULL);
		INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('999000333', '15553334444');`); err != nil {
		t.Fatalf("seed whatsmeow_lid_map: %v", err)
	}

	v2DBPath := filepath.Join(dataDir, "v2.db")
	v2Store, err := sqlite.Open(v2DBPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	const (
		pnRemote  = "whatsapp:15553334444@s.whatsapp.net"
		lidRemote = "whatsapp:999000333@lid"
		aci       = "33333333-4444-5555-6666-777777777777"
		aciRemote = "signal:" + aci
		e164      = "+15556667777"
		e164Rem   = "signal:" + e164
	)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-pn", pnRemote)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-lid", lidRemote)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-aci", aciRemote)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-e164", e164Rem)
	seedSignalBridgeAliasForTest(t, v2Store, "sig-primary", "person-sig", sqlite.IdentityProvenanceBridgeAlias, aci, e164)

	settings, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore: %v", err)
	}
	defer func() { _ = settings.Close() }()

	tracker := NewReadReceiptTracker()
	client := &struct{ id string }{id: "client"}
	var sent []string
	newHandler := func(store *ReadReceiptSettingsStore) http.Handler {
		return APIHandlerWithOptions(nil, nil, zerolog.Nop(), nil, APIOptions{
			DataDir:             dataDir,
			V2Primary:           true,
			V2:                  &V2Options{V2Store: v2Store},
			ReadReceiptSettings: store,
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
	}
	handler := newHandler(settings)

	// Choose Always on on the LID and ACI chats; linked PN/E.164 chats must not get stored rows.
	for _, convID := range []string{"v2-wa-lid", "v2-sig-aci"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"conversation_id":"`+convID+`","mode":"on"}}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/settings(%s, on) = %d (%s)", convID, rec.Code, rec.Body.String())
		}
	}
	wantStored := map[ReadReceiptOverrideKey]string{
		{Platform: "whatsapp", RemoteConversationID: lidRemote}: ReadReceiptModeOn,
		{Platform: "signal", RemoteConversationID: aciRemote}:   ReadReceiptModeOn,
	}
	if got := settings.Overrides(); !reflect.DeepEqual(got, wantStored) {
		t.Fatalf("stored Overrides() = %+v, want %+v", got, wantStored)
	}

	// Remove both links, then verify the other chats return to default (no override, no send).
	if _, err := sessDB.Exec(`DELETE FROM whatsmeow_lid_map WHERE lid = '999000333'`); err != nil {
		t.Fatalf("delete lid map: %v", err)
	}
	rawV2DB, err := sql.Open("sqlite", v2DBPath)
	if err != nil {
		t.Fatalf("open v2DB: %v", err)
	}
	defer func() { _ = rawV2DB.Close() }()
	aciKey, err := v2keys.IdentityKey("sig-primary", "signal", aci)
	if err != nil {
		t.Fatalf("IdentityKey(aci): %v", err)
	}
	aciID := v2keys.DeriveID("identity", "sig-primary", aciKey.Kind+"\x1f"+aciKey.Canonical)
	if _, err := rawV2DB.Exec(`DELETE FROM person_identities WHERE identity_id = ?`, aciID); err != nil {
		t.Fatalf("delete signal alias link: %v", err)
	}

	// Reopen the settings store from disk so we verify no linked peer rows were persisted.
	if err := settings.Close(); err != nil {
		t.Fatalf("close settings store: %v", err)
	}
	reopenedSettings, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("reopen settings store: %v", err)
	}
	defer func() { _ = reopenedSettings.Close() }()
	if got := reopenedSettings.Overrides(); !reflect.DeepEqual(got, wantStored) {
		t.Fatalf("reopened stored Overrides() = %+v, want %+v", got, wantStored)
	}
	handler = newHandler(reopenedSettings)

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
	wantAfterUnlink := map[string]string{
		"v2-wa-lid":  ReadReceiptModeOn,
		"v2-sig-aci": ReadReceiptModeOn,
	}
	if !reflect.DeepEqual(resp.ReadReceipts.Overrides, wantAfterUnlink) {
		t.Fatalf("after unlinking: overrides = %+v, want %+v", resp.ReadReceipts.Overrides, wantAfterUnlink)
	}

	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "whatsapp", RemoteConversationID: pnRemote, RemoteMessageID: "wa-unlinked",
		SenderID: "15553334444@s.whatsapp.net", TimestampMS: 5000, Client: client,
	})
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "signal", RemoteConversationID: e164Rem, RemoteMessageID: "sig-unlinked",
		SenderID: e164, TimestampMS: 5001, Client: client,
	})
	for _, item := range []struct {
		convID, msgID, srcID string
		ts                   int64
	}{
		{"v2-wa-pn", "m-wa", "wa-unlinked", 5000},
		{"v2-sig-e164", "m-sig", "sig-unlinked", 5001},
	} {
		b, _ := json.Marshal(map[string]any{
			"conversation_id": item.convID,
			"messages":        []map[string]any{{"message_id": item.msgID, "source_id": item.srcID, "timestamp_ms": item.ts}},
		})
		postRec := httptest.NewRecorder()
		handler.ServeHTTP(postRec, newLocalAPIRequest(http.MethodPost, "/api/read-receipts", strings.NewReader(string(b))))
		var out map[string]any
		_ = json.NewDecoder(postRec.Body).Decode(&out)
		if postRec.Code != http.StatusOK || out["disabled"] != true {
			t.Fatalf("POST /api/read-receipts(%s) after unlink = %d %v, want disabled=true", item.convID, postRec.Code, out)
		}
	}
	if len(sent) != 0 {
		t.Fatalf("sent = %v, want none after unlinking", sent)
	}
}

func TestReadReceiptSignalOneDirectionalV2LinkRejected(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	const (
		aci    = "44444444-5555-6666-7777-888888888888"
		oldNum = "+15550001234"
		newNum = "+15550005678"
	)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-aci", "signal:"+aci)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-old", "signal:"+oldNum)
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-new", "signal:"+newNum)
	seedSignalBridgeAliasForTest(t, v2Store, "sig-primary", "person-2nums", sqlite.IdentityProvenanceBridgeAlias, aci, oldNum, newNum)

	lookup := newReadReceiptPeerLookup(&V2Options{V2Store: v2Store}, true, "", nil, zerolog.Nop())
	for _, remote := range []string{"signal:" + aci, "signal:" + oldNum, "signal:" + newNum} {
		got, err := lookup.expand("signal", "sig-primary", remote)
		if err != nil {
			t.Fatalf("expand(%s): %v", remote, err)
		}
		if !reflect.DeepEqual(got, []string{remote}) {
			t.Fatalf("expand(%s) = %v, want [%s] (one-directional link must be rejected)", remote, got, remote)
		}
	}

	settings, err := OpenReadReceiptSettingsStore("")
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore: %v", err)
	}
	defer func() { _ = settings.Close() }()
	if _, err := settings.SetGlobalDefault(true); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}

	tracker := NewReadReceiptTracker()
	sigClient := &struct{ id string }{id: "sig"}
	var sent []string
	handler := APIHandlerWithOptions(nil, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary:           true,
		V2:                  &V2Options{V2Store: v2Store},
		ReadReceiptSettings: settings,
		ReadReceiptTracker:  tracker,
		SendSignalReadReceipt: func(_ context.Context, _ any, conversationID string, _ []signallive.ReadReceiptTarget) error {
			sent = append(sent, conversationID)
			return nil
		},
	})

	// Set ACI chat to Always off, then Old Number chat to Always on: ACI must keep Always off.
	for _, reqBody := range []string{
		`{"read_receipts":{"conversation_id":"v2-sig-aci","mode":"off"}}`,
		`{"read_receipts":{"conversation_id":"v2-sig-old","mode":"on"}}`,
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(reqBody)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/settings %s = %d (%s)", reqBody, rec.Code, rec.Body.String())
		}
	}
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/settings", nil))
	var getResp struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
	}
	if err := json.NewDecoder(getRec.Body).Decode(&getResp); err != nil {
		t.Fatalf("decode /api/settings: %v", err)
	}
	want := map[string]string{
		"v2-sig-aci": ReadReceiptModeOff,
		"v2-sig-old": ReadReceiptModeOn,
	}
	if !reflect.DeepEqual(getResp.ReadReceipts.Overrides, want) {
		t.Fatalf("overrides = %+v, want %+v", getResp.ReadReceipts.Overrides, want)
	}

	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "signal", RemoteConversationID: "signal:" + aci, RemoteMessageID: "sig-aci-msg",
		SenderID: aci, TimestampMS: 6000, Client: sigClient,
	})
	body, _ := json.Marshal(map[string]any{
		"conversation_id": "v2-sig-aci",
		"messages":        []map[string]any{{"message_id": "m1", "source_id": "sig-aci-msg", "timestamp_ms": 6000}},
	})
	rrRec := httptest.NewRecorder()
	handler.ServeHTTP(rrRec, newLocalAPIRequest(http.MethodPost, "/api/read-receipts", strings.NewReader(string(body))))
	var rrOut map[string]any
	_ = json.NewDecoder(rrRec.Body).Decode(&rrOut)
	if rrRec.Code != http.StatusOK || rrOut["disabled"] != true || len(sent) != 0 {
		t.Fatalf("ACI dispatch = %d %v sent=%v, want disabled=true", rrRec.Code, rrOut, sent)
	}
}

func TestReadReceiptFailedPeerLookupBehavior(t *testing.T) {
	dataDir := t.TempDir()
	// Create a valid whatsapp-session.db WITHOUT the whatsmeow_lid_map table.
	sessDB, err := sql.Open("sqlite", filepath.Join(dataDir, "whatsapp-session.db"))
	if err != nil {
		t.Fatalf("open whatsapp-session.db: %v", err)
	}
	if _, err := sessDB.Exec(`CREATE TABLE unrelated_table (id INTEGER PRIMARY KEY);`); err != nil {
		t.Fatalf("seed session db without lid map: %v", err)
	}
	_ = sessDB.Close()

	v2Store, err := sqlite.Open(filepath.Join(dataDir, "v2.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	const (
		pnRemote  = "whatsapp:15558889999@s.whatsapp.net"
		lidRemote = "whatsapp:999888777111@lid"
	)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-pn", pnRemote)
	seedV2ConversationForAliasTest(t, v2Store, "wa-primary", "whatsmeow", "v2-wa-lid", lidRemote)

	settings, err := OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("OpenReadReceiptSettingsStore: %v", err)
	}
	defer func() { _ = settings.Close() }()
	if _, err := settings.SetGlobalDefault(true); err != nil {
		t.Fatalf("SetGlobalDefault(true): %v", err)
	}

	tracker := NewReadReceiptTracker()
	waClient := &struct{ id string }{id: "wa-client"}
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
	})

	// 1. Sending: fails lookup -> must NOT send and must keep receipt pending in tracker.
	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "whatsapp", RemoteConversationID: pnRemote, RemoteMessageID: "wa-pending-1",
		SenderID: "15558889999@s.whatsapp.net", TimestampMS: 7000, Client: waClient,
	})
	rrBody, _ := json.Marshal(map[string]any{
		"conversation_id": "v2-wa-pn",
		"messages":        []map[string]any{{"message_id": "m-pend", "source_id": "wa-pending-1", "timestamp_ms": 7000}},
	})
	rrRec := httptest.NewRecorder()
	handler.ServeHTTP(rrRec, newLocalAPIRequest(http.MethodPost, "/api/read-receipts", strings.NewReader(string(rrBody))))
	if rrRec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /api/read-receipts with missing lid_map = %d (%s), want 500", rrRec.Code, rrRec.Body.String())
	}
	if len(sent) != 0 {
		t.Fatalf("sent = %v, want nothing sent on failed peer lookup", sent)
	}
	entry, found, inFlight := tracker.Take("whatsapp", pnRemote, "wa-pending-1", 7000)
	if !found || inFlight {
		t.Fatalf("expected receipt to remain pending in tracker (found=%v inFlight=%v)", found, inFlight)
	}
	tracker.FinishSend(entry, true)

	// 2. Always off: saves for this chat and returns warning that linked chat couldn't be checked.
	offRec := httptest.NewRecorder()
	handler.ServeHTTP(offRec, newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"conversation_id":"v2-wa-pn","mode":"off"}}`)))
	if offRec.Code != http.StatusOK {
		t.Fatalf("POST /api/settings(off) with failed lookup = %d (%s), want 200", offRec.Code, offRec.Body.String())
	}
	var offResp struct {
		ReadReceipts ReadReceiptSettingsSnapshot `json:"read_receipts"`
		Warning      string                      `json:"warning"`
	}
	if err := json.NewDecoder(offRec.Body).Decode(&offResp); err != nil {
		t.Fatalf("decode off response: %v", err)
	}
	if !strings.Contains(offResp.Warning, "linked chat") {
		t.Fatalf("warning = %q, want message that linked chat couldn't be checked", offResp.Warning)
	}
	if offResp.ReadReceipts.Overrides["v2-wa-pn"] != ReadReceiptModeOff {
		t.Fatalf("snapshot overrides = %+v, want v2-wa-pn=off", offResp.ReadReceipts.Overrides)
	}
	wantStored := map[ReadReceiptOverrideKey]string{
		{Platform: "whatsapp", RemoteConversationID: pnRemote}: ReadReceiptModeOff,
	}
	if got := settings.Overrides(); !reflect.DeepEqual(got, wantStored) {
		t.Fatalf("stored Overrides() = %+v, want %+v", got, wantStored)
	}

	// 3. Always on and Default: change nothing and return 503.
	for _, mode := range []string{ReadReceiptModeOn, ReadReceiptModeDefault} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"conversation_id":"v2-wa-pn","mode":"`+mode+`"}}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST /api/settings(%s) with failed lookup = %d (%s), want 503", mode, rec.Code, rec.Body.String())
		}
		if got := settings.Overrides(); !reflect.DeepEqual(got, wantStored) {
			t.Fatalf("after failed %s: stored Overrides() = %+v, want unchanged %+v", mode, got, wantStored)
		}
	}

	// 4. Signal v2Store lookup failure (e.g. missing person_identities table) behaves identically and logs safely.
	const sigSecret = "+15559990001"
	const sigRemote = "signal:" + sigSecret
	seedV2ConversationForAliasTest(t, v2Store, "sig-primary", "signal_cli", "v2-sig-fail", sigRemote)
	seedSignalBridgeAliasForTest(t, v2Store, "sig-primary", "person-fail", sqlite.IdentityProvenanceBridgeAlias, sigSecret)
	rawV2DB, err := sql.Open("sqlite", filepath.Join(dataDir, "v2.db"))
	if err != nil {
		t.Fatalf("open v2.db: %v", err)
	}
	if _, err := rawV2DB.Exec(`DROP TABLE person_identities`); err != nil {
		t.Fatalf("drop person_identities: %v", err)
	}
	_ = rawV2DB.Close()

	var sigLog bytes.Buffer
	sigLookup := newReadReceiptPeerLookup(&V2Options{V2Store: v2Store}, true, "", nil, zerolog.New(&sigLog))
	if peers, err := sigLookup.expand("signal", "sig-primary", sigRemote); err == nil || len(peers) != 0 {
		t.Fatalf("signal expand with broken v2Store = %v err=%v, want error", peers, err)
	}
	if sigLog.Len() == 0 || bytes.Contains(sigLog.Bytes(), []byte(sigSecret)) {
		t.Fatalf("signal error log = %q, want non-empty log without leaking %s", sigLog.String(), sigSecret)
	}

	tracker.Add(bridge.ReadReceiptCandidate{
		Platform: "signal", RemoteConversationID: sigRemote, RemoteMessageID: "sig-pending-1",
		SenderID: sigSecret, TimestampMS: 7001, Client: waClient,
	})
	sigRRBody, _ := json.Marshal(map[string]any{
		"conversation_id": "v2-sig-fail",
		"messages":        []map[string]any{{"message_id": "m-sig-pend", "source_id": "sig-pending-1", "timestamp_ms": 7001}},
	})
	sigRRRec := httptest.NewRecorder()
	handler.ServeHTTP(sigRRRec, newLocalAPIRequest(http.MethodPost, "/api/read-receipts", strings.NewReader(string(sigRRBody))))
	if sigRRRec.Code != http.StatusInternalServerError {
		t.Fatalf("Signal POST /api/read-receipts with broken v2Store = %d, want 500", sigRRRec.Code)
	}
	sigEntry, sigFound, sigInFlight := tracker.Take("signal", sigRemote, "sig-pending-1", 7001)
	if !sigFound || sigInFlight {
		t.Fatalf("expected Signal receipt to remain pending (found=%v inFlight=%v)", sigFound, sigInFlight)
	}
	tracker.FinishSend(sigEntry, true)

	sigOffRec := httptest.NewRecorder()
	handler.ServeHTTP(sigOffRec, newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"conversation_id":"v2-sig-fail","mode":"off"}}`)))
	if sigOffRec.Code != http.StatusOK {
		t.Fatalf("Signal POST /api/settings(off) = %d (%s), want 200", sigOffRec.Code, sigOffRec.Body.String())
	}
	var sigOffResp struct {
		Warning string `json:"warning"`
	}
	if err := json.NewDecoder(sigOffRec.Body).Decode(&sigOffResp); err != nil {
		t.Fatalf("decode signal off response: %v", err)
	}
	if !strings.Contains(sigOffResp.Warning, "linked chat") {
		t.Fatalf("signal warning = %q, want message that linked chat couldn't be checked", sigOffResp.Warning)
	}
	sigOnRec := httptest.NewRecorder()
	handler.ServeHTTP(sigOnRec, newLocalAPIRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"read_receipts":{"conversation_id":"v2-sig-fail","mode":"on"}}`)))
	if sigOnRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("Signal POST /api/settings(on) = %d, want 503", sigOnRec.Code)
	}

	// 5. Signal GetIdentityByCanonical failure (broken identities table) must also not leak phone number to log or response.
	identFailDir := t.TempDir()
	identV2Store, err := sqlite.Open(filepath.Join(identFailDir, "v2.db"))
	if err != nil {
		t.Fatalf("sqlite.Open(identities test): %v", err)
	}
	defer func() { _ = identV2Store.Close() }()
	const sigIdentSecret = "+15559990002"
	const sigIdentRemote = "signal:" + sigIdentSecret
	seedV2ConversationForAliasTest(t, identV2Store, "sig-primary", "signal_cli", "v2-sig-ident-fail", sigIdentRemote)
	rawIdentV2DB, err := sql.Open("sqlite", filepath.Join(identFailDir, "v2.db"))
	if err != nil {
		t.Fatalf("open ident v2.db: %v", err)
	}
	if _, err := rawIdentV2DB.Exec(`DROP TABLE identities`); err != nil {
		t.Fatalf("drop identities: %v", err)
	}
	_ = rawIdentV2DB.Close()

	var identLog bytes.Buffer
	identLookup := newReadReceiptPeerLookup(&V2Options{V2Store: identV2Store}, true, "", nil, zerolog.New(&identLog))
	if peers, expandErr := identLookup.expand("signal", "sig-primary", sigIdentRemote); expandErr == nil || len(peers) != 0 {
		t.Fatalf("signal expand with broken identities table = %v err=%v, want error", peers, expandErr)
	} else if strings.Contains(expandErr.Error(), sigIdentSecret) {
		t.Fatalf("signal expand error leaked %s: %v", sigIdentSecret, expandErr)
	}
	if identLog.Len() == 0 || bytes.Contains(identLog.Bytes(), []byte(sigIdentSecret)) {
		t.Fatalf("signal identities error log = %q, want non-empty log without leaking %s", identLog.String(), sigIdentSecret)
	}
}
