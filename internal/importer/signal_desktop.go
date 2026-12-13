package importer

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/pbkdf2"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

var (
	signalDesktopDefaultDir = filepath.Join(os.Getenv("HOME"), "Library", "Application Support", "Signal")
	signalDesktopLookPath   = exec.LookPath
	// runSignalDesktopHelper returns the helper's stdout, the JSON export.
	// On failure the *exec.ExitError carries stderr separately.
	runSignalDesktopHelper = func(ctx context.Context, helperPath, nodePath string, args ...string) ([]byte, error) {
		commandArgs := append([]string{helperPath}, args...)
		cmd := exec.CommandContext(ctx, nodePath, commandArgs...)
		return cmd.Output()
	}
	runSignalSafeStoragePassword = func(ctx context.Context) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "security", "find-generic-password", "-s", "Signal Safe Storage", "-w")
		return cmd.Output()
	}
	signalDesktopNodePathFn    = signalDesktopNodePath
	signalDesktopAddonPathFn   = signalDesktopAddonPath
	signalDesktopSQLKeyFn      = signalDesktopSQLKey
	writeSignalDesktopHelperFn = writeSignalDesktopHelper
)

//go:embed signal_desktop_export.cjs
var signalDesktopExportFS embed.FS

const (
	signalDesktopHelperTimeout = 30 * time.Second
	signalAttachmentPrefix     = "signallocal:"
)

// SignalDesktop imports historical messages from Signal Desktop's local archive.
type SignalDesktop struct {
	// SupportDir overrides the default Signal Desktop support directory.
	SupportDir string
	// SignalConfigDir optionally points to signal-cli's config directory so
	// missing remote signalatt: attachments can be repaired from Desktop copies.
	SignalConfigDir string
	// MyName is the local display name for outgoing messages.
	MyName string
	// MyAddress is the account identifier (usually phone number) to use for outgoing messages.
	MyAddress string
	// SinceMS limits the import to messages at or after this Unix millisecond timestamp.
	// When zero, the importer auto-detects the latest imported Signal timestamp and only imports newer rows.
	// Negative means force a full import.
	SinceMS int64
}

type signalDesktopExport struct {
	Conversations []signalDesktopConversationRow `json:"conversations"`
	Messages      []signalDesktopMessageRow      `json:"messages"`
}

type signalDesktopConversationRow struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	Name              string `json:"name"`
	ProfileName       string `json:"profile_name"`
	ProfileFamilyName string `json:"profile_family_name"`
	ProfileFullName   string `json:"profile_full_name"`
	E164              string `json:"e164"`
	ServiceID         string `json:"service_id"`
	GroupID           string `json:"group_id"`
	Members           string `json:"members"`
	ActiveAt          int64  `json:"active_at"`
}

type signalDesktopMessageRow struct {
	ID                  string `json:"id"`
	ConversationID      string `json:"conversation_id"`
	Type                string `json:"type"`
	Body                string `json:"body"`
	SentAt              int64  `json:"sent_at"`
	ReceivedAt          int64  `json:"received_at"`
	Source              string `json:"source"`
	SourceServiceID     string `json:"source_service_id"`
	QuoteJSON           string `json:"quote_json"`
	ReactionsJSON       string `json:"reactions_json"`
	EditHistoryJSON     string `json:"edit_history_json"`
	ContentType         string `json:"content_type"`
	AttachmentPath      string `json:"attachment_path"`
	AttachmentEncrypted bool   `json:"attachment_encrypted"`
	FileName            string `json:"file_name"`
	Caption             string `json:"caption"`
}

type signalDesktopIdentity struct {
	Address string
	Name    string
}

type signalDesktopQuote struct {
	ID        int64  `json:"id"`
	AuthorAci string `json:"authorAci"`
	Author    string `json:"author"`
	Text      string `json:"text"`
}

type signalDesktopReaction struct {
	Emoji     string `json:"emoji"`
	FromID    string `json:"fromId"`
	Timestamp int64  `json:"timestamp,omitempty"`
}

type signalDesktopActorReaction struct {
	ActorKey  string
	Actor     string
	Emoji     string
	Timestamp int64
}

type signalStoredReaction = db.SignalStoredReaction

func (s *SignalDesktop) ImportFromDB(store *db.Store) (*ImportResult, error) {
	supportDir := strings.TrimSpace(s.SupportDir)
	if supportDir == "" {
		supportDir = signalDesktopDefaultDir
	}
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("Signal Desktop database not found at %s", dbPath)
	}

	sinceMS := s.SinceMS
	if sinceMS < 0 {
		sinceMS = 0
	} else if sinceMS == 0 {
		// Incremental window anchored on the latest RECEIVED ts, not the
		// latest overall ts. If we anchored on the latter, a recent user
		// outgoing would advance the window past incoming messages that
		// the live signal-cli WebSocket missed during restart gaps. Using
		// the latest incoming keeps the window covering any inbound drift
		// without paying for a full scan every poll.
		if latest, err := store.LatestReceivedTimestamp("signal"); err == nil && latest > 0 {
			sinceMS = latest - 5*60*1000
		}
	}

	exported, err := s.exportDesktopArchive(supportDir, dbPath, sinceMS)
	if err != nil {
		return nil, err
	}

	byConversation := make(map[string]signalDesktopConversationRow, len(exported.Conversations))
	byServiceID := map[string]signalDesktopIdentity{}
	byE164 := map[string]signalDesktopIdentity{}
	for _, convo := range exported.Conversations {
		byConversation[convo.ID] = convo
		if !strings.EqualFold(strings.TrimSpace(convo.Type), "private") {
			continue
		}
		identity := signalDesktopIdentity{
			Address: signalDesktopBestAddress(convo),
			Name:    signalDesktopDisplayName(convo),
		}
		if id := strings.TrimSpace(convo.ServiceID); id != "" {
			byServiceID[id] = identity
		}
		if number := strings.TrimSpace(convo.E164); number != "" {
			byE164[number] = identity
		}
	}

	referenced := map[string]struct{}{}
	latestByConversation := map[string]int64{}
	for _, row := range exported.Messages {
		rawConvoID := strings.TrimSpace(row.ConversationID)
		if rawConvoID == "" {
			continue
		}
		if _, ok := byConversation[rawConvoID]; !ok {
			continue
		}
		referenced[rawConvoID] = struct{}{}
		ts := signalDesktopMessageTimestamp(row)
		if ts > latestByConversation[rawConvoID] {
			latestByConversation[rawConvoID] = ts
		}
	}

	result := &ImportResult{}
	for rawConvoID := range referenced {
		rawConvo := byConversation[rawConvoID]
		conversationID, conversation, ok := s.openMessageConversation(rawConvo, latestByConversation[rawConvoID], byServiceID, byE164)
		if !ok {
			continue
		}
		existing, _ := store.GetConversation(conversationID)
		if existing == nil {
			result.ConversationsCreated++
		}
		if err := store.UpsertConversation(conversation); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("conversation %s: %v", rawConvoID, err))
		}
	}

	// Process rows lacking sent_at before verified sent_at rows so legacy
	// unverified signal:local rows migrate cleanly onto signal:received
	// before verified outgoing rows reconcile against those timestamps.
	orderedMessages := make([]signalDesktopMessageRow, 0, len(exported.Messages))
	for _, row := range exported.Messages {
		if row.SentAt <= 0 {
			orderedMessages = append(orderedMessages, row)
		}
	}
	for _, row := range exported.Messages {
		if row.SentAt > 0 {
			orderedMessages = append(orderedMessages, row)
		}
	}

	for _, row := range orderedMessages {
		rawConvo, ok := byConversation[strings.TrimSpace(row.ConversationID)]
		if !ok {
			continue
		}
		msg, matchMediaRef, bodySynthesized, desktopReactions, err := s.buildSignalDesktopMessage(supportDir, rawConvo, row, byServiceID, byE164)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
			continue
		}
		if msg == nil {
			continue
		}
		editEntries := parseSignalDesktopEditHistory(row.EditHistoryJSON)
		editHistory := make([]db.SignalDesktopEditEntry, 0, len(editEntries))
		for _, entry := range editEntries {
			editHistory = append(editHistory, db.SignalDesktopEditEntry{
				Body:      entry.Body,
				Timestamp: entry.Timestamp,
			})
		}
		initialState := &db.SignalSyncState{
			EditCount:            len(editEntries),
			LiveEditedAtMS:       signalDesktopCurrentEditTimestamp(editEntries, msg.Body, bodySynthesized),
			BodySynthesized:      bodySynthesized,
			BodySynthesizedKnown: true,
			Reactions:            desktopReactionStateMap(desktopReactions),
		}
		hasDesktopMedia := matchMediaRef != "" || strings.TrimSpace(row.ContentType) != ""
		imported, updated, err := store.ReconcileSignalDesktopMessageWithOptions(
			msg,
			db.SignalDesktopReconcileOptions{
				MatchMediaID:       matchMediaRef,
				DesktopEditHistory: editHistory,
				HasSentAt:          row.SentAt > 0,
				HasDesktopMedia:    hasDesktopMedia,
				DesktopContentType: strings.TrimSpace(row.ContentType),
				InitialState:       initialState,
			},
			func(existing, canonical *db.Message, existingState, canonicalState, state *db.SignalSyncState, hasMessage func(string) bool) (bool, string, *db.SignalSyncState) {
				if existing != nil && canonical != nil && existing.MessageID != canonical.MessageID {
					merged := *canonical
					mergedState := cloneSignalSyncStateLocal(state, canonical.MessageID)
					foldLocalSignalIntoCanonical(&merged, existing, canonicalState, existingState, mergedState, s.SignalConfigDir, row.AttachmentEncrypted, hasMessage)
					_, nextState := mergeSignalDesktopMessage(&merged, msg, row.SentAt, row.EditHistoryJSON, bodySynthesized, hasDesktopMedia, desktopReactions, s.SignalConfigDir, mergedState, hasMessage)
					return true, existing.MessageID, nextState
				}
				target := existing
				if canonical != nil {
					target = canonical
				}
				changed, nextState := mergeSignalDesktopMessage(target, msg, row.SentAt, row.EditHistoryJSON, bodySynthesized, hasDesktopMedia, desktopReactions, s.SignalConfigDir, state, hasMessage)
				return changed, "", nextState
			},
		)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
			continue
		}
		if imported {
			result.MessagesImported++
		} else {
			result.MessagesDuplicate++
			if updated {
				result.MessagesUpdated++
			}
		}
	}

	return result, nil
}

func isSignalMediaPlaceholder(body string) bool {
	switch strings.TrimSpace(body) {
	case "[Attachment]", "[Photo]", "[Video]", "[Audio]":
		return true
	default:
		return false
	}
}

func signalMessageBodyIsPlaceholder(msg *db.Message, st *db.SignalSyncState) bool {
	if msg == nil {
		return true
	}
	trimmed := strings.TrimSpace(msg.Body)
	if trimmed == "" {
		return true
	}
	if st != nil && st.BodySynthesizedKnown {
		return st.BodySynthesized
	}
	return trimmed == "[Unsupported Signal message]"
}

func cloneSignalSyncStateLocal(st *db.SignalSyncState, messageID string) *db.SignalSyncState {
	out := &db.SignalSyncState{
		MessageID: messageID,
		Reactions: map[string]db.SignalReactionState{},
	}
	if st == nil {
		return out
	}
	*out = *st
	out.MessageID = messageID
	out.Reactions = make(map[string]db.SignalReactionState, len(st.Reactions))
	for k, v := range st.Reactions {
		out.Reactions[k] = v
	}
	return out
}

func sanitizeSignalDesktopAttachmentID(id string) string {
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func existingSignalMediaNeedsRepair(mediaID, signalConfigDir string) bool {
	trimmed := strings.TrimSpace(mediaID)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, signalAttachmentPrefix) {
		raw := strings.TrimSpace(strings.TrimPrefix(trimmed, signalAttachmentPrefix))
		decoded, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil {
			return true
		}
		path := strings.TrimSpace(string(decoded))
		if path == "" {
			return true
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return true
		}
		return false
	}
	const signalRemotePrefix = "signalatt:"
	if strings.HasPrefix(trimmed, signalRemotePrefix) {
		dir := strings.TrimSpace(signalConfigDir)
		if dir == "" {
			return false
		}
		attID := strings.TrimSpace(strings.TrimPrefix(trimmed, signalRemotePrefix))
		if attID == "" {
			return true
		}
		attachmentsDir := filepath.Join(filepath.Clean(dir), "attachments")
		candidates := []string{attID}
		if sanitized := sanitizeSignalDesktopAttachmentID(attID); sanitized != attID {
			candidates = append(candidates, sanitized)
		}
		for _, candidate := range candidates {
			base := filepath.Base(candidate)
			if base == "." || base == ".." || base == string(filepath.Separator) || base != candidate {
				continue
			}
			if info, err := os.Stat(filepath.Join(attachmentsDir, base)); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
				return false
			}
		}
		return true
	}
	return false
}

func foldLocalSignalIntoCanonical(canonical, local *db.Message, canonState, localState, mergedState *db.SignalSyncState, signalConfigDir string, attachmentEncrypted bool, hasMessage func(string) bool) {
	if canonical == nil || local == nil {
		return
	}
	if strings.TrimSpace(canonical.SenderName) == "" {
		canonical.SenderName = local.SenderName
	}
	if strings.TrimSpace(canonical.SenderNumber) == "" {
		canonical.SenderNumber = local.SenderNumber
	}
	if local.MentionsMe {
		canonical.MentionsMe = true
	}
	canonIsPlaceholder := signalMessageBodyIsPlaceholder(canonical, canonState)
	localIsPlaceholder := signalMessageBodyIsPlaceholder(local, localState)
	unverifiedMediaPlaceholder := !local.Edited &&
		(localState == nil || !localState.SentAtVerified) &&
		(localState == nil || !localState.BodySynthesizedKnown) &&
		isSignalMediaPlaceholder(local.Body)
	if strings.TrimSpace(local.Body) != "" &&
		(strings.TrimSpace(canonical.Body) == "" || (!unverifiedMediaPlaceholder && canonIsPlaceholder && !localIsPlaceholder)) {
		canonical.Body = local.Body
		if mergedState != nil {
			if localState != nil && localState.BodySynthesizedKnown {
				mergedState.BodySynthesized = localState.BodySynthesized
				mergedState.BodySynthesizedKnown = true
			} else if !isSignalMediaPlaceholder(local.Body) {
				mergedState.BodySynthesized = false
				mergedState.BodySynthesizedKnown = true
			} else {
				mergedState.BodySynthesized = false
				mergedState.BodySynthesizedKnown = false
			}
		}
	}
	if strings.TrimSpace(canonical.Status) == "" || strings.EqualFold(strings.TrimSpace(canonical.Status), "sending") {
		if strings.TrimSpace(local.Status) != "" {
			canonical.Status = local.Status
		}
	}
	if !attachmentEncrypted && existingSignalMediaNeedsRepair(canonical.MediaID, signalConfigDir) && !existingSignalMediaNeedsRepair(local.MediaID, signalConfigDir) {
		canonical.MediaID = local.MediaID
		canonical.MimeType = firstNonEmpty(local.MimeType, canonical.MimeType)
		canonical.DecryptionKey = local.DecryptionKey
	}
	if local.Edited {
		canonical.Edited = true
	}
	canonical.Reactions = db.MergeSignalReactionsJSONByActor(canonical.Reactions, local.Reactions, mergedState)
	if strings.TrimSpace(local.ReplyToID) != "" &&
		(strings.TrimSpace(canonical.ReplyToID) == "" || (hasMessage != nil && !hasMessage(canonical.ReplyToID) && hasMessage(local.ReplyToID))) {
		canonical.ReplyToID = local.ReplyToID
	}
	db.CopySignalTranscript(canonical, local)
}

type signalDesktopEditHistoryEntry struct {
	Body      string `json:"body"`
	Timestamp int64  `json:"timestamp,omitempty"`
}

func parseSignalDesktopEditHistory(editHistoryJSON string) []signalDesktopEditHistoryEntry {
	trimmedHistory := strings.TrimSpace(editHistoryJSON)
	if trimmedHistory == "" || trimmedHistory == "null" {
		return nil
	}
	var entries []signalDesktopEditHistoryEntry
	if err := json.Unmarshal([]byte(trimmedHistory), &entries); err != nil {
		return nil
	}
	return entries
}

func maxSignalDesktopEditHistoryTimestamp(entries []signalDesktopEditHistoryEntry) int64 {
	var maxTS int64
	for _, entry := range entries {
		if entry.Timestamp > maxTS {
			maxTS = entry.Timestamp
		}
	}
	return maxTS
}

func signalDesktopCurrentEditTimestamp(entries []signalDesktopEditHistoryEntry, currentBody string, bodySynthesized bool) int64 {
	trimmedCurrent := strings.TrimSpace(currentBody)
	var matchedMax int64
	foundMatch := false
	for _, entry := range entries {
		entryBody := strings.TrimSpace(entry.Body)
		if entryBody != trimmedCurrent && !(bodySynthesized && entryBody == "") {
			continue
		}
		if !foundMatch || entry.Timestamp > matchedMax {
			matchedMax = entry.Timestamp
			foundMatch = true
		}
	}
	if foundMatch {
		return matchedMax
	}
	return maxSignalDesktopEditHistoryTimestamp(entries)
}

func signalDesktopEditAdvancesPastLive(entries []signalDesktopEditHistoryEntry, existingBody string, liveEditedAtMS int64, allowPreUpgradeEmptyOrigin bool) bool {
	trimmedExisting := strings.TrimSpace(existingBody)
	if trimmedExisting == "" {
		return false
	}
	foundBody := false
	for _, entry := range entries {
		entryBody := strings.TrimSpace(entry.Body)
		if entryBody != trimmedExisting && !(allowPreUpgradeEmptyOrigin && entryBody == "") {
			continue
		}
		foundBody = true
		if liveEditedAtMS <= 0 || entry.Timestamp >= liveEditedAtMS {
			return true
		}
	}
	return foundBody && liveEditedAtMS <= 0
}

// mergeSignalDesktopMessage reconciles an incoming Signal Desktop row against an
// existing stored row so re-imports preserve live bridge metadata (identity,
// local "Me" sender name, mentions flag, non-sending status, media refs,
// reply targets, reaction freshness, and live body edits) and reports whether
// any stored message column changed alongside updated Signal sync state.
func mergeSignalDesktopMessage(
	existing, incoming *db.Message,
	rowSentAt int64,
	editHistoryJSON string,
	bodySynthesized bool,
	hasDesktopMedia bool,
	desktopReactions []signalDesktopActorReaction,
	signalConfigDir string,
	state *db.SignalSyncState,
	hasMessage func(string) bool,
) (bool, *db.SignalSyncState) {
	if existing == nil || incoming == nil {
		return true, nil
	}
	if state == nil {
		state = &db.SignalSyncState{
			MessageID: existing.MessageID,
			Reactions: map[string]db.SignalReactionState{},
		}
	}
	reconciledFromDifferentID := incoming.MessageID != existing.MessageID
	incoming.MessageID = existing.MessageID
	if reconciledFromDifferentID && rowSentAt > 0 && existing.MessageID == "signal:"+strconv.FormatInt(rowSentAt, 10) {
		incoming.TimestampMS = rowSentAt
	} else if existing.TimestampMS > 0 {
		incoming.TimestampMS = existing.TimestampMS
	}
	if strings.TrimSpace(incoming.SourcePlatform) == "" {
		incoming.SourcePlatform = existing.SourcePlatform
	}
	if (incoming.IsFromMe && strings.TrimSpace(existing.SenderName) != "") || strings.TrimSpace(incoming.SenderName) == "" {
		incoming.SenderName = existing.SenderName
	}
	if strings.TrimSpace(incoming.SenderNumber) == "" {
		incoming.SenderNumber = existing.SenderNumber
	}
	if existing.MentionsMe {
		incoming.MentionsMe = true
	}

	editEntries := parseSignalDesktopEditHistory(editHistoryJSON)
	desktopEditCount := len(editEntries)
	existingIsPlaceholder := signalMessageBodyIsPlaceholder(existing, state)
	bodyFromExisting := false
	bodyReplacedByDesktop := false
	allowPreUpgradeEmptyOrigin := !existing.Edited &&
		!state.BodySynthesizedKnown &&
		state.EditCount == 0 &&
		state.LiveEditedAtMS == 0 &&
		(hasDesktopMedia || strings.TrimSpace(existing.MediaID) != "" || strings.TrimSpace(existing.MimeType) != "") &&
		isSignalMediaPlaceholder(existing.Body)
	preUpgradeEditedWithoutSyncState := existing.Edited && state.LiveEditedAtMS == 0
	currentEditTS := signalDesktopCurrentEditTimestamp(editEntries, incoming.Body, bodySynthesized)
	if strings.TrimSpace(incoming.Body) == "" ||
		(bodySynthesized && strings.TrimSpace(existing.Body) != "" && !existingIsPlaceholder) {
		incoming.Body = existing.Body
		bodyFromExisting = true
	} else if strings.TrimSpace(existing.Body) != "" &&
		!existingIsPlaceholder &&
		strings.TrimSpace(existing.Body) != strings.TrimSpace(incoming.Body) {
		desktopIsOlderThanLive := currentEditTS > 0 && state.LiveEditedAtMS > 0 && currentEditTS < state.LiveEditedAtMS
		if preUpgradeEditedWithoutSyncState ||
			desktopIsOlderThanLive ||
			desktopEditCount < state.EditCount ||
			!signalDesktopEditAdvancesPastLive(editEntries, existing.Body, state.LiveEditedAtMS, allowPreUpgradeEmptyOrigin) {
			incoming.Body = existing.Body
			bodyFromExisting = true
		} else {
			bodyReplacedByDesktop = true
		}
	} else if strings.TrimSpace(existing.Body) != strings.TrimSpace(incoming.Body) {
		bodyReplacedByDesktop = true
	}

	nextState := &db.SignalSyncState{
		MessageID:            incoming.MessageID,
		LiveEditedAtMS:       state.LiveEditedAtMS,
		EditCount:            state.EditCount,
		SentAtVerified:       state.SentAtVerified,
		BodySynthesized:      state.BodySynthesized,
		BodySynthesizedKnown: state.BodySynthesizedKnown,
		Reactions:            map[string]db.SignalReactionState{},
	}
	if bodyReplacedByDesktop || (!bodyFromExisting && !bodySynthesized) {
		nextState.BodySynthesized = bodySynthesized
		nextState.BodySynthesizedKnown = true
	} else if bodyFromExisting && strings.TrimSpace(existing.Body) != "" {
		if state.BodySynthesizedKnown || !isSignalMediaPlaceholder(existing.Body) {
			nextState.BodySynthesized = existingIsPlaceholder
			nextState.BodySynthesizedKnown = true
		}
	} else if !nextState.BodySynthesizedKnown && bodySynthesized && existingIsPlaceholder {
		nextState.BodySynthesized = true
		nextState.BodySynthesizedKnown = true
	}
	if !bodyFromExisting && !preUpgradeEditedWithoutSyncState {
		if desktopEditCount > nextState.EditCount {
			nextState.EditCount = desktopEditCount
		}
		if currentEditTS > nextState.LiveEditedAtMS {
			nextState.LiveEditedAtMS = currentEditTS
		}
	}
	incoming.Edited = existing.Edited || (!bodyFromExisting && desktopEditCount > 0)

	if strings.TrimSpace(existing.Status) != "" && !strings.EqualFold(strings.TrimSpace(existing.Status), "sending") {
		incoming.Status = existing.Status
	}
	if strings.TrimSpace(existing.MediaID) != "" {
		if strings.TrimSpace(incoming.MediaID) != "" && existingSignalMediaNeedsRepair(existing.MediaID, signalConfigDir) {
			incoming.MimeType = firstNonEmpty(incoming.MimeType, existing.MimeType)
			incoming.DecryptionKey = ""
		} else {
			incoming.MediaID = existing.MediaID
			if strings.TrimSpace(existing.MimeType) != "" {
				incoming.MimeType = existing.MimeType
			}
			if strings.TrimSpace(existing.DecryptionKey) != "" && strings.TrimSpace(incoming.DecryptionKey) == "" {
				incoming.DecryptionKey = existing.DecryptionKey
			}
		}
	} else if strings.TrimSpace(existing.MimeType) != "" {
		incoming.MimeType = existing.MimeType
	}

	mergedReactions, nextReactionState := mergeSignalReactions(existing.Reactions, desktopReactions, state)
	if storedReactionsEquivalent(existing.Reactions, mergedReactions) {
		incoming.Reactions = existing.Reactions
	} else {
		incoming.Reactions = mergedReactions
	}
	nextState.Reactions = nextReactionState

	if strings.TrimSpace(existing.ReplyToID) != "" {
		replaceDanglingQuote := strings.TrimSpace(incoming.ReplyToID) != "" &&
			incoming.ReplyToID != existing.ReplyToID &&
			hasMessage != nil && !hasMessage(existing.ReplyToID) && hasMessage(incoming.ReplyToID)
		if !replaceDanglingQuote {
			incoming.ReplyToID = existing.ReplyToID
		}
	}
	if reconciledFromDifferentID || strings.TrimSpace(incoming.SourceID) == "" {
		incoming.SourceID = existing.SourceID
	}

	changed := existing.ConversationID != incoming.ConversationID ||
		existing.SenderName != incoming.SenderName ||
		existing.SenderNumber != incoming.SenderNumber ||
		existing.Body != incoming.Body ||
		existing.TimestampMS != incoming.TimestampMS ||
		existing.Status != incoming.Status ||
		existing.IsFromMe != incoming.IsFromMe ||
		existing.MentionsMe != incoming.MentionsMe ||
		existing.MediaID != incoming.MediaID ||
		existing.MimeType != incoming.MimeType ||
		existing.DecryptionKey != incoming.DecryptionKey ||
		existing.Reactions != incoming.Reactions ||
		existing.ReplyToID != incoming.ReplyToID ||
		existing.Edited != incoming.Edited ||
		existing.SourcePlatform != incoming.SourcePlatform ||
		existing.SourceID != incoming.SourceID
	return changed, nextState
}

func (s *SignalDesktop) exportDesktopArchive(supportDir, dbPath string, sinceMS int64) (*signalDesktopExport, error) {
	nodePath, err := signalDesktopNodePathFn()
	if err != nil {
		return nil, err
	}
	addonPath, err := signalDesktopAddonPathFn()
	if err != nil {
		return nil, err
	}
	sqlKey, err := signalDesktopSQLKeyFn(filepath.Join(supportDir, "config.json"))
	if err != nil {
		return nil, err
	}
	helperPath, cleanup, err := writeSignalDesktopHelperFn()
	if err != nil {
		return nil, err
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), signalDesktopHelperTimeout)
	defer cancel()
	output, err := runSignalDesktopHelper(
		ctx,
		helperPath,
		nodePath,
		dbPath,
		sqlKey,
		addonPath,
		strconv.FormatInt(sinceMS, 10),
	)
	if err != nil {
		// Never put stdout in the error: it is the export, every message
		// body in it, and import_messages hands errors to the model
		// verbatim, without the untrusted-content preamble.
		return nil, fmt.Errorf("export Signal Desktop archive: %w%s", err, signalDesktopHelperStderr(err))
	}

	var exported signalDesktopExport
	if err := json.Unmarshal(output, &exported); err != nil {
		return nil, fmt.Errorf("decode Signal Desktop export: %w", err)
	}
	return &exported, nil
}

// signalDesktopHelperStderrLimit caps how much of the helper's stderr an
// export error carries.
const signalDesktopHelperStderrLimit = 2000

// signalDesktopHelperStderr returns ": <stderr>" from a failed helper run,
// capped, or "" when the error carries none.
func signalDesktopHelperStderr(err error) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return ""
	}
	stderr := strings.TrimSpace(string(exitErr.Stderr))
	if stderr == "" {
		return ""
	}
	if len(stderr) > signalDesktopHelperStderrLimit {
		cut := signalDesktopHelperStderrLimit
		for cut > 0 && !utf8.RuneStart(stderr[cut]) {
			cut--
		}
		stderr = stderr[:cut] + "…"
	}
	return ": " + stderr
}

func (s *SignalDesktop) openMessageConversation(raw signalDesktopConversationRow, latestTS int64, byServiceID, byE164 map[string]signalDesktopIdentity) (string, *db.Conversation, bool) {
	openID := signalDesktopConversationID(raw)
	if openID == "" {
		return "", nil, false
	}
	participantsJSON := "[]"
	if strings.EqualFold(strings.TrimSpace(raw.Type), "group") {
		participants := make([]map[string]string, 0)
		for _, memberID := range strings.Fields(raw.Members) {
			identity := signalDesktopResolveIdentity(memberID, byServiceID, byE164)
			address := strings.TrimSpace(identity.Address)
			if address == "" {
				address = strings.TrimSpace(memberID)
			}
			name := strings.TrimSpace(identity.Name)
			if name == "" {
				name = address
			}
			participants = append(participants, map[string]string{
				"name":   name,
				"number": address,
			})
		}
		if data, err := json.Marshal(participants); err == nil {
			participantsJSON = string(data)
		}
	} else {
		address := signalDesktopBestAddress(raw)
		if address == "" {
			address = strings.TrimSpace(raw.ID)
		}
		name := signalDesktopDisplayName(raw)
		if data, err := json.Marshal([]map[string]string{{
			"name":   name,
			"number": address,
		}}); err == nil {
			participantsJSON = string(data)
		}
	}
	lastTS := latestTS
	if raw.ActiveAt > lastTS {
		lastTS = raw.ActiveAt
	}
	return openID, &db.Conversation{
		ConversationID: openID,
		Name:           signalDesktopDisplayName(raw),
		IsGroup:        strings.EqualFold(strings.TrimSpace(raw.Type), "group"),
		Participants:   participantsJSON,
		LastMessageTS:  lastTS,
		UnreadCount:    0,
		SourcePlatform: "signal",
	}, true
}

func (s *SignalDesktop) buildSignalDesktopMessage(
	supportDir string,
	rawConvo signalDesktopConversationRow,
	row signalDesktopMessageRow,
	byServiceID, byE164 map[string]signalDesktopIdentity,
) (*db.Message, string, bool, []signalDesktopActorReaction, error) {
	conversationID := signalDesktopConversationID(rawConvo)
	if conversationID == "" {
		return nil, "", false, nil, nil
	}
	timestamp := signalDesktopMessageTimestamp(row)
	if timestamp <= 0 {
		return nil, "", false, nil, nil
	}

	isOutgoing := strings.EqualFold(strings.TrimSpace(row.Type), "outgoing")
	body := strings.TrimSpace(row.Body)
	if body == "" {
		body = strings.TrimSpace(row.Caption)
	}
	bodySynthesized := false
	if body == "" && strings.TrimSpace(row.ContentType) != "" {
		body = signalDesktopAttachmentPlaceholder(row.ContentType)
		bodySynthesized = true
	}
	if body == "" {
		body = "[Attachment]"
		bodySynthesized = true
	}

	myName := strings.TrimSpace(s.MyName)
	if myName == "" {
		myName = "Me"
	}
	myAddress := strings.TrimSpace(s.MyAddress)

	senderName := myName
	senderAddress := myAddress
	if !isOutgoing {
		rawSender := firstNonEmpty(strings.TrimSpace(row.Source), strings.TrimSpace(row.SourceServiceID))
		if rawSender == "" && !strings.EqualFold(strings.TrimSpace(rawConvo.Type), "group") {
			rawSender = signalDesktopBestAddress(rawConvo)
		}
		identity := signalDesktopResolveIdentity(rawSender, byServiceID, byE164)
		senderAddress = firstNonEmpty(identity.Address, rawSender)
		senderName = firstNonEmpty(identity.Name, signalDesktopDisplayName(rawConvo), senderAddress)
	}

	replyToID := signalDesktopReplyToID(conversationID, row.QuoteJSON, byServiceID, byE164, myAddress)
	reactionsJSON, actorReactions, err := signalDesktopStoredReactions(row.ReactionsJSON, byServiceID, byE164)
	if err != nil {
		return nil, "", false, nil, err
	}

	messageID, sourceID := signalDesktopMessageIDs(conversationID, senderAddress, timestamp, body, isOutgoing)
	if row.SentAt <= 0 {
		if isOutgoing {
			// An outgoing Desktop row lacking sent_at holds only its received time,
			// so it must not masquerade as a Signal local send or sent-time match.
			sourceID = v2keys.SignalReceivedSourceID(conversationID, "me", timestamp)
			messageID = "signal:" + sourceID
		} else {
			// The Desktop row has no sent time, so timestamp is when it was
			// received. Signal names a message by its sender and sent timestamp;
			// a hash of the received time is not that name, and a reaction sent to
			// it would target nothing. The source ID says so. The message ID stays
			// as it was, so a re-import rewrites the row an earlier import stored
			// under the unmarked hash instead of adding a second one.
			sourceID = v2keys.SignalReceivedSourceID(conversationID, senderAddress, timestamp)
		}
	}
	msg := &db.Message{
		MessageID:      messageID,
		ConversationID: conversationID,
		SenderName:     senderName,
		SenderNumber:   senderAddress,
		Body:           body,
		TimestampMS:    timestamp,
		Status:         map[bool]string{true: "sent", false: "received"}[isOutgoing],
		IsFromMe:       isOutgoing,
		Edited:         len(parseSignalDesktopEditHistory(row.EditHistoryJSON)) > 0,
		Reactions:      reactionsJSON,
		ReplyToID:      replyToID,
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}

	var matchMediaRef string
	if attachmentPath := strings.TrimSpace(row.AttachmentPath); attachmentPath != "" {
		fullPath := filepath.Join(supportDir, "attachments.noindex", filepath.FromSlash(attachmentPath))
		matchMediaRef = encodeSignalDesktopLocalAttachment(fullPath)
		if !row.AttachmentEncrypted {
			if info, err := os.Stat(fullPath); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
				msg.MediaID = matchMediaRef
				msg.MimeType = strings.TrimSpace(row.ContentType)
			}
		}
	}

	return msg, matchMediaRef, bodySynthesized, actorReactions, nil
}

func signalDesktopNodePath() (string, error) {
	if resolved, err := signalDesktopLookPath("node"); err == nil && strings.TrimSpace(resolved) != "" {
		return resolved, nil
	}
	for _, candidate := range []string{
		"/opt/homebrew/bin/node",
		"/usr/local/bin/node",
		"/opt/local/bin/node",
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", errors.New("Node.js is required for Signal Desktop history import")
}

func signalDesktopAddonPath() (string, error) {
	arch := "darwin-arm64"
	switch runtime.GOARCH {
	case "amd64":
		arch = "darwin-x64"
	}
	candidates := []string{
		filepath.Join("/Applications/Signal.app", "Contents", "Resources", "app.asar.unpacked", "node_modules", "@signalapp", "sqlcipher", "prebuilds", arch, "@signalapp+sqlcipher.node"),
		filepath.Join(os.Getenv("HOME"), "Applications", "Signal.app", "Contents", "Resources", "app.asar.unpacked", "node_modules", "@signalapp", "sqlcipher", "prebuilds", arch, "@signalapp+sqlcipher.node"),
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", errors.New("Signal Desktop SQLCipher addon not found")
}

func signalDesktopSQLKey(configPath string) (string, error) {
	rawConfig, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("read Signal config.json: %w", err)
	}
	var cfg struct {
		EncryptedKey string `json:"encryptedKey"`
	}
	if err := json.Unmarshal(rawConfig, &cfg); err != nil {
		return "", fmt.Errorf("decode Signal config.json: %w", err)
	}
	encryptedKeyHex := strings.TrimSpace(cfg.EncryptedKey)
	if encryptedKeyHex == "" {
		return "", errors.New("Signal config.json is missing encryptedKey")
	}
	encryptedKey, err := hex.DecodeString(encryptedKeyHex)
	if err != nil {
		return "", fmt.Errorf("decode Signal encrypted key: %w", err)
	}
	if len(encryptedKey) <= 3 || string(encryptedKey[:3]) != "v10" {
		return "", errors.New("unsupported Signal encrypted key format")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	safeStorageRaw, err := runSignalSafeStoragePassword(ctx)
	if err != nil {
		return "", fmt.Errorf("read Signal Safe Storage password: %w", err)
	}
	safeStorage := strings.TrimSpace(string(safeStorageRaw))
	if safeStorage == "" {
		return "", errors.New("Signal Safe Storage password is empty")
	}

	key := pbkdf2.Key([]byte(safeStorage), []byte("saltysalt"), 1003, 16, sha1.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("create AES cipher: %w", err)
	}
	ciphertext := encryptedKey[3:]
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return "", errors.New("invalid Signal encrypted key payload")
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, bytes.Repeat([]byte(" "), aes.BlockSize)).CryptBlocks(plaintext, ciphertext)
	plaintext, err = pkcs7Unpad(plaintext, aes.BlockSize)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(plaintext)), nil
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid PKCS7 data")
	}
	padding := int(data[len(data)-1])
	if padding == 0 || padding > blockSize || padding > len(data) {
		return nil, errors.New("invalid PKCS7 padding")
	}
	for _, b := range data[len(data)-padding:] {
		if int(b) != padding {
			return nil, errors.New("invalid PKCS7 padding bytes")
		}
	}
	return data[:len(data)-padding], nil
}

func writeSignalDesktopHelper() (string, func(), error) {
	content, err := signalDesktopExportFS.ReadFile("signal_desktop_export.cjs")
	if err != nil {
		return "", nil, fmt.Errorf("read embedded Signal helper: %w", err)
	}
	file, err := os.CreateTemp("", "openmessage-signal-desktop-*.cjs")
	if err != nil {
		return "", nil, fmt.Errorf("create Signal helper temp file: %w", err)
	}
	if _, err := file.Write(content); err != nil {
		file.Close()
		_ = os.Remove(file.Name())
		return "", nil, fmt.Errorf("write Signal helper temp file: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(file.Name())
		return "", nil, fmt.Errorf("close Signal helper temp file: %w", err)
	}
	return file.Name(), func() {
		_ = os.Remove(file.Name())
	}, nil
}

func signalDesktopConversationID(raw signalDesktopConversationRow) string {
	if strings.EqualFold(strings.TrimSpace(raw.Type), "group") {
		groupID := strings.TrimSpace(raw.GroupID)
		if groupID == "" {
			return ""
		}
		return "signal-group:" + groupID
	}
	address := signalDesktopBestAddress(raw)
	if address == "" {
		return ""
	}
	return "signal:" + address
}

func signalDesktopBestAddress(raw signalDesktopConversationRow) string {
	return firstNonEmpty(strings.TrimSpace(raw.E164), strings.TrimSpace(raw.ServiceID), strings.TrimSpace(raw.ID))
}

func signalDesktopDisplayName(raw signalDesktopConversationRow) string {
	if name := strings.TrimSpace(raw.Name); name != "" {
		return name
	}
	if full := strings.TrimSpace(raw.ProfileFullName); full != "" {
		return full
	}
	full := strings.TrimSpace(strings.Join([]string{
		strings.TrimSpace(raw.ProfileName),
		strings.TrimSpace(raw.ProfileFamilyName),
	}, " "))
	if full != "" {
		return full
	}
	return signalDesktopBestAddress(raw)
}

func signalDesktopResolveIdentity(value string, byServiceID, byE164 map[string]signalDesktopIdentity) signalDesktopIdentity {
	value = strings.TrimSpace(value)
	if value == "" {
		return signalDesktopIdentity{}
	}
	if identity, ok := byE164[value]; ok {
		return identity
	}
	if identity, ok := byServiceID[value]; ok {
		return identity
	}
	return signalDesktopIdentity{Address: value, Name: value}
}

func signalDesktopMessageTimestamp(row signalDesktopMessageRow) int64 {
	if row.SentAt > 0 {
		return row.SentAt
	}
	return row.ReceivedAt
}

func signalDesktopReplyToID(conversationID, quoteJSON string, byServiceID, byE164 map[string]signalDesktopIdentity, myAddress string) string {
	quoteJSON = strings.TrimSpace(quoteJSON)
	if quoteJSON == "" || quoteJSON == "null" {
		return ""
	}
	var quote signalDesktopQuote
	if err := json.Unmarshal([]byte(quoteJSON), &quote); err != nil {
		return ""
	}
	if quote.ID == 0 {
		return ""
	}
	identity := signalDesktopResolveIdentity(firstNonEmpty(quote.AuthorAci, quote.Author), byServiceID, byE164)
	author := firstNonEmpty(identity.Address, strings.TrimSpace(quote.AuthorAci), strings.TrimSpace(quote.Author), myAddress)
	if author == "" {
		author = "unknown"
	}
	// Reply target id uses (conv, author, quote.ID = sent-timestamp). Text
	// is intentionally excluded so that an edit to the quoted message
	// doesn't invalidate existing reply links.
	sum := sha1.Sum([]byte(strings.Join([]string{
		strings.TrimSpace(conversationID),
		strings.TrimSpace(author),
		strconv.FormatInt(quote.ID, 10),
	}, "\x1f")))
	return "signal:" + hex.EncodeToString(sum[:])
}

func signalDesktopStoredReactions(reactionsJSON string, byServiceID, byE164 map[string]signalDesktopIdentity) (string, []signalDesktopActorReaction, error) {
	reactionsJSON = strings.TrimSpace(reactionsJSON)
	if reactionsJSON == "" || reactionsJSON == "null" {
		return "", nil, nil
	}
	var items []signalDesktopReaction
	if err := json.Unmarshal([]byte(reactionsJSON), &items); err != nil {
		return "", nil, err
	}
	if len(items) == 0 {
		return "", nil, nil
	}
	byEmoji := map[string]*signalStoredReaction{}
	var actorReactions []signalDesktopActorReaction
	for _, item := range items {
		emoji := strings.TrimSpace(item.Emoji)
		if emoji == "" {
			continue
		}
		entry := byEmoji[emoji]
		if entry == nil {
			entry = &signalStoredReaction{Emoji: emoji}
			byEmoji[emoji] = entry
		}
		entry.Count++
		actor := signalDesktopResolveIdentity(item.FromID, byServiceID, byE164).Address
		if actor == "" {
			actor = strings.TrimSpace(item.FromID)
		}
		if actor != "" {
			entry.Actors = appendUnique(entry.Actors, actor)
			actorReactions = append(actorReactions, signalDesktopActorReaction{
				ActorKey:  db.NormalizeSignalReactionActorKey(actor),
				Actor:     actor,
				Emoji:     emoji,
				Timestamp: item.Timestamp,
			})
		}
	}
	if len(byEmoji) == 0 {
		return "", nil, nil
	}
	out := make([]signalStoredReaction, 0, len(byEmoji))
	for _, entry := range byEmoji {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Emoji < out[j].Emoji
	})
	data, err := json.Marshal(out)
	if err != nil {
		return "", nil, err
	}
	return string(data), actorReactions, nil
}

func desktopReactionStateMap(reactions []signalDesktopActorReaction) map[string]db.SignalReactionState {
	if len(reactions) == 0 {
		return nil
	}
	out := make(map[string]db.SignalReactionState, len(reactions))
	for _, r := range reactions {
		if r.ActorKey == "" {
			continue
		}
		out[r.ActorKey] = db.SignalReactionState{
			Source:      "desktop",
			Emoji:       r.Emoji,
			UpdatedAtMS: r.Timestamp,
		}
	}
	return out
}

type activeActorReaction = db.ActiveSignalActorReaction

func encodeSignalStoredReactions(byActor map[string]activeActorReaction, unattributed []signalStoredReaction) string {
	return db.EncodeSignalStoredReactions(byActor, unattributed)
}

func storedReactionsEquivalent(aJSON, bJSON string) bool {
	if strings.TrimSpace(aJSON) == strings.TrimSpace(bJSON) {
		return true
	}
	aList, errA := db.ParseSignalStoredReactions(aJSON)
	bList, errB := db.ParseSignalStoredReactions(bJSON)
	if errA != nil || errB != nil || len(aList) != len(bList) {
		return false
	}
	canon := func(items []signalStoredReaction) map[string]signalStoredReaction {
		m := make(map[string]signalStoredReaction, len(items))
		for _, item := range items {
			actors := append([]string(nil), item.Actors...)
			sort.Strings(actors)
			m[item.Emoji] = signalStoredReaction{Emoji: item.Emoji, Count: item.Count, Actors: actors}
		}
		return m
	}
	am, bm := canon(aList), canon(bList)
	if len(am) != len(bm) {
		return false
	}
	for k, va := range am {
		vb, ok := bm[k]
		if !ok || va.Count != vb.Count || len(va.Actors) != len(vb.Actors) {
			return false
		}
		for i := range va.Actors {
			if va.Actors[i] != vb.Actors[i] {
				return false
			}
		}
	}
	return true
}

func mergeSignalReactions(
	existingJSON string,
	desktopReactions []signalDesktopActorReaction,
	state *db.SignalSyncState,
) (string, map[string]db.SignalReactionState) {
	existingList, err := db.ParseSignalStoredReactions(existingJSON)
	if err != nil {
		return existingJSON, state.Reactions
	}

	var unattributed []signalStoredReaction
	activeByActor := map[string]activeActorReaction{}
	for _, item := range existingList {
		emoji := strings.TrimSpace(item.Emoji)
		if emoji == "" {
			continue
		}
		if len(item.Actors) == 0 {
			unattributed = append(unattributed, item)
			continue
		}
		itemActors := map[string]struct{}{}
		for _, actor := range item.Actors {
			key := db.NormalizeSignalReactionActorKey(actor)
			if key == "" {
				continue
			}
			itemActors[key] = struct{}{}
			activeByActor[key] = activeActorReaction{
				Actor: strings.TrimSpace(actor),
				Emoji: emoji,
			}
		}
		if extra := item.Count - len(itemActors); extra > 0 {
			unattributed = append(unattributed, signalStoredReaction{
				Emoji: emoji,
				Count: extra,
			})
		}
	}

	desktopByActor := map[string]signalDesktopActorReaction{}
	for _, r := range desktopReactions {
		if r.ActorKey == "" {
			continue
		}
		desktopByActor[r.ActorKey] = r
	}

	nextReactionState := map[string]db.SignalReactionState{}
	for k, v := range state.Reactions {
		nextReactionState[k] = v
	}

	allKeysMap := map[string]struct{}{}
	for k := range activeByActor {
		allKeysMap[k] = struct{}{}
	}
	for k := range desktopByActor {
		allKeysMap[k] = struct{}{}
	}
	for k := range nextReactionState {
		allKeysMap[k] = struct{}{}
	}
	newlyNamedByEmoji := map[string]int{}
	for k := range allKeysMap {
		liveMeta, hasState := nextReactionState[k]
		dEntry, inDesktop := desktopByActor[k]
		eEntry, inExisting := activeByActor[k]

		if inDesktop {
			if hasState && liveMeta.Source == "live" {
				if dEntry.Timestamp > 0 && liveMeta.UpdatedAtMS > 0 {
					if dEntry.Timestamp > liveMeta.UpdatedAtMS {
						activeByActor[k] = activeActorReaction{Actor: dEntry.Actor, Emoji: dEntry.Emoji}
						nextReactionState[k] = db.SignalReactionState{
							Source:      "desktop",
							Emoji:       dEntry.Emoji,
							UpdatedAtMS: dEntry.Timestamp,
						}
					} else if liveMeta.Emoji == "" {
						delete(activeByActor, k)
					} else {
						activeByActor[k] = activeActorReaction{
							Actor: firstNonEmpty(eEntry.Actor, dEntry.Actor),
							Emoji: liveMeta.Emoji,
						}
					}
				} else if liveMeta.Emoji == dEntry.Emoji {
					ts := liveMeta.UpdatedAtMS
					if dEntry.Timestamp > ts {
						ts = dEntry.Timestamp
					}
					nextReactionState[k] = db.SignalReactionState{
						Source:      "desktop",
						Emoji:       dEntry.Emoji,
						UpdatedAtMS: ts,
					}
					if dEntry.Emoji == "" {
						delete(activeByActor, k)
					}
				} else if liveMeta.Emoji == "" {
					delete(activeByActor, k)
				}
			} else {
				if !inExisting && !hasState && strings.TrimSpace(dEntry.Emoji) != "" {
					newlyNamedByEmoji[strings.TrimSpace(dEntry.Emoji)]++
				}
				activeByActor[k] = activeActorReaction{
					Actor: firstNonEmpty(dEntry.Actor, eEntry.Actor),
					Emoji: dEntry.Emoji,
				}
				nextReactionState[k] = db.SignalReactionState{
					Source:      "desktop",
					Emoji:       dEntry.Emoji,
					UpdatedAtMS: dEntry.Timestamp,
				}
			}
			continue
		}

		// Not in Desktop snapshot:
		if hasState && liveMeta.Source == "live" {
			if liveMeta.Emoji == "" {
				// Keep the live removal tombstone so a stale/out-of-order
				// Desktop snapshot carrying an older timestamp cannot
				// resurrect the removed reaction later.
				delete(activeByActor, k)
			}
			continue
		}
		if hasState && liveMeta.Source == "desktop" {
			// Reaction originated from an earlier Desktop snapshot and was removed.
			delete(activeByActor, k)
			delete(nextReactionState, k)
			continue
		}
		if !inExisting {
			delete(nextReactionState, k)
		}
	}

	if len(newlyNamedByEmoji) > 0 && len(unattributed) > 0 {
		for i := range unattributed {
			emoji := strings.TrimSpace(unattributed[i].Emoji)
			if n := newlyNamedByEmoji[emoji]; n > 0 && unattributed[i].Count > 0 {
				if unattributed[i].Count <= n {
					newlyNamedByEmoji[emoji] -= unattributed[i].Count
					unattributed[i].Count = 0
				} else {
					unattributed[i].Count -= n
					newlyNamedByEmoji[emoji] = 0
				}
			}
		}
	}

	return encodeSignalStoredReactions(activeByActor, unattributed), nextReactionState
}

func signalDesktopMessageIDs(conversationID, sender string, timestamp int64, body string, isOutgoing bool) (string, string) {
	// Hash identity on (conv, sender, timestamp) only. Including body here
	// causes an edit to map to a different message id than the original,
	// which produces duplicate rows when the importer sees the edited body
	// and the live path already stored the pre-edit one (or vice versa).
	// Signal's own identity for a message is (sender, sent-timestamp).
	_ = body
	if isOutgoing {
		sum := sha1.Sum([]byte(strings.Join([]string{
			strings.TrimSpace(conversationID),
			"me",
			strconv.FormatInt(timestamp, 10),
		}, "\x1f")))
		sourceID := "local:" + hex.EncodeToString(sum[:])
		return "signal:" + sourceID, sourceID
	}
	sum := sha1.Sum([]byte(strings.Join([]string{
		strings.TrimSpace(conversationID),
		strings.TrimSpace(sender),
		strconv.FormatInt(timestamp, 10),
	}, "\x1f")))
	sourceID := hex.EncodeToString(sum[:])
	return "signal:" + sourceID, sourceID
}

func signalDesktopAttachmentPlaceholder(mimeType string) string {
	return db.SignalAttachmentPlaceholderForMIME(mimeType)
}

func encodeSignalDesktopLocalAttachment(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	return signalAttachmentPrefix + base64.RawURLEncoding.EncodeToString([]byte(path))
}

func appendUnique(items []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return items
	}
	for _, existing := range items {
		if strings.EqualFold(strings.TrimSpace(existing), value) {
			return items
		}
	}
	return append(items, value)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
