package whatsapp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func TestIngressAdapterProjectsWhatsAppConversationFramesToV2Read(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "adapter-v2.sqlite3")
	store, err := sqlite.Open(storePath)
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("store.Close(): %v", err)
		}
	})
	const accountID = "whatsapp-primary"
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   string(bridge.PlatformWhatsApp),
		DisplayName: "WhatsApp Adapter V2 Test",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: whatsappAdapterTestEpoch.UnixMilli(),
		UpdatedAtMS: whatsappAdapterTestEpoch.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	messages, err := sqlite.NewMessageRepository(store, func() time.Time { return whatsappAdapterTestEpoch })
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	reactions, err := sqlite.NewReactionRepository(store, func() time.Time { return whatsappAdapterTestEpoch })
	if err != nil {
		t.Fatalf("NewReactionRepository(): %v", err)
	}
	counters := &ingest.Counters{}
	worker, err := ingest.NewWorker(ingest.WorkerConfig{
		Store:     store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
		Logger:    zerolog.Nop(),
		Decoders:  []ingest.DecoderRegistration{ingest.NewWhatsAppDecoderRegistration()},
	})
	if err != nil {
		t.Fatalf("NewWorker(): %v", err)
	}
	sink, err := ingest.NewSink(ingest.SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatalf("NewSink(): %v", err)
	}

	workerCtx, stopWorker := context.WithCancel(context.Background())
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- worker.Run(workerCtx)
	}()
	t.Cleanup(func() {
		stopWorker()
		<-workerDone
	})

	client := newFakeLifecycleClient()
	observer := newIngressObserverHarness()
	a := newTestAdapter(t, client, func() time.Time { return whatsappAdapterTestEpoch })
	a.observeIngress = observer.Observe

	lifecycleRun, err := a.Start(context.Background(), bridge.StartRequest{
		AccountID:  accountID,
		Generation: 5,
	}, sink)
	if err != nil {
		t.Fatalf("Start(): %v", err)
	}
	t.Cleanup(func() { stopRun(t, lifecycleRun) })

	const groupJID = "120363421977423799@g.us"
	source := v2read.New(store)
	waitTitle := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if convo, err := source.GetConversation("whatsapp:" + groupJID); err == nil && convo.Name == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		convo, err := source.GetConversation("whatsapp:" + groupJID)
		t.Fatalf("v2read group title = (%+v, %v), want %q", convo, err, want)
	}

	payload1, err := json.Marshal(map[string]any{
		"kind":             "conversation",
		"chat_jid":         groupJID,
		"title":            "Adapter Initial Group",
		"title_provenance": "explicit",
		"remote_revision":  "wa:00000000000000000005:0000000001",
		"participants": []map[string]any{
			{"raw": "14155550100@s.whatsapp.net", "name": "Self User", "is_self": true},
			{"raw": "14155550101@s.whatsapp.net", "name": "Alice"},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload1: %v", err)
	}
	if !observer.Emit(whatsapplive.IngressFrame{
		DedupeKey:  "conv:group:1",
		ReceivedAt: whatsappAdapterTestEpoch,
		Payload:    payload1,
	}) {
		t.Fatal("observer not installed for payload1")
	}
	waitTitle("Adapter Initial Group")

	payload2, err := json.Marshal(map[string]any{
		"kind":                       "conversation",
		"chat_jid":                   groupJID,
		"title":                      "Adapter Renamed Group",
		"title_provenance":           "explicit",
		"keep_participants_if_empty": true,
		"remote_revision":            "wa:00000000000000000005:0000000002",
	})
	if err != nil {
		t.Fatalf("marshal payload2: %v", err)
	}
	if !observer.Emit(whatsapplive.IngressFrame{
		DedupeKey:  "conv:group:2",
		ReceivedAt: whatsappAdapterTestEpoch.Add(time.Second),
		Payload:    payload2,
	}) {
		t.Fatal("observer not installed for payload2")
	}
	waitTitle("Adapter Renamed Group")
}
