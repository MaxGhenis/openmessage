package v2read

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// ListConversations returns the newest limit v2 conversations and every older
// favorite, in cross-account recency order.
func (s *Source) ListConversations(limit int) ([]*db.Conversation, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	conversations, err := s.store.ListConversationsByRecencyAllAccounts(limit)
	if err != nil {
		return nil, err
	}
	return s.mapConversations("list conversations", conversations...)
}

// SearchConversationsByMetadata is the v2 counterpart of the legacy metadata
// search: a bounded title/participant substring match in SQL, mapping only the
// hits (at most limit) rather than the whole conversation list.
func (s *Source) SearchConversationsByMetadata(query string, limit int) ([]*db.Conversation, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	conversations, err := s.store.SearchConversationsByName(query, limit)
	if err != nil {
		return nil, err
	}
	return s.mapConversations("search conversations", conversations...)
}

// GetConversation returns one v2 conversation as the canonical legacy DTO.
// The id may be a v2 conversation ID or a legacy remote conversation ID; the
// returned DTO always carries the canonical v2 ID.
func (s *Source) GetConversation(id string) (*db.Conversation, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	conversation, err := s.store.GetConversation(s.resolveConversationID(id))
	if errors.Is(err, sqlite.ErrNotFound) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	mapped, err := s.mapConversations(fmt.Sprintf("get conversation %q", id), conversation)
	if err != nil {
		return nil, err
	}
	return mapped[0], nil
}

// mapConversations converts conversations to the legacy DTO, with one query for
// all their unread counts and one for the times of their last incoming messages.
func (s *Source) mapConversations(action string, conversations ...sqlite.Conversation) ([]*db.Conversation, error) {
	accounts, err := s.accountIndex()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	ids := make([]string, len(conversations))
	for i, conversation := range conversations {
		ids[i] = conversation.ConversationID
	}
	unread, err := s.store.UnreadCounts(ids)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	lastIncoming, err := s.store.LastIncomingTimes(ids)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	mapped := make([]*db.Conversation, 0, len(conversations))
	for _, conversation := range conversations {
		dto, err := s.mapConversation(conversation, accounts)
		if err != nil {
			return nil, err
		}
		dto.UnreadCount = unread[conversation.ConversationID]
		at := lastIncoming[conversation.ConversationID]
		dto.LastIncomingTS = &at
		mapped = append(mapped, dto)
	}
	return mapped, nil
}
