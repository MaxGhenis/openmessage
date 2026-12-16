package app

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/pblite"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakePayloadFrame describes one synthetic incoming data-route frame injected
// into a real *libgm.Client via HandleRPCMsg.
type fakePayloadFrame struct {
	delay      time.Duration
	action     gmproto.ActionType
	payload    proto.Message // encrypted field 8; nil = absent
	hasPayload bool          // force encrypted field 8 presence (even when empty)
	account    string        // encrypted field 11 account container; "" = absent
}

func encodeTestRPCFrame(t *testing.T, cli *libgm.Client, reqID string, f fakePayloadFrame) *gmproto.IncomingRPCMessage {
	t.Helper()
	data := &gmproto.RPCMessageData{
		SessionID: reqID,
		Action:    f.action,
	}
	if f.payload != nil || f.hasPayload {
		var plaintext []byte
		if f.payload != nil {
			var err error
			plaintext, err = proto.Marshal(f.payload)
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
		}
		enc, err := cli.AuthData.RequestCrypto.Encrypt(plaintext)
		if err != nil {
			t.Fatalf("encrypt payload: %v", err)
		}
		data.EncryptedData = enc
	}
	if f.account != "" {
		plaintext, err := proto.Marshal(&gmproto.EncryptedData2Container{
			AccountChange: &gmproto.AccountChangeOrSomethingEvent{Account: f.account},
		})
		if err != nil {
			t.Fatalf("marshal account container: %v", err)
		}
		enc, err := cli.AuthData.RequestCrypto.Encrypt(plaintext)
		if err != nil {
			t.Fatalf("encrypt account container: %v", err)
		}
		data.EncryptedData2 = enc
	}
	raw, err := proto.Marshal(data)
	if err != nil {
		t.Fatalf("marshal RPCMessageData: %v", err)
	}
	return &gmproto.IncomingRPCMessage{
		ResponseID:  "resp-" + reqID,
		BugleRoute:  gmproto.BugleRoute_DataEvent,
		MessageType: gmproto.MessageType_GAIA_1,
		MessageData: raw,
	}
}

func newRealBackfillTestApp(t *testing.T, onRequest func(cli *libgm.Client, reqID string, msg *gmproto.OutgoingRPCData)) (*App, *libgm.Client) {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	authData := libgm.NewAuthData() // DestRegID == uuid.Nil => QR session
	var cli *libgm.Client
	var mu sync.Mutex
	settings := exhttp.ClientSettings{
		TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
			return rtFunc(func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				var out gmproto.OutgoingRPCMessage
				if err := pblite.Unmarshal(body, &out); err != nil {
					return nil, err
				}
				var rpcData gmproto.OutgoingRPCData
				if err := proto.Unmarshal(out.GetData().GetMessageData(), &rpcData); err != nil {
					return nil, err
				}
				mu.Lock()
				c := cli
				mu.Unlock()
				if onRequest != nil {
					onRequest(c, out.GetData().GetRequestID(), &rpcData)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{libgm.ContentTypePBLite}},
					Body:       io.NopCloser(bytes.NewReader([]byte("[]"))),
					Request:    req,
				}, nil
			})
		},
	}
	mu.Lock()
	cli = libgm.NewClient(authData, nil, zerolog.Nop(), settings)
	mu.Unlock()
	cli.SetEventHandler(func(any) {})
	cli.SetResponsePayloadGrace(120 * time.Millisecond)

	a := &App{
		Store:  store,
		Logger: zerolog.Nop(),
		Client: &client.Client{GM: cli, Logger: zerolog.Nop()},
	}
	a.BeginGoogleGeneration(a.Client)
	return a, cli
}

// Regression for P0 (internal/app/backfill.go:319): on a QR session, an
// account-container-only frame arriving for a nonfinal conversation page must
// not complete ListConversations with an empty success; the waiter stays open
// so the real page arriving afterward is received and stored.
func TestBackfillPaginateFolderSurvivesAccountContainerFrameBeforeRealPage(t *testing.T) {
	var pageCalls int
	var mu sync.Mutex
	a, cli := newRealBackfillTestApp(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
		if rpcData.GetAction() != gmproto.ActionType_LIST_CONVERSATIONS {
			return
		}
		mu.Lock()
		pageCalls++
		call := pageCalls
		mu.Unlock()

		go func() {
			if call == 1 {
				c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
					action: gmproto.ActionType_LIST_CONVERSATIONS,
					payload: &gmproto.ListConversationsResponse{
						Conversations: []*gmproto.Conversation{
							{ConversationID: "conv-page-1", Name: "First"},
						},
						Cursor: &gmproto.Cursor{LastItemID: "conv-page-1"},
					},
				}))
				return
			}
			// Page 2: inject account-container-only frame first, then the real page.
			c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
				action:  gmproto.ActionType_LIST_CONVERSATIONS,
				account: "user@example.com",
			}))
			time.Sleep(25 * time.Millisecond)
			c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
				action: gmproto.ActionType_LIST_CONVERSATIONS,
				payload: &gmproto.ListConversationsResponse{
					Conversations: []*gmproto.Conversation{
						{ConversationID: "conv-page-2", Name: "Second"},
					},
				},
			}))
		}()
	})

	catchUp := &googleCatchUp{
		app:    a,
		reason: "test-paginate",
		token:  cli,
		gm:     newRealGMClient(cli),
	}
	seen := map[string]*gmproto.Conversation{}
	found, aborted := a.paginateFolder(catchUp, gmproto.ListConversationsRequest_INBOX, seen, nil)
	if aborted {
		t.Fatal("paginateFolder unexpectedly aborted")
	}
	if found != 2 || seen["conv-page-1"] == nil || seen["conv-page-2"] == nil {
		t.Fatalf("found=%d seen=%v, want both page-1 and page-2 conversations", found, seen)
	}
	if snap := a.BackfillProgress.snapshot(); snap.Errors != 0 {
		t.Fatalf("backfill errors = %d (%v), want 0", snap.Errors, snap.ErrorDetails)
	}
}

// Regression for P0 (internal/app/backfill.go:417): on a QR session, an
// account-container-only frame arriving for a nonfinal message page must not
// terminate FetchMessages early; the real page that follows must be ingested.
func TestBackfillFetchMessagesSurvivesAccountContainerFrameBeforeRealPage(t *testing.T) {
	var pageCalls int
	var mu sync.Mutex
	a, cli := newRealBackfillTestApp(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
		if rpcData.GetAction() != gmproto.ActionType_LIST_MESSAGES {
			return
		}
		mu.Lock()
		pageCalls++
		call := pageCalls
		mu.Unlock()

		go func() {
			if call == 1 {
				c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
					action: gmproto.ActionType_LIST_MESSAGES,
					payload: &gmproto.ListMessagesResponse{
						Messages: []*gmproto.Message{
							{MessageID: "msg-1", ConversationID: "conv-1", Timestamp: 2_000_000},
						},
						Cursor: &gmproto.Cursor{LastItemID: "msg-1"},
					},
				}))
				return
			}
			c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
				action:  gmproto.ActionType_LIST_MESSAGES,
				account: "user@example.com",
			}))
			time.Sleep(25 * time.Millisecond)
			c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
				action: gmproto.ActionType_LIST_MESSAGES,
				payload: &gmproto.ListMessagesResponse{
					Messages: []*gmproto.Message{
						{MessageID: "msg-2", ConversationID: "conv-1", Timestamp: 1_000_000},
					},
				},
			}))
		}()
	})

	catchUp := &googleCatchUp{
		app:    a,
		reason: "test-messages",
		token:  cli,
		gm:     newRealGMClient(cli),
	}
	total, aborted := a.deepBackfillConversationWithToken(catchUp, "conv-1", nil, 0)
	if aborted {
		t.Fatal("deepBackfillConversationWithToken unexpectedly aborted")
	}
	if total != 2 {
		t.Fatalf("total messages fetched = %d, want 2", total)
	}
	if snap := a.BackfillProgress.snapshot(); snap.Errors != 0 {
		t.Fatalf("backfill errors = %d (%v), want 0", snap.Errors, snap.ErrorDetails)
	}
}

// When only an account-container-only frame arrives and no real page follows,
// backfill must fail with libgm.ErrNoResponsePayload (AccountSwitch=true) and
// record errors rather than reporting zero-error completion.
func TestBackfillAccountContainerOnlyFrameWithoutRealPageFails(t *testing.T) {
	a, cli := newRealBackfillTestApp(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
		if rpcData.GetAction() != gmproto.ActionType_LIST_CONVERSATIONS {
			return
		}
		go func() {
			c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
				action:  gmproto.ActionType_LIST_CONVERSATIONS,
				account: "user@example.com",
			}))
		}()
	})
	a.SetGoogleConversationCounter(func() (int, error) { return 50, nil })

	catchUp := &googleCatchUp{
		app:    a,
		reason: "test-account-switch",
		token:  cli,
		gm:     newRealGMClient(cli),
	}
	found, aborted := a.paginateFolder(catchUp, gmproto.ListConversationsRequest_INBOX, map[string]*gmproto.Conversation{}, nil)
	if aborted {
		t.Fatal("paginateFolder aborted; account switch should record pull error without aborting as 401")
	}
	if found != 0 {
		t.Fatalf("found = %d, want 0", found)
	}
	if snap := a.BackfillProgress.snapshot(); snap.Errors == 0 {
		t.Fatal("expected backfill to record an error on account-container-only response, got 0")
	}
	h := a.GooglePullHealth()
	if h == nil || h.LastOutcome != GooglePullNoPayload || !h.AccountSwitch || !h.EmptyWithLocalHistory {
		t.Fatalf("pull health = %+v, want no_payload + account_switch + empty_with_local_history", h)
	}
	// Verify realGMClient itself surfaces libgm.ErrNoResponsePayload directly.
	_, err := newRealGMClient(cli).ListConversationsWithCursor(10, gmproto.ListConversationsRequest_INBOX, nil)
	if !errors.Is(err, libgm.ErrNoResponsePayload) || !IsGoogleAccountSwitchError(err) {
		t.Fatalf("err = %v, want libgm.ErrNoResponsePayload with AccountSwitch", err)
	}
}

// Legitimate empty listings (both encrypted empty payloads and bare listing
// headers) must still complete cleanly with zero errors.
func TestBackfillPreservesLegitimateEmptyListings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hasPayload bool
	}{
		{"encrypted_empty_payload", true},
		{"bare_listing_header", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, cli := newRealBackfillTestApp(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
				go func() {
					c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
						action:     rpcData.GetAction(),
						hasPayload: tc.hasPayload,
					}))
				}()
			})
			catchUp := &googleCatchUp{
				app:    a,
				reason: "test-empty",
				token:  cli,
				gm:     newRealGMClient(cli),
			}
			found, aborted := a.paginateFolder(catchUp, gmproto.ListConversationsRequest_INBOX, map[string]*gmproto.Conversation{}, nil)
			if aborted || found != 0 {
				t.Fatalf("paginateFolder: found=%d aborted=%v, want 0/false", found, aborted)
			}
			total, msgAborted := a.deepBackfillConversationWithToken(catchUp, "conv-empty", nil, 0)
			if msgAborted || total != 0 {
				t.Fatalf("deepBackfillConversationWithToken: total=%d aborted=%v, want 0/false", total, msgAborted)
			}
			if snap := a.BackfillProgress.snapshot(); snap.Errors != 0 {
				t.Fatalf("backfill errors = %d (%v), want 0 for legitimate empty listing", snap.Errors, snap.ErrorDetails)
			}
		})
	}
}

// Regression for Sol round-2 P0: once an account-container-only frame arrives
// for a paginated listing, a subsequent matching bare header must NOT claim
// the waiter as an empty success; both paginateFolder and
// deepBackfillConversationWithToken must still receive the real encrypted page
// arriving within the grace window.
func TestBackfillSurvivesAccountContainerThenBareHeaderThenRealPage(t *testing.T) {
	a, cli := newRealBackfillTestApp(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
		switch rpcData.GetAction() {
		case gmproto.ActionType_LIST_CONVERSATIONS:
			go func() {
				// 1. Account-container-only frame.
				c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
					action:  gmproto.ActionType_LIST_CONVERSATIONS,
					account: "user@example.com",
				}))
				time.Sleep(10 * time.Millisecond)
				// 2. Bare header frame (no field 5/8/11) — must be rejected.
				c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
					action: gmproto.ActionType_LIST_CONVERSATIONS,
				}))
				time.Sleep(10 * time.Millisecond)
				// 3. Real encrypted page arrives within grace.
				c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
					action: gmproto.ActionType_LIST_CONVERSATIONS,
					payload: &gmproto.ListConversationsResponse{
						Conversations: []*gmproto.Conversation{
							{ConversationID: "conv-after-bare-header", Name: "Alice"},
						},
					},
				}))
			}()
		case gmproto.ActionType_LIST_MESSAGES:
			go func() {
				c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
					action:  gmproto.ActionType_LIST_MESSAGES,
					account: "user@example.com",
				}))
				time.Sleep(10 * time.Millisecond)
				c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
					action: gmproto.ActionType_LIST_MESSAGES,
				}))
				time.Sleep(10 * time.Millisecond)
				c.HandleRPCMsg(encodeTestRPCFrame(t, c, reqID, fakePayloadFrame{
					action: gmproto.ActionType_LIST_MESSAGES,
					payload: &gmproto.ListMessagesResponse{
						Messages: []*gmproto.Message{
							{
								MessageID:      "msg-after-bare-header",
								ConversationID: "conv-after-bare-header",
								Timestamp:      time.Now().UnixMicro(),
								MessageInfo: []*gmproto.MessageInfo{{
									Data: &gmproto.MessageInfo_MessageContent{
										MessageContent: &gmproto.MessageContent{Content: "real page"},
									},
								}},
							},
						},
					},
				}))
			}()
		}
	})

	catchUp := &googleCatchUp{
		app:    a,
		reason: "test-three-frame",
		token:  cli,
		gm:     newRealGMClient(cli),
	}
	seen := map[string]*gmproto.Conversation{}
	found, aborted := a.paginateFolder(catchUp, gmproto.ListConversationsRequest_INBOX, seen, nil)
	if aborted || found != 1 || seen["conv-after-bare-header"] == nil {
		t.Fatalf("paginateFolder: found=%d aborted=%v seen=%v, want conv-after-bare-header", found, aborted, seen)
	}
	total, msgAborted := a.deepBackfillConversationWithToken(catchUp, "conv-after-bare-header", nil, 0)
	if msgAborted || total != 1 {
		t.Fatalf("deepBackfillConversationWithToken: total=%d aborted=%v, want 1/false", total, msgAborted)
	}
}
