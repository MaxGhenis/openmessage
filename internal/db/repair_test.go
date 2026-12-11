package db

import "testing"

func TestRepairLegacyArtifactsDeletesLegacyWhatsAppReactionPlaceholders(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "whatsapp:group@g.us",
		Name:           "Group",
		IsGroup:        true,
		LastMessageTS:  3000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:m1",
		ConversationID: "whatsapp:group@g.us",
		Body:           "real message",
		TimestampMS:    1000,
		SourcePlatform: "whatsapp",
		SourceID:       "m1",
	}); err != nil {
		t.Fatalf("seed real message: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:reaction-bad",
		ConversationID: "whatsapp:group@g.us",
		Body:           "[Reaction]",
		TimestampMS:    3000,
		SourcePlatform: "whatsapp",
		SourceID:       "reaction-bad",
	}); err != nil {
		t.Fatalf("seed legacy reaction placeholder: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "sms:literal",
		ConversationID: "whatsapp:group@g.us",
		Body:           "[Reaction]",
		TimestampMS:    2000,
		SourcePlatform: "sms",
		SourceID:       "literal",
	}); err != nil {
		t.Fatalf("seed literal message: %v", err)
	}

	report, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("RepairLegacyArtifacts(): %v", err)
	}
	if report.DeletedWhatsAppReactionPlaceholders != 1 {
		t.Fatalf("deleted = %d, want 1", report.DeletedWhatsAppReactionPlaceholders)
	}

	deleted, err := store.GetMessageByID("whatsapp:reaction-bad")
	if err != nil {
		t.Fatalf("GetMessageByID(deleted): %v", err)
	}
	if deleted != nil {
		t.Fatal("expected legacy reaction placeholder to be deleted")
	}

	literal, err := store.GetMessageByID("sms:literal")
	if err != nil {
		t.Fatalf("GetMessageByID(literal): %v", err)
	}
	if literal == nil {
		t.Fatal("expected literal [Reaction] message to remain")
	}

	convo, err := store.GetConversation("whatsapp:group@g.us")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo.LastMessageTS != 2000 {
		t.Fatalf("last_message_ts = %d, want 2000", convo.LastMessageTS)
	}
}

func TestRepairLegacyArtifactsDeletesLegacyWhatsAppUnsupportedPlaceholders(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "whatsapp:direct@s.whatsapp.net",
		Name:           "Direct",
		LastMessageTS:  3000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:real",
		ConversationID: "whatsapp:direct@s.whatsapp.net",
		Body:           "real message",
		TimestampMS:    1000,
		SourcePlatform: "whatsapp",
		SourceID:       "real",
	}); err != nil {
		t.Fatalf("seed real message: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:unsupported-bad",
		ConversationID: "whatsapp:direct@s.whatsapp.net",
		Body:           "[Unsupported message]",
		TimestampMS:    3000,
		SourcePlatform: "whatsapp",
		SourceID:       "unsupported-bad",
	}); err != nil {
		t.Fatalf("seed legacy unsupported placeholder: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "sms:literal-unsupported",
		ConversationID: "whatsapp:direct@s.whatsapp.net",
		Body:           "[Unsupported message]",
		TimestampMS:    2000,
		SourcePlatform: "sms",
		SourceID:       "literal-unsupported",
	}); err != nil {
		t.Fatalf("seed literal unsupported message: %v", err)
	}

	report, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("RepairLegacyArtifacts(): %v", err)
	}
	if report.DeletedWhatsAppUnsupportedRows != 1 {
		t.Fatalf("deleted unsupported = %d, want 1", report.DeletedWhatsAppUnsupportedRows)
	}

	deleted, err := store.GetMessageByID("whatsapp:unsupported-bad")
	if err != nil {
		t.Fatalf("GetMessageByID(deleted): %v", err)
	}
	if deleted != nil {
		t.Fatal("expected legacy unsupported placeholder to be deleted")
	}

	literal, err := store.GetMessageByID("sms:literal-unsupported")
	if err != nil {
		t.Fatalf("GetMessageByID(literal): %v", err)
	}
	if literal == nil {
		t.Fatal("expected literal unsupported message to remain")
	}

	convo, err := store.GetConversation("whatsapp:direct@s.whatsapp.net")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo.LastMessageTS != 2000 {
		t.Fatalf("last_message_ts = %d, want 2000", convo.LastMessageTS)
	}
}

func TestRepairLegacyArtifactsDeletesLegacySignalReactionPlaceholders(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "signal-group:abc",
		Name:           "Signal Group",
		IsGroup:        true,
		LastMessageTS:  3000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:real",
		ConversationID: "signal-group:abc",
		Body:           "real message",
		TimestampMS:    1000,
		SourcePlatform: "signal",
		SourceID:       "real",
	}); err != nil {
		t.Fatalf("seed real message: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:reaction-bad",
		ConversationID: "signal-group:abc",
		Body:           "[Reaction]",
		TimestampMS:    3000,
		SourcePlatform: "signal",
		SourceID:       "reaction-bad",
	}); err != nil {
		t.Fatalf("seed legacy reaction placeholder: %v", err)
	}

	report, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("RepairLegacyArtifacts(): %v", err)
	}
	if report.DeletedSignalReactionPlaceholders != 1 {
		t.Fatalf("deleted = %d, want 1", report.DeletedSignalReactionPlaceholders)
	}

	deleted, err := store.GetMessageByID("signal:reaction-bad")
	if err != nil {
		t.Fatalf("GetMessageByID(deleted): %v", err)
	}
	if deleted != nil {
		t.Fatal("expected legacy Signal reaction placeholder to be deleted")
	}

	convo, err := store.GetConversation("signal-group:abc")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo.LastMessageTS != 1000 {
		t.Fatalf("last_message_ts = %d, want 1000", convo.LastMessageTS)
	}
}

func TestRepairLegacyArtifactsFixesBlankSignalMessagesAndRebuildsFTS(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Felix",
		LastMessageTS:  2000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:empty",
		ConversationID: "signal:+15551234567",
		TimestampMS:    2000,
		SourcePlatform: "signal",
		SourceID:       "empty",
	}); err != nil {
		t.Fatalf("seed blank signal message: %v", err)
	}

	report, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("RepairLegacyArtifacts(): %v", err)
	}
	if report.FixedSignalBlankMessages != 1 {
		t.Fatalf("fixed blank signal rows = %d, want 1", report.FixedSignalBlankMessages)
	}

	msg, err := store.GetMessageByID("signal:empty")
	if err != nil {
		t.Fatalf("GetMessageByID(): %v", err)
	}
	if msg == nil {
		t.Fatal("expected repaired message to remain")
	}
	if msg.Body != repairedSignalBlankMessageBody {
		t.Fatalf("body = %q, want %q", msg.Body, repairedSignalBlankMessageBody)
	}

	var matchedID string
	if err := store.db.QueryRow(`
		SELECT message_id
		FROM `+searchIndexTable+`
		WHERE `+searchIndexTable+` MATCH ?
	`, `"`+repairedSignalBlankMessageBody+`"`).Scan(&matchedID); err != nil {
		t.Fatalf("query %s MATCH repaired body: %v", searchIndexTable, err)
	}
	if matchedID != "signal:empty" {
		t.Fatalf("%s MATCH matchedID = %q, want %q", searchIndexTable, matchedID, "signal:empty")
	}
	if _, err := store.db.Exec(`INSERT INTO ` + searchIndexTable + `(` + searchIndexTable + `, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Fatalf("%s content-aware integrity-check: %v", searchIndexTable, err)
	}
}

func TestRepairLegacyArtifactsReportsLegacyWhatsAppMediaPlaceholders(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "whatsapp:direct@s.whatsapp.net",
		Name:           "Jenn",
		LastMessageTS:  1000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:photo",
		ConversationID: "whatsapp:direct@s.whatsapp.net",
		Body:           "[Photo]",
		TimestampMS:    1000,
		SourcePlatform: "whatsapp",
		SourceID:       "photo",
	}); err != nil {
		t.Fatalf("seed placeholder media: %v", err)
	}

	report, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("RepairLegacyArtifacts(): %v", err)
	}
	if report.RemainingWhatsAppMediaPlaceholders != 1 {
		t.Fatalf("remaining media placeholders = %d, want 1", report.RemainingWhatsAppMediaPlaceholders)
	}

	msg, err := store.GetMessageByID("whatsapp:photo")
	if err != nil {
		t.Fatalf("GetMessageByID(): %v", err)
	}
	if msg == nil {
		t.Fatal("expected legacy media placeholder to remain untouched")
	}
}

func TestRepairLegacyArtifactsFixesOutgoingGoogleMessageAttribution(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "sms:will",
		Name:           "Will",
		LastMessageTS:  3000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "sms:good-outgoing",
		ConversationID: "sms:will",
		Body:           "Known good outgoing",
		TimestampMS:    1000,
		Status:         "OUTGOING_COMPLETE",
		IsFromMe:       true,
		SenderName:     "Max Ghenis",
		SenderNumber:   "+16506303657",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed known outgoing: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "sms:bad-outgoing",
		ConversationID: "sms:will",
		Body:           "Should be from me",
		TimestampMS:    2000,
		Status:         "OUTGOING_COMPLETE",
		IsFromMe:       false,
	}); err != nil {
		t.Fatalf("seed broken outgoing: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "sms:incoming",
		ConversationID: "sms:will",
		Body:           "Still incoming",
		TimestampMS:    3000,
		Status:         "INCOMING_COMPLETE",
		IsFromMe:       false,
		SenderName:     "Will",
		SenderNumber:   "+19145550123",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed incoming: %v", err)
	}

	report, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("RepairLegacyArtifacts(): %v", err)
	}
	if report.FixedGoogleOutgoingAttributionRows != 1 {
		t.Fatalf("fixed rows = %d, want 1", report.FixedGoogleOutgoingAttributionRows)
	}

	fixed, err := store.GetMessageByID("sms:bad-outgoing")
	if err != nil {
		t.Fatalf("GetMessageByID(fixed): %v", err)
	}
	if fixed == nil {
		t.Fatal("expected fixed outgoing message to remain")
	}
	if !fixed.IsFromMe {
		t.Fatal("expected fixed outgoing message to be marked from me")
	}
	if fixed.SenderName != "Max Ghenis" {
		t.Fatalf("sender_name = %q, want Max Ghenis", fixed.SenderName)
	}
	if fixed.SenderNumber != "+16506303657" {
		t.Fatalf("sender_number = %q, want +16506303657", fixed.SenderNumber)
	}
	if fixed.SourcePlatform != "sms" {
		t.Fatalf("source_platform = %q, want sms", fixed.SourcePlatform)
	}

	incoming, err := store.GetMessageByID("sms:incoming")
	if err != nil {
		t.Fatalf("GetMessageByID(incoming): %v", err)
	}
	if incoming == nil {
		t.Fatal("expected incoming message to remain")
	}
	if incoming.IsFromMe {
		t.Fatal("expected incoming message to remain not-from-me")
	}
}

func TestRepairLegacyArtifactsBackfillsBlankDisplayProtocol(t *testing.T) {
	store := newTestStore(t)

	seedConv := func(id, protocol, platform string) {
		t.Helper()
		if err := store.UpsertConversation(&Conversation{
			ConversationID:  id,
			Name:            id,
			LastMessageTS:   5000,
			SourcePlatform:  platform,
			DisplayProtocol: protocol,
		}); err != nil {
			t.Fatalf("seed conv %s: %v", id, err)
		}
	}
	seedMsg := func(id, convID, status string, ts int64, platform string) {
		t.Helper()
		if _, err := store.db.Exec(`
			INSERT INTO messages (message_id, conversation_id, body, timestamp_ms, status, is_from_me, source_platform)
			VALUES (?, ?, 'hi', ?, ?, 1, ?)
		`, id, convID, ts, status, platform); err != nil {
			t.Fatalf("insert raw msg %s: %v", id, err)
		}
	}

	// Oliver-style RCS thread with OUTGOING_DISPLAYED and no tombstones.
	seedConv("sms:oliver", "", "sms")
	seedMsg("m-oliver-1", "sms:oliver", "INCOMING_COMPLETE", 1000, "sms")
	seedMsg("m-oliver-2", "sms:oliver", "OUTGOING_DISPLAYED", 2000, "sms")

	// RBM thread (Royal Bank of Canada) with RBM tombstone + OUTGOING_DELIVERED.
	seedConv("sms:rbc", "", "sms")
	seedMsg("m-rbc-1", "sms:rbc", "MESSAGE_STATUS_TOMBSTONE_RBM_INCOMING_CONVERSATION_CREATED", 1000, "sms")
	seedMsg("m-rbc-2", "sms:rbc", "OUTGOING_DELIVERED", 2000, "sms")

	// Thread with older SMS tombstone then newer OUTGOING_DISPLAYED -> newest wins (RCS).
	seedConv("sms:upgraded", "", "sms")
	seedMsg("m-upg-1", "sms:upgraded", "TOMBSTONE_ONE_ON_ONE_SMS_CREATED", 1000, "sms")
	seedMsg("m-upg-2", "sms:upgraded", "OUTGOING_DISPLAYED", 2000, "sms")
	seedMsg("m-upg-3", "sms:upgraded", "TOMBSTONE_SHOW_LINK_PREVIEWS", 3000, "sms")

	// Thread with only OUTGOING_DELIVERED stays blank (SMS delivery reports exist).
	seedConv("sms:delivered-only", "", "sms")
	seedMsg("m-del-1", "sms:delivered-only", "OUTGOING_DELIVERED", 1000, "sms")

	// Already-populated Text conversation must not be overwritten.
	seedConv("sms:already-text", "Text", "sms")
	seedMsg("m-text-1", "sms:already-text", "OUTGOING_DISPLAYED", 1000, "sms")

	// Non-SMS conversation stays blank.
	seedConv("whatsapp:1", "", "whatsapp")
	seedMsg("m-wa-1", "whatsapp:1", "OUTGOING_DISPLAYED", 1000, "whatsapp")

	// SMS conversation containing only a mis-tagged whatsapp message stays blank.
	seedConv("sms:mixed-wa", "", "sms")
	seedMsg("m-mixed-wa-1", "sms:mixed-wa", "OUTGOING_DISPLAYED", 1000, "whatsapp")

	// Recipient-lost-RCS status does not mark blank thread as RCS; decryption error does.
	seedConv("sms:lost-rcs", "", "sms")
	seedMsg("m-lost-1", "sms:lost-rcs", "OUTGOING_FAILED_RECIPIENT_LOST_RCS", 1000, "sms")

	seedConv("sms:decrypt-err", "", "sms")
	seedMsg("m-dec-1", "sms:decrypt-err", "INCOMING_FAILED_TO_DECRYPT", 3000, "sms")

	// Pre-migration Text row (display_protocol='Text', display_protocol_ts=0, host last_message_ts=9999)
	// gets display_protocol_ts seeded from its matching SMS tombstone (1000) so newer RCS upgrades it.
	if _, err := store.db.Exec(`
		INSERT INTO conversations (conversation_id, name, last_message_ts, source_platform, display_protocol, display_protocol_ts)
		VALUES ('sms:premig-text', 'PreMigText', 9999, 'sms', 'Text', 0)
	`); err != nil {
		t.Fatalf("seed premig-text: %v", err)
	}
	seedMsg("m-pre-1", "sms:premig-text", "TOMBSTONE_ONE_ON_ONE_SMS_CREATED", 1000, "sms")

	report, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("RepairLegacyArtifacts(): %v", err)
	}
	if report.FixedConversationDisplayProtocols != 4 {
		t.Fatalf("FixedConversationDisplayProtocols = %d, want 4", report.FixedConversationDisplayProtocols)
	}

	want := map[string]struct {
		protocol string
		ts       int64
	}{
		"sms:oliver":         {"RCS", 2000},
		"sms:rbc":            {"RCS", 1000},
		"sms:upgraded":       {"RCS", 2000},
		"sms:decrypt-err":    {"RCS", 3000},
		"sms:premig-text":    {"Text", 1000},
		"sms:delivered-only": {"", 0},
		"sms:already-text":   {"Text", 0},
		"whatsapp:1":         {"", 0},
		"sms:mixed-wa":       {"", 0},
		"sms:lost-rcs":       {"", 0},
	}
	for id, w := range want {
		conv, err := store.GetConversation(id)
		if err != nil {
			t.Fatalf("GetConversation(%s): %v", id, err)
		}
		if conv.DisplayProtocol != w.protocol || conv.DisplayProtocolTS != w.ts {
			t.Errorf("%s = (%q, ts=%d), want (%q, ts=%d)", id, conv.DisplayProtocol, conv.DisplayProtocolTS, w.protocol, w.ts)
		}
	}

	// Phone RCS message at 2000 (< host LastMessageTS 9999, > repaired DisplayProtocolTS 1000) upgrades premig-text.
	if err := store.InferConversationDisplayProtocol("sms:premig-text", "RCS", 2000); err != nil {
		t.Fatalf("upgrade premig-text: %v", err)
	}
	preMig, _ := store.GetConversation("sms:premig-text")
	if preMig.DisplayProtocol != "RCS" || preMig.DisplayProtocolTS != 2000 {
		t.Fatalf("premig-text after upgrade = %+v, want RCS@2000", preMig)
	}

	// Historical backfill older than the repaired timestamp (2000) must not clobber Oliver's RCS.
	if err := store.InferConversationDisplayProtocol("sms:oliver", "Text", 1500); err != nil {
		t.Fatalf("InferConversationDisplayProtocol: %v", err)
	}
	oliver, _ := store.GetConversation("sms:oliver")
	if oliver.DisplayProtocol != "RCS" {
		t.Fatalf("older backfill clobbered repaired Oliver protocol = %q, want RCS", oliver.DisplayProtocol)
	}

	// Second run must be an idempotent no-op.
	second, err := store.RepairLegacyArtifacts()
	if err != nil {
		t.Fatalf("second RepairLegacyArtifacts(): %v", err)
	}
	if second.FixedConversationDisplayProtocols != 0 {
		t.Fatalf("second run FixedConversationDisplayProtocols = %d, want 0", second.FixedConversationDisplayProtocols)
	}
}
