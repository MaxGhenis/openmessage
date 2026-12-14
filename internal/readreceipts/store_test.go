package readreceipts_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/readreceipts"
	"github.com/maxghenis/openmessage/internal/storage/dataversion"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func TestSidecarStoreDoesNotBumpMainDatabaseDataVersion(t *testing.T) {
	dir := t.TempDir()
	v2Path := filepath.Join(dir, "store.sqlite3")
	legacyPath := filepath.Join(dir, "messages.db")
	sidecarPath := filepath.Join(dir, "read_receipts.sqlite3")

	v2Store, err := sqlite.Open(v2Path)
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	defer v2Store.Close()

	legacyStore, err := db.New(legacyPath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer legacyStore.Close()

	sidecar, err := readreceipts.Open(sidecarPath)
	if err != nil {
		t.Fatalf("readreceipts.Open(): %v", err)
	}
	defer sidecar.Close()

	v2Probe := dataversion.New(v2Path)
	defer v2Probe.Close()
	legacyProbe := dataversion.New(legacyPath)
	defer legacyProbe.Close()

	ctx := context.Background()
	v2Before, err := v2Probe.Read(ctx)
	if err != nil {
		t.Fatalf("v2Probe.Read(before): %v", err)
	}
	legacyBefore, err := legacyProbe.Read(ctx)
	if err != nil {
		t.Fatalf("legacyProbe.Read(before): %v", err)
	}

	id := readreceipts.Identity{
		Platform:             "whatsapp",
		ReceivingAccount:     "15550000001@s.whatsapp.net",
		RemoteConversationID: "whatsapp:15550001111@s.whatsapp.net",
		RemoteMessageID:      "WA-MSG-1",
		SenderID:             "15550001111@s.whatsapp.net",
		OccurredAtMS:         1738960000000,
	}
	if err := sidecar.SetSendReadReceiptsEnabled(false); err != nil {
		t.Fatalf("SetSendReadReceiptsEnabled(false): %v", err)
	}
	if err := sidecar.SetSendReadReceiptsEnabled(true); err != nil {
		t.Fatalf("SetSendReadReceiptsEnabled(true): %v", err)
	}
	if err := sidecar.RecordOutcome(id, readreceipts.StatusSent); err != nil {
		t.Fatalf("RecordOutcome(): %v", err)
	}
	recorded, err := sidecar.HasRecorded(id)
	if err != nil || !recorded {
		t.Fatalf("HasRecorded() = (%v, %v), want (true, nil)", recorded, err)
	}

	v2After, err := v2Probe.Read(ctx)
	if err != nil {
		t.Fatalf("v2Probe.Read(after): %v", err)
	}
	legacyAfter, err := legacyProbe.Read(ctx)
	if err != nil {
		t.Fatalf("legacyProbe.Read(after): %v", err)
	}
	if v2After != v2Before {
		t.Fatalf("v2 data_version changed from %d to %d", v2Before, v2After)
	}
	if legacyAfter != legacyBefore {
		t.Fatalf("legacy data_version changed from %d to %d", legacyBefore, legacyAfter)
	}
}

func TestCanonicalKeyBindsPlatformAccountMessageSenderAndTimestamp(t *testing.T) {
	base := readreceipts.Identity{
		Platform:             "signal",
		ReceivingAccount:     "+15551110001",
		RemoteConversationID: "signal:+15550002222",
		RemoteMessageID:      "abc123",
		SenderID:             "+15550002222",
		OccurredAtMS:         1738960000123,
	}
	baseKey := readreceipts.CanonicalKey(base)

	variants := []readreceipts.Identity{
		{Platform: "whatsapp", ReceivingAccount: base.ReceivingAccount, RemoteConversationID: base.RemoteConversationID, RemoteMessageID: base.RemoteMessageID, SenderID: base.SenderID, OccurredAtMS: base.OccurredAtMS},
		{Platform: base.Platform, ReceivingAccount: "+15551110002", RemoteConversationID: base.RemoteConversationID, RemoteMessageID: base.RemoteMessageID, SenderID: base.SenderID, OccurredAtMS: base.OccurredAtMS},
		{Platform: base.Platform, ReceivingAccount: base.ReceivingAccount, RemoteConversationID: "signal:+15550003333", RemoteMessageID: base.RemoteMessageID, SenderID: base.SenderID, OccurredAtMS: base.OccurredAtMS},
		{Platform: base.Platform, ReceivingAccount: base.ReceivingAccount, RemoteConversationID: base.RemoteConversationID, RemoteMessageID: "def456", SenderID: base.SenderID, OccurredAtMS: base.OccurredAtMS},
		{Platform: base.Platform, ReceivingAccount: base.ReceivingAccount, RemoteConversationID: base.RemoteConversationID, RemoteMessageID: base.RemoteMessageID, SenderID: "+15550009999", OccurredAtMS: base.OccurredAtMS},
		{Platform: base.Platform, ReceivingAccount: base.ReceivingAccount, RemoteConversationID: base.RemoteConversationID, RemoteMessageID: base.RemoteMessageID, SenderID: base.SenderID, OccurredAtMS: base.OccurredAtMS + 1},
	}
	for i, variant := range variants {
		if got := readreceipts.CanonicalKey(variant); got == baseKey {
			t.Fatalf("variant %d produced identical CanonicalKey %q", i, got)
		}
	}
}

func TestOptOutPersistenceAndFailClosed(t *testing.T) {
	var nilStore *readreceipts.Store
	if enabled, err := nilStore.SendReadReceiptsEnabled(); err == nil || enabled {
		t.Fatalf("nil store SendReadReceiptsEnabled() = (%v, %v), want (false, err)", enabled, err)
	}

	path := filepath.Join(t.TempDir(), "read_receipts.sqlite3")
	store, err := readreceipts.Open(path)
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	if enabled, err := store.SendReadReceiptsEnabled(); err != nil || !enabled {
		t.Fatalf("default SendReadReceiptsEnabled() = (%v, %v), want (true, nil)", enabled, err)
	}

	if err := store.SetSendReadReceiptsEnabled(false); err != nil {
		t.Fatalf("SetSendReadReceiptsEnabled(false): %v", err)
	}
	_ = store.Close()

	reopened, err := readreceipts.Open(path)
	if err != nil {
		t.Fatalf("reopen Open(): %v", err)
	}
	defer reopened.Close()
	if enabled, err := reopened.SendReadReceiptsEnabled(); err != nil || enabled {
		t.Fatalf("reopened SendReadReceiptsEnabled() = (%v, %v), want (false, nil)", enabled, err)
	}

	if err := reopened.SetSendReadReceiptsEnabled(true); err != nil {
		t.Fatalf("SetSendReadReceiptsEnabled(true): %v", err)
	}
	reopened.SetBeforeSettingsWriteHookForTest(func(bool) error {
		return errors.New("disk full")
	})
	if err := reopened.SetSendReadReceiptsEnabled(false); err == nil {
		t.Fatal("SetSendReadReceiptsEnabled(false) succeeded despite failing hook")
	}
	if enabled, err := reopened.SendReadReceiptsEnabled(); err != nil || enabled {
		t.Fatalf("after failed opt-out, SendReadReceiptsEnabled() = (%v, %v), want fail-closed (false, nil)", enabled, err)
	}
}
