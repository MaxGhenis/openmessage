package ingest

import (
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
)

func waWorkerRecord(t *testing.T, envelope whatsAppFrameEnvelope) bridge.RawIngressRecord {
	t.Helper()
	rec := waRecord(waJSON(t, envelope))
	rec.AccountID = waWorkerAccountID
	return rec
}

func waHistoryWorkerRecord(t *testing.T, history *waHistorySync.HistorySync) bridge.RawIngressRecord {
	t.Helper()
	rec := waHistoryRecord(t, history)
	rec.AccountID = waWorkerAccountID
	return rec
}

func TestV2WhatsAppHistorySyncGroupConversationsMetadataAndEmptyGroupPolicy(t *testing.T) {
	harness := newWhatsAppWorkerHarness(t)
	source := v2read.New(harness.store)

	activeGroupJID := "120363421977423583@g.us"
	rawTitleGroupJID := "120363421977423584@g.us"
	dormantGroupJID := "120363421977423585@g.us"

	history := &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
		Pushnames: []*waHistorySync.Pushname{
			{ID: proto.String("14155550101@s.whatsapp.net"), Pushname: proto.String("Alice")},
			{ID: proto.String("14155550102@s.whatsapp.net"), Pushname: proto.String("Bob")},
		},
		Conversations: []*waHistorySync.Conversation{
			{
				ID:          proto.String(activeGroupJID),
				Name:        proto.String("Weekend Crew"),
				DisplayName: proto.String("Old Display"),
				Participant: []*waHistorySync.GroupParticipant{
					{UserJID: proto.String("14155550101@s.whatsapp.net"), Rank: waHistorySync.GroupParticipant_SUPERADMIN.Enum()},
					{UserJID: proto.String("14155550102@s.whatsapp.net"), Rank: waHistorySync.GroupParticipant_REGULAR.Enum()},
				},
				Messages: []*waHistorySync.HistorySyncMsg{
					{
						Message: &waWeb.WebMessageInfo{
							Key: &waCommon.MessageKey{
								RemoteJID:   proto.String(activeGroupJID),
								ID:          proto.String("wa-hist-group-1"),
								FromMe:      proto.Bool(false),
								Participant: proto.String("14155550101@s.whatsapp.net"),
							},
							MessageTimestamp: proto.Uint64(1_700_000_101),
							PushName:         proto.String("Alice"),
							Message:          &waE2E.Message{Conversation: proto.String("Trailhead at 8")},
						},
					},
				},
			},
			{
				// Raw JID in Name must be rejected in favor of non-raw DisplayName.
				ID:          proto.String(rawTitleGroupJID),
				Name:        proto.String(rawTitleGroupJID),
				DisplayName: proto.String("Display Fallback Group"),
				Messages: []*waHistorySync.HistorySyncMsg{
					{
						Message: &waWeb.WebMessageInfo{
							Key: &waCommon.MessageKey{
								RemoteJID:   proto.String(rawTitleGroupJID),
								ID:          proto.String("wa-hist-group-2"),
								FromMe:      proto.Bool(true),
								Participant: proto.String("14155550100@s.whatsapp.net"),
							},
							MessageTimestamp: proto.Uint64(1_700_000_102),
							Message:          &waE2E.Message{Conversation: proto.String("On my way")},
						},
					},
				},
			},
			{
				// Group with zero historical messages sets UpdateOnlyIfExists so
				// nonexistent groups are not materialized prematurely as empty threads.
				ID:   proto.String(dormantGroupJID),
				Name: proto.String("Dormant Group"),
				Participant: []*waHistorySync.GroupParticipant{
					{UserJID: proto.String("14155550103@s.whatsapp.net")},
				},
			},
		},
	}

	i01MustAppend(t, harness.sink, waHistoryWorkerRecord(t, history))
	i01WaitFor(t, "history group conversations projected and imported", func() bool {
		snap := harness.counters.Snapshot(waWorkerAccountID)
		return snap.Projected == 1 && snap.Imported == 1
	})

	active, err := source.GetConversation(whatsAppRemoteConversationID(activeGroupJID))
	if err != nil {
		t.Fatalf("GetConversation(activeGroup): %v", err)
	}
	if active.Name != "Weekend Crew" || !active.IsGroup {
		t.Fatalf("active group = %+v, want Name=%q IsGroup=true", active, "Weekend Crew")
	}
	var participants []struct {
		Name   string `json:"name"`
		Number string `json:"number"`
	}
	if err := json.Unmarshal([]byte(active.Participants), &participants); err != nil {
		t.Fatalf("unmarshal active participants: %v", err)
	}
	if len(participants) != 2 {
		t.Fatalf("active participants = %+v, want 2 entries", participants)
	}

	rawFallback, err := source.GetConversation(whatsAppRemoteConversationID(rawTitleGroupJID))
	if err != nil {
		t.Fatalf("GetConversation(rawTitleGroup): %v", err)
	}
	if rawFallback.Name != "Display Fallback Group" {
		t.Fatalf("rawFallback.Name = %q, want %q", rawFallback.Name, "Display Fallback Group")
	}

	if _, err := source.GetConversation(whatsAppRemoteConversationID(dormantGroupJID)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("dormant group GetConversation err = %v, want sql.ErrNoRows", err)
	}
}

func TestV2WhatsAppConversationFramesProvenanceRevisionAndDelayedHistorySync(t *testing.T) {
	harness := newWhatsAppWorkerHarness(t)
	source := v2read.New(harness.store)

	groupJID := "120363421977423590@g.us"
	remoteID := whatsAppRemoteConversationID(groupJID)

	appendAndWait := func(env whatsAppFrameEnvelope, label string, check func(*db.Conversation) bool) *db.Conversation {
		t.Helper()
		i01MustAppend(t, harness.sink, waWorkerRecord(t, env))
		var got *db.Conversation
		i01WaitFor(t, label, func() bool {
			convo, err := source.GetConversation(remoteID)
			if err != nil {
				return false
			}
			got = convo
			return check(convo)
		})
		return got
	}

	// 1. Live create sets explicit subject and full participant list (including self).
	convo := appendAndWait(whatsAppFrameEnvelope{
		Kind:            whatsAppFrameConversation,
		ChatJID:         groupJID,
		Title:           "Project Launch",
		TitleProvenance: "explicit",
		RemoteRevision:  "wa:00000000000000000002:0000000001",
		Participants: []whatsAppConversationParticipant{
			{Raw: "14155550100@s.whatsapp.net", Name: "Self User", IsSelf: true},
			{Raw: "14155550101@s.whatsapp.net", Name: "Alice"},
			{Raw: "14155550102@s.whatsapp.net", Name: "Bob"},
		},
	}, "explicit group created", func(c *db.Conversation) bool {
		return c.Name == "Project Launch"
	})
	if !convo.IsGroup {
		t.Fatalf("convo.IsGroup = false, want true")
	}

	// 2. Omitted participants with KeepParticipantsIfEmpty preserves roster,
	//    and stale revision from an earlier epoch is ignored.
	i01MustAppend(t, harness.sink, waWorkerRecord(t, whatsAppFrameEnvelope{
		Kind:            whatsAppFrameConversation,
		ChatJID:         groupJID,
		Title:           "Stale Connection Title",
		TitleProvenance: "explicit",
		RemoteRevision:  "wa:00000000000000000001:0000000099",
		Participants:    []whatsAppConversationParticipant{{Raw: "14155550109@s.whatsapp.net", Name: "Wrong Peer"}},
	}))

	// 3. Newer frame with KeepParticipantsIfEmpty updates explicit title to "Alice & Bob"
	//    (explicitly named identical to derived fallback) without dropping roster.
	appendAndWait(whatsAppFrameEnvelope{
		Kind:                    whatsAppFrameConversation,
		ChatJID:                 groupJID,
		Title:                   "Alice & Bob",
		TitleProvenance:         "explicit",
		KeepParticipantsIfEmpty: true,
		RemoteRevision:          "wa:00000000000000000002:0000000002",
	}, "explicit title Alice & Bob updated", func(c *db.Conversation) bool {
		return c.Name == "Alice & Bob"
	})

	// Check participants still hold all 3 original members despite step 2 & 3.
	convo, err := source.GetConversation(remoteID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	var plist []struct {
		Number string `json:"number"`
		IsMe   bool   `json:"is_me"`
	}
	if err := json.Unmarshal([]byte(convo.Participants), &plist); err != nil {
		t.Fatalf("unmarshal participants: %v", err)
	}
	if len(plist) != 3 {
		t.Fatalf("participants = %+v, want 3 preserved members", plist)
	}

	// 4. Delayed HistorySync carrying old name AND derived update must NOT overwrite explicit "Alice & Bob".
	i01MustAppend(t, harness.sink, waHistoryWorkerRecord(t, &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{
			ID:   proto.String(groupJID),
			Name: proto.String("Stale Historical Subject"),
			Messages: []*waHistorySync.HistorySyncMsg{{
				Message: &waWeb.WebMessageInfo{
					Key: &waCommon.MessageKey{
						RemoteJID:   proto.String(groupJID),
						ID:          proto.String("wa-delayed-hist-1"),
						FromMe:      proto.Bool(false),
						Participant: proto.String("14155550101@s.whatsapp.net"),
					},
					MessageTimestamp: proto.Uint64(1_700_000_201),
					Message:          &waE2E.Message{Conversation: proto.String("Old msg")},
				},
			}},
		}},
	}))
	i01WaitFor(t, "delayed history message projected", func() bool {
		return harness.counters.Snapshot(waWorkerAccountID).Projected == 1
	})
	i01MustAppend(t, harness.sink, waWorkerRecord(t, whatsAppFrameEnvelope{
		Kind:                    whatsAppFrameConversation,
		ChatJID:                 groupJID,
		Title:                   "Wrong Derived Title",
		TitleProvenance:         "derived",
		KeepParticipantsIfEmpty: true,
		RemoteRevision:          "wa:00000000000000000002:0000000003",
	}))
	i01WaitFor(t, "derived frame revision applied", func() bool {
		raw, err := harness.store.GetConversationByRemote(waWorkerAccountID, remoteID)
		return err == nil && raw.RemoteRevision != nil && *raw.RemoteRevision == "wa:00000000000000000002:0000000003"
	})
	afterHist, err := source.GetConversation(remoteID)
	if err != nil {
		t.Fatalf("GetConversation after delayed history: %v", err)
	}
	if afterHist.Name != "Alice & Bob" {
		t.Fatalf("afterHist.Name = %q, want preserved explicit %q", afterHist.Name, "Alice & Bob")
	}

	// 5. Explicit subject clear switches to derived fallback with "cleared" provenance,
	//    and a second delayed HistorySync still cannot resurrect the old subject.
	appendAndWait(whatsAppFrameEnvelope{
		Kind:                    whatsAppFrameConversation,
		ChatJID:                 groupJID,
		Title:                   "Alice & Bob & Charlie",
		TitleProvenance:         "cleared",
		KeepParticipantsIfEmpty: true,
		RemoteRevision:          "wa:00000000000000000002:0000000004",
	}, "cleared title updated", func(c *db.Conversation) bool {
		return c.Name == "Alice & Bob & Charlie"
	})

	i01MustAppend(t, harness.sink, waHistoryWorkerRecord(t, &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{
			ID:   proto.String(groupJID),
			Name: proto.String("Resurrected Old Subject"),
			Messages: []*waHistorySync.HistorySyncMsg{{
				Message: &waWeb.WebMessageInfo{
					Key: &waCommon.MessageKey{
						RemoteJID:   proto.String(groupJID),
						ID:          proto.String("wa-delayed-hist-2"),
						FromMe:      proto.Bool(false),
						Participant: proto.String("14155550101@s.whatsapp.net"),
					},
					MessageTimestamp: proto.Uint64(1_700_000_202),
					Message:          &waE2E.Message{Conversation: proto.String("Older msg")},
				},
			}},
		}},
	}))
	i01WaitFor(t, "second delayed history message projected", func() bool {
		return harness.counters.Snapshot(waWorkerAccountID).Projected == 2
	})

	afterClear, err := source.GetConversation(remoteID)
	if err != nil {
		t.Fatalf("GetConversation after cleared + delayed history: %v", err)
	}
	if afterClear.Name != "Alice & Bob & Charlie" {
		t.Fatalf("afterClear.Name = %q, want %q (cleared must not be overwritten by delayed HistorySync)", afterClear.Name, "Alice & Bob & Charlie")
	}
}

func TestV2WhatsAppDelayedHistorySyncPreservesLiveParticipantsAndIdentityDisplayNames(t *testing.T) {
	harness := newWhatsAppWorkerHarness(t)
	source := v2read.New(harness.store)

	groupJID := "120363421977423591@g.us"
	remoteID := whatsAppRemoteConversationID(groupJID)

	i01MustAppend(t, harness.sink, waWorkerRecord(t, whatsAppFrameEnvelope{
		Kind:            whatsAppFrameConversation,
		ChatJID:         groupJID,
		Title:           "Live Crew",
		TitleProvenance: "explicit",
		RemoteRevision:  "wa:00000000000000000002:0000000001",
		Participants: []whatsAppConversationParticipant{
			{Raw: "14155550100@s.whatsapp.net", Name: "Self User", IsSelf: true},
			{Raw: "14155550101@s.whatsapp.net", Name: "Alice Real"},
			{Raw: "14155550102@s.whatsapp.net", Name: "Bob Real"},
		},
	}))
	i01WaitFor(t, "live conversation ready", func() bool {
		c, err := source.GetConversation(remoteID)
		return err == nil && c.Name == "Live Crew"
	})

	// Delayed HistorySync brings stale group title, subset participant roster (missing Bob & self),
	// and older/overwriting pushname for Alice — none of these may clobber live state.
	i01MustAppend(t, harness.sink, waHistoryWorkerRecord(t, &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Pushnames: []*waHistorySync.Pushname{
			{ID: proto.String("14155550101@s.whatsapp.net"), Pushname: proto.String("Old Alias")},
		},
		Conversations: []*waHistorySync.Conversation{{
			ID:   proto.String(groupJID),
			Name: proto.String("Old History Crew"),
			Participant: []*waHistorySync.GroupParticipant{
				{UserJID: proto.String("14155550100@s.whatsapp.net")},
				{UserJID: proto.String("14155550101@s.whatsapp.net")},
			},
			Messages: []*waHistorySync.HistorySyncMsg{{
				Message: &waWeb.WebMessageInfo{
					Key: &waCommon.MessageKey{
						RemoteJID:   proto.String(groupJID),
						ID:          proto.String("wa-hist-roster-guard-1"),
						FromMe:      proto.Bool(false),
						Participant: proto.String("14155550101@s.whatsapp.net"),
					},
					MessageTimestamp: proto.Uint64(1_700_000_250),
					PushName:         proto.String("Old Alias"),
					Message:          &waE2E.Message{Conversation: proto.String("Old hello")},
				},
			}},
		}},
	}))
	i01WaitFor(t, "delayed history message processed", func() bool {
		return harness.counters.Snapshot(waWorkerAccountID).Projected == 1
	})

	convo, err := source.GetConversation(remoteID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if convo.Name != "Live Crew" {
		t.Fatalf("convo.Name = %q, want preserved Live Crew", convo.Name)
	}
	var plist []struct {
		Name   string `json:"name"`
		Number string `json:"number"`
		IsMe   bool   `json:"is_me"`
	}
	if err := json.Unmarshal([]byte(convo.Participants), &plist); err != nil {
		t.Fatalf("unmarshal participants: %v", err)
	}
	if len(plist) != 3 {
		t.Fatalf("participants = %+v, want 3 preserved members (delayed HistorySync must not drop Bob)", plist)
	}
	var sawSelf, sawAliceReal bool
	for _, p := range plist {
		if p.Number == "+14155550100" && p.IsMe {
			sawSelf = true
		}
		if p.Number == "+14155550101" {
			if p.Name != "Alice Real" {
				t.Fatalf("Alice DisplayName = %q, want preserved Alice Real", p.Name)
			}
			sawAliceReal = true
		}
	}
	if !sawSelf || !sawAliceReal {
		t.Fatalf("participants = %+v, want self IsMe=true and Alice Real preserved", plist)
	}
}

func TestV2WhatsAppUnannotatedMigratedDerivedGroupTitleAllowsHistoryAndDerivedPromotion(t *testing.T) {
	harness := newWhatsAppWorkerHarness(t)
	source := v2read.New(harness.store)

	seedMigratedGroup := func(jid, title string) string {
		remoteID := whatsAppRemoteConversationID(jid)
		convID := v2keys.DeriveID("conversation", waWorkerAccountID, remoteID)
		aliceKey, err := v2keys.IdentityKey(waWorkerAccountID, string(bridge.PlatformWhatsApp), "+14155550101")
		if err != nil {
			t.Fatalf("IdentityKey(alice): %v", err)
		}
		bobKey, err := v2keys.IdentityKey(waWorkerAccountID, string(bridge.PlatformWhatsApp), "+14155550102")
		if err != nil {
			t.Fatalf("IdentityKey(bob): %v", err)
		}
		selfKey, err := v2keys.IdentityKey(waWorkerAccountID, string(bridge.PlatformWhatsApp), "+14155550100")
		if err != nil {
			t.Fatalf("IdentityKey(self): %v", err)
		}
		for _, spec := range []struct {
			key    v2keys.Identity
			raw    string
			name   string
			isSelf bool
		}{
			{selfKey, "+14155550100", "Self User", true},
			{aliceKey, "+14155550101", "Alice", false},
			{bobKey, "+14155550102", "Bob", false},
		} {
			if err := harness.store.UpsertIdentity(sqlite.Identity{
				IdentityID:     v2keys.DeriveID("identity", waWorkerAccountID, spec.key.Kind+"\x1f"+spec.key.Canonical),
				AccountID:      waWorkerAccountID,
				Kind:           sqlite.IdentityKind(spec.key.Kind),
				CanonicalValue: spec.key.Canonical,
				RawValue:       spec.raw,
				DisplayName:    spec.name,
				IsSelf:         spec.isSelf,
				MetadataJSON:   "{}",
				CreatedAtMS:    waWorkerNow.UnixMilli(),
				UpdatedAtMS:    waWorkerNow.UnixMilli(),
			}); err != nil {
				t.Fatalf("UpsertIdentity(%s): %v", spec.name, err)
			}
		}
		if err := harness.store.UpsertConversation(sqlite.Conversation{
			ConversationID:       convID,
			AccountID:            waWorkerAccountID,
			RemoteConversationID: remoteID,
			Kind:                 sqlite.ConversationKindGroup,
			Title:                title,
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          waWorkerNow.UnixMilli(),
			UpdatedAtMS:          waWorkerNow.UnixMilli(),
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := harness.store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
			{AccountID: waWorkerAccountID, ConversationID: convID, IdentityID: v2keys.DeriveID("identity", waWorkerAccountID, selfKey.Kind+"\x1f"+selfKey.Canonical), Role: sqlite.ParticipantRoleMember, DisplayName: "Self User", IsActive: true},
			{AccountID: waWorkerAccountID, ConversationID: convID, IdentityID: v2keys.DeriveID("identity", waWorkerAccountID, aliceKey.Kind+"\x1f"+aliceKey.Canonical), Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: waWorkerAccountID, ConversationID: convID, IdentityID: v2keys.DeriveID("identity", waWorkerAccountID, bobKey.Kind+"\x1f"+bobKey.Canonical), Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants: %v", err)
		}
		return remoteID
	}

	derivedGroupJID := "120363421977423592@g.us"
	derivedRemote := seedMigratedGroup(derivedGroupJID, "Alice & Bob")

	historyPromotedJID := "120363421977423593@g.us"
	historyPromotedRemote := seedMigratedGroup(historyPromotedJID, "Alice & Bob")

	namedGroupJID := "120363421977423594@g.us"
	namedRemote := seedMigratedGroup(namedGroupJID, "Board Meeting")

	// 1. Live derived roster update replaces unannotated migrated derived title.
	i01MustAppend(t, harness.sink, waWorkerRecord(t, whatsAppFrameEnvelope{
		Kind:            whatsAppFrameConversation,
		ChatJID:         derivedGroupJID,
		Title:           "Alice, Bob, Charlie",
		TitleProvenance: "derived",
		RemoteRevision:  "wa:00000000000000000002:0000000001",
		Participants: []whatsAppConversationParticipant{
			{Raw: "14155550100@s.whatsapp.net", Name: "Self User", IsSelf: true},
			{Raw: "14155550101@s.whatsapp.net", Name: "Alice"},
			{Raw: "14155550102@s.whatsapp.net", Name: "Bob"},
			{Raw: "14155550103@s.whatsapp.net", Name: "Charlie"},
		},
	}))
	i01WaitFor(t, "unannotated derived group updated", func() bool {
		c, err := source.GetConversation(derivedRemote)
		return err == nil && c.Name == "Alice, Bob, Charlie"
	})

	// 2. HistorySync promotes unannotated derived group to real subject, while preserving unannotated real subject.
	i01MustAppend(t, harness.sink, waHistoryWorkerRecord(t, &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{
			{
				ID:   proto.String(historyPromotedJID),
				Name: proto.String("Weekend Crew"),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID:   proto.String(historyPromotedJID),
							ID:          proto.String("wa-mig-hist-1"),
							Participant: proto.String("14155550101@s.whatsapp.net"),
						},
						MessageTimestamp: proto.Uint64(1_700_000_260),
						Message:          &waE2E.Message{Conversation: proto.String("Promote title")},
					},
				}},
			},
			{
				ID:   proto.String(namedGroupJID),
				Name: proto.String("Stale Historical Title"),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID:   proto.String(namedGroupJID),
							ID:          proto.String("wa-mig-hist-2"),
							Participant: proto.String("14155550101@s.whatsapp.net"),
						},
						MessageTimestamp: proto.Uint64(1_700_000_261),
						Message:          &waE2E.Message{Conversation: proto.String("Preserve real title")},
					},
				}},
			},
		},
	}))
	i01WaitFor(t, "migrated history promotion processed", func() bool {
		c, err := source.GetConversation(historyPromotedRemote)
		return err == nil && c.Name == "Weekend Crew" && harness.counters.Snapshot(waWorkerAccountID).Imported == 1
	})

	named, err := source.GetConversation(namedRemote)
	if err != nil {
		t.Fatalf("GetConversation(named): %v", err)
	}
	if named.Name != "Board Meeting" {
		t.Fatalf("named.Name = %q, want preserved %q", named.Name, "Board Meeting")
	}
}

func TestV2WhatsAppHistorySyncReactionOnlyGroupSetsUpdateOnlyIfExists(t *testing.T) {
	harness := newWhatsAppWorkerHarness(t)
	source := v2read.New(harness.store)

	unknownGroupJID := "120363421977423595@g.us"
	existingGroupJID := "120363421977423596@g.us"
	normalGroupJID := "120363421977423597@g.us"

	// Seed existing group with raw fallback title before HistorySync arrives.
	existingConvID := "wa-conv-existing-react"
	if err := harness.store.UpsertConversation(sqlite.Conversation{
		ConversationID:       existingConvID,
		AccountID:            waWorkerAccountID,
		RemoteConversationID: whatsAppRemoteConversationID(existingGroupJID),
		Kind:                 sqlite.ConversationKindGroup,
		Title:                existingGroupJID,
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          waWorkerNow.UnixMilli(),
		UpdatedAtMS:          waWorkerNow.UnixMilli(),
	}); err != nil {
		t.Fatalf("seed existing conversation: %v", err)
	}

	reactionOnlyMsg := func(remoteJID, id string) *waHistorySync.HistorySyncMsg {
		return &waHistorySync.HistorySyncMsg{
			Message: &waWeb.WebMessageInfo{
				Key: &waCommon.MessageKey{
					RemoteJID:   proto.String(remoteJID),
					ID:          proto.String(id),
					Participant: proto.String("14155550101@s.whatsapp.net"),
				},
				MessageTimestamp: proto.Uint64(1_700_000_270),
				Message: &waE2E.Message{
					ReactionMessage: &waE2E.ReactionMessage{
						Key:  &waCommon.MessageKey{ID: proto.String("target-1")},
						Text: proto.String("+"),
					},
				},
			},
		}
	}

	i01MustAppend(t, harness.sink, waHistoryWorkerRecord(t, &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{
			{
				ID:   proto.String(unknownGroupJID),
				Name: proto.String("Reaction Only Unknown"),
				Participant: []*waHistorySync.GroupParticipant{
					{UserJID: proto.String("14155550101@s.whatsapp.net")},
				},
				Messages: []*waHistorySync.HistorySyncMsg{reactionOnlyMsg(unknownGroupJID, "wa-react-only-1")},
			},
			{
				ID:       proto.String(existingGroupJID),
				Name:     proto.String("Reaction Updates Existing"),
				Messages: []*waHistorySync.HistorySyncMsg{reactionOnlyMsg(existingGroupJID, "wa-react-only-2")},
			},
			{
				ID:   proto.String(normalGroupJID),
				Name: proto.String("Real Message Group"),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID:   proto.String(normalGroupJID),
							ID:          proto.String("wa-real-msg-1"),
							Participant: proto.String("14155550101@s.whatsapp.net"),
						},
						MessageTimestamp: proto.Uint64(1_700_000_271),
						Message:          &waE2E.Message{Conversation: proto.String("Hello")},
					},
				}},
			},
		},
	}))
	i01WaitFor(t, "reaction-only history sync processed", func() bool {
		c, err := source.GetConversation(whatsAppRemoteConversationID(normalGroupJID))
		return err == nil && c.Name == "Real Message Group" && harness.counters.Snapshot(waWorkerAccountID).Projected == 1
	})

	if _, err := source.GetConversation(whatsAppRemoteConversationID(unknownGroupJID)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown reaction-only group GetConversation err = %v, want sql.ErrNoRows", err)
	}
	existing, err := source.GetConversation(whatsAppRemoteConversationID(existingGroupJID))
	if err != nil {
		t.Fatalf("GetConversation(existing): %v", err)
	}
	if existing.Name != "Reaction Updates Existing" {
		t.Fatalf("existing.Name = %q, want %q", existing.Name, "Reaction Updates Existing")
	}
}
