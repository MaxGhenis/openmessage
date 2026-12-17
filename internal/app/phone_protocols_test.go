package app

import (
	"errors"
	"path/filepath"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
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
		"recent reconciliation": func(a *App) error {
			a.reconcileRecentConversations("listen_recovered")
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
			checkStoredPhoneProtocol(t, a, "c1", "Text")

			late := &gmproto.ListConversationsResponse{Conversations: []*gmproto.Conversation{googleChatOfType("c1", gmproto.ConversationType_RCS)}}
			a.recordGoogleListPull(&mockGMClient{}, "late", gmproto.ListConversationsRequest_INBOX, true, late, nil)
			checkStoredPhoneProtocol(t, a, "c1", "Text")

			if err := a.Unpair(); err != nil {
				t.Fatal(err)
			}
			checkStoredPhoneProtocol(t, a, "c1", "")
		})
	}
}

func checkStoredPhoneProtocol(t *testing.T, a *App, id, want string) {
	t.Helper()
	stored, err := a.Store.GetConversation(id)
	if err != nil {
		t.Fatal(err)
	}
	if got := a.PhoneProtocols.Label(stored); got != want {
		t.Fatalf("label for %s = %q, want %q", id, got, want)
	}
}

func TestDeepBackfillReportsPhoneProtocolsBeyondFirstInboxPage(t *testing.T) {
	archived := googleChatOfType("archived", gmproto.ConversationType_SMS)
	archived.Participants[1].ID.Number = "+12025550102"
	a := newTestApp(t, &mockGMClient{conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
		gmproto.ListConversationsRequest_INBOX: {
			{makeConv("first", "Other")},
			{googleChatOfType("second", gmproto.ConversationType_RCS)},
		},
		gmproto.ListConversationsRequest_ARCHIVE: {{archived}},
	}})

	a.DeepBackfill()
	checkStoredPhoneProtocol(t, a, "second", "RCS")
	checkStoredPhoneProtocol(t, a, "archived", "Text")
}

func TestGoogleLookupsRefreshPhoneProtocol(t *testing.T) {
	const phone = "+12025550101"
	sms := googleChatOfType("c1", gmproto.ConversationType_SMS)
	setup := func(t *testing.T) *App {
		t.Helper()
		return newTestApp(t, &mockGMClient{
			conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
				gmproto.ListConversationsRequest_INBOX: {{googleChatOfType("c1", gmproto.ConversationType_RCS)}},
			},
			contacts:           []*gmproto.Contact{{Number: &gmproto.ContactNumber{Number: phone}}},
			getOrCreateResults: map[string]*gmproto.Conversation{phone: sms},
		})
	}

	t.Run("phone backfill", func(t *testing.T) {
		a := setup(t)
		if err := a.Backfill(); err != nil {
			t.Fatal(err)
		}
		a.recordGoogleLookupPull(&mockGMClient{}, "targeted", sms, nil)
		a.recordGoogleLookupPull(a.gmClient, "targeted", sms, errors.New("lookup failed"))
		checkStoredPhoneProtocol(t, a, "c1", "RCS")

		if err := a.BackfillConversationByPhone(phone); err != nil {
			t.Fatal(err)
		}
		checkStoredPhoneProtocol(t, a, "c1", "Text")
	})

	t.Run("contact discovery", func(t *testing.T) {
		// Discovery must note a newer answer even for an ID listed in INBOX.
		t.Setenv("OPENMESSAGES_BACKFILL_DISCOVER_ORPHANS", "1")
		a := setup(t)
		a.DeepBackfill()
		checkStoredPhoneProtocol(t, a, "c1", "Text")
	})
}

func TestGoogleLogoutForgetsPhoneProtocols(t *testing.T) {
	a, _ := newRealBackfillTestApp(t, nil)
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	a.StopGoogleAvatarSync()
	previous := a.EventHandler
	previous.Handle(googleChatOfType("c1", gmproto.ConversationType_RCS))
	previous.Handle(&events.ListenFatalError{})
	checkStoredPhoneProtocol(t, a, "c1", "RCS")

	current := a.BeginGoogleGeneration(&client.Client{})
	previous.Handle(&events.GaiaLoggedOut{})
	checkStoredPhoneProtocol(t, a, "c1", "RCS")
	current.Handler.Handle(&events.GaiaLoggedOut{})
	checkStoredPhoneProtocol(t, a, "c1", "")
}

type unpairOnSecondPage struct {
	*mockGMClient
	unpair func()
}

func (m unpairOnSecondPage) ListConversationsWithCursor(count int, folder gmproto.ListConversationsRequest_Folder, cursor *gmproto.Cursor) (*gmproto.ListConversationsResponse, error) {
	if cursor != nil {
		m.unpair()
	}
	return m.mockGMClient.ListConversationsWithCursor(count, folder, cursor)
}

func TestUnpairDuringFetchForgetsPhoneProtocols(t *testing.T) {
	a, _ := newRealBackfillTestApp(t, nil)
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	a.StopGoogleAvatarSync()
	catchUp := a.beginGoogleCatchUp("deep_backfill")
	if catchUp == nil || !catchUp.stillCurrent() {
		t.Fatal("expected a current Google generation")
	}

	// Keep the generation token and substitute only the page responses.
	catchUp.gm = unpairOnSecondPage{
		mockGMClient: &mockGMClient{conversations: map[gmproto.ListConversationsRequest_Folder][][]*gmproto.Conversation{
			gmproto.ListConversationsRequest_INBOX: {
				{googleChatOfType("c1", gmproto.ConversationType_RCS)},
				{googleChatOfType("c1", gmproto.ConversationType_SMS)},
			},
		}},
		unpair: func() {
			checkStoredPhoneProtocol(t, a, "c1", "RCS")
			if err := a.Unpair(); err != nil {
				t.Fatal(err)
			}
		},
	}
	a.paginateFolder(catchUp, gmproto.ListConversationsRequest_INBOX, map[string]*gmproto.Conversation{}, nil)
	checkStoredPhoneProtocol(t, a, "c1", "")
}

func TestLiveConnectionSharesPhoneProtocols(t *testing.T) {
	a := newTestApp(t, &mockGMClient{})
	if got := a.BeginGoogleGeneration(&client.Client{}).Handler.PhoneProtocols; got != &a.PhoneProtocols {
		t.Fatal("the live connection reports to a different place than the page reads")
	}
}
