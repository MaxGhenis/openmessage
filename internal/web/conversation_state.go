package web

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/readsource"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// conversationState stores what a person sets on a conversation from the page,
// in the store the page reads: *db.Store, or v2ConversationState on v2-primary.
type conversationState interface {
	SetConversationNotificationMode(id, mode string) error
	SetConversationFavorite(id string, favorite bool) error
	SetConversationTab(id, tab string) error
	SetConversationsTab(ids []string, tab string) error
	MarkConversationRead(id string) error
}

var errCustomTabInV2 = errors.New("Custom tabs aren't available with this message store yet. You can still use Archive.")

// v2ConversationState writes only the v2 store. The list of custom tabs still
// lives in the legacy store, which it reads to tell a custom tab from a wrong ID.
type v2ConversationState struct {
	v2    *V2Options
	reads readsource.ReadSource
	tabs  *db.Store
}

func (s v2ConversationState) SetConversationNotificationMode(id, mode string) error {
	mode, err := db.ParseNotificationMode(mode)
	if err != nil {
		return err
	}
	ids, err := s.resolve(id)
	if err != nil {
		return err
	}
	return s.v2.V2Store.SetConversationNotificationMode(ids[0], sqlite.NotificationMode(mode))
}

func (s v2ConversationState) SetConversationFavorite(id string, favorite bool) error {
	ids, err := s.resolve(id)
	if err != nil {
		return err
	}
	return s.v2.V2Store.SetConversationFavorite(ids[0], favorite)
}

func (s v2ConversationState) SetConversationTab(id, tab string) error {
	return s.SetConversationsTab([]string{id}, tab)
}

func (s v2ConversationState) SetConversationsTab(ids []string, tab string) error {
	tab, err := s.tabs.ValidateConversationTab(tab)
	if err != nil {
		return err
	}
	if tab != db.TabInbox && tab != db.TabArchive {
		return errCustomTabInV2
	}
	ids, err = s.resolve(ids...)
	if err != nil {
		return err
	}
	return s.v2.V2Store.SetConversationsArchived(ids, tab == db.TabArchive)
}

func (s v2ConversationState) MarkConversationRead(id string) error {
	ids, err := s.resolve(id)
	if err != nil {
		return err
	}
	return s.v2.V2Store.MarkConversationRead(ids[0])
}

func (s v2ConversationState) MarkConversationReadUpTo(id string, upToMS int64) error {
	ids, err := s.resolve(id)
	if err != nil {
		return err
	}
	return s.v2.V2Store.MarkConversationReadUpTo(ids[0], upToMS)
}

// resolve returns the v2 IDs of conversations named by a v2 ID or by the older
// remote ID.
func (s v2ConversationState) resolve(ids ...string) ([]string, error) {
	resolved := make([]string, len(ids))
	for i, id := range ids {
		conversation, err := s.reads.GetConversation(id)
		if err != nil {
			return nil, err
		}
		resolved[i] = conversation.ConversationID
	}
	return resolved, nil
}

// conversationStateError answers a change that was not stored: 404 for an
// unknown conversation, 409 for a custom tab in v2, else the route's status.
func conversationStateError(w http.ResponseWriter, action string, err error, status int) {
	switch {
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, sqlite.ErrNotFound):
		httpError(w, "conversation not found", http.StatusNotFound)
	case errors.Is(err, errCustomTabInV2):
		httpError(w, err.Error(), http.StatusConflict)
	default:
		httpError(w, action+": "+err.Error(), status)
	}
}
