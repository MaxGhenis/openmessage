package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/migration"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/dataversion"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/v2wire"
	"github.com/maxghenis/openmessage/internal/web"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

const (
	defaultPort        = 7010
	pagedConversation  = "conv-paged"
	pagedConversationN = 150
)

func main() {
	logger := zerolog.Nop()
	handler, cleanup, err := newE2EServer(logger)
	if err != nil {
		panic(err)
	}
	defer cleanup()

	addr := "127.0.0.1:" + strconv.Itoa(serverPort())
	if err := http.ListenAndServe(addr, handler); err != nil {
		panic(err)
	}
}

type e2eServer struct {
	handler  http.Handler
	v2Store  *sqlite.Store
	adapters map[string]*scripted.Adapter
}

type e2eAdapter struct {
	*scripted.Adapter
	reactions    *e2eReactionScript
	readReceipts *e2eReadReceiptScript
	nextID       *atomic.Int64
}

type e2eEditableAdapter struct {
	e2eAdapter
	edits *e2eEditScript
}

func (a e2eAdapter) DeclaredCapabilities() bridge.CapabilitySet {
	return bridge.CapabilitySet{
		TextSend:     true,
		MediaSend:    true,
		Reactions:    true,
		ReadReceipts: a.Platform() == bridge.PlatformWhatsApp || a.Platform() == bridge.PlatformSignal,
	}
}

func (a e2eEditableAdapter) DeclaredCapabilities() bridge.CapabilitySet {
	return bridge.CapabilitySet{
		TextSend:     true,
		MediaSend:    true,
		Reactions:    true,
		EditMessage:  true,
		ReadReceipts: a.Platform() == bridge.PlatformWhatsApp || a.Platform() == bridge.PlatformSignal,
	}
}

type e2eReadReceiptCall struct {
	AccountID      string   `json:"account_id"`
	Platform       string   `json:"platform"`
	ConversationID string   `json:"conversation_id"`
	MessageIDs     []string `json:"message_ids"`
	AuthorID       string   `json:"author_id"`
	ReadAtMS       int64    `json:"read_at_ms"`
}

type e2eReadReceiptScript struct {
	mu    sync.Mutex
	calls []e2eReadReceiptCall
}

func (s *e2eReadReceiptScript) record(call e2eReadReceiptCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *e2eReadReceiptScript) snapshot() []e2eReadReceiptCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]e2eReadReceiptCall, len(s.calls))
	copy(out, s.calls)
	return out
}

func (s *e2eReadReceiptScript) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

func (a e2eAdapter) MarkRead(_ context.Context, req bridge.ReadReceiptRequest) error {
	ids := make([]string, 0, len(req.Messages))
	author := ""
	for _, m := range req.Messages {
		ids = append(ids, m.RemoteID)
		if author == "" {
			author = m.AuthorID
		}
	}
	a.readReceipts.record(e2eReadReceiptCall{
		AccountID:      req.AccountID,
		Platform:       string(a.Platform()),
		ConversationID: req.Conversation.RemoteID,
		MessageIDs:     ids,
		AuthorID:       author,
		ReadAtMS:       req.ReadAt.UnixMilli(),
	})
	return nil
}

type e2eGooglePhone struct {
	e2eAdapter
	script  atomic.Pointer[e2eGoogleScript]
	waiting atomic.Bool
	resume  chan struct{}
}

type e2eGoogleScript struct {
	ConversationID string                     `json:"conversation_id"`
	Messages       []bridge.GoogleReadMessage `json:"messages"`
	Pause          bool                       `json:"pause"`
}

func (p *e2eGooglePhone) ListReadMessagesWithClient(ctx context.Context, client any, conversationID string) ([]bridge.GoogleReadMessage, error) {
	s := p.script.Load()
	if s == nil || client != p || s.ConversationID != conversationID {
		return nil, errors.New("unexpected Google conversation")
	}
	return s.Messages, ctx.Err()
}

func (p *e2eGooglePhone) MarkReadWithClient(ctx context.Context, client any, conversationID, messageID string) error {
	if p.script.Load().Pause {
		p.waiting.Store(true)
		defer p.waiting.Store(false)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return errors.New("timed out waiting for test to resume Google receipt")
		case <-p.resume:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.MarkRead(ctx, bridge.ReadReceiptRequest{
		AccountID:    p.AccountID(),
		Conversation: bridge.ConversationRef{RemoteID: conversationID},
		Messages:     []bridge.MessageRef{{RemoteID: messageID}},
		ReadAt:       time.Now(),
	})
}

type e2eEditCall struct {
	AccountID      string `json:"account_id"`
	ConversationID string `json:"conversation_id"`
	TargetRemoteID string `json:"target_remote_id"`
	Body           string `json:"body"`
}

type e2eEditScript struct {
	mu    sync.Mutex
	calls []e2eEditCall
}

func (s *e2eEditScript) record(call e2eEditCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *e2eEditScript) snapshot() []e2eEditCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]e2eEditCall(nil), s.calls...)
}

func (a e2eEditableAdapter) EditMessage(_ context.Context, req bridge.EditRequest) (bridge.SendResult, error) {
	window := bridge.SignalEditWindow
	if a.Platform() == bridge.PlatformWhatsApp {
		window = bridge.WhatsAppEditWindow
	}
	if req.Target.SentAt.IsZero() || time.Since(req.Target.SentAt) > window {
		return bridge.SendResult{}, bridge.OpError{
			Class:       bridge.FailureUnsupported,
			Operation:   "edit_message",
			Fingerprint: "e2e_edit_window_expired",
			Dispatch:    bridge.DispatchNotCalled,
			Cause:       fmt.Errorf("edit window expired"),
		}
	}
	a.edits.record(e2eEditCall{
		AccountID:      req.AccountID,
		ConversationID: req.Conversation.RemoteID,
		TargetRemoteID: req.Target.RemoteID,
		Body:           req.Body,
	})
	return bridge.SendResult{
		RemoteMessageID: req.Target.RemoteID,
		AcceptedAt:      time.Now(),
	}, nil
}

// SendText accepts each text unless a test queued a result for the next one.
// The scripted adapter answers an unscripted text with a transient failure, and
// the outbox retries those every few seconds for good. Each retry makes every
// open page refetch its thread, so the first plain send in the suite would
// leave every later test racing background refetches.
func (a e2eAdapter) SendText(ctx context.Context, req bridge.TextRequest) (bridge.SendResult, error) {
	result, err := a.Adapter.SendText(ctx, req)
	var failure bridge.OpError
	if errors.As(err, &failure) && failure.Fingerprint == "scripted_text_queue_empty" {
		return a.acceptedText(), nil
	}
	return result, err
}

// acceptedText is a successful text result with a remote ID the platform could
// have assigned. Signal's are send timestamps, so they must be numbers.
func (a e2eAdapter) acceptedText() bridge.SendResult {
	remoteID := strconv.FormatInt(a.nextID.Add(1), 10)
	if a.Platform() != bridge.PlatformSignal {
		remoteID = "e2e-remote-" + remoteID
	}
	return bridge.SendResult{RemoteMessageID: remoteID, AcceptedAt: time.Now()}
}

// SendReaction gives a scripted account the reaction sender the scripted
// adapter lacks. It accepts each reaction unless a test queued a failure for
// the next one.
func (a e2eAdapter) SendReaction(context.Context, bridge.ReactionRequest) (bridge.SendResult, error) {
	if failure := a.reactions.next(); failure != nil {
		return bridge.SendResult{}, *failure
	}
	return bridge.SendResult{AcceptedAt: time.Now()}, nil
}

type e2eReactionScript struct {
	mu       sync.Mutex
	failures []bridge.OpError
}

func (s *e2eReactionScript) enqueueFailure(failure bridge.OpError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, failure)
}

func (s *e2eReactionScript) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = nil
}

func (s *e2eReactionScript) next() *bridge.OpError {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.failures) == 0 {
		return nil
	}
	failure := s.failures[0]
	s.failures = s.failures[1:]
	return &failure
}

func (s *e2eServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func newE2EServer(logger zerolog.Logger) (_ *e2eServer, cleanup func(), resultErr error) {
	dataDir, err := os.MkdirTemp("", "openmessage-e2e-")
	if err != nil {
		return nil, nil, err
	}
	// Playwright puts this fixed test token in its contexts' cookie jar, so
	// the suite runs against the same enforced auth as a real daemon.
	if token := strings.TrimSpace(os.Getenv("OPENMESSAGES_E2E_CONTROL_TOKEN")); token != "" {
		if err := os.WriteFile(filepath.Join(dataDir, web.ControlTokenFile), []byte(token+"\n"), 0o600); err != nil {
			_ = os.RemoveAll(dataDir)
			return nil, nil, err
		}
	}
	controlAuth, err := web.NewControlAuth(dataDir, logger)
	if err != nil {
		_ = os.RemoveAll(dataDir)
		return nil, nil, err
	}
	legacyPath := filepath.Join(dataDir, "messages.db")
	store, err := db.New(legacyPath)
	if err != nil {
		_ = os.RemoveAll(dataDir)
		return nil, nil, err
	}

	if err := seedFixture(store); err != nil {
		_ = store.Close()
		_ = os.RemoveAll(dataDir)
		return nil, nil, err
	}

	v2StorePath := filepath.Join(dataDir, "store.sqlite3")
	blobPath := filepath.Join(dataDir, "blobs")
	if _, err := migration.Transform(context.Background(), migration.Options{
		SourcePath:      legacyPath,
		TempStorePath:   v2StorePath,
		TempBlobPath:    blobPath,
		TargetPath:      dataDir,
		TargetStorePath: v2StorePath,
	}); err != nil {
		_ = store.Close()
		_ = os.RemoveAll(dataDir)
		return nil, nil, err
	}
	v2Store, err := sqlite.Open(v2StorePath)
	if err != nil {
		_ = store.Close()
		_ = os.RemoveAll(dataDir)
		return nil, nil, err
	}
	blobs, err := blob.New(blobPath)
	if err != nil {
		_ = v2Store.Close()
		_ = store.Close()
		_ = os.RemoveAll(dataDir)
		return nil, nil, err
	}

	type e2ePlatformClient struct {
		platform string
		account  string
	}
	var accountMu sync.RWMutex
	activeWhatsAppClient := &e2ePlatformClient{platform: "whatsapp", account: "15550000001@s.whatsapp.net"}
	activeSignalClient := &e2ePlatformClient{platform: "signal", account: "+15551234567"}
	getActiveClient := func(platform string) *e2ePlatformClient {
		accountMu.RLock()
		defer accountMu.RUnlock()
		switch platform {
		case "whatsapp":
			return activeWhatsAppClient
		case "signal":
			return activeSignalClient
		default:
			return nil
		}
	}
	receiptSettings, err := web.OpenReadReceiptSettingsStore(dataDir)
	if err != nil {
		_ = v2Store.Close()
		_ = store.Close()
		_ = os.RemoveAll(dataDir)
		return nil, nil, err
	}
	cleanupOnInitErr := func() {
		_ = receiptSettings.Close()
		_ = v2Store.Close()
		_ = store.Close()
		_ = os.RemoveAll(dataDir)
	}
	receiptTracker := web.NewReadReceiptTracker()

	var nextID atomic.Int64
	nextID.Store(time.Now().UnixNano())
	events := web.NewEventBroker()
	registry := bridge.NewRegistry()
	adapters := map[string]*scripted.Adapter{
		"google-primary":   scripted.New("google-primary", bridge.PlatformGoogle),
		"whatsapp-primary": scripted.New("whatsapp-primary", bridge.PlatformWhatsApp),
		"signal-primary":   scripted.New("signal-primary", bridge.PlatformSignal),
	}
	accounts := map[string]e2eAdapter{}
	reactionScripts := map[string]*e2eReactionScript{}
	editScript := &e2eEditScript{}
	readReceiptScript := &e2eReadReceiptScript{}
	for _, adapter := range adapters {
		for i := 0; i < 128; i++ {
			adapter.EnqueueMediaResult(bridge.SendResult{
				RemoteMessageID: fmt.Sprintf("e2e-media-remote-%s-%d", adapter.AccountID(), i),
				AcceptedAt:      time.Now(),
			})
		}
		reactionScripts[adapter.AccountID()] = &e2eReactionScript{}
		baseAdapter := e2eAdapter{
			Adapter:      adapter,
			reactions:    reactionScripts[adapter.AccountID()],
			readReceipts: readReceiptScript,
			nextID:       &nextID,
		}
		accounts[adapter.AccountID()] = baseAdapter
		var regAdapter bridge.Adapter = baseAdapter
		if adapter.Platform() == bridge.PlatformWhatsApp || adapter.Platform() == bridge.PlatformSignal {
			regAdapter = e2eEditableAdapter{e2eAdapter: baseAdapter, edits: editScript}
		}
		if err := registry.Register(regAdapter); err != nil {
			cleanupOnInitErr()
			return nil, nil, err
		}
	}
	clock := messaging.SystemClock{}
	messageService, err := messaging.NewMessageService(v2Store, registry, blobs, clock, messaging.CryptoIDSource{})
	if err != nil {
		cleanupOnInitErr()
		return nil, nil, err
	}
	mediaService, err := media.NewService(v2Store, registry, blobs, clock)
	if err != nil {
		cleanupOnInitErr()
		return nil, nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	e2eChanges := make(chan struct{}, 1)
	// Every /_e2e route that writes a store must call signalE2EChange after the
	// write. Otherwise the notifier finds the moved revision on its next
	// five-second tick, and the app refetches the open thread at a random point
	// in whichever test is running.
	signalE2EChange := func() {
		select {
		case e2eChanges <- struct{}{}:
		default:
		}
	}
	var runWG sync.WaitGroup
	runWG.Add(2)
	go func() {
		defer runWG.Done()
		_ = messageService.Run(runCtx)
	}()
	go func() {
		defer runWG.Done()
		// Same revision gate as production (cmd/v2stack.go), so the suite
		// runs against a notifier that publishes only for real changes.
		v2Revision := dataversion.New(v2StorePath)
		defer v2Revision.Close()
		legacyRevision := dataversion.New(legacyPath)
		defer legacyRevision.Close()
		notifier := &v2wire.PrimaryNotifier{Sources: []func() <-chan struct{}{
			messageService.Changes,
			func() <-chan struct{} { return e2eChanges },
		}, Revisions: []v2wire.PrimaryNotifierRevision{
			{Name: "v2", Read: v2Revision.Read},
			{Name: "legacy", Read: legacyRevision.Read},
		}, Events: events, Logger: logger}
		_ = notifier.Run(runCtx)
	}()
	type mediaBlob struct {
		data []byte
		mime string
	}
	var mediaStore sync.Map
	var syntheticReadReceipts sync.Map
	mediaStore.Store("m10media", mediaBlob{
		data: []byte{
			0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
			0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
			0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
			0x08, 0x04, 0x00, 0x00, 0x00, 0xb5, 0x1c, 0x0c,
			0x02, 0x00, 0x00, 0x00, 0x0b, 0x49, 0x44, 0x41,
			0x54, 0x78, 0xda, 0x63, 0xfc, 0xff, 0x1f, 0x00,
			0x03, 0x03, 0x02, 0x00, 0xee, 0xd9, 0xf7, 0x00,
			0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
			0x42, 0x60, 0x82,
		},
		mime: "image/png",
	})
	v2DataProbe := dataversion.New(v2StorePath)
	legacyDataProbe := dataversion.New(legacyPath)
	googleReceipts := web.NewGoogleReadReceipts()
	googlePhone := &e2eGooglePhone{e2eAdapter: accounts["google-primary"], resume: make(chan struct{}, 1)}
	base := web.APIHandlerWithOptions(store, nil, logger, nil, web.APIOptions{
		Auth:      controlAuth,
		DataDir:   dataDir,
		Reads:     v2read.New(v2Store),
		V2Primary: true,
		V2: &web.V2Options{
			Service: messageService, Media: mediaService, V2Store: v2Store, Blobs: blobs, Registry: registry,
		},
		ReadReceiptSettings: receiptSettings,
		ReadReceiptTracker:  receiptTracker,
		GoogleReadReceipts:  googleReceipts,
		GooglePhone:         googlePhone,
		SendWhatsAppReadReceipt: func(ctx context.Context, client any, conversationID string, messageIDs []string, senderID string, readAt time.Time) error {
			c, ok := client.(*e2ePlatformClient)
			if !ok || c == nil || c != getActiveClient("whatsapp") {
				return whatsapplive.ErrReadReceiptClientChanged
			}
			lease, err := registry.Acquire(ctx, "whatsapp-primary", bridge.CapabilityReadReceipts)
			if err != nil {
				return err
			}
			defer lease.Close()
			msgs := make([]bridge.MessageRef, 0, len(messageIDs))
			for _, id := range messageIDs {
				msgs = append(msgs, bridge.MessageRef{RemoteID: id, AuthorID: senderID})
			}
			return lease.ReadReceipt.MarkRead(ctx, bridge.ReadReceiptRequest{
				AccountID:    "whatsapp-primary",
				Conversation: bridge.ConversationRef{RemoteID: conversationID},
				Messages:     msgs,
				ReadAt:       readAt,
			})
		},
		SendSignalReadReceipt: func(ctx context.Context, client any, conversationID string, targets []signallive.ReadReceiptTarget) error {
			c, ok := client.(*e2ePlatformClient)
			if !ok || c == nil || c != getActiveClient("signal") {
				return signallive.ErrReadReceiptClientChanged
			}
			lease, err := registry.Acquire(ctx, "signal-primary", bridge.CapabilityReadReceipts)
			if err != nil {
				return err
			}
			defer lease.Close()
			msgs := make([]bridge.MessageRef, 0, len(targets))
			for _, t := range targets {
				msgs = append(msgs, bridge.MessageRef{
					RemoteID: t.RemoteID,
					AuthorID: t.AuthorID,
					Outgoing: t.Outgoing,
					SentAt:   t.SentAt,
				})
			}
			return lease.ReadReceipt.MarkRead(ctx, bridge.ReadReceiptRequest{
				AccountID:    "signal-primary",
				Conversation: bridge.ConversationRef{RemoteID: conversationID},
				Messages:     msgs,
				ReadAt:       time.Now(),
			})
		},
		Events:       events,
		IdentityName: "Max Ghenis",
		IsConnected:  func() bool { return true },
		FetchLinkPreview: func(ctx context.Context, rawURL string) (*web.LinkPreview, error) {
			switch rawURL {
			case "https://example.com/story":
				return &web.LinkPreview{
					URL:         rawURL,
					Title:       "Example Story",
					Description: "A compact social preview for the seeded test link.",
					SiteName:    "Example",
					ImageURL:    "https://images.example.com/story.png",
					Domain:      "example.com",
				}, nil
			case "https://openai.com/research":
				return &web.LinkPreview{
					URL:         rawURL,
					Title:       "OpenAI Research",
					Description: "Updates and papers from the research team.",
					SiteName:    "OpenAI",
					ImageURL:    "https://images.example.com/openai-research.png",
					Domain:      "openai.com",
				}, nil
			default:
				return nil, web.ErrNoLinkPreview
			}
		},
		FetchLinkPreviewImage: func(ctx context.Context, rawURL string) ([]byte, string, error) {
			switch rawURL {
			case "https://images.example.com/story.png", "https://images.example.com/openai-research.png":
				return []byte{
					0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
					0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
					0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
					0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
					0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
					0x54, 0x08, 0xd7, 0x63, 0xf8, 0xff, 0xff, 0x3f,
					0x00, 0x05, 0xfe, 0x02, 0xfe, 0xdc, 0xcc, 0x59,
					0xe7, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
					0x44, 0xae, 0x42, 0x60, 0x82,
				}, "image/png", nil
			default:
				return nil, "", web.ErrNoLinkPreview
			}
		},
		WhatsAppStatus: func() any {
			return map[string]any{"connected": true, "paired": true}
		},
		PairWhatsAppPhone: func(phone string) (string, error) {
			return "E2EPAIR1", nil
		},
		SignalStatus: func() any {
			return map[string]any{"connected": true, "paired": true, "account": "+15551234567"}
		},
		ConnectSignal: func() error { return nil },
		UnpairSignal:  func() error { return nil },
		SignalQRCode: func() (any, error) {
			return map[string]any{"png_data_url": "data:image/png;base64,ZmFrZQ=="}, nil
		},
		LeaveWhatsAppGroup: func(string) error { return nil },
		SendWhatsAppMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			messageID := fmt.Sprintf("whatsapp:e2e-media-%d", nextID.Add(1))
			now := time.Now().UnixMilli()
			mediaStore.Store(messageID, mediaBlob{
				data: append([]byte(nil), data...),
				mime: mime,
			})
			return &db.Message{
				MessageID:      messageID,
				ConversationID: conversationID,
				SenderName:     "Me",
				SenderNumber:   "+15551234567",
				Body:           caption,
				TimestampMS:    now,
				Status:         "OUTGOING_COMPLETE",
				IsFromMe:       true,
				MediaID:        "wa:e2e-media",
				MimeType:       mime,
				DecryptionKey:  "e2e",
				ReplyToID:      replyToID,
				SourcePlatform: "whatsapp",
				SourceID:       strings.TrimPrefix(messageID, "whatsapp:"),
			}, nil
		},
		SendSignalMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			messageID := fmt.Sprintf("signal:e2e-media-%d", nextID.Add(1))
			now := time.Now().UnixMilli()
			mediaStore.Store(messageID, mediaBlob{
				data: append([]byte(nil), data...),
				mime: mime,
			})
			body := caption
			if body == "" {
				body = "[Attachment]"
			}
			return &db.Message{
				MessageID:      messageID,
				ConversationID: conversationID,
				SenderName:     "Me",
				SenderNumber:   "+15551234567",
				Body:           body,
				TimestampMS:    now,
				Status:         "sent",
				IsFromMe:       true,
				MediaID:        "signalatt:e2e-media",
				MimeType:       mime,
				ReplyToID:      replyToID,
				SourcePlatform: "signal",
				SourceID:       strings.TrimPrefix(messageID, "signal:"),
			}, nil
		},
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			raw, ok := mediaStore.Load(msg.MessageID)
			if !ok {
				return nil, "", fmt.Errorf("media %s not found", msg.MessageID)
			}
			blob := raw.(mediaBlob)
			return append([]byte(nil), blob.data...), blob.mime, nil
		},
		DownloadSignalMedia: func(msg *db.Message) ([]byte, string, error) {
			raw, ok := mediaStore.Load(msg.MessageID)
			if !ok {
				return nil, "", fmt.Errorf("media %s not found", msg.MessageID)
			}
			blob := raw.(mediaBlob)
			return append([]byte(nil), blob.data...), blob.mime, nil
		},
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/_e2e/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Body               string `json:"body"`
			ConversationID     string `json:"conversation_id"`
			IsFromMe           bool   `json:"is_from_me"`
			MentionsMe         bool   `json:"mentions_me"`
			SenderName         string `json:"sender_name"`
			SenderNumber       string `json:"sender_number"`
			TimestampMS        int64  `json:"timestamp_ms"`
			Status             string `json:"status"`
			HistorySync        bool   `json:"history_sync"`
			MediaMime          string `json:"media_mime"`
			MediaBase64        string `json:"media_base64"`
			MediaUnavailable   bool   `json:"media_unavailable"`
			MediaPendingRemote bool   `json:"media_pending_remote"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ConversationID == "" || req.Body == "" {
			http.Error(w, "conversation_id and body are required", http.StatusBadRequest)
			return
		}
		if req.TimestampMS == 0 {
			req.TimestampMS = time.Now().UnixMilli()
		}
		msg, err := upsertSyntheticMessage(store, req.ConversationID, req.Body, req.TimestampMS, req.IsFromMe, req.MentionsMe, req.SenderName, req.SenderNumber, req.Status, nextID.Add(1))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var v2Attachment *sqlite.MessageAttachment
		if strings.TrimSpace(req.MediaMime) != "" {
			remoteID := fmt.Sprintf("e2e-att-%d", nextID.Add(1))
			if req.MediaPendingRemote {
				remoteID = ""
			}
			att := sqlite.MessageAttachment{
				RemoteID: remoteID,
				Ordinal:  0,
				Filename: "attachment",
				MIME:     strings.TrimSpace(req.MediaMime),
				State:    "pending",
			}
			if req.MediaUnavailable {
				errText := sqlite.UnavailableAttachmentErrorPrefix + "this app has no copy of this attachment"
				att.LastError = &errText
			} else if strings.TrimSpace(req.MediaBase64) != "" {
				rawBytes, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.MediaBase64))
				if decErr != nil {
					http.Error(w, "invalid media_base64", http.StatusBadRequest)
					return
				}
				ref, putErr := blobs.Put(r.Context(), bytes.NewReader(rawBytes), att.MIME, 10<<20)
				if putErr != nil {
					http.Error(w, putErr.Error(), http.StatusInternalServerError)
					return
				}
				size := ref.Size
				hash := ref.Hash
				att.State = "downloaded"
				att.SizeBytes = &size
				att.BlobHash = &hash
			}
			v2Attachment = &att
		}
		v2ConversationID, v2MessageID, err := importSyntheticV2MessageWithAttachment(v2Store, store, msg, v2Attachment)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		remoteMessageID := strings.TrimSpace(msg.SourceID)
		if remoteMessageID == "" {
			remoteMessageID = msg.MessageID
		}
		if !req.IsFromMe && !req.HistorySync && !bridge.IsReadReceiptPlaceholderBody(req.Body) {
			if conv, convErr := store.GetConversation(req.ConversationID); convErr == nil && conv != nil {
				platform := strings.ToLower(strings.TrimSpace(conv.SourcePlatform))
				if client := getActiveClient(platform); client != nil {
					receiptTracker.Add(bridge.ReadReceiptCandidate{
						Platform:             platform,
						RemoteConversationID: conv.ConversationID,
						RemoteMessageID:      remoteMessageID,
						SenderID:             strings.TrimSpace(msg.SenderNumber),
						TimestampMS:          msg.TimestampMS,
						Client:               client,
					})
				}
			}
		}
		if strings.EqualFold(strings.TrimSpace(req.Status), "read") {
			syntheticReadReceipts.Store(v2MessageID, struct{}{})
		}
		// The daemon's transports publish the legacy ID too (cmd/serve.go).
		events.PublishMessages(req.ConversationID)
		events.PublishConversations()
		signalE2EChange()
		writeJSON(w, map[string]any{
			"message_id":      msg.MessageID,
			"v2_message_id":   v2MessageID,
			"source_id":       remoteMessageID,
			"conversation_id": v2ConversationID,
			"success":         true,
		})
	})

	mux.HandleFunc("/_e2e/drafts", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Body           string `json:"body"`
			ConversationID string `json:"conversation_id"`
			DraftID        string `json:"draft_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ConversationID == "" || req.Body == "" {
			http.Error(w, "conversation_id and body are required", http.StatusBadRequest)
			return
		}
		if req.DraftID == "" {
			req.DraftID = fmt.Sprintf("draft-%d", nextID.Add(1))
		}
		req.ConversationID = v2ConversationIDForLegacy(store, req.ConversationID)
		// A draft sends once, so each test's new one replaces the thread's last.
		previous, err := store.ListDrafts(req.ConversationID)
		for _, draft := range previous {
			err = errors.Join(err, store.DeleteDraft(draft.DraftID))
		}
		if err := errors.Join(err, store.UpsertDraft(&db.Draft{
			DraftID:        req.DraftID,
			ConversationID: req.ConversationID,
			Body:           req.Body,
			CreatedAt:      time.Now().UnixMilli(),
		})); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		events.PublishDrafts(req.ConversationID)
		signalE2EChange()
		writeJSON(w, map[string]any{
			"draft_id": req.DraftID,
			"success":  true,
		})
	})

	mux.HandleFunc("/_e2e/read-receipt-aliases", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost && r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Platform string `json:"platform"`
			LID      string `json:"lid"`
			PN       string `json:"pn"`
			ACI      string `json:"aci"`
			E164     string `json:"e164"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodDelete {
			v2DB, err := sql.Open("sqlite", v2StorePath)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			defer func() { _ = v2DB.Close() }()
			if _, err := v2DB.Exec(`PRAGMA foreign_keys = ON; PRAGMA busy_timeout = 5000;`); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			switch strings.ToLower(strings.TrimSpace(req.Platform)) {
			case "whatsapp":
				pn := strings.TrimSpace(req.PN)
				lid := strings.TrimSpace(req.LID)
				dbPath := filepath.Join(dataDir, "whatsapp-session.db")
				if sessDB, err := sql.Open("sqlite", dbPath); err == nil {
					_, _ = sessDB.Exec(`DELETE FROM whatsmeow_lid_map WHERE lid = ? OR pn = ?`, lid, pn)
					_ = sessDB.Close()
				}
				for _, convID := range []string{"whatsapp:" + pn + "@s.whatsapp.net", "whatsapp:" + lid + "@lid"} {
					if err := store.DeleteConversation(convID); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					v2ID := v2keys.DeriveID("conversation", "whatsapp-primary", convID)
					if _, err := v2DB.Exec(`DELETE FROM conversations WHERE conversation_id = ?`, v2ID); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
				}
			case "signal":
				aci := strings.TrimSpace(req.ACI)
				e164 := strings.TrimSpace(req.E164)
				for _, convID := range []string{"signal:" + aci, "signal:" + e164} {
					if convID == "signal:" || (convID == "signal:"+e164 && e164 == "+14155550115") {
						continue
					}
					if err := store.DeleteConversation(convID); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					v2ID := v2keys.DeriveID("conversation", "signal-primary", convID)
					if _, err := v2DB.Exec(`DELETE FROM conversations WHERE conversation_id = ?`, v2ID); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
				}
				if aciKey, err := v2keys.IdentityKey("signal-primary", "signal", aci); err == nil {
					aciID := v2keys.DeriveID("identity", "signal-primary", aciKey.Kind+"\x1f"+aciKey.Canonical)
					_, _ = v2DB.Exec(`DELETE FROM person_identities WHERE identity_id = ?`, aciID)
					_, _ = v2DB.Exec(`DELETE FROM identities WHERE identity_id = ?`, aciID)
				}
				if e164Key, err := v2keys.IdentityKey("signal-primary", "signal", e164); err == nil {
					e164ID := v2keys.DeriveID("identity", "signal-primary", e164Key.Kind+"\x1f"+e164Key.Canonical)
					personID := v2keys.DeriveID("person", "signal-primary", e164Key.Canonical)
					_, _ = v2DB.Exec(`DELETE FROM person_identities WHERE person_id = ? AND provenance = ?`, personID, string(sqlite.IdentityProvenanceBridgeAlias))
					if e164 != "+14155550115" {
						_, _ = v2DB.Exec(`DELETE FROM identities WHERE identity_id = ?`, e164ID)
					}
					_, _ = v2DB.Exec(`DELETE FROM people WHERE person_id = ? AND display_name = 'Alias Peer'`, personID)
				}
			default:
				http.Error(w, "unsupported platform", http.StatusBadRequest)
				return
			}
			events.PublishConversations()
			signalE2EChange()
			writeJSON(w, map[string]any{"success": true})
			return
		}
		ensureSplitConvo := func(platform, accountID, convID, title, number string) error {
			if err := store.UpsertConversation(&db.Conversation{
				ConversationID: convID,
				Name:           title,
				Participants:   fmt.Sprintf(`[{"name":%q,"number":%q}]`, title, number),
				LastMessageTS:  time.Now().UnixMilli(),
				SourcePlatform: platform,
			}); err != nil {
				return err
			}
			nowMS := time.Now().UnixMilli()
			v2ID := v2keys.DeriveID("conversation", accountID, convID)
			return v2Store.UpsertConversation(sqlite.Conversation{
				ConversationID:       v2ID,
				AccountID:            accountID,
				RemoteConversationID: convID,
				Kind:                 sqlite.ConversationKindDirect,
				NotificationMode:     sqlite.NotificationModeAll,
				Title:                title,
				MetadataJSON:         "{}",
				LastMessageAtMS:      nowMS,
				CreatedAtMS:          nowMS,
				UpdatedAtMS:          nowMS,
			})
		}
		switch strings.ToLower(strings.TrimSpace(req.Platform)) {
		case "whatsapp":
			dbPath := filepath.Join(dataDir, "whatsapp-session.db")
			sessDB, err := sql.Open("sqlite", dbPath)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			defer func() { _ = sessDB.Close() }()
			if _, err := sessDB.Exec(`CREATE TABLE IF NOT EXISTS whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT NOT NULL);
				INSERT OR REPLACE INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)`,
				strings.TrimSpace(req.LID), strings.TrimSpace(req.PN)); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			pn := strings.TrimSpace(req.PN)
			lid := strings.TrimSpace(req.LID)
			if err := ensureSplitConvo("whatsapp", "whatsapp-primary", "whatsapp:"+pn+"@s.whatsapp.net", "Split WA PN", "+"+pn); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if err := ensureSplitConvo("whatsapp", "whatsapp-primary", "whatsapp:"+lid+"@lid", "Split WA LID", lid); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		case "signal":
			nowMS := time.Now().UnixMilli()
			aciKey, err := v2keys.IdentityKey("signal-primary", "signal", req.ACI)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			e164Key, err := v2keys.IdentityKey("signal-primary", "signal", req.E164)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			aciID := v2keys.DeriveID("identity", "signal-primary", aciKey.Kind+"\x1f"+aciKey.Canonical)
			e164ID := v2keys.DeriveID("identity", "signal-primary", e164Key.Kind+"\x1f"+e164Key.Canonical)
			e164DisplayName := "Split Sig PN"
			if existing, err := v2Store.GetIdentity(e164ID); err == nil && existing.DisplayName != "" {
				e164DisplayName = existing.DisplayName
			}
			for _, id := range []sqlite.Identity{
				{IdentityID: aciID, AccountID: "signal-primary", Kind: sqlite.IdentityKind(aciKey.Kind), CanonicalValue: aciKey.Canonical, RawValue: req.ACI, DisplayName: "Split Sig ACI", MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS},
				{IdentityID: e164ID, AccountID: "signal-primary", Kind: sqlite.IdentityKind(e164Key.Kind), CanonicalValue: e164Key.Canonical, RawValue: req.E164, DisplayName: e164DisplayName, MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS},
			} {
				if err := v2Store.UpsertIdentity(id); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			personID := v2keys.DeriveID("person", "signal-primary", e164Key.Canonical)
			if err := v2Store.CreatePerson(sqlite.Person{PersonID: personID, DisplayName: "Alias Peer", CreatedAtMS: nowMS, UpdatedAtMS: nowMS}); err != nil && !errors.Is(err, sqlite.ErrConstraintViolation) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			for _, id := range []string{aciID, e164ID} {
				if err := v2Store.LinkIdentityToPerson(sqlite.PersonIdentity{
					IdentityID: id,
					PersonID:   personID,
					Provenance: sqlite.IdentityProvenanceBridgeAlias,
					Confidence: 1.0,
					LinkedAtMS: nowMS,
				}); err != nil && !errors.Is(err, sqlite.ErrDuplicateIdentityLink) {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			e164Trimmed := strings.TrimSpace(req.E164)
			if existingConv, err := store.GetConversation("signal:" + e164Trimmed); err != nil || existingConv == nil {
				if err := ensureSplitConvo("signal", "signal-primary", "signal:"+e164Trimmed, "Split Sig PN", e164Trimmed); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			if err := ensureSplitConvo("signal", "signal-primary", "signal:"+strings.TrimSpace(req.ACI), "Split Sig ACI", strings.TrimSpace(req.ACI)); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		default:
			http.Error(w, "unsupported platform", http.StatusBadRequest)
			return
		}
		events.PublishConversations()
		signalE2EChange()
		writeJSON(w, map[string]any{"success": true})
	})

	mux.HandleFunc("/_e2e/typing", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ConversationID string `json:"conversation_id"`
			SenderName     string `json:"sender_name"`
			SenderNumber   string `json:"sender_number"`
			Typing         bool   `json:"typing"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ConversationID == "" {
			http.Error(w, "conversation_id is required", http.StatusBadRequest)
			return
		}
		events.PublishTyping(v2ConversationIDForLegacy(store, req.ConversationID), req.SenderName, req.SenderNumber, req.Typing)
		writeJSON(w, map[string]any{"success": true})
	})

	mux.HandleFunc("/_e2e/avatar", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			SourcePlatform string `json:"source_platform"`
			ParticipantID  string `json:"participant_id"`
			ContactID      string `json:"contact_id"`
			PhoneNumber    string `json:"phone_number"`
			DisplayName    string `json:"display_name"`
			MimeType       string `json:"mime_type"`
			ImageBase64    string `json:"image_base64"`
			ImageHash      string `json:"image_hash"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := []byte("avatar-bytes")
		if req.ImageBase64 != "" {
			encoded := req.ImageBase64
			if idx := strings.Index(encoded, ","); idx >= 0 {
				encoded = encoded[idx+1:]
			}
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				http.Error(w, "invalid image_base64", http.StatusBadRequest)
				return
			}
			data = decoded
		}
		mimeType := strings.TrimSpace(req.MimeType)
		if mimeType == "" {
			mimeType = "image/png"
		}
		imageHash := strings.TrimSpace(req.ImageHash)
		if imageHash == "" {
			imageHash = fmt.Sprintf("e2e-avatar-%d", nextID.Add(1))
		}
		if err := store.UpsertContactAvatar(db.ContactAvatarCandidate{
			SourcePlatform: req.SourcePlatform,
			ParticipantID:  req.ParticipantID,
			ContactID:      req.ContactID,
			PhoneNumber:    req.PhoneNumber,
			DisplayName:    req.DisplayName,
			Source:         "e2e",
		}, data, mimeType, imageHash, time.Now().UnixMilli()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		signalE2EChange()
		writeJSON(w, map[string]any{"success": true, "image_hash": imageHash})
	})

	mux.HandleFunc("POST /_e2e/bridges/{account}/next-result", func(w http.ResponseWriter, r *http.Request) {
		adapter, ok := accounts[r.PathValue("account")]
		if !ok {
			http.Error(w, "unknown bridge account", http.StatusNotFound)
			return
		}
		var req struct {
			Result string `json:"next_result"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Result {
		case "uncertain":
			adapter.EnqueueTextError(bridge.OpError{Class: bridge.FailureTransient, Operation: "send_text", Fingerprint: "e2e_uncertain", Dispatch: bridge.DispatchUncertain, Cause: fmt.Errorf("scripted uncertain result")})
		case "success":
			adapter.EnqueueTextResult(adapter.acceptedText())
		case "signed_out":
			adapter.EnqueueTextError(bridge.OpError{Class: bridge.FailureReauthRequired, Operation: "send_text", Fingerprint: "e2e_signed_out", Dispatch: bridge.DispatchNotCalled, Cause: fmt.Errorf("scripted signed-out result")})
		case "other_people":
			adapter.EnqueueTextError(bridge.OpError{Class: bridge.FailureRecipientMismatch, Operation: "send_text", Fingerprint: "e2e_other_people", Dispatch: bridge.DispatchNotCalled, Cause: fmt.Errorf("scripted other-people result")})
		default:
			http.Error(w, "next_result must be success, uncertain, signed_out or other_people", http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"success": true})
	})

	mux.HandleFunc("POST /_e2e/bridges/{account}/next-reaction", func(w http.ResponseWriter, r *http.Request) {
		script := reactionScripts[r.PathValue("account")]
		if script == nil {
			http.Error(w, "unknown bridge account", http.StatusNotFound)
			return
		}
		var req struct {
			Result string `json:"next_result"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		failure := bridge.OpError{Operation: "send_reaction", Cause: fmt.Errorf("scripted %s reaction", req.Result)}
		switch req.Result {
		case "clear":
			script.clear()
			writeJSON(w, map[string]any{"success": true})
			return
		case "not_connected":
			failure.Class, failure.Fingerprint, failure.Dispatch = bridge.FailureTransient, "e2e_not_connected", bridge.DispatchNotCalled
		case "rejected":
			failure.Class, failure.Fingerprint, failure.Dispatch = bridge.FailureUnsupported, "e2e_rejected", bridge.DispatchNotCalled
		case "uncertain":
			failure.Class, failure.Fingerprint, failure.Dispatch = bridge.FailureTransient, "e2e_uncertain", bridge.DispatchUncertain
		default:
			http.Error(w, "next_result must be not_connected, rejected, uncertain or clear", http.StatusBadRequest)
			return
		}
		script.enqueueFailure(failure)
		writeJSON(w, map[string]any{"success": true})
	})

	mux.HandleFunc("GET /_e2e/edits", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, editScript.snapshot())
	})

	mux.HandleFunc("GET /_e2e/read-receipts", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, readReceiptScript.snapshot())
	})

	mux.HandleFunc("DELETE /_e2e/read-receipts", func(w http.ResponseWriter, _ *http.Request) {
		readReceiptScript.clear()
		writeJSON(w, map[string]any{"success": true})
	})

	mux.HandleFunc("POST /_e2e/google-phone", func(w http.ResponseWriter, r *http.Request) {
		var script e2eGoogleScript
		if err := json.NewDecoder(r.Body).Decode(&script); err != nil || len(script.Messages) == 0 {
			http.Error(w, "expected a list starting at the last read message", http.StatusBadRequest)
			return
		}
		known := script.Messages[0]
		googlePhone.script.Store(&script)
		googleReceipts.Observe(googlePhone, &gmproto.Conversation{
			ConversationID:       script.ConversationID,
			LatestMessageID:      known.ID,
			LastMessageTimestamp: known.TimestampUS,
		})
		writeJSON(w, map[string]any{"success": true})
	})
	mux.HandleFunc("GET /_e2e/google-phone", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"waiting": googlePhone.waiting.Load()})
	})
	mux.HandleFunc("POST /_e2e/google-phone/resume", func(w http.ResponseWriter, r *http.Request) {
		if !googlePhone.waiting.Load() {
			http.Error(w, "no Google receipt waiting", http.StatusConflict)
			return
		}
		select {
		case googlePhone.resume <- struct{}{}:
			writeJSON(w, map[string]any{"success": true})
		default:
			http.Error(w, "Google receipt already resumed", http.StatusConflict)
		}
	})

	// Changes who a seeded SMS chat is with. Two or more numbers make it a group.
	mux.HandleFunc("POST /_e2e/people", func(w http.ResponseWriter, r *http.Request) {
		conversation, err := v2Store.GetConversation(v2ConversationIDForLegacy(store, r.FormValue("conversation_id")))
		numbers := strings.Split(r.FormValue("numbers"), ",")
		conversation.Title, conversation.Kind = r.FormValue("name"), sqlite.ConversationKindDirect
		if len(numbers) > 1 {
			conversation.Kind = sqlite.ConversationKindGroup
		}
		err = errors.Join(err, v2Store.UpsertConversation(conversation))
		var people []sqlite.ConversationParticipant
		for _, number := range numbers {
			identity, readErr := v2Store.GetIdentityByCanonical(conversation.AccountID, "e164", number)
			err = errors.Join(err, readErr)
			people = append(people, sqlite.ConversationParticipant{
				IdentityID: identity.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: identity.DisplayName, IsActive: true,
			})
		}
		if err = errors.Join(err, v2Store.ReplaceConversationParticipants(conversation.ConversationID, people)); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		events.PublishConversations()
		signalE2EChange()
		writeJSON(w, map[string]any{"success": true})
	})

	mux.HandleFunc("POST /_e2e/account", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Platform         string `json:"platform"`
			ReceivingAccount string `json:"receiving_account"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		accountMu.Lock()
		switch strings.ToLower(strings.TrimSpace(req.Platform)) {
		case "whatsapp":
			activeWhatsAppClient = &e2ePlatformClient{platform: "whatsapp", account: strings.TrimSpace(req.ReceivingAccount)}
		case "signal":
			activeSignalClient = &e2ePlatformClient{platform: "signal", account: strings.TrimSpace(req.ReceivingAccount)}
		default:
			accountMu.Unlock()
			http.Error(w, "platform must be whatsapp or signal", http.StatusBadRequest)
			return
		}
		accountMu.Unlock()
		writeJSON(w, map[string]any{"success": true})
	})

	mux.HandleFunc("GET /_e2e/data-versions", func(w http.ResponseWriter, r *http.Request) {
		v2Ver, v2Err := v2DataProbe.Read(r.Context())
		legacyVer, legacyErr := legacyDataProbe.Read(r.Context())
		if v2Err != nil || legacyErr != nil {
			http.Error(w, fmt.Sprintf("read data versions: v2=%v legacy=%v", v2Err, legacyErr), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"v2": v2Ver, "legacy": legacyVer})
	})

	mux.Handle("/", withPrimaryFixtureProjection(
		withSyntheticReadReceipts(withMarkReadSignal(base, signalE2EChange), &syntheticReadReceipts),
		store,
		v2read.New(v2Store),
	))

	server := &e2eServer{handler: mux, v2Store: v2Store, adapters: adapters}
	cleanup = func() {
		cancel()
		runWG.Wait()
		_ = v2DataProbe.Close()
		_ = legacyDataProbe.Close()
		_ = receiptSettings.Close()
		_ = v2Store.Close()
		_ = store.Close()
		_ = os.RemoveAll(dataDir)
	}
	return server, cleanup, nil
}

func v2ConversationIDForLegacy(store *db.Store, legacyID string) string {
	conversation, err := store.GetConversation(legacyID)
	if err != nil || conversation == nil {
		return legacyID
	}
	accountID := "google-primary"
	switch strings.ToLower(strings.TrimSpace(conversation.SourcePlatform)) {
	case "whatsapp":
		accountID = "whatsapp-primary"
	case "signal":
		accountID = "signal-primary"
	}
	return v2keys.DeriveID("conversation", accountID, legacyID)
}

func legacyConversationIDForV2(store *db.Store, v2ID string) string {
	conversations, err := store.ListConversations(1000)
	if err != nil {
		return v2ID
	}
	for _, conversation := range conversations {
		if v2ConversationIDForLegacy(store, conversation.ConversationID) == v2ID {
			return conversation.ConversationID
		}
	}
	return v2ID
}

// withPrimaryFixtureProjection preserves fixture-only legacy metadata at the
// v2-primary read boundary. Production remains authoritative for message and
// conversation state; this adapter only restores metadata absent from the clean schema.
// A chat's unread count, favorite, notification mode and tab always come from
// the v2 reads.
func withPrimaryFixtureProjection(next http.Handler, legacy *db.Store, reads *v2read.Source) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || (r.URL.Path != "/api/conversations" && r.URL.Path != "/api/search") {
			next.ServeHTTP(w, r)
			return
		}
		recorder := &responseRecorder{header: make(http.Header), status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		if recorder.status != http.StatusOK {
			copyRecordedResponse(w, recorder)
			return
		}

		var rows []map[string]any
		if err := json.Unmarshal(recorder.body, &rows); err != nil {
			copyRecordedResponse(w, recorder)
			return
		}
		if r.URL.Path == "/api/search" {
			matches, err := legacy.SearchConversationsByMetadata(r.URL.Query().Get("q"), 500)
			if err == nil {
				rows = rows[:0]
				for _, conversation := range matches {
					row := fixtureConversationMap(conversation)
					if stored, err := reads.GetConversation(v2ConversationIDForLegacy(legacy, conversation.ConversationID)); err == nil {
						row["is_favorite"], row["notification_mode"], row["tab"] = stored.IsFavorite, stored.NotificationMode, stored.Tab
						row["UnreadCount"] = stored.UnreadCount
					}
					rows = append(rows, row)
				}
			}
		}
		for _, row := range rows {
			v2ID, _ := row["ConversationID"].(string)
			legacyID := legacyConversationIDForV2(legacy, v2ID)
			conversation, err := legacy.GetConversation(legacyID)
			if err != nil || conversation == nil {
				continue
			}
			row["ConversationID"] = v2ConversationIDForLegacy(legacy, legacyID)
			row["Participants"] = conversation.Participants
			row["DisplayProtocol"] = conversation.DisplayProtocol
			row["source_platform"] = conversation.SourcePlatform
		}
		for key, values := range recorder.header {
			w.Header()[key] = values
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(recorder.status)
		_ = json.NewEncoder(w).Encode(rows)
	})
}

func fixtureConversationMap(conversation *db.Conversation) map[string]any {
	return map[string]any{
		"ConversationID": conversation.ConversationID,
		"Name":           conversation.Name, "IsGroup": conversation.IsGroup,
		"Participants": conversation.Participants, "LastMessageTS": conversation.LastMessageTS,
		"source_platform": conversation.SourcePlatform,
		"DisplayProtocol": conversation.DisplayProtocol,
	}
}

func copyRecordedResponse(w http.ResponseWriter, recorder *responseRecorder) {
	for key, values := range recorder.header {
		w.Header()[key] = values
	}
	w.WriteHeader(recorder.status)
	_, _ = w.Write(recorder.body)
}

// importSyntheticV2Message mirrors an e2e transport arrival into the same
// durable store used by v2-primary reads. The legacy row remains useful to
// legacy-only fixture endpoints, but it is never used as the primary signal.
func importSyntheticV2Message(v2Store *sqlite.Store, legacy *db.Store, msg *db.Message) (string, string, error) {
	return importSyntheticV2MessageWithAttachment(v2Store, legacy, msg, nil)
}

func importSyntheticV2MessageWithAttachment(v2Store *sqlite.Store, legacy *db.Store, msg *db.Message, attachment *sqlite.MessageAttachment) (string, string, error) {
	legacyConversation, err := legacy.GetConversation(msg.ConversationID)
	if err != nil {
		return "", "", fmt.Errorf("get synthetic conversation %q: %w", msg.ConversationID, err)
	}
	if legacyConversation == nil {
		return "", "", fmt.Errorf("synthetic conversation %q not found", msg.ConversationID)
	}
	accountID := "google-primary"
	switch strings.ToLower(strings.TrimSpace(legacyConversation.SourcePlatform)) {
	case "whatsapp":
		accountID = "whatsapp-primary"
	case "signal":
		accountID = "signal-primary"
	}
	conversationID := v2keys.DeriveID("conversation", accountID, msg.ConversationID)
	conversation, err := v2Store.GetConversation(conversationID)
	if err != nil {
		return "", "", fmt.Errorf("get v2 synthetic conversation %q: %w", conversationID, err)
	}

	var senderIdentityID *string
	identities, err := v2Store.ListIdentities(accountID)
	if err != nil {
		return "", "", fmt.Errorf("list v2 identities for %q: %w", accountID, err)
	}
	for _, identity := range identities {
		matches := msg.IsFromMe && identity.IsSelf
		if !matches && strings.TrimSpace(msg.SenderNumber) != "" {
			matches = identity.CanonicalValue == msg.SenderNumber || identity.RawValue == msg.SenderNumber
		}
		if matches {
			identityID := identity.IdentityID
			senderIdentityID = &identityID
			break
		}
	}

	remoteMessageID := strings.TrimSpace(msg.SourceID)
	if remoteMessageID == "" {
		remoteMessageID = msg.MessageID
	}
	messageID := v2keys.DeriveID("message", accountID, msg.ConversationID+"\x1f"+remoteMessageID)
	direction := sqlite.MessageDirectionIncoming
	if msg.IsFromMe {
		direction = sqlite.MessageDirectionOutgoing
	}
	repository, err := sqlite.NewMessageRepository(v2Store, time.Now)
	if err != nil {
		return "", "", err
	}
	var attachments []sqlite.MessageAttachment
	if attachment != nil {
		attachments = append(attachments, *attachment)
	}
	if err := repository.ImportMessage(context.Background(), sqlite.MessageProjection{Message: sqlite.Message{
		MessageID:        messageID,
		ConversationID:   conversationID,
		AccountID:        accountID,
		RemoteMessageID:  remoteMessageID,
		SenderIdentityID: senderIdentityID,
		Direction:        direction,
		Body:             msg.Body,
		MentionsMe:       msg.MentionsMe,
		State:            sqlite.MessageStateActive,
		OccurredAtMS:     msg.TimestampMS,
	}, Attachments: attachments}); err != nil {
		return "", "", fmt.Errorf("import synthetic v2 message: %w", err)
	}
	if attachment != nil && attachment.State == "downloaded" && attachment.BlobHash != nil && attachment.SizeBytes != nil {
		attRepo, attErr := sqlite.NewMessageAttachmentRepository(v2Store, time.Now)
		if attErr != nil {
			return "", "", fmt.Errorf("create attachment repository: %w", attErr)
		}
		if markErr := attRepo.MarkDownloaded(context.Background(), messageID, attachment.Ordinal, *attachment.BlobHash, *attachment.SizeBytes, attachment.MIME); markErr != nil {
			return "", "", fmt.Errorf("mark synthetic attachment downloaded: %w", markErr)
		}
	}
	if msg.TimestampMS > conversation.LastMessageAtMS {
		if err := v2Store.BumpConversationRecency(conversationID, msg.TimestampMS); err != nil {
			return "", "", err
		}
	}
	return conversationID, messageID, nil
}

// withSyntheticReadReceipts adapts the receipt fixture to the v2-primary read
// seam. V2 receipt ingest persists a read cursor, while the legacy DTO exposed
// to the current UI still carries per-message Status; keep that compatibility
// projection test-local instead of writing the legacy message store only.
func withSyntheticReadReceipts(next http.Handler, receipts *sync.Map) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/messages") {
			next.ServeHTTP(w, r)
			return
		}
		recorder := &responseRecorder{header: make(http.Header), status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		for key, values := range recorder.header {
			w.Header()[key] = values
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(recorder.status)
		if recorder.status != http.StatusOK {
			_, _ = w.Write(recorder.body)
			return
		}
		var messages []map[string]any
		if err := json.Unmarshal(recorder.body, &messages); err != nil {
			_, _ = w.Write(recorder.body)
			return
		}
		for _, message := range messages {
			messageID, _ := message["MessageID"].(string)
			if _, ok := receipts.Load(messageID); ok {
				message["Status"] = "READ"
			}
		}
		_ = json.NewEncoder(w).Encode(messages)
	})
}

// withMarkReadSignal calls signalE2EChange after each /api/mark-read, for the
// reason given there: the page posts one for a message it shows in the open chat.
func withMarkReadSignal(next http.Handler, signal func()) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.URL.Path == "/api/mark-read" {
			signal()
		}
	})
}

type responseRecorder struct {
	header http.Header
	body   []byte
	status int
}

func (r *responseRecorder) Header() http.Header    { return r.header }
func (r *responseRecorder) WriteHeader(status int) { r.status = status }
func (r *responseRecorder) Write(body []byte) (int, error) {
	r.body = append(r.body, body...)
	return len(body), nil
}

func seedFixture(store *db.Store) error {
	if err := store.SeedDemo(); err != nil {
		return err
	}
	if err := store.SetConversationDisplayProtocol("conv1", "RCS"); err != nil {
		return err
	}
	for _, convoID := range []string{"conv3", "conv5"} {
		if err := setConversationPlatform(store, convoID, "whatsapp"); err != nil {
			return err
		}
	}
	if err := seedSyntheticConversation(store, &db.Conversation{
		ConversationID: "conv9",
		Name:           "Jordan Rivera",
		Participants:   `[{"name":"Jordan Rivera","number":"+14695550142"}]`,
		LastMessageTS:  1738959300000,
		SourcePlatform: "sms",
	}, []*db.Message{
		{
			MessageID:      "m9a",
			ConversationID: "conv9",
			SenderName:     "Jordan Rivera",
			SenderNumber:   "+14695550142",
			Body:           "Can you text me the gate code when you get a chance?",
			TimestampMS:    1738958400000,
			Status:         "delivered",
			SourcePlatform: "sms",
		},
		{
			MessageID:      "m9b",
			ConversationID: "conv9",
			SenderName:     "Me",
			SenderNumber:   "+15551234567",
			Body:           "Yep, I'll send it before you head over.",
			TimestampMS:    1738959300000,
			Status:         "delivered",
			IsFromMe:       true,
			SourcePlatform: "sms",
		},
	}); err != nil {
		return err
	}
	if err := seedSyntheticConversation(store, &db.Conversation{
		ConversationID: "wa1",
		Name:           "Jordan Rivera",
		Participants:   `[{"name":"Jordan Rivera","number":"+14695550142"}]`,
		LastMessageTS:  1738960200000,
		UnreadCount:    1,
		SourcePlatform: "whatsapp",
	}, []*db.Message{
		{
			MessageID:      "m10a",
			ConversationID: "wa1",
			SenderName:     "Jordan Rivera",
			SenderNumber:   "+14695550142",
			Body:           "Sent the menu here too in case WhatsApp is easier.",
			TimestampMS:    1738959000000,
			Status:         "delivered",
			SourcePlatform: "whatsapp",
		},
		{
			MessageID:      "m10b",
			ConversationID: "wa1",
			SenderName:     "Jordan Rivera",
			SenderNumber:   "+14695550142",
			Body:           "Also, do you want me to bring dessert?",
			TimestampMS:    1738959900000,
			Status:         "delivered",
			SourcePlatform: "whatsapp",
		},
		{
			MessageID:      "m10media",
			ConversationID: "wa1",
			SenderName:     "Jordan Rivera",
			SenderNumber:   "+14695550142",
			Body:           "Lisbon photo",
			TimestampMS:    1738960200000,
			Status:         "delivered",
			MediaID:        "wa:seed-media",
			MimeType:       "image/png",
			SourcePlatform: "whatsapp",
		},
	}); err != nil {
		return err
	}
	if err := seedSyntheticConversation(store, &db.Conversation{
		ConversationID: "conv11",
		Name:           "Jordan Rivera",
		Participants:   `[{"name":"Jordan Rivera","number":"+14155550114"}]`,
		LastMessageTS:  1738959000000,
		SourcePlatform: "sms",
	}, []*db.Message{
		{
			MessageID:      "m11a",
			ConversationID: "conv11",
			SenderName:     "Jordan Rivera",
			SenderNumber:   "+14155550114",
			Body:           "Wrong Jordan, different line.",
			TimestampMS:    1738959000000,
			Status:         "delivered",
			SourcePlatform: "sms",
		},
	}); err != nil {
		return err
	}
	if err := seedSyntheticConversation(store, &db.Conversation{
		ConversationID: "signal:+14155550115",
		Name:           "Taylor Price",
		Participants:   `[{"name":"Taylor Price","number":"+14155550115"}]`,
		LastMessageTS:  1738959605000,
		UnreadCount:    0,
		SourcePlatform: "signal",
	}, []*db.Message{
		{
			MessageID:      "signal:seed-1",
			ConversationID: "signal:+14155550115",
			SenderName:     "Taylor Price",
			SenderNumber:   "+14155550115",
			Body:           "Signal is easier for me if you want to reply here.",
			TimestampMS:    1738959605000,
			Status:         "received",
			SourcePlatform: "signal",
			SourceID:       "seed-1",
		},
	}); err != nil {
		return err
	}
	if err := seedSyntheticConversation(store, &db.Conversation{
		ConversationID: "signal-group:4E8CCQ1ArzxJpbH53gUdo7SyJ/3d7wXnjOW/nTUdqDw=",
		Name:           "Strategy Lab",
		Participants:   `[{"name":"Devon Hart","number":"a1a98e48-7fa6-402e-9f62-b687098fed68"}]`,
		LastMessageTS:  1738960200000,
		UnreadCount:    0,
		SourcePlatform: "signal",
		IsGroup:        true,
	}, []*db.Message{
		{
			MessageID:      "signal:seed-group-1",
			ConversationID: "signal-group:4E8CCQ1ArzxJpbH53gUdo7SyJ/3d7wXnjOW/nTUdqDw=",
			SenderName:     "Devon Hart",
			SenderNumber:   "a1a98e48-7fa6-402e-9f62-b687098fed68",
			Body:           "Not directly related, but the recent logistics outage should update everyone on how quickly coordination software is becoming a strategic lever:",
			TimestampMS:    1738960200000,
			Status:         "received",
			SourcePlatform: "signal",
			SourceID:       "seed-group-1",
		},
	}); err != nil {
		return err
	}
	// Leaving a group takes its WhatsApp ID, and no other group here has one.
	const potteryGroup = "whatsapp:120363019999999999@g.us"
	if err := seedSyntheticConversation(store, &db.Conversation{
		ConversationID: potteryGroup, Name: "Pottery Class", IsGroup: true, SourcePlatform: "whatsapp",
		Participants: `[{"name":"Noah Patel","number":"+13105550113"}]`, LastMessageTS: 1738700000000,
	}, []*db.Message{{
		MessageID: "wa-pottery", ConversationID: potteryGroup, SenderName: "Noah Patel", SenderNumber: "+13105550113",
		Body: "The kiln is free on Thursday", TimestampMS: 1738700000000, Status: "delivered", SourcePlatform: "whatsapp",
	}}); err != nil {
		return err
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: pagedConversation,
		Name:           "Paged Thread",
		Participants:   `[{"name":"Pat Page","number":"+15550001111"}]`,
		LastMessageTS:  pagedMessageTimestamp(pagedConversationN),
		SourcePlatform: "sms",
	}); err != nil {
		return err
	}
	for i := 1; i <= pagedConversationN; i++ {
		if err := store.UpsertMessage(&db.Message{
			MessageID:      fmt.Sprintf("paged-%03d", i),
			ConversationID: pagedConversation,
			SenderName:     pagedSenderName(i),
			SenderNumber:   pagedSenderNumber(i),
			Body:           fmt.Sprintf("Paged message %03d", i),
			TimestampMS:    pagedMessageTimestamp(i),
			Status:         "delivered",
			IsFromMe:       i%2 == 0,
			SourcePlatform: "sms",
		}); err != nil {
			return err
		}
	}
	return nil
}

func seedSyntheticConversation(store *db.Store, convo *db.Conversation, msgs []*db.Message) error {
	if err := store.UpsertConversation(convo); err != nil {
		return err
	}
	for _, msg := range msgs {
		if err := store.UpsertMessage(msg); err != nil {
			return err
		}
	}
	return nil
}

func upsertSyntheticMessage(store *db.Store, conversationID, body string, timestampMS int64, isFromMe, mentionsMe bool, senderName, senderNumber, status string, id int64) (*db.Message, error) {
	// Refuse an unknown conversation before writing anything. The v2 import would
	// fail on it later, after the legacy store had already gained a stray row.
	conv, err := store.GetConversation(conversationID)
	if err != nil {
		return nil, fmt.Errorf("get synthetic conversation %q: %w", conversationID, err)
	}
	if conv == nil {
		return nil, fmt.Errorf("synthetic conversation %q not found", conversationID)
	}
	platform := conv.SourcePlatform
	if platform == "" {
		platform = "sms"
	}
	if strings.TrimSpace(status) == "" {
		status = syntheticStatus(isFromMe)
	}
	sourceID := ""
	if platform == "signal" {
		if isFromMe {
			// Signal edits require a positive base-10 timestamp-style remote ID.
			sourceID = fmt.Sprintf("%d", id)
		} else {
			sourceID = v2keys.SignalIncomingSourceID(conversationID, senderNumber, timestampMS)
		}
	}
	msg := &db.Message{
		MessageID:      fmt.Sprintf("e2e-%d", id),
		ConversationID: conversationID,
		SenderName:     senderName,
		SenderNumber:   senderNumber,
		Body:           body,
		TimestampMS:    timestampMS,
		Status:         status,
		IsFromMe:       isFromMe,
		MentionsMe:     mentionsMe,
		SourcePlatform: platform,
		SourceID:       sourceID,
	}
	if err := store.UpsertMessage(msg); err != nil {
		return nil, err
	}

	conv.LastMessageTS = timestampMS
	if !isFromMe {
		conv.UnreadCount++
	}
	if err := store.UpsertConversation(conv); err != nil {
		return nil, err
	}
	return msg, nil
}

func setConversationPlatform(store *db.Store, conversationID, platform string) error {
	conv, err := store.GetConversation(conversationID)
	if err != nil || conv == nil {
		return err
	}
	conv.SourcePlatform = platform
	if err := store.UpsertConversation(conv); err != nil {
		return err
	}
	msgs, err := store.GetMessagesByConversation(conversationID, 1000)
	if err != nil {
		return err
	}
	for _, msg := range msgs {
		msg.SourcePlatform = platform
		if err := store.UpsertMessage(msg); err != nil {
			return err
		}
	}
	return nil
}

func pagedMessageTimestamp(i int) int64 {
	base := time.Date(2025, time.February, 5, 8, 0, 0, 0, time.UTC).UnixMilli()
	return base + int64(i*60_000)
}

func pagedSenderName(i int) string {
	if i%2 == 0 {
		return "Me"
	}
	return "Pat Page"
}

func pagedSenderNumber(i int) string {
	if i%2 == 0 {
		return "+15551234567"
	}
	return "+15550001111"
}

func serverPort() int {
	if raw := os.Getenv("OPENMESSAGES_E2E_PORT"); raw != "" {
		if port, err := strconv.Atoi(raw); err == nil && port > 0 {
			return port
		}
	}
	return defaultPort
}

func syntheticStatus(isFromMe bool) string {
	if isFromMe {
		return "OUTGOING_COMPLETE"
	}
	return "delivered"
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
