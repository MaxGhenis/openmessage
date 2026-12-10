package client

import (
	"net/http/httptest"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/util/exhttp"
)

func TestApplyBrowserCookiesUpdatesNextRequest(t *testing.T) {
	log := zerolog.Nop()
	auth := libgm.NewAuthData()
	auth.SetCookies(map[string]string{"SAPISID": "old", "relay-only": "keep"})
	client := &Client{GM: libgm.NewClient(auth, nil, log, exhttp.ClientSettings{}), Logger: log}

	oldRequest := httptest.NewRequest("POST", "https://messages.google.com", nil)
	auth.AddCookiesToRequest(oldRequest)
	client.ApplyBrowserCookies(map[string]string{"SAPISID": "new"})
	nextRequest := httptest.NewRequest("POST", "https://messages.google.com", nil)
	auth.AddCookiesToRequest(nextRequest)
	for name, want := range map[string]string{"SAPISID": "new", "relay-only": "keep"} {
		if got, err := nextRequest.Cookie(name); err != nil || got.Value != want {
			t.Fatalf("next request did not contain expected %s", name)
		}
	}
	oldCookie, err := oldRequest.Cookie("SAPISID")
	if err != nil || oldCookie.Value != "old" {
		t.Fatal("an already-built request was modified")
	}
	if got := nextRequest.Header.Get("Authorization"); got == "" || got == oldRequest.Header.Get("Authorization") {
		t.Fatal("next request did not use the updated account authorization")
	}
}
