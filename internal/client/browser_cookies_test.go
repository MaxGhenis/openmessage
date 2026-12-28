package client

import (
	"net/http/httptest"
	"sync"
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
	client.ApplyBrowserCookies(map[string]string{"SAPISID": "old"}, map[string]string{"SAPISID": "new"})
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

func TestApplyBrowserCookiesPreservesLiveUpdates(t *testing.T) {
	for _, tt := range []struct {
		name, previous, live, changed, want string
	}{
		{"server updated since browser read", "old", "server", "rotated", "server"},
		{"initial browser read omitted cookie", "", "server", "browser", "server"},
		{"session changed profiles", "previous-account", "current-account", "rotated", "current-account"},
		{"cookie absent from browser baseline and live jar", "", "", "new", "new"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := NewForPairing(zerolog.Nop())
			cookies := map[string]string{"SAPISID": "unchanged"}
			if tt.live != "" {
				cookies["OSID"] = tt.live
			}
			client.GM.AuthData.SetCookies(cookies)
			client.ApplyBrowserCookies(map[string]string{"OSID": tt.previous}, map[string]string{"OSID": tt.changed})
			if got := client.GM.AuthData.Cookies["OSID"]; got != tt.want {
				t.Errorf("live cookie = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestApplyBrowserCookiesConcurrentSessionReads(t *testing.T) {
	client := NewForPairing(zerolog.Nop())
	client.GM.AuthData.SetCookies(map[string]string{"SAPISID": "first"})
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Go(func() {
		<-start
		for range 100 {
			client.ApplyBrowserCookies(map[string]string{"SAPISID": "first"}, map[string]string{"SAPISID": "second"})
			client.ApplyBrowserCookies(map[string]string{"SAPISID": "second"}, map[string]string{"SAPISID": "first"})
		}
	})
	workers.Go(func() {
		<-start
		for range 100 {
			if _, err := client.SessionData(); err != nil {
				t.Errorf("snapshot live session: %v", err)
			}
		}
	})
	workers.Go(func() {
		<-start
		for range 100 {
			req := httptest.NewRequest("POST", "https://messages.google.com", nil)
			client.GM.AuthData.AddCookiesToRequest(req)
			if _, err := req.Cookie("SAPISID"); err != nil {
				t.Errorf("read live request cookie: %v", err)
			}
		}
	})
	close(start)
	workers.Wait()
}
