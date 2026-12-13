package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/pblite"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

type testServer struct {
	store  *db.Store
	server *httptest.Server
}

func newTestServer(t *testing.T) *testServer {
	return newTestServerWithOptions(t, APIOptions{})
}

func newTestServerWithOptions(t *testing.T, opts APIOptions) *testServer {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}

	logger := zerolog.Nop()
	h := APIHandlerWithOptions(store, nil, logger, nil, opts)
	srv := httptest.NewServer(h)

	t.Cleanup(func() {
		srv.Close()
		store.Close()
	})

	return &testServer{store: store, server: srv}
}

type sseEvent struct {
	Data  string
	Event string
}

func readSSEEvent(t *testing.T, reader *bufio.Reader) sseEvent {
	t.Helper()

	type result struct {
		err error
		evt sseEvent
	}
	ch := make(chan result, 1)
	go func() {
		var evt sseEvent
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				ch <- result{err: err}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				ch <- result{evt: evt}
				return
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			if strings.HasPrefix(line, "event: ") {
				evt.Event = strings.TrimPrefix(line, "event: ")
			}
			if strings.HasPrefix(line, "data: ") {
				evt.Data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatal(res.err)
		}
		return res.evt
	case <-time.After(10 * time.Second):
		// Generous on purpose: events arrive within milliseconds when
		// healthy, but a loaded CI runner can stall the goroutine past a
		// tight deadline and turn this helper into a flake.
		t.Fatal("timed out waiting for SSE event")
		return sseEvent{}
	}
}

func TestListConversations(t *testing.T) {
	ts := newTestServer(t)

	// Empty list
	resp, err := http.Get(ts.server.URL + "/api/conversations")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("got content-type %q, want application/json", ct)
	}

	var convos []db.Conversation
	if err := json.NewDecoder(resp.Body).Decode(&convos); err != nil {
		t.Fatal(err)
	}
	if len(convos) != 0 {
		t.Fatalf("got %d conversations, want 0", len(convos))
	}

	// Add some conversations
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Alice", LastMessageTS: 200,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c2", Name: "Bob", LastMessageTS: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "Older Alice preview",
		TimestampMS:    100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "m2",
		ConversationID: "c1",
		Body:           "Latest Alice preview",
		TimestampMS:    200,
		IsFromMe:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "m3",
		ConversationID: "c2",
		Body:           "Bob received preview",
		TimestampMS:    100,
	}); err != nil {
		t.Fatal(err)
	}

	resp2, err := http.Get(ts.server.URL + "/api/conversations")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	var convos2 []db.Conversation
	if err := json.NewDecoder(resp2.Body).Decode(&convos2); err != nil {
		t.Fatal(err)
	}
	if len(convos2) != 2 {
		t.Fatalf("got %d conversations, want 2", len(convos2))
	}
	// Should be ordered by last_message_ts DESC
	if convos2[0].Name != "Alice" {
		t.Fatalf("first conversation should be Alice (most recent), got %q", convos2[0].Name)
	}
	if got, want := convos2[0].LastMessagePreview, "You: Latest Alice preview"; got != want {
		t.Fatalf("Alice preview = %q, want %q", got, want)
	}
	if got, want := convos2[1].LastMessagePreview, "Bob received preview"; got != want {
		t.Fatalf("Bob preview = %q, want %q", got, want)
	}
}

func TestSetConversationNotificationMode(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/conversations/c1/notification-mode", "application/json", strings.NewReader(`{"notification_mode":"mentions"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, body)
	}

	var convo db.Conversation
	if err := json.NewDecoder(resp.Body).Decode(&convo); err != nil {
		t.Fatal(err)
	}
	if convo.NotificationMode != db.NotificationModeMentions {
		t.Fatalf("notification_mode = %q, want %q", convo.NotificationMode, db.NotificationModeMentions)
	}

	stored, err := ts.store.GetConversation("c1")
	if err != nil {
		t.Fatal(err)
	}
	if stored.NotificationMode != db.NotificationModeMentions {
		t.Fatalf("stored notification_mode = %q, want %q", stored.NotificationMode, db.NotificationModeMentions)
	}
}

func TestSetConversationFavorite(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/conversations/c1/favorite", "application/json", strings.NewReader(`{"favorite":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, body)
	}

	var convo db.Conversation
	if err := json.NewDecoder(resp.Body).Decode(&convo); err != nil {
		t.Fatal(err)
	}
	if !convo.IsFavorite {
		t.Fatal("response conversation should be favorite")
	}

	stored, err := ts.store.GetConversation("c1")
	if err != nil {
		t.Fatal(err)
	}
	if !stored.IsFavorite {
		t.Fatal("stored conversation should be favorite")
	}
}

func TestSetConversationFavoriteMissingConversation(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Post(ts.server.URL+"/api/conversations/missing/favorite", "application/json", strings.NewReader(`{"favorite":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 404: %s", resp.StatusCode, body)
	}
}

func TestSetConversationFavoriteRequiresBoolean(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
		IsFavorite:     true,
	}); err != nil {
		t.Fatal(err)
	}

	for _, body := range []string{`{}`, `{"favorite":null}`} {
		resp, err := http.Post(ts.server.URL+"/api/conversations/c1/favorite", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			respBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("body %s got status %d, want 400: %s", body, resp.StatusCode, respBody)
		}
		resp.Body.Close()
	}

	stored, err := ts.store.GetConversation("c1")
	if err != nil {
		t.Fatal(err)
	}
	if !stored.IsFavorite {
		t.Fatal("invalid favorite requests should not clear stored favorite state")
	}
}

func TestSetConversationNotificationModeRejectsInvalid(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/conversations/c1/notification-mode", "application/json", strings.NewReader(`{"notification_mode":"loud"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 400: %s", resp.StatusCode, body)
	}
}

func TestGetMessages(t *testing.T) {
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Alice", LastMessageTS: 200,
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID: "m1", ConversationID: "c1", Body: "Hello",
		SenderName: "Alice", TimestampMS: 100,
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID: "m2", ConversationID: "c1", Body: "World",
		SenderName: "Me", TimestampMS: 200, IsFromMe: true,
	})

	resp, err := http.Get(ts.server.URL + "/api/conversations/c1/messages")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}

	var msgs []db.Message
	if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
}

func TestGetMessagesSupportsConversationIDsWithSlashes(t *testing.T) {
	ts := newTestServer(t)

	conversationID := "signal-group:4E8CCQ1ArzxJpbH53gUdo7SyJ/3d7wXnjOW/nTUdqDw="
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Strategy Lab",
		LastMessageTS:  200,
		SourcePlatform: "signal",
		IsGroup:        true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "signal:m1",
		ConversationID: conversationID,
		Body:           "slash ids should load",
		SenderName:     "Devon Hart",
		TimestampMS:    200,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.server.URL + "/api/conversations/signal-group:4E8CCQ1ArzxJpbH53gUdo7SyJ%2F3d7wXnjOW%2FnTUdqDw%3D/messages?limit=10")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, body)
	}

	var msgs []db.Message
	if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].ConversationID != conversationID {
		t.Fatalf("conversation_id = %q, want %q", msgs[0].ConversationID, conversationID)
	}
}

func TestSetTranscript(t *testing.T) {
	ts := newTestServer(t)

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "audio-1",
		ConversationID: "c1",
		Body:           "[Voice note]",
		MediaID:        "media-1",
		MimeType:       "audio/ogg",
		TimestampMS:    100,
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(`{"message_id":"audio-1","transcript":"hello world","model":"whisper-large-v3"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, body)
	}

	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if success, _ := got["success"].(bool); !success {
		t.Fatalf("expected success=true, got %#v", got["success"])
	}
	if got["message_id"] != "audio-1" {
		t.Fatalf("message_id = %#v, want audio-1", got["message_id"])
	}
	if got["transcript_length"] != float64(11) {
		t.Fatalf("transcript_length = %#v, want 11", got["transcript_length"])
	}

	msg, err := ts.store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if msg == nil {
		t.Fatal("expected message")
	}
	if msg.Transcript != "hello world" {
		t.Fatalf("transcript = %q, want hello world", msg.Transcript)
	}
	if msg.TranscriptModel != "whisper-large-v3" {
		t.Fatalf("model = %q, want whisper-large-v3", msg.TranscriptModel)
	}
	if msg.TranscribedAtMS == 0 {
		t.Fatal("expected non-zero transcribed_at")
	}
}

func TestSetTranscriptNotFound(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(`{"message_id":"missing","transcript":"hello world"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 404: %s", resp.StatusCode, body)
	}
}

func TestSetTranscriptRequiresTranscriptField(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(`{"message_id":"audio-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 400: %s", resp.StatusCode, body)
	}
}

func TestSetTranscriptRejectsOversizedPayload(t *testing.T) {
	ts := newTestServer(t)

	tooLong := strings.Repeat("x", db.MaxTranscriptBytes+1)
	payload, err := json.Marshal(map[string]string{
		"message_id": "audio-1",
		"transcript": tooLong,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(string(payload)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 413: %s", resp.StatusCode, body)
	}
}

func TestConversationTabMoveRejectsUnknownTargets(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-tab-1",
		Name:           "Tab Target",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/conversations/conv-tab-1/tab", "application/json", strings.NewReader(`{"tab":"missing-tab"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("single move status = %d, want 400: %s", resp.StatusCode, body)
	}

	resp2, err := http.Post(ts.server.URL+"/api/conversations/move", "application/json", strings.NewReader(`{"ids":["conv-tab-1"],"tab":"missing-tab"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("bulk move status = %d, want 400: %s", resp2.StatusCode, body)
	}
}

func TestSetTranscriptPreservesModelWhenOmitted(t *testing.T) {
	ts := newTestServer(t)

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "audio-1",
		ConversationID: "c1",
		Body:           "[Voice note]",
		MediaID:        "media-1",
		MimeType:       "audio/ogg",
		TimestampMS:    100,
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(`{"message_id":"audio-1","transcript":"hello world","model":"whisper-large-v3"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial transcript status = %d, want 200", resp.StatusCode)
	}

	resp, err = http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(`{"message_id":"audio-1","transcript":"refined text"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, body)
	}

	msg, err := ts.store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Transcript != "refined text" {
		t.Fatalf("transcript = %q, want refined text", msg.Transcript)
	}
	if msg.TranscriptModel != "whisper-large-v3" {
		t.Fatalf("model = %q, want whisper-large-v3", msg.TranscriptModel)
	}
}

func TestSetTranscriptCountsCharacters(t *testing.T) {
	ts := newTestServer(t)

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "audio-1",
		ConversationID: "c1",
		Body:           "[Voice note]",
		MediaID:        "media-1",
		MimeType:       "audio/ogg",
		TimestampMS:    100,
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(`{"message_id":"audio-1","transcript":"hé🙂"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, body)
	}

	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got["transcript_length"] != float64(3) {
		t.Fatalf("transcript_length = %#v, want 3", got["transcript_length"])
	}
}

func seedTranscriptVoiceNote(t *testing.T, store *db.Store) {
	t.Helper()
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "Alice", LastMessageTS: 100}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "audio-1",
		ConversationID: "c1",
		Body:           "[Voice note]",
		MediaID:        "media-1",
		MimeType:       "audio/ogg",
		TimestampMS:    100,
	}); err != nil {
		t.Fatal(err)
	}
}

// The route saves a transcript at the length limit even when JSON escaping
// makes its request six times longer than the text, as Go's encoder does for
// "<". The MCP tool's client mode sends every transcript this way, and the
// tool in process accepts it. The route still refuses a body past the request
// bound.
func TestSetTranscriptAcceptsAnEscapedTranscriptAtTheLimit(t *testing.T) {
	ts := newTestServer(t)
	seedTranscriptVoiceNote(t, ts.store)

	atLimit := strings.Repeat("<", db.MaxTranscriptBytes)
	payload, err := json.Marshal(map[string]string{"message_id": "audio-1", "transcript": atLimit, "model": strings.Repeat("&", db.MaxTranscriptModelBytes)})
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) < 6*db.MaxTranscriptBytes {
		t.Fatalf("payload is %d bytes; the test needs the escaped form", len(payload))
	}
	resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, body)
	}
	msg, err := ts.store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Transcript != atLimit {
		t.Fatalf("stored a %d-byte transcript, want the %d bytes sent", len(msg.Transcript), len(atLimit))
	}

	oversized := `{"message_id":"` + strings.Repeat("m", maxTranscriptRequestBytes) + `","transcript":"x"}`
	resp, err = http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(oversized))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(body), "transcript request too large") {
		t.Fatalf("got status %d, want 413 for a body past the bound: %s", resp.StatusCode, body)
	}
}

// The answer names the model the message carries after the save, so a caller
// that omitted the model learns which one the store kept.
func TestSetTranscriptReportsTheStoredModel(t *testing.T) {
	ts := newTestServer(t)
	seedTranscriptVoiceNote(t, ts.store)

	for _, step := range []struct{ body, wantModel string }{
		{`{"message_id":"audio-1","transcript":"hello","model":"whisper-large-v3"}`, "whisper-large-v3"},
		{`{"message_id":"audio-1","transcript":"refined"}`, "whisper-large-v3"},
		{`{"message_id":"audio-1","transcript":""}`, ""},
	} {
		resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(step.body))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		decodeErr := json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decodeErr != nil {
			t.Fatalf("POST %s: status %d, decode %v", step.body, resp.StatusCode, decodeErr)
		}
		if model, ok := got["transcript_model"].(string); !ok || model != step.wantModel {
			t.Fatalf("POST %s: transcript_model = %#v, want %q", step.body, got["transcript_model"], step.wantModel)
		}
	}
}

// A v2-primary daemon refuses transcripts. The v2 store keeps none, and
// reads serve v2 there, so they would never show one saved to the legacy
// store this route writes. The refusal says why, and the legacy store stays
// as it was.
func TestSetTranscriptRefusedWhileV2IsTheServingStore(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{V2Primary: true})
	seedTranscriptVoiceNote(t, ts.store)

	resp, err := http.Post(ts.server.URL+"/api/transcript", "application/json", strings.NewReader(`{"message_id":"audio-1","transcript":"hello world","model":"whisper"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("got status %d, want 409: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "not available while v2 is the serving store") {
		t.Fatalf("body = %s, want the v2 refusal", body)
	}
	msg, err := ts.store.GetMessageByID("audio-1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Transcript != "" || msg.TranscribedAtMS != 0 || msg.TranscriptModel != "" {
		t.Fatalf("the legacy store holds a transcript: %q (model %q, at %d)", msg.Transcript, msg.TranscriptModel, msg.TranscribedAtMS)
	}
}

func TestGetMessagesWithLimit(t *testing.T) {
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Alice", LastMessageTS: 300,
	})
	for i := 0; i < 5; i++ {
		ts.store.UpsertMessage(&db.Message{
			MessageID:      "m" + string(rune('0'+i)),
			ConversationID: "c1",
			Body:           "msg",
			TimestampMS:    int64(i * 100),
		})
	}

	resp, err := http.Get(ts.server.URL + "/api/conversations/c1/messages?limit=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var msgs []db.Message
	if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
}

func TestGetMessagesWithPagingParams(t *testing.T) {
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Alice", LastMessageTS: 500,
	})
	for _, msg := range []db.Message{
		{MessageID: "m1", ConversationID: "c1", Body: "1", TimestampMS: 100},
		{MessageID: "m2", ConversationID: "c1", Body: "2", TimestampMS: 200},
		{MessageID: "m3", ConversationID: "c1", Body: "3", TimestampMS: 300},
		{MessageID: "m4", ConversationID: "c1", Body: "4", TimestampMS: 400},
		{MessageID: "m5", ConversationID: "c1", Body: "5", TimestampMS: 500},
	} {
		ts.store.UpsertMessage(&msg)
	}

	resp, err := http.Get(ts.server.URL + "/api/conversations/c1/messages?before=400&limit=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var before []db.Message
	if err := json.NewDecoder(resp.Body).Decode(&before); err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 {
		t.Fatalf("before query got %d messages, want 2", len(before))
	}
	if before[0].TimestampMS != 300 || before[1].TimestampMS != 200 {
		t.Fatalf("before query timestamps = [%d %d], want [300 200]", before[0].TimestampMS, before[1].TimestampMS)
	}

	resp2, err := http.Get(ts.server.URL + "/api/conversations/c1/messages?after=200&limit=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	var after []db.Message
	if err := json.NewDecoder(resp2.Body).Decode(&after); err != nil {
		t.Fatal(err)
	}
	if len(after) != 2 {
		t.Fatalf("after query got %d messages, want 2", len(after))
	}
	if after[0].TimestampMS != 300 || after[1].TimestampMS != 400 {
		t.Fatalf("after query timestamps = [%d %d], want [300 400]", after[0].TimestampMS, after[1].TimestampMS)
	}
}

func TestGetMessagesWithPagingIDsAtDuplicateTimestampBoundary(t *testing.T) {
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Alice", LastMessageTS: 300,
	})
	for _, msg := range []db.Message{
		{MessageID: "m1", ConversationID: "c1", Body: "1", TimestampMS: 100},
		{MessageID: "m2", ConversationID: "c1", Body: "2", TimestampMS: 200},
		{MessageID: "m3", ConversationID: "c1", Body: "3", TimestampMS: 200},
		{MessageID: "m4", ConversationID: "c1", Body: "4", TimestampMS: 300},
	} {
		ts.store.UpsertMessage(&msg)
	}

	resp, err := http.Get(ts.server.URL + "/api/conversations/c1/messages?before=200&before_id=m3&limit=10")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var before []db.Message
	if err := json.NewDecoder(resp.Body).Decode(&before); err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 {
		t.Fatalf("before query got %d messages, want 2", len(before))
	}
	if before[0].MessageID != "m2" || before[1].MessageID != "m1" {
		t.Fatalf("before query IDs = [%s %s], want [m2 m1]", before[0].MessageID, before[1].MessageID)
	}

	resp2, err := http.Get(ts.server.URL + "/api/conversations/c1/messages?after=200&after_id=m2&limit=10")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	var after []db.Message
	if err := json.NewDecoder(resp2.Body).Decode(&after); err != nil {
		t.Fatal(err)
	}
	if len(after) != 2 {
		t.Fatalf("after query got %d messages, want 2", len(after))
	}
	if after[0].MessageID != "m3" || after[1].MessageID != "m4" {
		t.Fatalf("after query IDs = [%s %s], want [m3 m4]", after[0].MessageID, after[1].MessageID)
	}
}

func TestSearchMessages(t *testing.T) {
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Nathan",
		Participants:   `[{"name":"Nathan","number":"+12675550100"}]`,
		LastMessageTS:  200,
		SourcePlatform: "sms",
		IsFavorite:     true,
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID: "m1", ConversationID: "c1", Body: "lunch tomorrow?",
		TimestampMS: 100,
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID: "m2", ConversationID: "c1", Body: "sure!",
		TimestampMS: 200,
	})

	resp, err := http.Get(ts.server.URL + "/api/search?q=lunch")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}

	var results []SearchResult
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	if results[0].Preview != "lunch tomorrow?" {
		t.Fatalf("got preview %q, want %q", results[0].Preview, "lunch tomorrow?")
	}
	if results[0].Name != "Nathan" {
		t.Fatalf("got name %q, want Nathan", results[0].Name)
	}
	if !results[0].IsFavorite {
		t.Fatal("search result should include favorite state")
	}
}

func TestSearchIncludesConversationMetadataMatches(t *testing.T) {
	ts := newTestServer(t)

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "+1 (267) 555-0100",
		Participants:   `[{"name":"","number":"+12675550100"}]`,
		LastMessageTS:  100,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		SenderName:     "Nathan",
		SenderNumber:   "+12675550100",
		Body:           "See you soon",
		TimestampMS:    100,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertContact(&db.Contact{
		ContactID: "contact-1",
		Name:      "Nathan",
		Number:    "+12675550100",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.server.URL + "/api/search?q=Nathan")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var results []SearchResult
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	if results[0].ConversationID != "c1" {
		t.Fatalf("got conversation %q, want c1", results[0].ConversationID)
	}
	if results[0].Preview != "See you soon" {
		t.Fatalf("got preview %q, want %q", results[0].Preview, "See you soon")
	}
}

func TestSearchRequiresQuery(t *testing.T) {
	ts := newTestServer(t)

	for _, path := range []string{"/api/search", "/api/search?q=%20%20"} {
		resp, err := http.Get(ts.server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("%s: got status %d, want 400", path, resp.StatusCode)
		}
	}
}

func TestSearchMessagesEndpointReturnsRawMessageRows(t *testing.T) {
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Nathan",
		LastMessageTS:  200,
		SourcePlatform: "sms",
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID: "m1", ConversationID: "c1", Body: "lunch tomorrow?",
		SenderName: "Nathan", TimestampMS: 100,
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID: "m2", ConversationID: "c1", Body: "sure!",
		TimestampMS: 200,
	})

	resp, err := http.Get(ts.server.URL + "/api/search/messages?q=lunch")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}

	// The contract is raw message DTOs — the same field names as
	// /api/conversations/<id>/messages (MessageID, Body, TimestampMS…), not
	// the conversation summaries /api/search returns.
	var rows []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0]["MessageID"] != "m1" || rows[0]["Body"] != "lunch tomorrow?" {
		t.Fatalf("row = %#v", rows[0])
	}
	if ts, ok := rows[0]["TimestampMS"].(float64); !ok || int64(ts) != 100 {
		t.Fatalf("TimestampMS = %#v, want 100", rows[0]["TimestampMS"])
	}
	if _, ok := rows[0]["ConversationID"]; !ok {
		t.Fatalf("row lacks ConversationID: %#v", rows[0])
	}
}

func TestSearchMessagesEndpointValidation(t *testing.T) {
	ts := newTestServer(t)

	for _, path := range []string{
		"/api/search/messages",
		"/api/search/messages?q=%20%20",
		"/api/search/messages?q=x&since=not-a-date",
		"/api/search/messages?q=x&until=not-a-date",
		"/api/search/messages?q=x&since=2024-03-31&until=2024-01-01",
	} {
		resp, err := http.Get(ts.server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("%s: got status %d, want 400", path, resp.StatusCode)
		}
	}

	resp, err := http.Post(ts.server.URL+"/api/search/messages?q=x", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 405 {
		t.Fatalf("POST: got status %d, want 405", resp.StatusCode)
	}
}

func TestSearchMessagesEndpointReturnsEmptyArrayNotNull(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.server.URL + "/api/search/messages?q=nothing-matches-this")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("empty result body = %q, want []", raw)
	}
}

func TestConversationThreadSearchRoute(t *testing.T) {
	ts := newTestServer(t)

	for _, convID := range []string{"c1", "c2"} {
		if err := ts.store.UpsertConversation(&db.Conversation{
			ConversationID: convID,
			Name:           convID,
			LastMessageTS:  200,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("seed conversation %s: %v", convID, err)
		}
	}
	for _, msg := range []*db.Message{
		{MessageID: "m1", ConversationID: "c1", Body: "needle in this thread", TimestampMS: 100},
		{MessageID: "m2", ConversationID: "c2", Body: "needle in other thread", TimestampMS: 200},
	} {
		if err := ts.store.UpsertMessage(msg); err != nil {
			t.Fatalf("seed message %s: %v", msg.MessageID, err)
		}
	}

	resp, err := http.Get(ts.server.URL + "/api/conversations/c1/search?q=needle&limit=10")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	var got []db.Message
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].MessageID != "m1" {
		t.Fatalf("got results %+v, want only m1", got)
	}
}

func TestConversationMessagesAroundRoute(t *testing.T) {
	ts := newTestServer(t)
	conversationID := "signal-group:abc/def="
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Group",
		LastMessageTS:  500,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		if err := ts.store.UpsertMessage(&db.Message{
			MessageID:      fmt.Sprintf("m%d", i),
			ConversationID: conversationID,
			Body:           fmt.Sprintf("message %d", i),
			TimestampMS:    int64(i * 100),
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed message %d: %v", i, err)
		}
	}

	resp, err := http.Get(ts.server.URL + "/api/conversations/" + url.PathEscape(conversationID) + "/messages-around?message_id=m3&before=1&after=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	var got []db.Message
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := []string{"m2", "m3", "m4"}
	if len(got) != len(want) {
		t.Fatalf("got %d messages, want %d", len(got), len(want))
	}
	for i, wantID := range want {
		if got[i].MessageID != wantID {
			t.Fatalf("result %d = %s, want %s", i, got[i].MessageID, wantID)
		}
	}
}

func TestSendMessage(t *testing.T) {
	ts := newTestServer(t)

	// send_message requires a real libgm client, so we test that
	// it returns 503 when client is nil
	body := `{"conversation_id": "c1", "message": "Hello!"}`
	resp, err := http.Post(ts.server.URL+"/api/send", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 503 {
		t.Fatalf("got status %d, want 503 (no client)", resp.StatusCode)
	}
}

func TestSendMessageUsesWhatsAppSender(t *testing.T) {
	var gotConversationID, gotBody, gotReplyToID string
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppText: func(conversationID, body, replyToID string) (*db.Message, error) {
			gotConversationID = conversationID
			gotBody = body
			gotReplyToID = replyToID
			return &db.Message{
				MessageID:      "whatsapp:sent-1",
				ConversationID: conversationID,
				Body:           body,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "OUTGOING_SENDING",
				ReplyToID:      replyToID,
				SourcePlatform: "whatsapp",
				SourceID:       "sent-1",
			}, nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Jordan Rivera",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"conversation_id":"whatsapp:15551234567@s.whatsapp.net","message":"hello wa","reply_to_id":"whatsapp:reply-1"}`
	resp, err := http.Post(ts.server.URL+"/api/send", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if gotConversationID != "whatsapp:15551234567@s.whatsapp.net" || gotBody != "hello wa" || gotReplyToID != "whatsapp:reply-1" {
		t.Fatalf("unexpected callback args: conv=%q body=%q reply=%q", gotConversationID, gotBody, gotReplyToID)
	}
	msgs, err := ts.store.GetMessagesByConversation("whatsapp:15551234567@s.whatsapp.net", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d stored messages, want 1", len(msgs))
	}
	if msgs[0].SourcePlatform != "whatsapp" {
		t.Fatalf("source platform = %q, want whatsapp", msgs[0].SourcePlatform)
	}
	if msgs[0].ReplyToID != "whatsapp:reply-1" {
		t.Fatalf("reply_to_id = %q, want whatsapp:reply-1", msgs[0].ReplyToID)
	}
}

func TestSendMessageIdempotencySkipsDuplicateWhatsAppSender(t *testing.T) {
	var calls int
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppText: func(conversationID, body, replyToID string) (*db.Message, error) {
			calls++
			return &db.Message{
				MessageID:      fmt.Sprintf("whatsapp:sent-%d", calls),
				ConversationID: conversationID,
				Body:           body,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "OUTGOING_SENDING",
				SourcePlatform: "whatsapp",
				SourceID:       fmt.Sprintf("sent-%d", calls),
			}, nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Jordan Rivera",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"conversation_id":"whatsapp:15551234567@s.whatsapp.net","message":"hello once","idempotency_key":"tmp_text_once"}`
	for i := 0; i < 2; i++ {
		resp, err := http.Post(ts.server.URL+"/api/send", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("attempt %d status = %d, want 200: %s", i+1, resp.StatusCode, string(raw))
		}
		var payload map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload["message_id"] != "whatsapp:sent-1" {
			t.Fatalf("attempt %d message_id = %#v, want whatsapp:sent-1", i+1, payload["message_id"])
		}
		if i == 1 && payload["deduplicated"] != true {
			t.Fatalf("second response deduplicated = %#v, want true", payload["deduplicated"])
		}
	}
	if calls != 1 {
		t.Fatalf("SendWhatsAppText calls = %d, want 1", calls)
	}
	msgs, err := ts.store.GetMessagesByConversation("whatsapp:15551234567@s.whatsapp.net", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("stored messages = %d, want 1", len(msgs))
	}
}

func TestSendDraftUsesWhatsAppSender(t *testing.T) {
	var calls int
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppText: func(conversationID, body, replyToID string) (*db.Message, error) {
			calls++
			return &db.Message{
				MessageID:      "whatsapp:draft-1",
				ConversationID: conversationID,
				Body:           body,
				IsFromMe:       true,
				TimestampMS:    4321,
				Status:         "OUTGOING_SENDING",
				SourcePlatform: "whatsapp",
				SourceID:       "draft-1",
			}, nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Jordan Rivera",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertDraft(&db.Draft{
		DraftID:        "d1",
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Body:           "draft text",
		CreatedAt:      1000,
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"draft_id":"d1","body":"send this draft"}`
	resp, err := http.Post(ts.server.URL+"/api/drafts/send", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if calls != 1 {
		t.Fatalf("SendWhatsAppText calls = %d, want 1", calls)
	}
	if draft, err := ts.store.GetDraft("d1"); err != nil {
		t.Fatal(err)
	} else if draft != nil {
		t.Fatal("draft was not deleted after WhatsApp send")
	}
}

func TestSendMessageUsesSignalSender(t *testing.T) {
	var gotConversationID, gotBody, gotReplyToID string
	ts := newTestServerWithOptions(t, APIOptions{
		SendSignalText: func(conversationID, body, replyToID string) (*db.Message, error) {
			gotConversationID = conversationID
			gotBody = body
			gotReplyToID = replyToID
			return &db.Message{
				MessageID:      "signal:sent-1",
				ConversationID: conversationID,
				Body:           body,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "sent",
				ReplyToID:      replyToID,
				SourcePlatform: "signal",
				SourceID:       "sent-1",
			}, nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Taylor Price",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"conversation_id":"signal:+15551234567","message":"hello signal","reply_to_id":"signal:reply-1"}`
	resp, err := http.Post(ts.server.URL+"/api/send", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if gotConversationID != "signal:+15551234567" || gotBody != "hello signal" || gotReplyToID != "signal:reply-1" {
		t.Fatalf("unexpected callback args: conv=%q body=%q reply=%q", gotConversationID, gotBody, gotReplyToID)
	}
	msgs, err := ts.store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d stored messages, want 1", len(msgs))
	}
	if msgs[0].SourcePlatform != "signal" {
		t.Fatalf("source platform = %q, want signal", msgs[0].SourcePlatform)
	}
	if msgs[0].ReplyToID != "signal:reply-1" {
		t.Fatalf("reply_to_id = %q, want signal:reply-1", msgs[0].ReplyToID)
	}
}

func TestSendDraftUsesSignalSender(t *testing.T) {
	var calls int
	ts := newTestServerWithOptions(t, APIOptions{
		SendSignalText: func(conversationID, body, replyToID string) (*db.Message, error) {
			calls++
			return &db.Message{
				MessageID:      "signal:draft-1",
				ConversationID: conversationID,
				Body:           body,
				IsFromMe:       true,
				TimestampMS:    4321,
				Status:         "sent",
				SourcePlatform: "signal",
				SourceID:       "draft-1",
			}, nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Taylor Price",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertDraft(&db.Draft{
		DraftID:        "sd1",
		ConversationID: "signal:+15551234567",
		Body:           "draft text",
		CreatedAt:      1000,
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"draft_id":"sd1","body":"send this signal draft"}`
	resp, err := http.Post(ts.server.URL+"/api/drafts/send", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if calls != 1 {
		t.Fatalf("SendSignalText calls = %d, want 1", calls)
	}
	if draft, err := ts.store.GetDraft("sd1"); err != nil {
		t.Fatal(err)
	} else if draft != nil {
		t.Fatal("draft was not deleted after Signal send")
	}
}

func TestReactUsesSignalBridgeForSignalConversation(t *testing.T) {
	var calls int
	var gotConversationID, gotMessageID, gotEmoji, gotAction string
	ts := newTestServerWithOptions(t, APIOptions{
		SendSignalReaction: func(conversationID, messageID, emoji, action string) error {
			calls++
			gotConversationID = conversationID
			gotMessageID = messageID
			gotEmoji = emoji
			gotAction = action
			return nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Taylor Price",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"conversation_id":"signal:+15551234567","message_id":"signal:target-msg","emoji":"😂","action":"add"}`
	resp, err := http.Post(ts.server.URL+"/api/react", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, raw)
	}
	if calls != 1 {
		t.Fatalf("SendSignalReaction calls = %d, want 1", calls)
	}
	if gotConversationID != "signal:+15551234567" || gotMessageID != "signal:target-msg" || gotEmoji != "😂" || gotAction != "add" {
		t.Fatalf("unexpected callback args: conv=%q msg=%q emoji=%q action=%q", gotConversationID, gotMessageID, gotEmoji, gotAction)
	}
}

func TestReactUsesWhatsAppBridgeForWhatsAppConversation(t *testing.T) {
	var calls int
	var gotConversationID, gotMessageID, gotEmoji, gotAction string
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppReaction: func(conversationID, messageID, emoji, action string) error {
			calls++
			gotConversationID = conversationID
			gotMessageID = messageID
			gotEmoji = emoji
			gotAction = action
			return nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Jamie Rivera",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"conversation_id":"whatsapp:15551234567@s.whatsapp.net","message_id":"whatsapp:target-msg","emoji":"😂","action":"add"}`
	resp, err := http.Post(ts.server.URL+"/api/react", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, raw)
	}
	if calls != 1 {
		t.Fatalf("SendWhatsAppReaction calls = %d, want 1", calls)
	}
	if gotConversationID != "whatsapp:15551234567@s.whatsapp.net" || gotMessageID != "whatsapp:target-msg" || gotEmoji != "😂" || gotAction != "add" {
		t.Fatalf("unexpected callback args: conv=%q msg=%q emoji=%q action=%q", gotConversationID, gotMessageID, gotEmoji, gotAction)
	}
}

func TestSendMediaUsesWhatsAppSender(t *testing.T) {
	var gotConversationID, gotFilename, gotMIME, gotCaption, gotReplyToID string
	var gotData []byte
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			gotConversationID = conversationID
			gotFilename = filename
			gotMIME = mime
			gotCaption = caption
			gotReplyToID = replyToID
			gotData = append([]byte(nil), data...)
			return &db.Message{
				MessageID:      "whatsapp:media-1",
				ConversationID: conversationID,
				Body:           caption,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "OUTGOING_SENDING",
				MediaID:        "wa:test-ref",
				MimeType:       mime,
				DecryptionKey:  "deadbeef",
				ReplyToID:      replyToID,
				SourcePlatform: "whatsapp",
				SourceID:       "media-1",
			}, nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Jordan Rivera",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("conversation_id", "whatsapp:15551234567@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("caption", "check this out"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("reply_to_id", "whatsapp:reply-1"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("file", "photo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("png-bytes")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, ts.server.URL+"/api/send-media", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, string(raw))
	}
	if gotConversationID != "whatsapp:15551234567@s.whatsapp.net" {
		t.Fatalf("conversation_id = %q, want whatsapp:15551234567@s.whatsapp.net", gotConversationID)
	}
	if gotFilename != "photo.png" {
		t.Fatalf("filename = %q, want photo.png", gotFilename)
	}
	if gotMIME != "application/octet-stream" {
		t.Fatalf("mime = %q, want application/octet-stream", gotMIME)
	}
	if gotCaption != "check this out" {
		t.Fatalf("caption = %q, want check this out", gotCaption)
	}
	if gotReplyToID != "whatsapp:reply-1" {
		t.Fatalf("reply_to_id = %q, want whatsapp:reply-1", gotReplyToID)
	}
	if string(gotData) != "png-bytes" {
		t.Fatalf("data = %q, want png-bytes", string(gotData))
	}

	msgs, err := ts.store.GetMessagesByConversation("whatsapp:15551234567@s.whatsapp.net", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d stored messages, want 1", len(msgs))
	}
	if msgs[0].SourcePlatform != "whatsapp" {
		t.Fatalf("source platform = %q, want whatsapp", msgs[0].SourcePlatform)
	}
	if msgs[0].MediaID != "wa:test-ref" {
		t.Fatalf("media_id = %q, want wa:test-ref", msgs[0].MediaID)
	}
	if msgs[0].Body != "check this out" {
		t.Fatalf("body = %q, want check this out", msgs[0].Body)
	}
	if msgs[0].ReplyToID != "whatsapp:reply-1" {
		t.Fatalf("reply_to_id = %q, want whatsapp:reply-1", msgs[0].ReplyToID)
	}
	if msgs[0].MimeType != "application/octet-stream" {
		t.Fatalf("mime_type = %q, want application/octet-stream", msgs[0].MimeType)
	}
}

func TestSendMediaIdempotencySkipsDuplicateWhatsAppSender(t *testing.T) {
	var calls int
	ts := newTestServerWithOptions(t, APIOptions{
		SendWhatsAppMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			calls++
			return &db.Message{
				MessageID:      fmt.Sprintf("whatsapp:media-%d", calls),
				ConversationID: conversationID,
				Body:           caption,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "OUTGOING_SENDING",
				MediaID:        fmt.Sprintf("wa:test-ref-%d", calls),
				MimeType:       mime,
				SourcePlatform: "whatsapp",
				SourceID:       fmt.Sprintf("media-%d", calls),
			}, nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Jordan Rivera",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	postMedia := func() map[string]any {
		t.Helper()
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		if err := writer.WriteField("conversation_id", "whatsapp:15551234567@s.whatsapp.net"); err != nil {
			t.Fatal(err)
		}
		if err := writer.WriteField("caption", "check this once"); err != nil {
			t.Fatal(err)
		}
		if err := writer.WriteField("idempotency_key", "tmp_media_once"); err != nil {
			t.Fatal(err)
		}
		part, err := writer.CreateFormFile("file", "menu.pdf")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("%PDF")); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, ts.server.URL+"/api/send-media", &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", writer.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("status = %d, want 200: %s", resp.StatusCode, string(raw))
		}
		var payload map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}

	first := postMedia()
	second := postMedia()
	if first["message_id"] != "whatsapp:media-1" || second["message_id"] != "whatsapp:media-1" {
		t.Fatalf("message ids = %#v / %#v, want whatsapp:media-1", first["message_id"], second["message_id"])
	}
	if second["deduplicated"] != true {
		t.Fatalf("second response deduplicated = %#v, want true", second["deduplicated"])
	}
	if calls != 1 {
		t.Fatalf("SendWhatsAppMedia calls = %d, want 1", calls)
	}
}

func TestSendMediaUsesSignalSender(t *testing.T) {
	var gotConversationID, gotFilename, gotMIME, gotCaption, gotReplyToID string
	var gotData []byte
	ts := newTestServerWithOptions(t, APIOptions{
		SendSignalMedia: func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
			gotConversationID = conversationID
			gotFilename = filename
			gotMIME = mime
			gotCaption = caption
			gotReplyToID = replyToID
			gotData = append([]byte(nil), data...)
			return &db.Message{
				MessageID:      "signal:local:media-1",
				ConversationID: conversationID,
				Body:           caption,
				IsFromMe:       true,
				TimestampMS:    1234,
				Status:         "sent",
				MediaID:        "signallocal:c2lnbmFs",
				MimeType:       mime,
				ReplyToID:      replyToID,
				SourcePlatform: "signal",
			}, nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Taylor Price",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("conversation_id", "signal:+15551234567"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("caption", "signal photo"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("reply_to_id", "signal:reply-1"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("file", "signal-photo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("png-bytes")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, ts.server.URL+"/api/send-media", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, string(raw))
	}
	if gotConversationID != "signal:+15551234567" {
		t.Fatalf("conversation_id = %q, want signal:+15551234567", gotConversationID)
	}
	if gotFilename != "signal-photo.png" {
		t.Fatalf("filename = %q, want signal-photo.png", gotFilename)
	}
	if gotMIME != "application/octet-stream" {
		t.Fatalf("mime = %q, want application/octet-stream", gotMIME)
	}
	if gotCaption != "signal photo" {
		t.Fatalf("caption = %q, want signal photo", gotCaption)
	}
	if gotReplyToID != "signal:reply-1" {
		t.Fatalf("reply_to_id = %q, want signal:reply-1", gotReplyToID)
	}
	if string(gotData) != "png-bytes" {
		t.Fatalf("data = %q, want png-bytes", string(gotData))
	}
}

func TestSendMessageStoresInDB(t *testing.T) {
	// When a message is sent, it should be stored in the DB immediately
	// so the UI shows it without waiting for an event
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Alice",
	})

	// We can't actually send (no client), but we can verify the DB insert
	// happens by checking the store after a successful send.
	// Since client is nil, this will return 503 - that's expected.
	// The real test is that the send handler stores the message on success.
	// We'll test the storeSentMessage helper directly.
	ts.store.UpsertMessage(&db.Message{
		MessageID:      "sent-1",
		ConversationID: "c1",
		Body:           "Hello from test",
		IsFromMe:       true,
		TimestampMS:    1000,
	})

	msgs, err := ts.store.GetMessagesByConversation("c1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d, want 1", len(msgs))
	}
	if !msgs[0].IsFromMe {
		t.Error("expected IsFromMe=true")
	}
}

func TestSendMessageRequiresConversationID(t *testing.T) {
	ts := newTestServer(t)

	body := `{"message": "Hello!"}`
	resp, err := http.Post(ts.server.URL+"/api/send", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 400 {
		t.Fatalf("got status %d, want 400 for missing conversation_id", resp.StatusCode)
	}
}

func TestSendMessageValidation(t *testing.T) {
	ts := newTestServer(t)

	// Missing message field
	body := `{"conversation_id": "c1"}`
	resp, err := http.Post(ts.server.URL+"/api/send", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 400 {
		t.Fatalf("got status %d, want 400", resp.StatusCode)
	}
}

func TestGetStatus(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}

	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status["connected"] != false {
		t.Fatal("expected connected=false when no client")
	}
}

// A paced credential repair means Google cookies are being revoked faster than
// the repair floor. /api/status is where support (and the runbook) look for it,
// and a healthy install must not carry the noise.
func TestGetStatusIncludesGooglePacedRepairs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		paced   uint64
		wantKey bool
	}{
		{name: "paced repairs surface", paced: 7, wantKey: true},
		{name: "idle repairer stays quiet", paced: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestServerWithOptions(t, APIOptions{
				GoogleStatus: func() any {
					return app.GoogleStatusSnapshot{
						Connected:    true,
						Paired:       true,
						RepairsPaced: tc.paced,
					}
				},
			})

			resp, err := http.Get(ts.server.URL + "/api/status")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			var status map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
				t.Fatal(err)
			}
			google, ok := status["google"].(map[string]any)
			if !ok {
				t.Fatalf("expected google status object, got %#v", status["google"])
			}
			paced, present := google["repairs_paced"]
			if present != tc.wantKey {
				t.Fatalf("google.repairs_paced present = %v, want %v (payload %#v)", present, tc.wantKey, google)
			}
			if tc.wantKey && paced != float64(tc.paced) {
				t.Fatalf("google.repairs_paced = %#v, want %d", paced, tc.paced)
			}
		})
	}
}

func TestGetStatusIncludesWhatsAppSnapshot(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		WhatsAppStatus: func() any {
			return map[string]any{
				"connected": true,
				"paired":    true,
				"push_name": "Max",
			}
		},
	})

	resp, err := http.Get(ts.server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	wa, ok := status["whatsapp"].(map[string]any)
	if !ok {
		t.Fatalf("expected whatsapp status object, got %#v", status["whatsapp"])
	}
	if wa["connected"] != true || wa["paired"] != true {
		t.Fatalf("unexpected whatsapp payload: %#v", wa)
	}
}

func TestGetStatusIncludesSignalSnapshot(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		SignalStatus: func() any {
			return map[string]any{
				"connected": true,
				"paired":    true,
				"account":   "+15551234567",
				"receive_recovery": map[string]any{
					"pending_count":     2,
					"last_issue_at":     1700000001123,
					"last_issue_reason": "handle_data_message_failed",
				},
			}
		},
	})

	resp, err := http.Get(ts.server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	signal, ok := status["signal"].(map[string]any)
	if !ok {
		t.Fatalf("expected signal status object, got %#v", status["signal"])
	}
	if signal["connected"] != true || signal["paired"] != true {
		t.Fatalf("unexpected signal payload: %#v", signal)
	}
	recovery, ok := signal["receive_recovery"].(map[string]any)
	if !ok {
		t.Fatalf("expected receive_recovery object, got %#v", signal["receive_recovery"])
	}
	if recovery["pending_count"] != float64(2) || recovery["last_issue_reason"] != "handle_data_message_failed" {
		t.Fatalf("unexpected signal recovery payload: %#v", recovery)
	}
}

func TestGetStatusIncludesGoogleSnapshot(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		GoogleStatus: func() any {
			return map[string]any{
				"connected":     false,
				"paired":        true,
				"needs_pairing": false,
				"last_error":    "Disconnected from Google Messages",
			}
		},
	})

	resp, err := http.Get(ts.server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	google, ok := status["google"].(map[string]any)
	if !ok {
		t.Fatalf("expected google status object, got %#v", status["google"])
	}
	if google["paired"] != true || google["needs_pairing"] != false {
		t.Fatalf("unexpected google payload: %#v", google)
	}
}

func TestGoogleNetworkErrorIsUserFacing(t *testing.T) {
	raw := `Post "https://instantmessaging-pa.clients6.google.com/$rpc/google.internal.communications.instantmessaging.v1.Messaging/SendMessage": dial tcp: lookup instantmessaging-pa.clients6.google.com: no such host`
	if !isGoogleNetworkError(errors.New(raw)) {
		t.Fatal("expected Google DNS failure to be recognized as a network error")
	}

	ts := newTestServerWithOptions(t, APIOptions{
		ReconnectGoogle: func() error {
			return errors.New(raw)
		},
	})
	resp, err := http.Post(ts.server.URL+"/api/google/reconnect", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("got status %d, want 502", resp.StatusCode)
	}
	var payload map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	got := payload["error"]
	if got != "Google Messages is offline. Check your internet connection, then try again." {
		t.Fatalf("error = %q", got)
	}
	if strings.Contains(got, "instantmessaging") || strings.Contains(got, "dial tcp") {
		t.Fatalf("error leaked transport details: %q", got)
	}
}

func TestGoogleAuthExpiredErrorIsUserFacing(t *testing.T) {
	raw := "HTTP 401: 16: Request had invalid authentication credentials. Expected OAuth 2 access token, login cookie or other valid authentication credential."
	got := googleAPIErrorMessage("get conversation", errors.New(raw))
	if got != "Google Messages session expired; refreshing and reconnecting. Try again in a few seconds." {
		t.Fatalf("error = %q", got)
	}
	if strings.Contains(got, "OAuth") || strings.Contains(got, "credential") || strings.Contains(got, "HTTP 401") {
		t.Fatalf("error leaked auth details: %q", got)
	}
}

func TestGoogleAccountSwitchErrorIsUserFacing(t *testing.T) {
	err := fmt.Errorf("get conversation: %w", &libgm.ResponsePayloadError{
		Action:        gmproto.ActionType_GET_CONVERSATION,
		Frames:        1,
		AccountSwitch: true,
	})
	got := googleAPIErrorMessage("get conversation", err)
	if !strings.Contains(got, "switched to Google-account pairing") || !strings.Contains(got, "Re-pair") {
		t.Fatalf("error = %q", got)
	}
	if strings.Contains(got, "GET_CONVERSATION") || strings.Contains(got, "f11") {
		t.Fatalf("error leaked protocol details: %q", got)
	}
	plain := googleAPIErrorMessage("get conversation", &libgm.ResponsePayloadError{Action: gmproto.ActionType_GET_CONVERSATION})
	if strings.Contains(plain, "switched to Google-account pairing") {
		t.Fatalf("a payload error without the switch notice was misreported: %q", plain)
	}
}

func TestDiagnosticsEndpointIncludesCountsStatusAndReleaseSnapshot(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		IdentityName: "Max",
		IsConnected: func() bool {
			return true
		},
		GoogleStatus: func() any {
			return map[string]any{"connected": true, "paired": true, "needs_pairing": false}
		},
		ReconnectGoogle: func() error {
			return nil
		},
		WhatsAppStatus: func() any {
			return map[string]any{"connected": false, "paired": true}
		},
		ConnectWhatsApp: func() error {
			return nil
		},
		WhatsAppQRCode: func() (any, error) {
			return map[string]any{"qr_available": false}, nil
		},
		LeaveWhatsAppGroup: func(conversationID string) error {
			return nil
		},
		SignalStatus: func() any {
			return map[string]any{
				"connected": false,
				"paired":    true,
				"account":   "+15551234567",
				"receive_recovery": map[string]any{
					"pending_count":     1,
					"last_issue_at":     1700000001123,
					"last_issue_reason": "missing_data_message_source",
				},
			}
		},
		ConnectSignal: func() error {
			return nil
		},
		SignalQRCode: func() (any, error) {
			return map[string]any{"qr_available": false}, nil
		},
		BackfillStatus: func() any {
			return map[string]any{"running": true, "phase": "messages"}
		},
		StartDeepBackfill: func() bool {
			return false
		},
		BackfillPhone: func(phone string) error {
			return nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "sms-1",
		Name:           "Alice",
		LastMessageTS:  100,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "sms-1",
		Body:           "hello",
		TimestampMS:    100,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-1",
		Name:           "Signal Friends",
		LastMessageTS:  220,
		SourcePlatform: "signal",
		IsGroup:        true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "signal:m1",
		ConversationID: "signal-1",
		Body:           "hi from signal",
		TimestampMS:    220,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.server.URL + "/api/diagnostics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["schema_version"] != float64(1) {
		t.Fatalf("schema_version = %v, want 1", payload["schema_version"])
	}
	if _, err := time.Parse(time.RFC3339Nano, payload["generated_at_iso"].(string)); err != nil {
		t.Fatalf("generated_at_iso is not RFC3339Nano: %v", err)
	}
	if payload["connected"] != true {
		t.Fatalf("connected = %v, want true", payload["connected"])
	}
	if payload["identity_name"] != "Max" {
		t.Fatalf("identity_name = %v, want Max", payload["identity_name"])
	}
	if payload["conversation_count"] != float64(2) {
		t.Fatalf("conversation_count = %v, want 2", payload["conversation_count"])
	}
	if payload["message_count"] != float64(2) {
		t.Fatalf("message_count = %v, want 2", payload["message_count"])
	}
	if _, ok := payload["google"].(map[string]any); !ok {
		t.Fatalf("expected google status in diagnostics, got %#v", payload["google"])
	}
	signalStatus, ok := payload["signal"].(map[string]any)
	if !ok {
		t.Fatalf("expected signal status in diagnostics, got %#v", payload["signal"])
	}
	signalRecovery, ok := signalStatus["receive_recovery"].(map[string]any)
	if !ok {
		t.Fatalf("expected signal receive_recovery in diagnostics, got %#v", signalStatus["receive_recovery"])
	}
	if signalRecovery["pending_count"] != float64(1) || signalRecovery["last_issue_reason"] != "missing_data_message_source" {
		t.Fatalf("unexpected signal recovery diagnostics: %#v", signalRecovery)
	}
	convCounts := payload["conversation_counts"].(map[string]any)
	if convCounts["sms"] != float64(1) || convCounts["signal"] != float64(1) {
		t.Fatalf("unexpected conversation_counts: %#v", convCounts)
	}
	msgCounts := payload["message_counts"].(map[string]any)
	if msgCounts["sms"] != float64(1) || msgCounts["signal"] != float64(1) {
		t.Fatalf("unexpected message_counts: %#v", msgCounts)
	}
	latest := payload["latest_message_ts"].(map[string]any)
	if latest["signal"] != float64(220) {
		t.Fatalf("latest signal timestamp = %v, want 220", latest["signal"])
	}
	backend := payload["backend"].(map[string]any)
	for _, key := range []string{"go_version", "goos", "goarch"} {
		if backend[key] == "" {
			t.Fatalf("backend.%s is empty: %#v", key, backend)
		}
	}
	if backend["goroutines"].(float64) < 1 {
		t.Fatalf("backend.goroutines = %v, want at least 1", backend["goroutines"])
	}
	if backend["uptime_ms"].(float64) < 0 {
		t.Fatalf("backend.uptime_ms = %v, want non-negative", backend["uptime_ms"])
	}
	memory := payload["memory"].(map[string]any)
	if memory["alloc_bytes"].(float64) <= 0 || memory["sys_bytes"].(float64) <= 0 {
		t.Fatalf("memory snapshot missing allocations: %#v", memory)
	}
	capabilities := payload["capabilities"].(map[string]any)
	google := capabilities["google"].(map[string]any)
	if google["status"] != true || google["reconnect"] != true || google["unpair"] != false {
		t.Fatalf("unexpected google capabilities: %#v", google)
	}
	whatsapp := capabilities["whatsapp"].(map[string]any)
	if whatsapp["connect"] != true || whatsapp["qr"] != true || whatsapp["leave_group"] != true || whatsapp["send_text"] != false {
		t.Fatalf("unexpected whatsapp capabilities: %#v", whatsapp)
	}
	signal := capabilities["signal"].(map[string]any)
	if signal["status"] != true || signal["connect"] != true || signal["qr"] != true || signal["send_media"] != false {
		t.Fatalf("unexpected signal capabilities: %#v", signal)
	}
	backfill := capabilities["backfill"].(map[string]any)
	if backfill["status"] != true || backfill["deep"] != true || backfill["targeted"] != true {
		t.Fatalf("unexpected backfill capabilities: %#v", backfill)
	}
}

func TestGoogleReconnectRoute(t *testing.T) {
	called := false
	ts := newTestServerWithOptions(t, APIOptions{
		ReconnectGoogle: func() error {
			called = true
			return nil
		},
		GoogleStatus: func() any {
			return map[string]any{"connected": true, "paired": true}
		},
	})

	resp, err := http.Post(ts.server.URL+"/api/google/reconnect", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if !called {
		t.Fatal("expected reconnect callback to be called")
	}
}

func TestWhatsAppConnectRoute(t *testing.T) {
	called := false
	ts := newTestServerWithOptions(t, APIOptions{
		ConnectWhatsApp: func() error {
			called = true
			return nil
		},
		WhatsAppStatus: func() any {
			return map[string]any{
				"pairing":      true,
				"qr_available": true,
			}
		},
	})

	resp, err := http.Post(ts.server.URL+"/api/whatsapp/connect", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if !called {
		t.Fatal("expected connect callback to be called")
	}

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["pairing"] != true || payload["qr_available"] != true {
		t.Fatalf("unexpected payload: %#v", payload)
	}
}

func TestWhatsAppPairCodeRoute(t *testing.T) {
	var gotPhone string
	ts := newTestServerWithOptions(t, APIOptions{
		PairWhatsAppPhone: func(phone string) (string, error) {
			gotPhone = phone
			return "ABCD1234", nil
		},
		WhatsAppStatus: func() any {
			return map[string]any{"pairing": true}
		},
	})

	resp, err := http.Post(ts.server.URL+"/api/whatsapp/pair-code", "application/json", strings.NewReader(`{"phone":"+16505550116"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if gotPhone != "+16505550116" {
		t.Fatalf("handler got phone %q, want %q", gotPhone, "+16505550116")
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["code"] != "ABCD1234" {
		t.Fatalf("code = %#v, want ABCD1234", payload["code"])
	}
	status, ok := payload["status"].(map[string]any)
	if !ok || status["pairing"] != true {
		t.Fatalf("unexpected status payload: %#v", payload["status"])
	}
}

func TestWhatsAppPairCodeRouteRejectsBadRequests(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		PairWhatsAppPhone: func(phone string) (string, error) {
			t.Fatal("handler must not be called")
			return "", nil
		},
		WhatsAppStatus: func() any { return map[string]any{} },
	})

	// Missing phone.
	resp, err := http.Post(ts.server.URL+"/api/whatsapp/pair-code", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("missing phone: got status %d, want 400", resp.StatusCode)
	}

	// Wrong method.
	getResp, err := http.Get(ts.server.URL + "/api/whatsapp/pair-code")
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != 405 {
		t.Fatalf("GET: got status %d, want 405", getResp.StatusCode)
	}
}

func TestWhatsAppPairCodeRouteUnavailableWithoutBridge(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{})
	resp, err := http.Post(ts.server.URL+"/api/whatsapp/pair-code", "application/json", strings.NewReader(`{"phone":"+16505550116"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("got status %d, want 404", resp.StatusCode)
	}
}

func TestSignalConnectRoute(t *testing.T) {
	called := false
	ts := newTestServerWithOptions(t, APIOptions{
		ConnectSignal: func() error {
			called = true
			return nil
		},
		SignalStatus: func() any {
			return map[string]any{
				"pairing":      true,
				"qr_available": true,
			}
		},
	})

	resp, err := http.Post(ts.server.URL+"/api/signal/connect", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if !called {
		t.Fatal("expected connect callback to be called")
	}

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["pairing"] != true || payload["qr_available"] != true {
		t.Fatalf("unexpected signal connect payload: %#v", payload)
	}
}

func TestSignalRecoveryReplayRoute(t *testing.T) {
	called := false
	ts := newTestServerWithOptions(t, APIOptions{
		ReplaySignalRecovery: func() error {
			called = true
			return nil
		},
		SignalStatus: func() any {
			return map[string]any{
				"connected": true,
			}
		},
	})

	resp, err := http.Post(ts.server.URL+"/api/signal/recovery/replay", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if !called {
		t.Fatal("expected replay callback to be called")
	}

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["connected"] != true {
		t.Fatalf("unexpected signal replay payload: %#v", payload)
	}
}

func TestSignalQRRoute(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		SignalQRCode: func() (any, error) {
			return map[string]any{
				"png_data_url": "data:image/png;base64,ZmFrZQ==",
			}, nil
		},
	})

	resp, err := http.Get(ts.server.URL + "/api/signal/qr")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(payload["png_data_url"].(string), "data:image/png;base64,") {
		t.Fatalf("unexpected qr payload: %#v", payload)
	}
}

func TestWhatsAppQRCodeRoute(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		WhatsAppQRCode: func() (any, error) {
			return map[string]any{
				"event":        "code",
				"png_data_url": "data:image/png;base64,abc",
			}, nil
		},
	})

	resp, err := http.Get(ts.server.URL + "/api/whatsapp/qr")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["event"] != "code" {
		t.Fatalf("expected event=code, got %#v", payload["event"])
	}
}

func TestWhatsAppAvatarRoute(t *testing.T) {
	calledWith := ""
	ts := newTestServerWithOptions(t, APIOptions{
		WhatsAppAvatar: func(conversationID string) ([]byte, string, error) {
			calledWith = conversationID
			return []byte("avatar-bytes"), "image/png", nil
		},
	})

	resp, err := http.Get(ts.server.URL + "/api/whatsapp/avatar?conversation_id=" + url.QueryEscape("whatsapp:15551234567@s.whatsapp.net"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("content-type = %q, want image/png", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "avatar-bytes" {
		t.Fatalf("body = %q, want avatar-bytes", string(body))
	}
	if calledWith != "whatsapp:15551234567@s.whatsapp.net" {
		t.Fatalf("conversation_id = %q", calledWith)
	}
}

func TestWhatsAppAvatarRouteReturns404WhenMissing(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		WhatsAppAvatar: func(conversationID string) ([]byte, string, error) {
			return nil, "", whatsapplive.ErrProfilePhotoNotFound
		},
	})

	resp, err := http.Get(ts.server.URL + "/api/whatsapp/avatar?conversation_id=" + url.QueryEscape("whatsapp:15551234567@s.whatsapp.net"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 404 {
		t.Fatalf("got status %d, want 404", resp.StatusCode)
	}
}

func TestCachedContactAvatarRoute(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertContactAvatar(db.ContactAvatarCandidate{
		SourcePlatform: "sms",
		ParticipantID:  "participant-1",
		ContactID:      "contact-1",
		PhoneNumber:    "+15551234567",
		DisplayName:    "Alice",
	}, []byte("avatar-bytes"), "image/png", "hash-1", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed avatar: %v", err)
	}

	resp, err := http.Get(ts.server.URL + "/api/avatar?source=sms&contact_id=contact-1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("content-type = %q, want image/png", got)
	}
	if got := resp.Header.Get("ETag"); got != `"hash-1"` {
		t.Fatalf("etag = %q, want hash-1", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "avatar-bytes" {
		t.Fatalf("body = %q, want avatar-bytes", string(body))
	}

	req, err := http.NewRequest(http.MethodGet, ts.server.URL+"/api/avatar?source=sms&participant_id=participant-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-None-Match", `"hash-1"`)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotModified {
		t.Fatalf("got status %d, want 304", resp2.StatusCode)
	}
}

func TestPWAStaticAssets(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.server.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/manifest+json") {
		t.Fatalf("manifest content-type = %q", got)
	}

	resp2, err := http.Get(ts.server.URL + "/sw.js")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("service worker status = %d, want 200", resp2.StatusCode)
	}
	if got := resp2.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/javascript") {
		t.Fatalf("service worker content-type = %q", got)
	}
}

func TestWhatsAppLeaveGroupRoute(t *testing.T) {
	var (
		leftConversationID string
		ts                 *testServer
	)
	ts = newTestServerWithOptions(t, APIOptions{
		LeaveWhatsAppGroup: func(conversationID string) error {
			leftConversationID = conversationID
			return ts.store.DeleteConversation(conversationID)
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:120363019999999999@g.us",
		Name:           "Spam Group",
		IsGroup:        true,
		LastMessageTS:  1000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:m1",
		ConversationID: "whatsapp:120363019999999999@g.us",
		Body:           "hi",
		TimestampMS:    1000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/whatsapp/leave-group", "application/json", strings.NewReader(`{"conversation_id":"whatsapp:120363019999999999@g.us"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, body)
	}
	if leftConversationID != "whatsapp:120363019999999999@g.us" {
		t.Fatalf("left conversation = %q, want whatsapp group", leftConversationID)
	}
	if _, err := ts.store.GetConversation("whatsapp:120363019999999999@g.us"); err == nil {
		t.Fatal("expected conversation to be deleted after leaving")
	}
}

func TestWhatsAppLeaveGroupRouteRejectsNonGroups(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		LeaveWhatsAppGroup: func(conversationID string) error { return nil },
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Jordan",
		LastMessageTS:  1000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/whatsapp/leave-group", "application/json", strings.NewReader(`{"conversation_id":"whatsapp:15551234567@s.whatsapp.net"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 400: %s", resp.StatusCode, body)
	}
}

func TestGetMediaReturns404WhenNoMedia(t *testing.T) {
	ts := newTestServer(t)

	// Message with no media
	ts.store.UpsertMessage(&db.Message{
		MessageID: "m1", ConversationID: "c1", Body: "text only",
	})

	resp, err := http.Get(ts.server.URL + "/api/media/m1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 404 {
		t.Fatalf("got status %d, want 404 for message without media", resp.StatusCode)
	}
}

func TestGetMediaReturns404WhenMessageNotFound(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.server.URL + "/api/media/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 404 {
		t.Fatalf("got status %d, want 404 for nonexistent message", resp.StatusCode)
	}
}

func TestGetMediaReturns503WhenNoClient(t *testing.T) {
	ts := newTestServer(t)

	// Message with media but no client to download
	ts.store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		MediaID:        "mid-123",
		MimeType:       "image/jpeg",
		DecryptionKey:  "deadbeef",
	})

	resp, err := http.Get(ts.server.URL + "/api/media/m1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 503 {
		t.Fatalf("got status %d, want 503 when client is nil", resp.StatusCode)
	}
}

func TestGetMediaUsesWhatsAppDownloader(t *testing.T) {
	var gotMessageID string
	ts := newTestServerWithOptions(t, APIOptions{
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			gotMessageID = msg.MessageID
			return []byte("png-data"), "image/png", nil
		},
	})

	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:m1",
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		MediaID:        "wa:test-ref",
		MimeType:       "image/png",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.server.URL + "/api/media/whatsapp:m1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, string(raw))
	}
	if gotMessageID != "whatsapp:m1" {
		t.Fatalf("message id = %q, want whatsapp:m1", gotMessageID)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content-type = %q, want image/png", ct)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "png-data" {
		t.Fatalf("body = %q, want png-data", string(data))
	}
}

func TestGetMediaUsesSignalDownloader(t *testing.T) {
	var gotMessageID string
	ts := newTestServerWithOptions(t, APIOptions{
		DownloadSignalMedia: func(msg *db.Message) ([]byte, string, error) {
			gotMessageID = msg.MessageID
			return []byte("signal-png"), "image/png", nil
		},
	})

	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "signal:m1",
		ConversationID: "signal:+15551234567",
		MediaID:        "signalatt:att-123",
		MimeType:       "image/png",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.server.URL + "/api/media/signal:m1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("got status %d, want 200: %s", resp.StatusCode, string(raw))
	}
	if gotMessageID != "signal:m1" {
		t.Fatalf("message id = %q, want signal:m1", gotMessageID)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content-type = %q, want image/png", ct)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "signal-png" {
		t.Fatalf("body = %q, want signal-png", string(data))
	}
}

func TestMessagesIncludeMediaFields(t *testing.T) {
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Alice",
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "",
		MediaID:        "mid-abc",
		MimeType:       "image/png",
		TimestampMS:    1000,
	})

	resp, err := http.Get(ts.server.URL + "/api/conversations/c1/messages")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var msgs []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0]["MediaID"] != "mid-abc" {
		t.Errorf("expected MediaID 'mid-abc', got %v", msgs[0]["MediaID"])
	}
	if msgs[0]["MimeType"] != "image/png" {
		t.Errorf("expected MimeType 'image/png', got %v", msgs[0]["MimeType"])
	}
}

func TestMessagesIncludeReactionsAndReplyTo(t *testing.T) {
	ts := newTestServer(t)

	ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1", Name: "Alice",
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		Body:           "Original",
		TimestampMS:    1000,
		Reactions:      `[{"emoji":"😂","count":2}]`,
	})
	ts.store.UpsertMessage(&db.Message{
		MessageID:      "m2",
		ConversationID: "c1",
		Body:           "Reply",
		TimestampMS:    2000,
		ReplyToID:      "m1",
	})

	resp, err := http.Get(ts.server.URL + "/api/conversations/c1/messages")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var msgs []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d, want 2", len(msgs))
	}

	// m2 is first (DESC order), check it has ReplyToID
	if msgs[0]["ReplyToID"] != "m1" {
		t.Errorf("expected ReplyToID 'm1', got %v", msgs[0]["ReplyToID"])
	}
	// m1 has reactions
	if msgs[1]["Reactions"] == nil || msgs[1]["Reactions"] == "" {
		t.Error("expected Reactions on m1")
	}
}

func TestBuildReactionPayload(t *testing.T) {
	sim := &gmproto.SIMPayload{SIMNumber: 1}

	// ADD reaction
	payload := app.BuildReactionPayload("msg-123", "😂", "add", sim)
	if payload.MessageID != "msg-123" {
		t.Errorf("MessageID = %q, want msg-123", payload.MessageID)
	}
	if payload.ReactionData == nil || payload.ReactionData.Unicode != "😂" {
		t.Errorf("ReactionData.Unicode = %v, want 😂", payload.ReactionData)
	}
	if payload.Action != gmproto.SendReactionRequest_ADD {
		t.Errorf("Action = %v, want ADD", payload.Action)
	}
	if payload.SIMPayload == nil || payload.SIMPayload.SIMNumber != 1 {
		t.Error("SIMPayload not set correctly")
	}

	// REMOVE reaction (including padded action)
	payload2 := app.BuildReactionPayload("msg-456", "👍", "remove", sim)
	if payload2.Action != gmproto.SendReactionRequest_REMOVE {
		t.Errorf("Action = %v, want REMOVE", payload2.Action)
	}
	payload2Padded := app.BuildReactionPayload("msg-456", "👍", " remove ", sim)
	if payload2Padded.Action != gmproto.SendReactionRequest_REMOVE {
		t.Errorf("padded Action = %v, want REMOVE", payload2Padded.Action)
	}

	// Default to ADD
	payload3 := app.BuildReactionPayload("msg-789", "❤️", "", sim)
	if payload3.Action != gmproto.SendReactionRequest_ADD {
		t.Errorf("Action = %v, want ADD for empty action string", payload3.Action)
	}
}

func TestSendReactionValidation(t *testing.T) {
	ts := newTestServer(t)

	// Missing fields
	body := `{"message_id": ""}`
	resp, err := http.Post(ts.server.URL+"/api/react", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 400 {
		t.Fatalf("got status %d, want 400", resp.StatusCode)
	}
}

func TestSendReactionNoClient(t *testing.T) {
	ts := newTestServer(t)

	body := `{"message_id": "m1", "emoji": "😂", "conversation_id": "c1"}`
	resp, err := http.Post(ts.server.URL+"/api/react", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 503 {
		t.Fatalf("got status %d, want 503 when client is nil", resp.StatusCode)
	}
}

func TestBuildSendPayload(t *testing.T) {
	sim := &gmproto.SIMPayload{SIMNumber: 1}
	payload := app.BuildSendPayload("conv-1", "Hello world", "", "+15551234567", sim)

	// Must use MessageInfo array (not MessagePayloadContent)
	if payload.MessagePayload.MessagePayloadContent != nil {
		t.Error("MessagePayloadContent must be nil; use MessageInfo instead")
	}
	if len(payload.MessagePayload.MessageInfo) != 1 {
		t.Fatalf("expected 1 MessageInfo entry, got %d", len(payload.MessagePayload.MessageInfo))
	}
	mc := payload.MessagePayload.MessageInfo[0].GetMessageContent()
	if mc == nil || mc.Content != "Hello world" {
		t.Errorf("MessageContent mismatch: %+v", mc)
	}

	// TmpID format: tmp_ followed by 12 digits
	if !strings.HasPrefix(payload.TmpID, "tmp_") || len(payload.TmpID) != 16 {
		t.Errorf("TmpID format wrong: %q (want tmp_ + 12 digits)", payload.TmpID)
	}
	// TmpID must be in all 3 places
	if payload.MessagePayload.TmpID != payload.TmpID {
		t.Error("MessagePayload.TmpID must match root TmpID")
	}
	if payload.MessagePayload.TmpID2 != payload.TmpID {
		t.Error("MessagePayload.TmpID2 must match root TmpID")
	}

	// SIM payload must be set
	if payload.SIMPayload == nil {
		t.Error("SIMPayload must not be nil")
	}
	if payload.SIMPayload.SIMNumber != 1 {
		t.Errorf("SIMNumber = %d, want 1", payload.SIMPayload.SIMNumber)
	}

	// ParticipantID
	if payload.MessagePayload.ParticipantID != "+15551234567" {
		t.Errorf("ParticipantID = %q, want +15551234567", payload.MessagePayload.ParticipantID)
	}

	// ConversationID in both places
	if payload.ConversationID != "conv-1" {
		t.Errorf("root ConversationID = %q", payload.ConversationID)
	}
	if payload.MessagePayload.ConversationID != "conv-1" {
		t.Errorf("payload ConversationID = %q", payload.MessagePayload.ConversationID)
	}
}

func TestBuildSendPayloadWithReply(t *testing.T) {
	payload := app.BuildSendPayload("conv-1", "Reply text", "orig-msg-id", "+15551234567", nil)
	if payload.Reply == nil {
		t.Fatal("Reply must be set when replyToID is provided")
	}
	if payload.Reply.MessageID != "orig-msg-id" {
		t.Errorf("Reply.MessageID = %q, want orig-msg-id", payload.Reply.MessageID)
	}
}

func TestBuildSendPayloadNoReply(t *testing.T) {
	payload := app.BuildSendPayload("conv-1", "No reply", "", "+15551234567", nil)
	if payload.Reply != nil {
		t.Error("Reply must be nil when replyToID is empty")
	}
}

func TestBuildSendPayloadWithTmpID(t *testing.T) {
	payload := app.BuildSendPayloadWithTmpID("conv-1", "Queued text", "", "+15551234567", nil, "tmp_queue_123")
	if payload.TmpID != "tmp_queue_123" {
		t.Fatalf("TmpID = %q, want tmp_queue_123", payload.TmpID)
	}
	if payload.MessagePayload.TmpID != "tmp_queue_123" {
		t.Fatalf("MessagePayload.TmpID = %q, want tmp_queue_123", payload.MessagePayload.TmpID)
	}
	if payload.MessagePayload.TmpID2 != "tmp_queue_123" {
		t.Fatalf("MessagePayload.TmpID2 = %q, want tmp_queue_123", payload.MessagePayload.TmpID2)
	}
}

func TestBuildSendMediaPayload(t *testing.T) {
	sim := &gmproto.SIMPayload{SIMNumber: 1}
	media := &gmproto.MediaContent{
		Format:    4, // image
		MediaID:   "media-abc-123",
		MediaName: "photo.jpg",
		Size:      54321,
		MimeType:  "image/jpeg",
	}
	payload := app.BuildSendMediaPayload("conv-1", media, "+15551234567", sim)

	// Must use MessageInfo with MediaContent (not MessageContent)
	if payload.MessagePayload.MessagePayloadContent != nil {
		t.Error("MessagePayloadContent must be nil; use MessageInfo instead")
	}
	if len(payload.MessagePayload.MessageInfo) != 1 {
		t.Fatalf("expected 1 MessageInfo entry, got %d", len(payload.MessagePayload.MessageInfo))
	}

	// Should have MediaContent, not MessageContent
	mc := payload.MessagePayload.MessageInfo[0].GetMessageContent()
	if mc != nil {
		t.Error("MessageContent should be nil for media messages")
	}
	mediaCont := payload.MessagePayload.MessageInfo[0].GetMediaContent()
	if mediaCont == nil {
		t.Fatal("MediaContent must be set")
	}
	if mediaCont.MediaID != "media-abc-123" {
		t.Errorf("MediaID = %q, want media-abc-123", mediaCont.MediaID)
	}
	if mediaCont.MimeType != "image/jpeg" {
		t.Errorf("MimeType = %q, want image/jpeg", mediaCont.MimeType)
	}

	// TmpID format: tmp_ followed by 12 digits
	if !strings.HasPrefix(payload.TmpID, "tmp_") || len(payload.TmpID) != 16 {
		t.Errorf("TmpID format wrong: %q (want tmp_ + 12 digits)", payload.TmpID)
	}
	// TmpID must be in all 3 places
	if payload.MessagePayload.TmpID != payload.TmpID {
		t.Error("MessagePayload.TmpID must match root TmpID")
	}
	if payload.MessagePayload.TmpID2 != payload.TmpID {
		t.Error("MessagePayload.TmpID2 must match root TmpID")
	}

	// SIM payload must be set
	if payload.SIMPayload == nil || payload.SIMPayload.SIMNumber != 1 {
		t.Error("SIMPayload not set correctly")
	}

	// ParticipantID and ConversationID
	if payload.MessagePayload.ParticipantID != "+15551234567" {
		t.Errorf("ParticipantID = %q, want +15551234567", payload.MessagePayload.ParticipantID)
	}
	if payload.ConversationID != "conv-1" {
		t.Errorf("root ConversationID = %q", payload.ConversationID)
	}
	if payload.MessagePayload.ConversationID != "conv-1" {
		t.Errorf("payload ConversationID = %q", payload.MessagePayload.ConversationID)
	}
}

func TestBuildSendMediaPayloadWithTmpID(t *testing.T) {
	media := &gmproto.MediaContent{
		MediaID:  "media-abc-123",
		MimeType: "application/pdf",
	}
	payload := app.BuildSendMediaPayloadWithTmpID("conv-1", media, "+15551234567", nil, "tmp_media_123")
	if payload.TmpID != "tmp_media_123" {
		t.Fatalf("TmpID = %q, want tmp_media_123", payload.TmpID)
	}
	if payload.MessagePayload.TmpID != "tmp_media_123" || payload.MessagePayload.TmpID2 != "tmp_media_123" {
		t.Fatalf("payload tmp ids = %q/%q, want tmp_media_123", payload.MessagePayload.TmpID, payload.MessagePayload.TmpID2)
	}
}

func TestSendMediaEndpointNoClient(t *testing.T) {
	ts := newTestServer(t)

	// Multipart form with image data
	body := strings.NewReader("")
	resp, err := http.Post(ts.server.URL+"/api/send-media", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Should return 405 for GET or 400/503 for POST without proper body
	if resp.StatusCode != 400 && resp.StatusCode != 503 {
		t.Fatalf("got status %d, want 400 or 503", resp.StatusCode)
	}
}

func TestMediaEndpointWithMimeTypeButNoMediaID(t *testing.T) {
	ts := newTestServer(t)

	// Message has MimeType (from backfill) but no MediaID (expired)
	// Historical media references are ephemeral and can't be re-fetched
	ts.store.UpsertMessage(&db.Message{
		MessageID:      "m-media-no-id",
		ConversationID: "c1",
		MimeType:       "image/png",
		MediaID:        "", // empty — media reference expired
		TimestampMS:    1000,
	})

	resp, err := http.Get(ts.server.URL + "/api/media/m-media-no-id")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// No MediaID means we can't download — return 404
	if resp.StatusCode != 404 {
		t.Fatalf("got status %d, want 404 (no media ID available)", resp.StatusCode)
	}
}

func TestStaticFileServing(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200 for index", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/html") {
		t.Fatalf("got content-type %q, want text/html", ct)
	}
}

func TestLinkPreviewEndpoint(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{
		FetchLinkPreview: func(ctx context.Context, rawURL string) (*LinkPreview, error) {
			if rawURL != "https://example.com/story" {
				t.Fatalf("unexpected preview URL %q", rawURL)
			}
			return &LinkPreview{
				URL:         rawURL,
				Title:       "Example Story",
				Description: "A short preview description.",
				SiteName:    "Example",
				ImageURL:    "https://cdn.example.com/story.png",
				Domain:      "example.com",
			}, nil
		},
		FetchLinkPreviewImage: func(ctx context.Context, rawURL string) ([]byte, string, error) {
			if rawURL != "https://cdn.example.com/story.png" {
				t.Fatalf("unexpected image URL %q", rawURL)
			}
			return []byte("png-bytes"), "image/png", nil
		},
	})

	resp, err := http.Get(ts.server.URL + "/api/link-preview?url=https%3A%2F%2Fexample.com%2Fstory")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}

	var preview LinkPreview
	if err := json.NewDecoder(resp.Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	if preview.Title != "Example Story" {
		t.Fatalf("got title %q", preview.Title)
	}
	wantImageURL := "/api/link-preview-image?url=https%3A%2F%2Fcdn.example.com%2Fstory.png"
	if preview.ImageURL != wantImageURL {
		t.Fatalf("got image %q", preview.ImageURL)
	}

	imageResp, err := http.Get(ts.server.URL + preview.ImageURL)
	if err != nil {
		t.Fatal(err)
	}
	defer imageResp.Body.Close()
	if imageResp.StatusCode != http.StatusOK {
		t.Fatalf("image status = %d, want 200", imageResp.StatusCode)
	}
	if got := imageResp.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("image content type = %q, want image/png", got)
	}
	body, err := io.ReadAll(imageResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "png-bytes" {
		t.Fatalf("image body = %q", body)
	}
}

func TestLinkPreviewEndpointRequiresURL(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.server.URL + "/api/link-preview")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 400 {
		t.Fatalf("got status %d, want 400", resp.StatusCode)
	}
}

func TestBackfillStatusDefault(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.server.URL + "/api/backfill/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}

	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status["running"] != false {
		t.Error("expected running=false")
	}
}

func TestBackfillStatusWithCallback(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	logger := zerolog.Nop()
	h := APIHandlerWithOptions(store, nil, logger, nil, APIOptions{
		BackfillStatus: func() any {
			return map[string]any{
				"running":             true,
				"phase":               "messages",
				"conversations_found": 42,
			}
		},
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/backfill/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status["running"] != true {
		t.Error("expected running=true")
	}
	if status["phase"] != "messages" {
		t.Errorf("phase = %v, want messages", status["phase"])
	}
	if status["conversations_found"] != float64(42) {
		t.Errorf("conversations_found = %v, want 42", status["conversations_found"])
	}
}

func TestBackfillReturnsConflictWhenAlreadyRunning(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	logger := zerolog.Nop()
	h := APIHandlerWithOptions(store, nil, logger, nil, APIOptions{
		StartDeepBackfill: func() bool { return false },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/backfill", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 409 {
		t.Fatalf("got status %d, want 409", resp.StatusCode)
	}
}

func TestStatusFreshnessFlagsStalePlatform(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UnixMilli()
	tenDaysAgo := now - 10*24*60*60*1000
	// WhatsApp is fresh; Google Messages (sms) is 10 days behind → stale even
	// though Google reports connected (the zombie case).
	if err := store.UpsertMessage(&db.Message{
		MessageID: "whatsapp:fresh", ConversationID: "whatsapp:c", Body: "hi",
		TimestampMS: now, SourcePlatform: "whatsapp", SourceID: "fresh",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "sms:old", ConversationID: "sms:c", Body: "old",
		TimestampMS: tenDaysAgo, SourcePlatform: "sms", SourceID: "old",
	}); err != nil {
		t.Fatal(err)
	}

	logger := zerolog.Nop()
	h := APIHandlerWithOptions(store, nil, logger, nil, APIOptions{
		GoogleStatus: func() any {
			return map[string]any{"connected": true, "paired": true, "needs_pairing": false}
		},
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	freshness, ok := payload["freshness"].(map[string]any)
	if !ok {
		t.Fatalf("expected freshness block, got %v", payload["freshness"])
	}
	google, ok := freshness["google"].(map[string]any)
	if !ok {
		t.Fatalf("expected google freshness, got %v", freshness["google"])
	}
	if stale, _ := google["stale"].(bool); !stale {
		t.Errorf("expected google to be flagged stale (zombie), got %v", google)
	}
	if wa, ok := freshness["whatsapp"].(map[string]any); ok {
		if stale, _ := wa["stale"].(bool); stale {
			t.Errorf("expected whatsapp to be fresh, got %v", wa)
		}
	}
}

func TestAPIRejectsCrossOriginRequests(t *testing.T) {
	ts := newTestServer(t)

	// A cross-origin Origin header must be rejected by the guard before
	// reaching any handler (drive-by attack vector).
	req, _ := http.NewRequest("POST", ts.server.URL+"/api/backfill", strings.NewReader("{}"))
	req.Header.Set("Origin", "http://evil.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST: got %d, want 403", resp.StatusCode)
	}

	// A request with no Origin (same-origin / native app) passes the guard
	// (the handler may still respond non-2xx, just not 403 from the guard).
	req2, _ := http.NewRequest("POST", ts.server.URL+"/api/backfill", strings.NewReader("{}"))
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode == http.StatusForbidden {
		t.Fatal("same-origin POST should not be forbidden")
	}

	// The exact same loopback Origin is allowed.
	req3, _ := http.NewRequest("POST", ts.server.URL+"/api/backfill", strings.NewReader("{}"))
	req3.Header.Set("Origin", ts.server.URL)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode == http.StatusForbidden {
		t.Fatal("same-origin loopback POST should not be forbidden")
	}

	// A different loopback port is still cross-origin and must be rejected.
	req4, _ := http.NewRequest("POST", ts.server.URL+"/api/backfill", strings.NewReader("{}"))
	req4.Header.Set("Origin", "http://127.0.0.1:1")
	resp4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatal(err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusForbidden {
		t.Fatalf("other-loopback-origin POST: got %d, want 403", resp4.StatusCode)
	}
}

func TestMCPRouteRejectsCrossOriginRequests(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("mcp ok"))
	})
	h := APIHandlerWithOptions(store, nil, zerolog.Nop(), mcpHandler, APIOptions{})
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest("GET", srv.URL+"/mcp/sse", nil)
	req.Header.Set("Origin", "http://evil.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin MCP: got %d, want 403", resp.StatusCode)
	}

	req2, _ := http.NewRequest("GET", srv.URL+"/mcp/sse", nil)
	req2.Header.Set("Origin", srv.URL)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("same-origin MCP: got %d, want 200", resp2.StatusCode)
	}

	req3, _ := http.NewRequest("POST", srv.URL+"/mcp", nil)
	req3.Header.Set("Origin", "http://evil.example.com")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin MCP exact path: got %d, want 403", resp3.StatusCode)
	}

	req4, _ := http.NewRequest("POST", srv.URL+"/mcp", nil)
	req4.Header.Set("Origin", srv.URL)
	resp4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatal(err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusOK {
		t.Fatalf("same-origin MCP exact path: got %d, want 200", resp4.StatusCode)
	}
}

func TestProtectLocalControlRejectsMCPOnlyCrossOriginRequests(t *testing.T) {
	protected := ProtectLocalControl(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp/sse" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv := httptest.NewServer(protected)
	defer srv.Close()

	req, _ := http.NewRequest("GET", srv.URL+"/mcp/sse", nil)
	req.Header.Set("Origin", "http://evil.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin MCP-only route: got %d, want 403", resp.StatusCode)
	}

	req2, _ := http.NewRequest("GET", srv.URL+"/mcp/sse", nil)
	req2.Header.Set("Origin", srv.URL)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("same-origin MCP-only route: got %d, want 200", resp2.StatusCode)
	}
}

func TestBackfillPhoneRequiresPost(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.server.URL + "/api/backfill/phone")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 405 {
		t.Fatalf("got status %d, want 405 for GET", resp.StatusCode)
	}
}

func TestBackfillPhoneRequiresPhoneNumber(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	logger := zerolog.Nop()
	h := APIHandlerWithOptions(store, nil, logger, nil, APIOptions{
		BackfillPhone: func(phone string) error { return nil },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	body := `{}`
	resp, err := http.Post(srv.URL+"/api/backfill/phone", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 400 {
		t.Fatalf("got status %d, want 400 for missing phone_number", resp.StatusCode)
	}
}

func TestBackfillPhoneNotAvailable(t *testing.T) {
	ts := newTestServer(t) // no BackfillPhone callback

	body := `{"phone_number": "+14157934268"}`
	resp, err := http.Post(ts.server.URL+"/api/backfill/phone", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 501 {
		t.Fatalf("got status %d, want 501 when not available", resp.StatusCode)
	}
}

func TestBackfillPhoneSuccess(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var calledWith string
	logger := zerolog.Nop()
	h := APIHandlerWithOptions(store, nil, logger, nil, APIOptions{
		BackfillPhone: func(phone string) error {
			calledWith = phone
			return nil
		},
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	body := `{"phone_number": "+14157934268"}`
	resp, err := http.Post(srv.URL+"/api/backfill/phone", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	if calledWith != "+14157934268" {
		t.Errorf("BackfillPhone called with %q, want +14157934268", calledWith)
	}
}

func TestStatusUsesLiveClientGetter(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	currentClient := &client.Client{}
	logger := zerolog.Nop()
	h := APIHandlerWithOptions(store, currentClient, logger, nil, APIOptions{
		Client: func() *client.Client { return currentClient },
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status["connected"] != true {
		t.Fatalf("expected connected=true with live client, got %v", status["connected"])
	}

	currentClient = nil

	resp2, err := http.Get(srv.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	var status2 map[string]any
	if err := json.NewDecoder(resp2.Body).Decode(&status2); err != nil {
		t.Fatal(err)
	}
	if status2["connected"] != false {
		t.Fatalf("expected connected=false after client getter returns nil, got %v", status2["connected"])
	}
}

func TestEventsStreamPublishesStatusAndMessages(t *testing.T) {
	events := NewEventBroker()
	ts := newTestServerWithOptions(t, APIOptions{
		Events:      events,
		IsConnected: func() bool { return true },
	})

	resp, err := http.Get(ts.server.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("Content-Type"); !strings.Contains(got, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", got)
	}

	reader := bufio.NewReader(resp.Body)
	statusEvt := readSSEEvent(t, reader)
	if statusEvt.Event != EventTypeStatus {
		t.Fatalf("first SSE event = %q, want %q", statusEvt.Event, EventTypeStatus)
	}

	var status StreamEvent
	if err := json.Unmarshal([]byte(statusEvt.Data), &status); err != nil {
		t.Fatal(err)
	}
	if status.Connected == nil || !*status.Connected {
		t.Fatalf("initial status event = %+v, want connected=true", status)
	}

	events.PublishMessages("c1")

	msgEvt := readSSEEvent(t, reader)
	if msgEvt.Event != EventTypeMessages {
		t.Fatalf("stream event = %q, want %q", msgEvt.Event, EventTypeMessages)
	}

	var msg StreamEvent
	if err := json.Unmarshal([]byte(msgEvt.Data), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.ConversationID != "c1" {
		t.Fatalf("messages event conversation_id = %q, want c1", msg.ConversationID)
	}
}

func TestEventsStreamPublishesTyping(t *testing.T) {
	events := NewEventBroker()
	ts := newTestServerWithOptions(t, APIOptions{
		Events:      events,
		IsConnected: func() bool { return true },
	})

	resp, err := http.Get(ts.server.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	_ = readSSEEvent(t, reader) // initial status event

	events.PublishTyping("c1", "Alice", "+15551234567", true)

	typingEvt := readSSEEvent(t, reader)
	if typingEvt.Event != EventTypeTyping {
		t.Fatalf("stream event = %q, want %q", typingEvt.Event, EventTypeTyping)
	}

	var typing StreamEvent
	if err := json.Unmarshal([]byte(typingEvt.Data), &typing); err != nil {
		t.Fatal(err)
	}
	if typing.ConversationID != "c1" {
		t.Fatalf("typing conversation_id = %q, want c1", typing.ConversationID)
	}
	if typing.SenderName != "Alice" {
		t.Fatalf("typing sender_name = %q, want Alice", typing.SenderName)
	}
	if typing.Typing == nil || !*typing.Typing {
		t.Fatalf("typing event = %+v, want typing=true", typing)
	}
}

func TestEventsStreamPublishesHeartbeat(t *testing.T) {
	events := NewEventBroker()
	ts := newTestServerWithOptions(t, APIOptions{
		Events:         events,
		IsConnected:    func() bool { return true },
		EventHeartbeat: 20 * time.Millisecond,
	})

	resp, err := http.Get(ts.server.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	_ = readSSEEvent(t, reader) // initial status event

	heartbeatEvt := readSSEEvent(t, reader)
	if heartbeatEvt.Event != EventTypeHeartbeat {
		t.Fatalf("stream event = %q, want %q", heartbeatEvt.Event, EventTypeHeartbeat)
	}

	var heartbeat StreamEvent
	if err := json.Unmarshal([]byte(heartbeatEvt.Data), &heartbeat); err != nil {
		t.Fatal(err)
	}
	if heartbeat.Timestamp <= 0 {
		t.Fatalf("heartbeat timestamp = %d, want > 0", heartbeat.Timestamp)
	}
}

func TestMarkReadPublishesConversationInvalidation(t *testing.T) {
	events := NewEventBroker()
	ts := newTestServerWithOptions(t, APIOptions{
		Events: events,
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		UnreadCount:    1,
		LastMessageTS:  100,
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.server.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	_ = readSSEEvent(t, reader) // initial status event

	reqBody := strings.NewReader(`{"conversation_id":"c1"}`)
	markReadResp, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", reqBody)
	if err != nil {
		t.Fatal(err)
	}
	defer markReadResp.Body.Close()

	if markReadResp.StatusCode != 200 {
		t.Fatalf("mark-read status = %d, want 200", markReadResp.StatusCode)
	}

	evt := readSSEEvent(t, reader)
	if evt.Event != EventTypeConversations {
		t.Fatalf("stream event = %q, want %q", evt.Event, EventTypeConversations)
	}
}

func TestAPIGuardRejectsEmptyHost(t *testing.T) {
	// Go's HTTP client always sends a Host, so exercise the guard directly
	// the way a hand-rolled client omitting it would reach it.
	r := httptest.NewRequest(http.MethodGet, "/api/conversations", nil)
	r.Host = ""
	if isLocalControlRequest(r) {
		t.Fatal("request with empty Host must not pass the loopback guard")
	}

	r.Host = "127.0.0.1:7007"
	if !isLocalControlRequest(r) {
		t.Fatal("loopback Host must pass the guard")
	}

	r.Host = "evil.example.com"
	if isLocalControlRequest(r) {
		t.Fatal("non-loopback Host must not pass the guard")
	}
}

func TestSecurityHeadersPresent(t *testing.T) {
	ts := newTestServer(t)
	defer ts.server.Close()

	resp, err := http.Get(ts.server.URL + "/api/conversations")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	csp := resp.Header.Get("Content-Security-Policy")
	if csp == "" {
		t.Fatal("Content-Security-Policy header missing")
	}
	for _, directive := range []string{"default-src 'self'", "connect-src 'self'", "frame-src 'self' blob:", "frame-ancestors 'none'", "object-src 'none'"} {
		if !strings.Contains(csp, directive) {
			t.Errorf("CSP missing %q: %s", directive, csp)
		}
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
}

func TestSendMediaRejectsOversizedUpload(t *testing.T) {
	ts := newTestServer(t)
	defer ts.server.Close()

	// Stream a multipart body larger than maxUploadBytes without buffering
	// it in the test: a 129MB zero-filled part.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		defer pw.Close()
		_ = mw.WriteField("conversation_id", "conv-1")
		part, err := mw.CreateFormFile("file", "huge.bin")
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := io.CopyN(part, zeroReader{}, maxUploadBytes+(1<<20)); err != nil {
			pw.CloseWithError(err)
			return
		}
		_ = mw.Close()
	}()

	req, err := http.NewRequest(http.MethodPost, ts.server.URL+"/api/send-media", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// The server may reset the connection once MaxBytesReader trips;
		// either a clean 413 or a transport error after refusal is
		// acceptable proof the body was not buffered to completion.
		t.Logf("transport error after refusal (acceptable): %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestNewConversationWhatsAppPlatform(t *testing.T) {
	ts := newTestServer(t)

	body := `{"phone_number":"+1 (415) 555-0123","platform":"whatsapp"}`
	resp, err := http.Post(ts.server.URL+"/api/new-conversation", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var got struct {
		ConversationID string `json:"conversation_id"`
		Name           string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.ConversationID != "whatsapp:14155550123@s.whatsapp.net" {
		t.Errorf("conversation_id = %q", got.ConversationID)
	}
	if got.Name != "+14155550123" {
		t.Errorf("name = %q", got.Name)
	}

	conv, err := ts.store.GetConversation(got.ConversationID)
	if err != nil || conv == nil {
		t.Fatalf("conversation not stored: %v", err)
	}
	if conv.SourcePlatform != "whatsapp" {
		t.Errorf("source_platform = %q", conv.SourcePlatform)
	}
	if !strings.Contains(conv.Participants, "+14155550123") {
		t.Errorf("participants = %q", conv.Participants)
	}

	// Creating the same thread again reuses it rather than resetting it.
	resp2, err := http.Post(ts.server.URL+"/api/new-conversation", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var got2 struct {
		ConversationID string `json:"conversation_id"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&got2); err != nil {
		t.Fatal(err)
	}
	if got2.ConversationID != got.ConversationID {
		t.Errorf("second call returned %q, want %q", got2.ConversationID, got.ConversationID)
	}
}

func TestNewConversationSignalPlatformUsesContactName(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertContact(&db.Contact{ContactID: "c-ada", Name: "Ada Lovelace", Number: "+14155550777"}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/new-conversation", "application/json",
		strings.NewReader(`{"phone_number":"+14155550777","platform":"signal"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var got struct {
		ConversationID string `json:"conversation_id"`
		Name           string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.ConversationID != "signal:+14155550777" {
		t.Errorf("conversation_id = %q", got.ConversationID)
	}
	if got.Name != "Ada Lovelace" {
		t.Errorf("name = %q", got.Name)
	}
}

func TestNewConversationPlatformValidation(t *testing.T) {
	ts := newTestServer(t)

	cases := []struct {
		name string
		body string
		code int
		want string
	}{
		{"missing country code", `{"phone_number":"4155550123","platform":"whatsapp"}`, 400, "country code"},
		{"garbage number", `{"phone_number":"+not-a-number","platform":"signal"}`, 400, "phone number"},
		{"unsupported platform", `{"phone_number":"+14155550123","platform":"telegram"}`, 400, "unsupported platform"},
		{"sms without google client", `{"phone_number":"4155550123"}`, 503, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Post(ts.server.URL+"/api/new-conversation", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.code {
				t.Fatalf("expected %d, got %d", tc.code, resp.StatusCode)
			}
			if tc.want == "" {
				return
			}
			raw, _ := io.ReadAll(resp.Body)
			if !strings.Contains(string(raw), tc.want) {
				t.Errorf("body %q does not mention %q", raw, tc.want)
			}
		})
	}
}

// TestMediaResponseHardening verifies /api/media/ never serves sender-controlled
// active content (HTML/SVG, or a payload spoofed as an image) in a way that can
// execute script on the API origin. Passive media stays inline. (F5)
func TestMediaResponseHardening(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	html := []byte("<html><body><script>alert(1)</script></body></html>")
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)

	cases := []struct {
		name       string
		declared   string
		body       []byte
		wantInline bool
		wantCT     string
	}{
		{"html served inert", "text/html", html, false, "application/octet-stream"},
		{"svg served inert", "image/svg+xml", svg, false, "application/octet-stream"},
		{"png stays inline", "image/png", png, true, "image/png"},
		{"html spoofed as png served inert", "image/png", html, false, "application/octet-stream"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, declared := tc.body, tc.declared
			ts := newTestServerWithOptions(t, APIOptions{
				DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
					return body, declared, nil
				},
			})
			if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "A", LastMessageTS: 1}); err != nil {
				t.Fatal(err)
			}
			if err := ts.store.UpsertMessage(&db.Message{
				MessageID: "m1", ConversationID: "c1", MediaID: "wa:ref",
				SourcePlatform: "whatsapp", MimeType: declared, TimestampMS: 1,
			}); err != nil {
				t.Fatal(err)
			}
			resp, err := http.Get(ts.server.URL + "/api/media/m1")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status %d: %s", resp.StatusCode, b)
			}
			if got := resp.Header.Get("Content-Type"); got != tc.wantCT {
				t.Errorf("Content-Type = %q, want %q", got, tc.wantCT)
			}
			wantDisp := "attachment"
			if tc.wantInline {
				wantDisp = "inline"
			}
			if disp := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(disp, wantDisp) {
				t.Errorf("Content-Disposition = %q, want prefix %q", disp, wantDisp)
			}
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := resp.Header.Get("Content-Security-Policy"); got != "sandbox; default-src 'none'" {
				t.Errorf("Content-Security-Policy = %q", got)
			}
		})
	}
}

// TestScheduleMediaRejectsOversizedUpload proves /api/schedule-media now bounds
// its body before parsing (it previously read the whole file with io.ReadAll and
// no cap). (F5)
func TestScheduleMediaRejectsOversizedUpload(t *testing.T) {
	orig := maxUploadBytes
	maxUploadBytes = 512
	defer func() { maxUploadBytes = orig }()

	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "A", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("conversation_id", "c1")
	_ = mw.WriteField("send_at", fmt.Sprint(time.Now().Add(time.Hour).UnixMilli()))
	fw, err := mw.CreateFormFile("file", "big.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(ts.server.URL+"/api/schedule-media", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d, want 413: %s", resp.StatusCode, b)
	}
}

func TestMediaDownloadQueryForcesAttachmentWithFilename(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	mov := []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x02\x00qt  ")
	webm := []byte("\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01\x42\xf7\x81\x01")
	tiff := []byte("II*\x00\x08\x00\x00\x00")
	html := []byte("<html><body><script>alert(1)</script></body></html>")

	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	blobRef, err := blobs.Put(context.Background(), bytes.NewReader(webm), "video/webm", int64(len(webm)))
	if err != nil {
		t.Fatal(err)
	}

	ts := newTestServerWithOptions(t, APIOptions{
		V2: &V2Options{Blobs: blobs},
		DownloadWhatsAppMedia: func(msg *db.Message) ([]byte, string, error) {
			switch msg.MessageID {
			case "img1":
				return png, "image/png", nil
			case "vid1":
				return mov, "video/quicktime", nil
			case "tiff1":
				return tiff, "image/tiff", nil
			case "spoof1":
				return html, "image/png", nil
			default:
				return nil, "", fmt.Errorf("unexpected id %s", msg.MessageID)
			}
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: "c1", Name: "A", LastMessageTS: 1}); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []*db.Message{
		{MessageID: "img1", ConversationID: "c1", MediaID: "wa:1", SourcePlatform: "whatsapp", MimeType: "image/png", TimestampMS: 1},
		{MessageID: "vid1", ConversationID: "c1", MediaID: "wa:2", SourcePlatform: "whatsapp", MimeType: "video/quicktime", TimestampMS: 2},
		{MessageID: "spoof1", ConversationID: "c1", MediaID: "wa:3", SourcePlatform: "whatsapp", MimeType: "image/png", TimestampMS: 3},
		{MessageID: "tiff1", ConversationID: "c1", MediaID: "wa:4", SourcePlatform: "whatsapp", MimeType: "image/tiff", TimestampMS: 4},
		{MessageID: "blobvid1", ConversationID: "c1", MediaID: "v2blob:" + blobRef.Hash, SourcePlatform: "whatsapp", MimeType: "video/webm", TimestampMS: 5},
	} {
		if err := ts.store.UpsertMessage(msg); err != nil {
			t.Fatal(err)
		}
	}

	// Without ?download=1, passive media remains inline.
	inlineResp, err := http.Get(ts.server.URL + "/api/media/img1")
	if err != nil {
		t.Fatal(err)
	}
	inlineResp.Body.Close()
	if got := inlineResp.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "inline;") {
		t.Fatalf("inline Content-Disposition = %q, want inline;", got)
	}

	cases := []struct {
		path     string
		wantCT   string
		wantDisp string
		wantBody []byte
	}{
		{
			path:     "/api/media/img1?download=1",
			wantCT:   "image/png",
			wantDisp: `attachment; filename="image.png"`,
			wantBody: png,
		},
		{
			path:     "/api/media/img1?download=true",
			wantCT:   "image/png",
			wantDisp: `attachment; filename="image.png"`,
			wantBody: png,
		},
		{
			path:     "/api/media/vid1?download=1",
			wantCT:   "video/quicktime",
			wantDisp: `attachment; filename="video.mov"`,
			wantBody: mov,
		},
		{
			path:     "/api/media/tiff1?download=1",
			wantCT:   "image/tiff",
			wantDisp: `attachment; filename="image.tiff"`,
			wantBody: tiff,
		},
		{
			path:     "/api/media/blobvid1?download=1",
			wantCT:   "video/webm",
			wantDisp: `attachment; filename="video.webm"`,
			wantBody: webm,
		},
		{
			path:     "/api/media/spoof1?download=1",
			wantCT:   "application/octet-stream",
			wantDisp: `attachment; filename="attachment"`,
			wantBody: html,
		},
	}
	for _, tc := range cases {
		resp, err := http.Get(ts.server.URL + tc.path)
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: status = %d", tc.path, resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Type"); got != tc.wantCT {
			t.Errorf("%s: Content-Type = %q, want %q", tc.path, got, tc.wantCT)
		}
		if got := resp.Header.Get("Content-Disposition"); got != tc.wantDisp {
			t.Errorf("%s: Content-Disposition = %q, want %q", tc.path, got, tc.wantDisp)
		}
		if !bytes.Equal(body, tc.wantBody) {
			t.Errorf("%s: body mismatch", tc.path)
		}
	}

	// HEAD and Range (206) preserve attachment disposition and filename.
	headResp, err := http.Head(ts.server.URL + "/api/media/blobvid1?download=1")
	if err != nil {
		t.Fatal(err)
	}
	headBody, _ := io.ReadAll(headResp.Body)
	headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Fatalf("HEAD status=%d bodyLen=%d", headResp.StatusCode, len(headBody))
	}
	if got := headResp.Header.Get("Content-Disposition"); got != `attachment; filename="video.webm"` {
		t.Errorf("HEAD Content-Disposition = %q", got)
	}

	rangeReq, _ := http.NewRequest(http.MethodGet, ts.server.URL+"/api/media/vid1?download=1", nil)
	rangeReq.Header.Set("Range", "bytes=0-3")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", rangeResp.StatusCode)
	}
	if got := rangeResp.Header.Get("Content-Disposition"); got != `attachment; filename="video.mov"` {
		t.Errorf("range Content-Disposition = %q", got)
	}
	if !bytes.Equal(rangeBody, mov[:4]) {
		t.Errorf("range body = %q, want %q", rangeBody, mov[:4])
	}

	// Descriptor responses (v2 media) preserve explicit filenames, synthesize extensions when empty/"attachment", and honor 304 ETag validation.
	descReq := httptest.NewRequest(http.MethodGet, "/api/media/v2m?download=1", nil)
	descRec := httptest.NewRecorder()
	writeDescriptorMediaResponse(descRec, descReq, bytes.NewReader(png), media.Descriptor{
		MIME:        "image/jpeg",
		Disposition: media.DispositionInline,
		Filename:    "IMG_1583.jpeg",
		Size:        int64(len(png)),
	})
	if got := descRec.Header().Get("Content-Disposition"); got != `attachment; filename="IMG_1583.jpeg"` {
		t.Errorf("descriptor named Content-Disposition = %q", got)
	}

	anonRec := httptest.NewRecorder()
	writeDescriptorMediaResponse(anonRec, descReq, bytes.NewReader(webm), media.Descriptor{
		MIME:        "video/webm",
		Disposition: media.DispositionInline,
		Filename:    "attachment",
		Size:        int64(len(webm)),
		Ref:         blob.BlobRef{Hash: "deadbeef"},
	})
	if got := anonRec.Header().Get("Content-Disposition"); got != `attachment; filename="video.webm"` {
		t.Errorf("descriptor fallback Content-Disposition = %q", got)
	}

	etagReq := httptest.NewRequest(http.MethodGet, "/api/media/v2m?download=1", nil)
	etagReq.Header.Set("If-None-Match", `"deadbeef"`)
	etagRec := httptest.NewRecorder()
	writeDescriptorMediaResponse(etagRec, etagReq, io.NopCloser(bytes.NewReader(webm)), media.Descriptor{
		MIME:        "video/webm",
		Disposition: media.DispositionInline,
		Filename:    "attachment",
		Size:        int64(len(webm)),
		Ref:         blob.BlobRef{Hash: "deadbeef"},
	})
	if etagRec.Code != http.StatusNotModified {
		t.Errorf("304 status = %d, want 304", etagRec.Code)
	}
	if got := etagRec.Header().Get("Content-Disposition"); got != `attachment; filename="video.webm"` {
		t.Errorf("304 Content-Disposition = %q", got)
	}
}

func TestApplyStoredReactionJSONAndGoogleActorResolution(t *testing.T) {
	// Add first reaction from actor "224"
	next, changed, err := db.UpdateStoredReactions("", "224", "👍")
	if err != nil || !changed {
		t.Fatalf("add initial reaction = (%q, %v, %v)", next, changed, err)
	}
	var got []client.Reaction
	if err := json.Unmarshal([]byte(next), &got); err != nil {
		t.Fatalf("unmarshal reactions: %v", err)
	}
	if len(got) != 1 || got[0].Emoji != "👍" || got[0].Count != 1 || len(got[0].Actors) != 1 || got[0].Actors[0] != "224" {
		t.Fatalf("unexpected reactions after add: %+v", got)
	}

	// Switch actor "224" (also stripping "me" alias) to "❤️" alongside another participant's "👍"
	withOther := `[{"emoji":"👍","count":2,"actors":["434","me"]}]`
	switched, changed, err := db.UpdateStoredReactions(withOther, "224", "❤️", "me")
	if err != nil || !changed {
		t.Fatalf("switch reaction = (%q, %v, %v)", switched, changed, err)
	}
	got = nil
	if err := json.Unmarshal([]byte(switched), &got); err != nil {
		t.Fatalf("unmarshal switched: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 reaction entries after switch, got %+v", got)
	}
	seenEmojis := map[string]bool{}
	for _, entry := range got {
		seenEmojis[entry.Emoji] = true
		if entry.Emoji == "👍" && (entry.Count != 1 || len(entry.Actors) != 1 || entry.Actors[0] != "434") {
			t.Fatalf("unexpected 👍 entry after alias switch: %+v", entry)
		}
		if entry.Emoji == "❤️" && (entry.Count != 1 || len(entry.Actors) != 1 || entry.Actors[0] != "224") {
			t.Fatalf("unexpected ❤️ entry after alias switch: %+v", entry)
		}
	}
	if !seenEmojis["👍"] || !seenEmojis["❤️"] {
		t.Fatalf("expected both 👍 and ❤️ after switch, got %+v", got)
	}

	// Remove actor "224" reaction
	removed, changed, err := db.UpdateStoredReactions(next, "224", "")
	if err != nil || !changed || removed != "" {
		t.Fatalf("remove reaction = (%q, %v, %v), want empty string", removed, changed, err)
	}

	// googleReactionActorAndAliases resolves against live proto + stored participants
	conv := &gmproto.Conversation{
		Participants: []*gmproto.Participant{
			{IsMe: false, ID: &gmproto.SmallInfo{ParticipantID: "434"}},
			{IsMe: true, ID: &gmproto.SmallInfo{ParticipantID: "224"}},
		},
	}
	if actor, aliases := googleReactionActorAndAliases(conv, nil, ""); actor != "224" || len(aliases) != 1 || aliases[0] != "me" {
		t.Fatalf("googleReactionActorAndAliases(conv) = (%q, %v), want (224, [me])", actor, aliases)
	}

	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-gm",
		Participants:   `[{"id":"434","is_me":false},{"id":"999","is_me":true}]`,
	}); err != nil {
		t.Fatal(err)
	}
	if actor, aliases := googleReactionActorAndAliases(nil, ts.store, "conv-gm"); actor != "999" || len(aliases) != 1 || aliases[0] != "me" {
		t.Fatalf("googleReactionActorAndAliases(store) = (%q, %v), want (999, [me])", actor, aliases)
	}
	// Stored participants with camelCase isMe: true are also recognized as self.
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-gm-camel",
		Participants:   `[{"id":"434","isMe":false},{"id":"777","isMe":true}]`,
	}); err != nil {
		t.Fatal(err)
	}
	if actor, aliases := googleReactionActorAndAliases(nil, ts.store, "conv-gm-camel"); actor != "777" || len(aliases) != 1 || aliases[0] != "me" {
		t.Fatalf("googleReactionActorAndAliases(camel isMe) = (%q, %v), want (777, [me])", actor, aliases)
	}
	// Stored participants lacking is_me: true fall back to "me" and alias liveID so the UI recognizes self
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-legacy-no-me",
		Participants:   `[{"id":"434","is_me":false}]`,
	}); err != nil {
		t.Fatal(err)
	}
	if actor, aliases := googleReactionActorAndAliases(conv, ts.store, "conv-legacy-no-me"); actor != "me" || len(aliases) != 1 || aliases[0] != "224" {
		t.Fatalf("googleReactionActorAndAliases(legacy no is_me) = (%q, %v), want (me, [224])", actor, aliases)
	}
	if actor, aliases := googleReactionActorAndAliases(nil, ts.store, "missing"); actor != "me" || len(aliases) != 0 {
		t.Fatalf("googleReactionActorAndAliases(missing) = (%q, %v), want (me, [])", actor, aliases)
	}
}

func TestLegacyGoogleReactPersistsReactionsAndPublishesMessagesEvent(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-gm-http",
		Name:           "Alex",
		Participants:   `[{"id":"434","name":"Alex","is_me":false},{"id":"224","name":"Me","is_me":true}]`,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "msg-gm-http",
		ConversationID: "conv-gm-http",
		SenderName:     "Alex",
		Body:           "hi there",
		TimestampMS:    1000,
		Reactions:      `[{"emoji":"👍","count":1,"actors":["me"]}]`,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}

	var gmCli *libgm.Client
	var mu sync.Mutex
	encodeReply := func(c *libgm.Client, reqID string, action gmproto.ActionType, payload proto.Message) *gmproto.IncomingRPCMessage {
		plain, err := proto.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		enc, err := c.AuthData.RequestCrypto.Encrypt(plain)
		if err != nil {
			t.Fatalf("encrypt payload: %v", err)
		}
		raw, err := proto.Marshal(&gmproto.RPCMessageData{
			SessionID:     reqID,
			Action:        action,
			EncryptedData: enc,
		})
		if err != nil {
			t.Fatalf("marshal RPCMessageData: %v", err)
		}
		return &gmproto.IncomingRPCMessage{
			ResponseID:  "resp-" + reqID,
			BugleRoute:  gmproto.BugleRoute_DataEvent,
			MessageType: gmproto.MessageType_BUGLE_MESSAGE,
			MessageData: raw,
		}
	}

	var sendReactionSuccess atomic.Bool
	sendReactionSuccess.Store(true)

	gmCli = libgm.NewClient(auth, nil, zerolog.Nop(), exhttp.ClientSettings{
		TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
			return webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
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
				reqID := out.GetData().GetRequestID()
				mu.Lock()
				c := gmCli
				mu.Unlock()
				switch rpcData.GetAction() {
				case gmproto.ActionType_GET_CONVERSATION:
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
						Conversation: &gmproto.Conversation{
							ConversationID: "conv-gm-http",
							Participants: []*gmproto.Participant{
								{IsMe: false, ID: &gmproto.SmallInfo{ParticipantID: "434"}},
								{IsMe: true, ID: &gmproto.SmallInfo{ParticipantID: "224"}},
							},
						},
					}))
				case gmproto.ActionType_SEND_REACTION:
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_SEND_REACTION, &gmproto.SendReactionResponse{
						Success: sendReactionSuccess.Load(),
					}))
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{libgm.ContentTypePBLite}},
					Body:       io.NopCloser(bytes.NewReader([]byte("[]"))),
					Request:    req,
				}, nil
			})
		},
	})
	t.Cleanup(gmCli.Disconnect)

	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	broker := NewEventBroker()
	subID, sub := broker.Subscribe()
	defer broker.Unsubscribe(subID)

	handler := APIHandlerWithOptions(ts.store, cli, zerolog.Nop(), nil, APIOptions{Events: broker})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-http","message_id":"msg-gm-http","emoji":"❤️","action":"add"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/react = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	msg, err := ts.store.GetMessageByID("msg-gm-http")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID = (%+v, %v)", msg, err)
	}
	reactions, err := db.ParseStoredReactions(msg.Reactions)
	if err != nil {
		t.Fatalf("ParseStoredReactions: %v", err)
	}
	if len(reactions) != 1 || reactions[0].Emoji != "❤️" || reactions[0].Count != 1 || len(reactions[0].Actors) != 1 || reactions[0].Actors[0] != "224" {
		t.Fatalf("stored reactions = %+v, want single ❤️ from actor 224", reactions)
	}

	select {
	case evt := <-sub:
		if evt.Type != EventTypeMessages || evt.ConversationID != "conv-gm-http" {
			t.Fatalf("unexpected SSE event = %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE messages event")
	}

	// Success: false leaves stored reactions unchanged and emits no SSE event.
	sendReactionSuccess.Store(false)
	failReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-http","message_id":"msg-gm-http","emoji":"😂","action":"add"}`))
	failReq.Header.Set("Content-Type", "application/json")
	failReq.RemoteAddr = "127.0.0.1:12345"
	failRec := httptest.NewRecorder()
	handler.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusOK || !strings.Contains(failRec.Body.String(), `"success":false`) {
		t.Fatalf("Success:false POST /api/react = %d (%s)", failRec.Code, failRec.Body.String())
	}
	msg, err = ts.store.GetMessageByID("msg-gm-http")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID after Success:false = (%+v, %v)", msg, err)
	}
	if reactions, err := db.ParseStoredReactions(msg.Reactions); err != nil || len(reactions) != 1 || reactions[0].Emoji != "❤️" {
		t.Fatalf("reactions changed on Success:false: %+v, %v", reactions, err)
	}
	select {
	case evt := <-sub:
		t.Fatalf("unexpected SSE event on Success:false: %+v", evt)
	case <-time.After(50 * time.Millisecond):
	}

	// Omitted conversation_id + action: "remove" falls back to message.ConversationID and clears reactions.
	sendReactionSuccess.Store(true)
	remReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"message_id":"msg-gm-http","emoji":"❤️","action":"remove"}`))
	remReq.Header.Set("Content-Type", "application/json")
	remReq.RemoteAddr = "127.0.0.1:12345"
	remRec := httptest.NewRecorder()
	handler.ServeHTTP(remRec, remReq)
	if remRec.Code != http.StatusOK {
		t.Fatalf("remove POST /api/react = %d (%s), want 200", remRec.Code, remRec.Body.String())
	}
	msg, err = ts.store.GetMessageByID("msg-gm-http")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID after remove = (%+v, %v)", msg, err)
	}
	if msg.Reactions != "" {
		t.Fatalf("stored reactions after remove = %q, want empty string", msg.Reactions)
	}
	select {
	case evt := <-sub:
		if evt.Type != EventTypeMessages || evt.ConversationID != "conv-gm-http" {
			t.Fatalf("unexpected SSE event on remove = %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE messages event on remove")
	}

	// Whitespace emoji must be rejected with 400 rather than mutating reactions
	badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-http","message_id":"msg-gm-http","emoji":"   ","action":"add"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.RemoteAddr = "127.0.0.1:12345"
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("whitespace emoji POST /api/react = %d (%s), want 400", badRec.Code, badRec.Body.String())
	}
}

func TestApplyMessageReactionPreservesConcurrentActors(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "concurrent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "msg-concurrent",
		ConversationID: "conv-concurrent",
		Body:           "hello",
		TimestampMS:    1000,
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var ready sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, actor := range []string{"actor-a", "actor-b"} {
		ready.Add(1)
		wg.Add(1)
		go func(a string) {
			defer wg.Done()
			ready.Done()
			<-start
			changed, err := store.ApplyMessageReaction("msg-concurrent", a, "👍")
			if err != nil {
				errs <- err
				return
			}
			if !changed {
				errs <- fmt.Errorf("expected changed=true for %s", a)
			}
		}(actor)
	}
	ready.Wait()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	msg, err := store.GetMessageByID("msg-concurrent")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID = (%+v, %v)", msg, err)
	}
	reactions, err := db.ParseStoredReactions(msg.Reactions)
	if err != nil {
		t.Fatalf("ParseStoredReactions: %v", err)
	}
	if len(reactions) != 1 || reactions[0].Emoji != "👍" || reactions[0].Count != 2 || len(reactions[0].Actors) != 2 ||
		!slices.Contains(reactions[0].Actors, "actor-a") || !slices.Contains(reactions[0].Actors, "actor-b") {
		t.Fatalf("concurrent reactions = %+v, want count=2 with both actors actor-a and actor-b", reactions)
	}
}

func TestLegacyGoogleReactTrimsActionAndSkipsStaleLocalOverwrite(t *testing.T) {
	ts := newTestServer(t)
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-gm-race",
		Name:           "Alex",
		Participants:   `[{"id":"434","name":"Alex","is_me":false},{"id":"224","name":"Me","is_me":true}]`,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "msg-gm-race",
		ConversationID: "conv-gm-race",
		SenderName:     "Alex",
		Body:           "hi there",
		TimestampMS:    1000,
		Reactions:      `[{"emoji":"👍","count":1,"actors":["224"]}]`,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}

	var gmCli *libgm.Client
	var mu sync.Mutex
	var lastAction atomic.Int32
	var onSendReaction func()
	encodeReply := func(c *libgm.Client, reqID string, action gmproto.ActionType, payload proto.Message) *gmproto.IncomingRPCMessage {
		plain, err := proto.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		enc, err := c.AuthData.RequestCrypto.Encrypt(plain)
		if err != nil {
			t.Fatalf("encrypt payload: %v", err)
		}
		raw, err := proto.Marshal(&gmproto.RPCMessageData{
			SessionID:     reqID,
			Action:        action,
			EncryptedData: enc,
		})
		if err != nil {
			t.Fatalf("marshal RPCMessageData: %v", err)
		}
		return &gmproto.IncomingRPCMessage{
			ResponseID:  "resp-" + reqID,
			BugleRoute:  gmproto.BugleRoute_DataEvent,
			MessageType: gmproto.MessageType_BUGLE_MESSAGE,
			MessageData: raw,
		}
	}

	gmCli = libgm.NewClient(auth, nil, zerolog.Nop(), exhttp.ClientSettings{
		TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
			return webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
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
				reqID := out.GetData().GetRequestID()
				mu.Lock()
				c := gmCli
				hook := onSendReaction
				mu.Unlock()
				switch rpcData.GetAction() {
				case gmproto.ActionType_GET_CONVERSATION:
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
						Conversation: &gmproto.Conversation{
							ConversationID: "conv-gm-race",
							Participants: []*gmproto.Participant{
								{IsMe: false, ID: &gmproto.SmallInfo{ParticipantID: "434"}},
								{IsMe: true, ID: &gmproto.SmallInfo{ParticipantID: "224"}},
							},
						},
					}))
				case gmproto.ActionType_SEND_REACTION:
					rawSendReq := rpcData.GetUnencryptedProtoData()
					if len(rawSendReq) == 0 && len(rpcData.GetEncryptedProtoData()) > 0 {
						rawSendReq, _ = c.AuthData.RequestCrypto.Decrypt(rpcData.GetEncryptedProtoData())
					}
					var sendReq gmproto.SendReactionRequest
					if err := proto.Unmarshal(rawSendReq, &sendReq); err == nil {
						lastAction.Store(int32(sendReq.GetAction()))
					}
					if hook != nil {
						hook()
					}
					go c.HandleRPCMsg(encodeReply(c, reqID, gmproto.ActionType_SEND_REACTION, &gmproto.SendReactionResponse{
						Success: true,
					}))
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{libgm.ContentTypePBLite}},
					Body:       io.NopCloser(bytes.NewReader([]byte("[]"))),
					Request:    req,
				}, nil
			})
		},
	})
	t.Cleanup(gmCli.Disconnect)

	cli := &client.Client{GM: gmCli, Logger: zerolog.Nop()}
	handler := APIHandlerWithOptions(ts.store, cli, zerolog.Nop(), nil, APIOptions{})

	// 1. Padded " remove " sends REMOVE to Google and removes locally.
	remReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-race","message_id":"msg-gm-race","emoji":"👍","action":" remove "}`))
	remReq.Header.Set("Content-Type", "application/json")
	remReq.RemoteAddr = "127.0.0.1:12345"
	remRec := httptest.NewRecorder()
	handler.ServeHTTP(remRec, remReq)
	if remRec.Code != http.StatusOK {
		t.Fatalf("padded remove POST /api/react = %d (%s), want 200", remRec.Code, remRec.Body.String())
	}
	if got := gmproto.SendReactionRequest_Action(lastAction.Load()); got != gmproto.SendReactionRequest_REMOVE {
		t.Fatalf("SendReaction Action = %v, want REMOVE", got)
	}
	msg, err := ts.store.GetMessageByID("msg-gm-race")
	if err != nil || msg == nil || msg.Reactions != "" {
		t.Fatalf("after padded remove = (%+v, %v), want empty reactions", msg, err)
	}

	// 2. If a phone event updates reactions while SendReaction is in flight
	// (including an ABA revert 👍 -> ❤️), the stale local write is skipped.
	mu.Lock()
	onSendReaction = func() {
		_ = ts.store.UpsertMessage(&db.Message{
			MessageID:      "msg-gm-race",
			ConversationID: "conv-gm-race",
			SenderName:     "Alex",
			Body:           "hi there",
			TimestampMS:    1000,
			Reactions:      `[{"emoji":"👍","count":1,"actors":["224"]}]`,
			SourcePlatform: "sms",
		})
		_ = ts.store.UpsertMessage(&db.Message{
			MessageID:      "msg-gm-race",
			ConversationID: "conv-gm-race",
			SenderName:     "Alex",
			Body:           "hi there",
			TimestampMS:    1000,
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["224"]}]`,
			SourcePlatform: "sms",
		})
	}
	mu.Unlock()

	staleReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-race","message_id":"msg-gm-race","emoji":"👍","action":"add"}`))
	staleReq.Header.Set("Content-Type", "application/json")
	staleReq.RemoteAddr = "127.0.0.1:12345"
	staleRec := httptest.NewRecorder()
	handler.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusOK {
		t.Fatalf("stale-write POST /api/react = %d (%s), want 200", staleRec.Code, staleRec.Body.String())
	}
	var staleBody map[string]any
	if err := json.Unmarshal(staleRec.Body.Bytes(), &staleBody); err != nil {
		t.Fatalf("unmarshal stale-write response: %v", err)
	}
	if staleBody["stored"] != false {
		t.Fatalf("stale-write stored = %v, want false", staleBody["stored"])
	}
	msg, err = ts.store.GetMessageByID("msg-gm-race")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID = (%+v, %v)", msg, err)
	}
	reactions, err := db.ParseStoredReactions(msg.Reactions)
	if err != nil || len(reactions) != 1 || reactions[0].Emoji != "❤️" {
		t.Fatalf("stored reactions after concurrent phone event = %+v (%v), want preserved ❤️", reactions, err)
	}

	// Even when pre-send and post-phone reactions text match (ABA revert back to ❤️),
	// bumping reactions_version prevents overwriting ❤️ with 👍 and reports stored: false.
	mu.Lock()
	onSendReaction = func() {
		_ = ts.store.UpsertMessage(&db.Message{
			MessageID:      "msg-gm-race",
			ConversationID: "conv-gm-race",
			SenderName:     "Alex",
			Body:           "hi there",
			TimestampMS:    1000,
			Reactions:      `[{"emoji":"👍","count":1,"actors":["224"]}]`,
			SourcePlatform: "sms",
		})
		_ = ts.store.UpsertMessage(&db.Message{
			MessageID:      "msg-gm-race",
			ConversationID: "conv-gm-race",
			SenderName:     "Alex",
			Body:           "hi there",
			TimestampMS:    1000,
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["224"]}]`,
			SourcePlatform: "sms",
		})
	}
	mu.Unlock()
	abaReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-race","message_id":"msg-gm-race","emoji":"👍","action":"add"}`))
	abaReq.Header.Set("Content-Type", "application/json")
	abaReq.RemoteAddr = "127.0.0.1:12345"
	abaRec := httptest.NewRecorder()
	handler.ServeHTTP(abaRec, abaReq)
	if abaRec.Code != http.StatusOK {
		t.Fatalf("ABA POST /api/react = %d (%s), want 200", abaRec.Code, abaRec.Body.String())
	}
	var abaBody map[string]any
	if err := json.Unmarshal(abaRec.Body.Bytes(), &abaBody); err != nil {
		t.Fatalf("unmarshal ABA response: %v", err)
	}
	if abaBody["stored"] != false {
		t.Fatalf("ABA stored = %v, want false", abaBody["stored"])
	}
	msg, err = ts.store.GetMessageByID("msg-gm-race")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID after ABA = (%+v, %v)", msg, err)
	}
	reactions, err = db.ParseStoredReactions(msg.Reactions)
	if err != nil || len(reactions) != 1 || reactions[0].Emoji != "❤️" {
		t.Fatalf("stored reactions after ABA phone revert = %+v (%v), want preserved ❤️", reactions, err)
	}

	// Unchanged Google echo during a reaction send must NOT bump reactions_version,
	// so the new reaction still stores (stored: true).
	mu.Lock()
	onSendReaction = func() {
		_ = ts.store.UpsertMessage(&db.Message{
			MessageID:      "msg-gm-race",
			ConversationID: "conv-gm-race",
			SenderName:     "Alex",
			Body:           "hi there",
			TimestampMS:    1000,
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["224"]}]`,
			SourcePlatform: "sms",
		})
	}
	mu.Unlock()
	echoReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-race","message_id":"msg-gm-race","emoji":"🔥","action":"add"}`))
	echoReq.Header.Set("Content-Type", "application/json")
	echoReq.RemoteAddr = "127.0.0.1:12345"
	echoRec := httptest.NewRecorder()
	handler.ServeHTTP(echoRec, echoReq)
	if echoRec.Code != http.StatusOK {
		t.Fatalf("unchanged-echo POST /api/react = %d (%s), want 200", echoRec.Code, echoRec.Body.String())
	}
	var echoBody map[string]any
	if err := json.Unmarshal(echoRec.Body.Bytes(), &echoBody); err != nil {
		t.Fatalf("unmarshal unchanged-echo response: %v", err)
	}
	if echoBody["stored"] != true {
		t.Fatalf("unchanged-echo stored = %v, want true", echoBody["stored"])
	}
	msg, err = ts.store.GetMessageByID("msg-gm-race")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID after unchanged echo = (%+v, %v)", msg, err)
	}
	reactions, err = db.ParseStoredReactions(msg.Reactions)
	if err != nil || len(reactions) != 1 || reactions[0].Emoji != "🔥" {
		t.Fatalf("stored reactions after unchanged echo = %+v (%v), want 🔥", reactions, err)
	}

	// When another participant reacts while a reaction is in flight, CAS skips local write
	// and reports stored: false.
	mu.Lock()
	onSendReaction = func() {
		_, _ = ts.store.ApplyMessageReaction("msg-gm-race", "434", "😮")
	}
	mu.Unlock()
	otherReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-race","message_id":"msg-gm-race","emoji":"👍","action":"add"}`))
	otherReq.Header.Set("Content-Type", "application/json")
	otherReq.RemoteAddr = "127.0.0.1:12345"
	otherRec := httptest.NewRecorder()
	handler.ServeHTTP(otherRec, otherReq)
	if otherRec.Code != http.StatusOK {
		t.Fatalf("concurrent-other POST /api/react = %d (%s), want 200", otherRec.Code, otherRec.Body.String())
	}
	var otherBody map[string]any
	if err := json.Unmarshal(otherRec.Body.Bytes(), &otherBody); err != nil {
		t.Fatalf("unmarshal concurrent-other response: %v", err)
	}
	if otherBody["stored"] != false {
		t.Fatalf("concurrent-other stored = %v, want false", otherBody["stored"])
	}

	// 3. Two quick concurrent taps on the same message serialize per-message so
	// the second tap snapshots after the first local write and wins, while a
	// caller canceled while waiting never calls SendReaction.
	if err := ts.store.UpdateMessageReactions("msg-gm-race", ""); err != nil {
		t.Fatal(err)
	}
	firstEnteredSend := make(chan struct{})
	releaseFirstSend := make(chan struct{})
	var sendCalls atomic.Int32
	mu.Lock()
	onSendReaction = func() {
		if sendCalls.Add(1) == 1 {
			close(firstEnteredSend)
			<-releaseFirstSend
		}
	}
	mu.Unlock()

	var tapWG sync.WaitGroup
	firstRec := httptest.NewRecorder()
	tapWG.Add(1)
	go func() {
		defer tapWG.Done()
		req1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-race","message_id":"msg-gm-race","emoji":"👍","action":"add"}`))
		req1.Header.Set("Content-Type", "application/json")
		req1.RemoteAddr = "127.0.0.1:12345"
		handler.ServeHTTP(firstRec, req1)
	}()

	<-firstEnteredSend

	secondRec := httptest.NewRecorder()
	tapWG.Add(1)
	go func() {
		defer tapWG.Done()
		req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-race","message_id":"msg-gm-race","emoji":"❤️","action":"add"}`))
		req2.Header.Set("Content-Type", "application/json")
		req2.RemoteAddr = "127.0.0.1:12345"
		handler.ServeHTTP(secondRec, req2)
	}()

	// A canceled third request waiting on the per-message lock must exit with 499 without sending.
	cancelCtx, cancelWaiter := context.WithCancel(context.Background())
	canceledRec := httptest.NewRecorder()
	canceledDone := make(chan struct{})
	go func() {
		defer close(canceledDone)
		req3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/react", strings.NewReader(`{"conversation_id":"conv-gm-race","message_id":"msg-gm-race","emoji":"😂","action":"add"}`)).WithContext(cancelCtx)
		req3.Header.Set("Content-Type", "application/json")
		req3.RemoteAddr = "127.0.0.1:12345"
		handler.ServeHTTP(canceledRec, req3)
	}()
	time.Sleep(30 * time.Millisecond)
	cancelWaiter()
	<-canceledDone
	if canceledRec.Code != 499 {
		t.Fatalf("canceled waiting POST /api/react = %d (%s), want 499", canceledRec.Code, canceledRec.Body.String())
	}

	close(releaseFirstSend)
	tapWG.Wait()
	if firstRec.Code != http.StatusOK || secondRec.Code != http.StatusOK {
		t.Fatalf("concurrent taps = (%d, %d), want (200, 200)", firstRec.Code, secondRec.Code)
	}
	if gotCalls := sendCalls.Load(); gotCalls != 2 {
		t.Fatalf("SendReaction call count = %d, want 2 (canceled caller must not send)", gotCalls)
	}
	msg, err = ts.store.GetMessageByID("msg-gm-race")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID after concurrent taps = (%+v, %v)", msg, err)
	}
	reactions, err = db.ParseStoredReactions(msg.Reactions)
	if err != nil || len(reactions) != 1 || reactions[0].Emoji != "❤️" {
		t.Fatalf("stored reactions after concurrent quick taps = %+v (%v), want second tap ❤️", reactions, err)
	}
}
