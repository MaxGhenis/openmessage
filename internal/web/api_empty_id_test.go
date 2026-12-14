package web

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestSendEndpointsRejectWhitespaceConversationID(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	handler := APIHandlerWithOptions(store, nil, zerolog.Nop(), nil, APIOptions{})

	// /api/send with whitespace conversation_id
	sendReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send", strings.NewReader(`{"conversation_id":"   ","message":"hello"}`))
	sendReq.Header.Set("Content-Type", "application/json")
	sendReq.Header.Set("Origin", "http://127.0.0.1:7007")
	sendRec := httptest.NewRecorder()
	handler.ServeHTTP(sendRec, sendReq)
	if sendRec.Code != http.StatusBadRequest {
		t.Fatalf("/api/send whitespace conversation_id status = %d, want 400 (body=%s)", sendRec.Code, sendRec.Body.String())
	}

	// /api/send-media with whitespace conversation_id
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("conversation_id", "   "); err != nil {
		t.Fatal(err)
	}
	part, err := mw.CreateFormFile("file", "photo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("fake-png")); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	mediaReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7007/api/send-media", &body)
	mediaReq.Header.Set("Content-Type", mw.FormDataContentType())
	mediaReq.Header.Set("Origin", "http://127.0.0.1:7007")
	mediaRec := httptest.NewRecorder()
	handler.ServeHTTP(mediaRec, mediaReq)
	if mediaRec.Code != http.StatusBadRequest {
		t.Fatalf("/api/send-media whitespace conversation_id status = %d, want 400 (body=%s)", mediaRec.Code, mediaRec.Body.String())
	}

	count, err := store.MessageCount("")
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected 0 messages persisted, got %d", count)
	}
}
