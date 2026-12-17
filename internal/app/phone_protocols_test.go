package app

import (
	"path/filepath"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
)

func googleChatOfType(id string, kind gmproto.ConversationType) *gmproto.Conversation {
	conv := makeConv(id, "Ana")
	conv.Type = kind
	conv.Participants = []*gmproto.Participant{
		{ID: &gmproto.SmallInfo{Number: "+12025550100"}, IsMe: true},
		{ID: &gmproto.SmallInfo{Number: "+12025550101"}},
	}
	return conv
}

func TestFetchedListsReportPhoneProtocol(t *testing.T) {
	list := map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
		gmproto.ListConversationsRequest_INBOX: {{googleChatOfType("c1", gmproto.ConversationType_SMS)}},
	}
	fetches := map[string]func(*App) error{
		"startup fetch": (*App).Backfill,
		"fetch everything": func(a *App) error {
			a.DeepBackfill()
			return nil
		},
	}
	for name, fetch := range fetches {
		t.Run(name, func(t *testing.T) {
			a := newTestApp(t, &mockGMClient{conversations: list})
			a.SessionPath = filepath.Join(t.TempDir(), "session.json")
			if err := fetch(a); err != nil {
				t.Fatal(err)
			}
			stored, err := a.Store.GetConversation("c1")
			if err != nil {
				t.Fatal(err)
			}
			if got := a.PhoneProtocols.Label(stored); got != "Text" {
				t.Fatalf("label = %q, want Text", got)
			}

			late := &gmproto.ListConversationsResponse{Conversations: []*gmproto.Conversation{googleChatOfType("c1", gmproto.ConversationType_RCS)}}
			a.recordGoogleListPull(&mockGMClient{}, "late", gmproto.ListConversationsRequest_INBOX, true, late, nil)
			if got := a.PhoneProtocols.Label(stored); got != "Text" {
				t.Fatalf("label after a retired client's answer = %q, want Text", got)
			}

			if err := a.Unpair(); err != nil {
				t.Fatal(err)
			}
			if got := a.PhoneProtocols.Label(stored); got != "" {
				t.Fatalf("label after unpairing = %q, want none", got)
			}
		})
	}
}

func TestLiveConnectionSharesPhoneProtocols(t *testing.T) {
	a := newTestApp(t, &mockGMClient{})
	if got := a.BeginGoogleGeneration(&client.Client{}).Handler.PhoneProtocols; got != &a.PhoneProtocols {
		t.Fatal("the live connection reports to a different place than the page reads")
	}
}
