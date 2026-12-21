package importer

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"database/sql"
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
	// The database key goes in on stdin: any local user can read arguments.
	runSignalDesktopHelper = func(ctx context.Context, helperPath, nodePath, sqlKey string, args ...string) ([]byte, error) {
		commandArgs := append([]string{helperPath}, args...)
		cmd := exec.CommandContext(ctx, nodePath, commandArgs...)
		cmd.Stdin = strings.NewReader(sqlKey)
		snapshot := "0"
		if signalDesktopGOOS == "linux" {
			// Read a private copy: the addon would create files beside
			// a closed app's database. A copy on every macOS poll costs
			// a full write when the temp folder is on another volume.
			snapshot = "1"
		}
		cmd.Env = append(os.Environ(), "OPENMESSAGE_SIGNAL_DB_SNAPSHOT="+snapshot)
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
	// MyName is the local display name for outgoing messages.
	MyName string
	// MyAddress is the account identifier (usually phone number) to use for outgoing messages.
	MyAddress string
	// SinceMS limits the import to messages at or after this Unix millisecond timestamp.
	// When zero, the importer auto-detects the latest imported Signal timestamp and only imports newer rows.
	// Linux has no periodic full rescan to bring in the rest, so there zero means a full import.
	// Negative means force a full import.
	SinceMS int64
}

type signalDesktopExport struct {
	Conversations      []signalDesktopConversationRow `json:"conversations"`
	Messages           []signalDesktopMessageRow      `json:"messages"`
	MaxServerTimestamp int64                          `json:"max_server_timestamp"`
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
	ServerTimestamp     int64  `json:"server_timestamp"`
	Source              string `json:"source"`
	SourceServiceID     string `json:"source_service_id"`
	QuoteJSON           string `json:"quote_json"`
	ReactionsJSON       string `json:"reactions_json"`
	ContentType         string `json:"content_type"`
	AttachmentPath      string `json:"attachment_path"`
	AttachmentEncrypted int64  `json:"attachment_encrypted"` // 1 when Desktop encrypted the file on disk (localKey set)
	FileName            string `json:"file_name"`
	Caption             string `json:"caption"`
	MentionsMe          int64  `json:"mentions_me"`     // 0 or 1; 0 once the message is edited
	DesktopEditTS       int64  `json:"desktop_edit_ts"` // editMessageTimestamp when edited in Desktop, else 0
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
	Emoji  string `json:"emoji"`
	FromID string `json:"fromId"`
}

type signalStoredReaction struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

func (s *SignalDesktop) ImportFromDB(store *db.Store) (*ImportResult, error) {
	supportDir := strings.TrimSpace(s.SupportDir)
	if supportDir == "" {
		supportDir = signalDesktopDefaultDir
		if signalDesktopGOOS == "linux" {
			var err error
			if supportDir, err = signalDesktopLinuxSupportDir(); err != nil {
				return nil, err
			}
		}
	}
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("check Signal Desktop database: %w", err)
	}

	sinceMS := s.SinceMS
	if sinceMS < 0 {
		sinceMS = 0
	} else if sinceMS == 0 && signalDesktopGOOS != "linux" {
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

	// Enforce bidirectional 1:1 uniqueness across Desktop private conversations,
	// observed message-level (source, sourceServiceId) pairs, persisted
	// signal_account_aliases, and persisted live signal_observed_phone_acis
	// BEFORE recording any self alias or pruning ambiguous Desktop entries, so
	// ambiguous mappings are neither persisted nor reconstructed during
	// deferred quote resolution.
	persistedAliases, _ := store.SignalAccountAliasPairs()
	persistedObserved, _ := store.SignalObservedPhoneACIPairs()
	var msgObservedPairs [][2]string
	for _, row := range exported.Messages {
		src := strings.TrimSpace(row.Source)
		sid := strings.TrimSpace(row.SourceServiceID)
		if src != "" && sid != "" && !strings.EqualFold(src, sid) {
			msgObservedPairs = append(msgObservedPairs, [2]string{src, sid})
		}
	}
	uniqueAliases, ambiguousPhones := signalDesktopUniqueAliasMap(byServiceID, byE164, persistedAliases, msgObservedPairs, persistedObserved)
	// Persist observed (phone, ACI) pairs from Desktop messages and private
	// conversations into signal_observed_phone_acis (strictly as ambiguity
	// evidence, never promoted into signal_account_aliases) so subsequent
	// incremental exports or live frames detect phone reuse across imports.
	recordObserved := func(a, b string) {
		a, b = strings.TrimSpace(a), strings.TrimSpace(b)
		if strings.HasPrefix(a, "+") && b != "" && !strings.HasPrefix(b, "+") {
			_ = store.RecordSignalObservedPhoneACI(a, b)
		} else if strings.HasPrefix(b, "+") && a != "" && !strings.HasPrefix(a, "+") {
			_ = store.RecordSignalObservedPhoneACI(b, a)
		}
	}
	for _, pair := range msgObservedPairs {
		recordObserved(pair[0], pair[1])
	}
	for _, c := range exported.Conversations {
		recordObserved(c.E164, c.ServiceID)
	}
	if myAddr := strings.TrimSpace(s.MyAddress); myAddr != "" {
		for _, c := range exported.Conversations {
			e164 := strings.TrimSpace(c.E164)
			sid := strings.TrimSpace(c.ServiceID)
			if e164 != "" && sid != "" &&
				(strings.EqualFold(e164, myAddr) || strings.EqualFold(sid, myAddr)) &&
				strings.EqualFold(uniqueAliases[strings.ToLower(sid)], e164) {
				_ = store.RecordSignalAccountAlias(e164, sid)
			}
		}
	}
	for sid, ident := range byServiceID {
		identAddr := strings.TrimSpace(ident.Address)
		if identAddr != "" && !strings.EqualFold(sid, identAddr) &&
			!strings.EqualFold(uniqueAliases[strings.ToLower(sid)], identAddr) {
			byServiceID[sid] = signalDesktopIdentity{Address: sid, Name: ident.Name}
		}
	}
	for _, pair := range persistedAliases {
		a, b := strings.TrimSpace(pair[0]), strings.TrimSpace(pair[1])
		if a == "" || b == "" || !strings.EqualFold(uniqueAliases[strings.ToLower(a)], b) {
			continue
		}
		if strings.HasPrefix(a, "+") && !strings.HasPrefix(b, "+") {
			if _, exists := byServiceID[b]; !exists {
				byServiceID[b] = signalDesktopIdentity{Address: a, Name: a}
			}
		} else if strings.HasPrefix(b, "+") && !strings.HasPrefix(a, "+") {
			if _, exists := byServiceID[a]; !exists {
				byServiceID[a] = signalDesktopIdentity{Address: b, Name: b}
			}
		}
	}

	aliasIdx := newSignalDesktopAliasIndex(byServiceID, byE164, uniqueAliases, ambiguousPhones)
	// When a private conversation's phone number became ambiguous, keep that
	// conversation bound to its existing signal:<phone> thread ONLY when the
	// store exclusively holds durable author-ACI provenance for this contact's
	// ServiceID in signal:<phone>. That keeps rescans and new replies in the
	// same thread while isolating any conflicting ACI under signal:<aci>.
	for _, c := range exported.Conversations {
		if strings.EqualFold(strings.TrimSpace(c.Type), "group") {
			continue
		}
		e164 := strings.TrimSpace(c.E164)
		sid := strings.TrimSpace(c.ServiceID)
		if e164 == "" || sid == "" || !ambiguousPhones[strings.ToLower(e164)] {
			continue
		}
		phoneConv := "signal:" + e164
		if exclusive, err := store.HasExclusiveSignalAuthorACIInConversation(phoneConv, sid); err == nil && exclusive {
			aliasIdx.dmConvOverride[strings.TrimSpace(c.ID)] = phoneConv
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
		conversationID, conversation, ok := s.openMessageConversation(rawConvo, latestByConversation[rawConvoID], aliasIdx)
		if !ok {
			continue
		}
		created, err := store.InsertConversationIfAbsent(conversation)
		if created {
			result.ConversationsCreated++
		} else if err == nil {
			// The chat may have newer live messages: keep its unread count
			// and never move its recency back.
			existing, gerr := store.GetConversation(conversationID)
			if gerr != nil {
				if !errors.Is(gerr, sql.ErrNoRows) {
					err = gerr
				}
			} else if existing != nil {
				if existing.Name != conversation.Name ||
					existing.IsGroup != conversation.IsGroup ||
					existing.Participants != conversation.Participants ||
					existing.SourcePlatform != conversation.SourcePlatform {
					if uerr := store.UpdateConversationMetadata(conversationID, conversation.Name, conversation.IsGroup, conversation.Participants, conversation.SourcePlatform); uerr != nil {
						err = uerr
					} else {
						result.ConversationsUpdated++
					}
				}
				if err == nil {
					err = store.BumpConversationTimestamp(conversationID, conversation.LastMessageTS)
				}
			}
		}
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("conversation %s: %v", rawConvoID, err))
		}
	}

	type deferredReply struct {
		messageID            string
		expectedSourceID     string
		expectedIsFromMe     bool
		expectedReplySenders []string
		conversationID       string
		quoteJSON            string
	}
	var deferredReplies []deferredReply

	desktopServerTS := exported.MaxServerTimestamp
	for _, row := range exported.Messages {
		if row.ServerTimestamp > desktopServerTS {
			desktopServerTS = row.ServerTimestamp
		}
	}

	textBefore := map[string]string{}        // existing message ID -> its text before this import
	replyBefore := map[string]string{}       // existing message ID -> its reply_to_id before this import
	insertedIDs := map[string]bool{}         // message IDs newly inserted during this import batch
	genuineSentIDs := map[string]bool{}      // message IDs belonging to genuine (SentAt > 0) sends in this batch
	skippedToSurvivor := map[string]string{} // skipped deterministic ID -> surviving pre-v0.2.9 ID in this batch
	// Pre-scan the batch so genuine sends claim their primary IDs regardless of
	// row ordering relative to colliding received-only rows at the same timestamp.
	for _, row := range exported.Messages {
		if row.SentAt <= 0 {
			continue
		}
		rawConvo, ok := byConversation[strings.TrimSpace(row.ConversationID)]
		if !ok {
			continue
		}
		if preview, err := s.openMessageMessage(supportDir, rawConvo, row, aliasIdx); err == nil && preview != nil {
			genuineSentIDs[preview.MessageID] = true
		}
	}
	for _, row := range exported.Messages {
		rawConvo, ok := byConversation[strings.TrimSpace(row.ConversationID)]
		if !ok {
			continue
		}
		msg, err := s.openMessageMessage(supportDir, rawConvo, row, aliasIdx)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
			continue
		}
		if msg == nil {
			continue
		}
		// Retain the original sender imported from Desktop before any existing
		// row's sender is copied in, so a senderless import never borrows
		// another account's identity to consume an identified placeholder.
		importSender := strings.TrimSpace(msg.SenderNumber)
		isGroupConvo := strings.EqualFold(strings.TrimSpace(rawConvo.Type), "group")
		explicitACI := strings.TrimSpace(row.SourceServiceID)
		if explicitACI == "" && !isGroupConvo {
			explicitACI = strings.TrimSpace(rawConvo.ServiceID)
		}
		if strings.HasPrefix(explicitACI, "+") {
			explicitACI = ""
		}
		existing, _ := store.GetMessageByID(msg.MessageID)
		incomingReceived := row.SentAt <= 0 || strings.HasPrefix(strings.TrimSpace(msg.SourceID), "received:")
		if existing == nil && !msg.IsFromMe && !incomingReceived && explicitACI != "" && msg.TimestampMS > 0 {
			// If this incoming message was previously stored under a phone hash
			// before phone ambiguity emerged, reuse the unique durable author
			// ACI match so Desktop rescans update in place instead of creating
			// a duplicate ACI-keyed copy.
			byACI, aciErr := store.FindSignalMessageByAuthorACI(msg.ConversationID, explicitACI, msg.TimestampMS)
			if aciErr == nil && byACI == nil && !isGroupConvo {
				rawPhone := strings.TrimSpace(row.Source)
				if rawPhone == "" {
					rawPhone = strings.TrimSpace(rawConvo.E164)
				}
				if strings.HasPrefix(rawPhone, "+") {
					if phoneConv := "signal:" + rawPhone; phoneConv != msg.ConversationID {
						byACI, aciErr = store.FindSignalMessageByAuthorACI(phoneConv, explicitACI, msg.TimestampMS)
					}
				}
			}
			if aciErr == nil && byACI != nil {
				if byACI.MessageID != msg.MessageID &&
					!byACI.Edited && row.DesktopEditTS == 0 &&
					len([]rune(strings.TrimSpace(msg.Body))) < len([]rune(strings.TrimSpace(byACI.Body))) {
					msg.Body = byACI.Body
				}
				msg.ConversationID = byACI.ConversationID
				msg.MessageID = byACI.MessageID
				msg.SourceID = byACI.SourceID
				existing = byACI
			}
		}
		sameAccount := existing != nil && existing.IsFromMe && msg.IsFromMe &&
			signalDesktopCanUpdateStoredOutgoing(existing.SenderNumber, importSender, aliasIdx)
		existingReceived := existing != nil && strings.HasPrefix(strings.TrimSpace(existing.SourceID), "received:")
		durableGenuine, provErr := store.IsSignalGenuineSend(msg.MessageID)
		if provErr != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("message %s provenance lookup: %v", row.ID, provErr))
			continue
		}
		// A genuine send (SentAt > 0) and a distinct received-only row
		// (SentAt <= 0, ReceivedAt == T) hash to the same primary ID. Separate
		// them into disjoint IDs (for both outgoing and incoming messages) while
		// still allowing an older unmarked received-only row with the same
		// message to be reclassified in place when no genuine send owns the slot.
		existingLooksDistinctGenuine := existing != nil && !existingReceived && (genuineSentIDs[msg.MessageID] ||
			durableGenuine ||
			existing.Edited ||
			strings.TrimSpace(existing.SourceID) == strconv.FormatInt(msg.TimestampMS, 10) ||
			(strings.TrimSpace(existing.MediaID) != "" && strings.TrimSpace(msg.MediaID) != "" &&
				strings.TrimSpace(existing.MediaID) != strings.TrimSpace(msg.MediaID)) ||
			(strings.TrimSpace(existing.Body) != "" && strings.TrimSpace(msg.Body) != "" &&
				strings.TrimSpace(existing.Body) != strings.TrimSpace(msg.Body)))
		sameAccountReceivedCollision := false
		if msg.IsFromMe {
			if incomingReceived && genuineSentIDs[msg.MessageID] && !existingReceived {
				sameAccountReceivedCollision = true
			} else if sameAccount && existingReceived != incomingReceived {
				if existingReceived && !incomingReceived {
					sameAccountReceivedCollision = true
				} else if existingLooksDistinctGenuine {
					sameAccountReceivedCollision = true
				}
			}
		} else if existing != nil && !existing.IsFromMe {
			if incomingReceived && !existingReceived && (genuineSentIDs[msg.MessageID] || existingLooksDistinctGenuine) {
				// Separate incoming received-only collision from the genuine
				// incoming message at signal:<40-hex>.
				msg.MessageID = "signal:" + msg.SourceID
				existing, _ = store.GetMessageByID(msg.MessageID)
			} else if existingReceived && !incomingReceived {
				// UpsertSignalDesktopMessage will atomically relocate the live
				// received-only incoming row inside its transaction; treat the
				// incoming genuine row as a fresh insert.
				existing = nil
			}
		} else if !msg.IsFromMe && incomingReceived && genuineSentIDs[msg.MessageID] {
			msg.MessageID = "signal:" + msg.SourceID
			existing, _ = store.GetMessageByID(msg.MessageID)
		}
		conflictingLocal := msg.IsFromMe && ((existing != nil && existing.IsFromMe && !sameAccount) || sameAccountReceivedCollision)
		if existing != nil && !conflictingLocal && existing.IsFromMe && msg.IsFromMe {
			msg.SenderNumber = signalDesktopPreferPhoneSender(existing.SenderNumber, msg.SenderNumber, aliasIdx)
		}
		if (existing == nil || conflictingLocal) && msg.IsFromMe && msg.TimestampMS > 0 {
			if row.SentAt > 0 && !strings.HasPrefix(strings.TrimSpace(msg.SourceID), "received:") {
				canonID := "signal:" + strconv.FormatInt(msg.TimestampMS, 10)
				if canon, _ := store.GetMessageByID(canonID); canon != nil &&
					canon.ConversationID == msg.ConversationID &&
					canon.SourcePlatform == "signal" &&
					canon.IsFromMe &&
					signalDesktopCanUpdateStoredOutgoing(canon.SenderNumber, importSender, aliasIdx) {
					existing = canon
					conflictingLocal = false
					msg.MessageID = canon.MessageID
					msg.SourceID = canon.SourceID
					msg.SenderNumber = signalDesktopPreferPhoneSender(canon.SenderNumber, msg.SenderNumber, aliasIdx)
				}
				if existing == nil || conflictingLocal {
					rawAddr := firstNonEmpty(strings.TrimSpace(msg.SenderNumber), strings.TrimSpace(s.MyAddress))
					aliases := signalDesktopAccountAliases(rawAddr, aliasIdx)
					if sameAccountReceivedCollision && len(aliases) == 0 {
						aliases = []string{"me"}
					}
					for _, aliasAddr := range aliases {
						fbID := "signal:" + strconv.FormatInt(msg.TimestampMS, 10) + ":" + v2keys.SignalIncomingSourceID(msg.ConversationID, aliasAddr, msg.TimestampMS)
						if fb, _ := store.GetMessageByID(fbID); fb != nil &&
							fb.ConversationID == msg.ConversationID &&
							fb.SourcePlatform == "signal" &&
							fb.IsFromMe &&
							signalDesktopCanUpdateStoredOutgoing(fb.SenderNumber, importSender, aliasIdx) {
							existing = fb
							conflictingLocal = false
							msg.MessageID = fb.MessageID
							msg.SourceID = fb.SourceID
							msg.SenderNumber = signalDesktopPreferPhoneSender(fb.SenderNumber, msg.SenderNumber, aliasIdx)
							break
						}
					}
				}
				// Phone-only Desktop rescans may lack the original ACI mapping
				// used to hash an existing composite fallback whose SenderNumber
				// was normalized to the account's phone number. Match a unique
				// owned composite fallback rather than inserting a duplicate.
				if (existing == nil || conflictingLocal) && importSender != "" {
					if fb, fbCount := findUniqueOwnedSignalDesktopFallback(store, msg.ConversationID, importSender, msg.TimestampMS, aliasIdx); fbCount == 1 && fb != nil {
						existing = fb
						conflictingLocal = false
						msg.MessageID = fb.MessageID
						msg.SourceID = fb.SourceID
						msg.SenderNumber = signalDesktopPreferPhoneSender(fb.SenderNumber, msg.SenderNumber, aliasIdx)
					}
				}
			} else {
				// Received-only outgoing collision fallback: search across all
				// verified aliases before creating a new received:sent:<hash> row.
				rawAddr := firstNonEmpty(strings.TrimSpace(msg.SenderNumber), strings.TrimSpace(s.MyAddress))
				aliases := signalDesktopAccountAliases(rawAddr, aliasIdx)
				if sameAccountReceivedCollision && len(aliases) == 0 {
					aliases = []string{"me"}
				}
				for _, aliasAddr := range aliases {
					recFBID := "signal:received:sent:" + v2keys.SignalIncomingSourceID(msg.ConversationID, aliasAddr, msg.TimestampMS)
					if fb, _ := store.GetMessageByID(recFBID); fb != nil &&
						fb.ConversationID == msg.ConversationID &&
						fb.SourcePlatform == "signal" &&
						fb.IsFromMe &&
						signalDesktopCanUpdateStoredOutgoing(fb.SenderNumber, importSender, aliasIdx) {
						existing = fb
						conflictingLocal = false
						msg.MessageID = fb.MessageID
						msg.SourceID = fb.SourceID
						msg.SenderNumber = signalDesktopPreferPhoneSender(fb.SenderNumber, msg.SenderNumber, aliasIdx)
						break
					}
				}
			}
		}
		// Outgoing Desktop IDs hash (conversationID, "me", timestamp) without the
		// account, so a previous Signal account's outgoing row or a same-account
		// received-only collision can occupy the same ID. Do not overwrite it;
		// store this distinct message under a disjoint collision fallback ID.
		if conflictingLocal {
			rawAddr := firstNonEmpty(strings.TrimSpace(msg.SenderNumber), strings.TrimSpace(s.MyAddress))
			resolvedAddr := strings.TrimSpace(signalDesktopResolveIdentity(rawAddr, aliasIdx).Address)
			fallbackAddr := firstNonEmpty(resolvedAddr, rawAddr)
			hashSeed := fallbackAddr
			if hashSeed == "" {
				if !sameAccountReceivedCollision {
					result.MessagesDuplicate++
					continue
				}
				hashSeed = "me"
			}
			if fallbackAddr != "" {
				msg.SenderNumber = fallbackAddr
			}
			fallbackHash := v2keys.SignalIncomingSourceID(msg.ConversationID, hashSeed, msg.TimestampMS)
			if row.SentAt > 0 {
				sourceID := strconv.FormatInt(msg.TimestampMS, 10) + ":" + fallbackHash
				msg.MessageID = "signal:" + sourceID
				msg.SourceID = sourceID
			} else {
				sourceID := "received:sent:" + fallbackHash
				msg.MessageID = "signal:" + sourceID
				msg.SourceID = sourceID
			}
			existing, _ = store.GetMessageByID(msg.MessageID)
			if existing != nil && (!existing.IsFromMe ||
				!signalDesktopCanUpdateStoredOutgoing(existing.SenderNumber, importSender, aliasIdx)) {
				result.MessagesDuplicate++
				continue
			}
			if existing != nil {
				msg.SenderNumber = signalDesktopPreferPhoneSender(existing.SenderNumber, msg.SenderNumber, aliasIdx)
			}
		}
		isGenuineRow := row.SentAt > 0 && !strings.HasPrefix(strings.TrimSpace(msg.SourceID), "received:")
		receivedCollisionID := ""
		if !isGenuineRow && msg.TimestampMS > 0 {
			if msg.IsFromMe {
				rawAddr := firstNonEmpty(strings.TrimSpace(msg.SenderNumber), strings.TrimSpace(s.MyAddress))
				resolvedAddr := strings.TrimSpace(signalDesktopResolveIdentity(rawAddr, aliasIdx).Address)
				seed := firstNonEmpty(resolvedAddr, rawAddr, "me")
				receivedCollisionID = "signal:received:sent:" + v2keys.SignalIncomingSourceID(msg.ConversationID, seed, msg.TimestampMS)
			} else if strings.HasPrefix(strings.TrimSpace(msg.SourceID), "received:") {
				receivedCollisionID = "signal:" + strings.TrimSpace(msg.SourceID)
			}
		}
		var mergedPlaceholderID string
		if isGenuineRow && msg.TimestampMS > 0 {
			if placeholder := findSignalDesktopMissingEditPlaceholder(store, msg, importSender, explicitACI, aliasIdx); placeholder != nil && placeholder.MessageID != msg.MessageID {
				mergedPlaceholderID = placeholder.MessageID
			}
		}
		var allowedSenderAliases []string
		conflictFallbackID := ""
		receivedOutgoingFallbackID := ""
		if msg.IsFromMe && msg.TimestampMS > 0 {
			if isGenuineRow {
				receivedOutgoingFallbackID = "signal:" + strconv.FormatInt(msg.TimestampMS, 10) + ":" + v2keys.SignalIncomingSourceID(msg.ConversationID, "me", msg.TimestampMS)
			}
			if importSender != "" {
				allowedSenderAliases = signalDesktopAccountAliases(importSender, aliasIdx)
				resolvedAddr := strings.TrimSpace(signalDesktopResolveIdentity(importSender, aliasIdx).Address)
				fbSeed := firstNonEmpty(resolvedAddr, importSender)
				if fbSeed != "" {
					fbHash := v2keys.SignalIncomingSourceID(msg.ConversationID, fbSeed, msg.TimestampMS)
					if isGenuineRow {
						conflictFallbackID = "signal:" + strconv.FormatInt(msg.TimestampMS, 10) + ":" + fbHash
					} else {
						conflictFallbackID = "signal:received:sent:" + fbHash
					}
				}
			}
		}
		desktopReactions := msg.Reactions
		desktopEditTS := row.DesktopEditTS
		var upsertRes db.SignalDesktopUpsertResult
		if existing == nil {
			survivorID, survivorSourceID, err := store.SignalDuplicateSurvivorWithEditedAndACI(msg, desktopEditTS, explicitACI)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
				continue
			}
			if survivorID != "" {
				verifiedSurvivor := true
				if !incomingReceived {
					matched, pErr := store.RecordSignalDesktopSkippedDuplicateProvenance(
						survivorID,
						msg.ConversationID,
						msg.TimestampMS,
						msg.IsFromMe,
						msg.SenderNumber,
						allowedSenderAliases,
						explicitACI,
						desktopEditTS,
					)
					if pErr != nil {
						result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, pErr))
					}
					verifiedSurvivor = matched
				}
				if verifiedSurvivor {
					result.MessagesDuplicate++
					skippedToSurvivor[msg.MessageID] = survivorID
					surv, survErr := store.GetMessageByID(survivorID)
					if survErr != nil {
						result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, survErr))
						continue
					}
					survCompatible := surv != nil && surv.IsFromMe == msg.IsFromMe &&
						surv.ConversationID == msg.ConversationID &&
						surv.TimestampMS == msg.TimestampMS &&
						((strings.TrimSpace(surv.SenderNumber) == "" && strings.TrimSpace(msg.SenderNumber) == "") ||
							(strings.TrimSpace(surv.SenderNumber) != "" && strings.TrimSpace(msg.SenderNumber) != "" &&
								signalDesktopSameAccount(surv.SenderNumber, msg.SenderNumber, aliasIdx)))
					if survCompatible && !surv.IsFromMe && explicitACI != "" {
						if survACI, aErr := store.SignalMessageAuthorACI(survivorID); aErr != nil || (survACI != "" && !strings.EqualFold(survACI, explicitACI)) {
							survCompatible = false
						}
					}
					if quote := strings.TrimSpace(row.QuoteJSON); quote != "" && quote != "null" {
						if survCompatible {
							if !insertedIDs[survivorID] {
								if _, seen := replyBefore[survivorID]; !seen {
									replyBefore[survivorID] = surv.ReplyToID
								}
							}
							var replySenders []string
							if survSender := strings.TrimSpace(surv.SenderNumber); survSender != "" {
								replySenders = signalDesktopAccountAliases(survSender, aliasIdx)
							} else if msgSender := strings.TrimSpace(msg.SenderNumber); msgSender != "" {
								replySenders = signalDesktopAccountAliases(msgSender, aliasIdx)
							}
							deferredReplies = append(deferredReplies, deferredReply{
								messageID:            survivorID,
								expectedSourceID:     strings.TrimSpace(survivorSourceID),
								expectedIsFromMe:     surv.IsFromMe,
								expectedReplySenders: replySenders,
								conversationID:       msg.ConversationID,
								quoteJSON:            row.QuoteJSON,
							})
						}
					}
					continue
				}
			}
			result.MessagesImported++
			upsertRes, err = store.UpsertSignalDesktopMessageWithAuthorACI(msg, importSender, allowedSenderAliases, isGenuineRow, receivedCollisionID, conflictFallbackID, receivedOutgoingFallbackID, mergedPlaceholderID, desktopReactions, desktopServerTS, desktopEditTS, explicitACI)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
				continue
			}
			if upsertRes.Skipped {
				result.MessagesImported--
				result.MessagesDuplicate++
				continue
			}
			msg.MessageID = upsertRes.FinalMessageID
			msg.SourceID = upsertRes.FinalSourceID
			insertedIDs[msg.MessageID] = true
		} else {
			result.MessagesDuplicate++
			msg.Reactions = ""
			if !insertedIDs[msg.MessageID] {
				if _, seen := textBefore[msg.MessageID]; !seen {
					textBefore[msg.MessageID] = existing.Body
				}
				if _, seen := replyBefore[msg.MessageID]; !seen {
					replyBefore[msg.MessageID] = existing.ReplyToID
				}
			}
			var err error
			upsertRes, err = store.UpsertSignalDesktopMessageWithAuthorACI(msg, importSender, allowedSenderAliases, isGenuineRow, receivedCollisionID, conflictFallbackID, receivedOutgoingFallbackID, mergedPlaceholderID, desktopReactions, desktopServerTS, desktopEditTS, explicitACI)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
				continue
			}
			if upsertRes.Skipped {
				continue
			}
			msg.MessageID = upsertRes.FinalMessageID
			msg.SourceID = upsertRes.FinalSourceID
		}
		if upsertRes.RelocatedTo != "" {
			for i := range deferredReplies {
				if deferredReplies[i].messageID == msg.MessageID &&
					strings.HasPrefix(deferredReplies[i].expectedSourceID, "received:") {
					deferredReplies[i].messageID = upsertRes.RelocatedTo
				}
			}
		}
		if isGenuineRow {
			genuineSentIDs[msg.MessageID] = true
		}
		for _, id := range upsertRes.ClearedReplies {
			if !insertedIDs[id] {
				if _, seen := replyBefore[id]; !seen {
					replyBefore[id] = msg.MessageID
				}
			}
		}
		if quote := strings.TrimSpace(row.QuoteJSON); quote != "" && quote != "null" {
			var replySenders []string
			if trimmedSender := strings.TrimSpace(msg.SenderNumber); trimmedSender != "" {
				replySenders = signalDesktopAccountAliases(trimmedSender, aliasIdx)
			}
			deferredReplies = append(deferredReplies, deferredReply{
				messageID:            msg.MessageID,
				expectedSourceID:     strings.TrimSpace(msg.SourceID),
				expectedIsFromMe:     msg.IsFromMe,
				expectedReplySenders: replySenders,
				conversationID:       msg.ConversationID,
				quoteJSON:            row.QuoteJSON,
			})
		}
	}

	// Resolve all reply links after the batch has been imported/updated so that
	// targets imported later—or legacy unmarked rows now marked "received:"—are
	// up to date, and write only reply_to_id conditionally without overwriting
	// valid links or concurrent live updates to other columns.
	myAddress := strings.TrimSpace(s.MyAddress)
	for _, pending := range deferredReplies {
		replyToID, expectedAuthors, allowSenderlessSelf := signalDesktopReplyTargetWithAliases(store, pending.conversationID, pending.quoteJSON, aliasIdx, myAddress, skippedToSurvivor)
		if replyToID == "" || replyToID == pending.messageID {
			continue
		}
		if _, err := store.SetSignalReplyToIfUnresolvedChecked(
			pending.messageID,
			pending.expectedSourceID,
			pending.expectedIsFromMe,
			pending.expectedReplySenders,
			replyToID,
			expectedAuthors,
			allowSenderlessSelf,
		); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("message %s reply link: %v", pending.messageID, err))
		}
	}

	// A message counts as updated once, and only if its text or reply link
	// ended up different on a message that already existed before this batch.
	// Two Desktop rows can share one message, and counting each write would
	// report the same back-and-forth on every rescan.
	updatedIDs := map[string]bool{}
	for messageID, before := range textBefore {
		if insertedIDs[messageID] {
			continue
		}
		if after, _ := store.GetMessageByID(messageID); after != nil && after.Body != before {
			updatedIDs[messageID] = true
		}
	}
	for messageID, before := range replyBefore {
		if insertedIDs[messageID] {
			continue
		}
		if after, _ := store.GetMessageByID(messageID); after != nil && after.ReplyToID != before {
			updatedIDs[messageID] = true
		}
	}
	result.MessagesUpdated += len(updatedIDs)
	return result, nil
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
		sqlKey,
		dbPath,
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

func (s *SignalDesktop) openMessageConversation(raw signalDesktopConversationRow, latestTS int64, aliasIdx *signalDesktopAliasIndex) (string, *db.Conversation, bool) {
	openID := signalDesktopConversationIDWithAliases(raw, aliasIdx)
	if openID == "" {
		return "", nil, false
	}
	participantsJSON := "[]"
	if strings.EqualFold(strings.TrimSpace(raw.Type), "group") {
		participants := make([]map[string]string, 0)
		for _, memberID := range strings.Fields(raw.Members) {
			identity := signalDesktopResolveIdentity(memberID, aliasIdx)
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
		address := signalDesktopBestAddressWithAliases(raw, aliasIdx)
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

func (s *SignalDesktop) openMessageMessage(supportDir string, rawConvo signalDesktopConversationRow, row signalDesktopMessageRow, aliasIdx *signalDesktopAliasIndex) (*db.Message, error) {
	conversationID := signalDesktopConversationIDWithAliases(rawConvo, aliasIdx)
	if conversationID == "" {
		return nil, nil
	}
	timestamp := signalDesktopMessageTimestamp(row)
	if timestamp <= 0 {
		return nil, nil
	}

	isOutgoing := strings.EqualFold(strings.TrimSpace(row.Type), "outgoing")
	body := strings.TrimSpace(row.Body)
	if body == "" {
		body = strings.TrimSpace(row.Caption)
	}
	if body == "" && strings.TrimSpace(row.ContentType) != "" {
		body = signalDesktopAttachmentPlaceholder(row.ContentType)
	}
	if body == "" {
		body = "[Attachment]"
	}

	myName := strings.TrimSpace(s.MyName)
	if myName == "" {
		myName = "Me"
	}
	myAddress := strings.TrimSpace(s.MyAddress)

	senderName := myName
	senderAddress := myAddress
	if !isOutgoing {
		rowPhone := strings.TrimSpace(row.Source)
		rowACI := strings.TrimSpace(row.SourceServiceID)
		rawSender := firstNonEmpty(rowPhone, rowACI)
		if rowACI != "" && rowPhone != "" && aliasIdx != nil &&
			!strings.EqualFold(aliasIdx.unique[strings.ToLower(rowACI)], rowPhone) &&
			aliasIdx.ambiguousPhones[strings.ToLower(rowPhone)] {
			rawSender = rowACI
		}
		if rawSender == "" && !strings.EqualFold(strings.TrimSpace(rawConvo.Type), "group") {
			rawSender = signalDesktopBestAddressWithAliases(rawConvo, aliasIdx)
		}
		identity := signalDesktopResolveIdentity(rawSender, aliasIdx)
		senderAddress = firstNonEmpty(identity.Address, rawSender)
		senderName = firstNonEmpty(identity.Name, signalDesktopDisplayName(rawConvo), senderAddress)
	}

	reactionsJSON, err := signalDesktopStoredReactions(row.ReactionsJSON, aliasIdx)
	if err != nil {
		return nil, err
	}

	messageID, sourceID := signalDesktopMessageIDs(conversationID, senderAddress, timestamp, body, isOutgoing)
	if row.SentAt <= 0 {
		// The Desktop row has no sent time, so timestamp is when it was
		// received. Signal names a message by its sender and sent timestamp;
		// a hash of the received time is not that name, and a reaction or quote
		// targeting it would name the wrong message. The "received:" source ID
		// prefix says so. The message ID stays as it was, so a re-import
		// rewrites the row an earlier import stored under the unmarked hash
		// instead of adding a second one.
		if isOutgoing {
			sourceID = "received:" + sourceID
		} else {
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
		MentionsMe:     row.MentionsMe != 0,
		Reactions:      reactionsJSON,
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}

	// OpenMessage can't decrypt Desktop's encrypted attachments, so it leaves
	// the media empty and the stored copy, if any, stays.
	if row.AttachmentEncrypted == 0 {
		if attachmentPath := strings.TrimSpace(row.AttachmentPath); attachmentPath != "" {
			fullPath := filepath.Join(supportDir, "attachments.noindex", filepath.FromSlash(attachmentPath))
			if info, err := os.Stat(fullPath); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
				msg.MediaID = encodeSignalDesktopLocalAttachment(fullPath)
				msg.MimeType = strings.TrimSpace(row.ContentType)
			}
		}
	}

	return msg, nil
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
	if signalDesktopGOOS == "linux" {
		return signalDesktopLinuxAddonPath()
	}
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
	if signalDesktopGOOS == "linux" {
		return signalDesktopLinuxSQLKey(rawConfig)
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
	return decryptSignalEncryptedKey(encryptedKey, []byte(safeStorage), 1003)
}

// decryptSignalEncryptedKey opens an encryptedKey from Signal's config.json.
// iterations is Chromium's PBKDF2 count: 1003 on macOS, 1 on Linux.
func decryptSignalEncryptedKey(encryptedKey, safeStorage []byte, iterations int) (string, error) {
	key := pbkdf2.Key(safeStorage, []byte("saltysalt"), iterations, 16, sha1.New)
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
	// The helper snapshots the encrypted database beside itself. Clean up
	// the whole private directory even when the helper times out.
	dir, err := os.MkdirTemp("", "openmessage-signal-desktop-*")
	if err != nil {
		return "", nil, fmt.Errorf("create Signal helper directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "export.cjs")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("write Signal helper temp file: %w", err)
	}
	return path, cleanup, nil
}

func signalDesktopConversationID(raw signalDesktopConversationRow) string {
	return signalDesktopConversationIDWithAliases(raw, nil)
}

func signalDesktopConversationIDWithAliases(raw signalDesktopConversationRow, aliasIdx *signalDesktopAliasIndex) string {
	if strings.EqualFold(strings.TrimSpace(raw.Type), "group") {
		groupID := strings.TrimSpace(raw.GroupID)
		if groupID == "" {
			return ""
		}
		return "signal-group:" + groupID
	}
	if aliasIdx != nil {
		if override := strings.TrimSpace(aliasIdx.dmConvOverride[strings.TrimSpace(raw.ID)]); override != "" {
			return override
		}
	}
	address := signalDesktopBestAddressWithAliases(raw, aliasIdx)
	if address == "" {
		return ""
	}
	return "signal:" + address
}

func signalDesktopBestAddress(raw signalDesktopConversationRow) string {
	return signalDesktopBestAddressWithAliases(raw, nil)
}

func signalDesktopBestAddressWithAliases(raw signalDesktopConversationRow, aliasIdx *signalDesktopAliasIndex) string {
	e164 := strings.TrimSpace(raw.E164)
	sid := strings.TrimSpace(raw.ServiceID)
	if e164 != "" && sid != "" && aliasIdx != nil &&
		!strings.EqualFold(aliasIdx.unique[strings.ToLower(sid)], e164) &&
		aliasIdx.ambiguousPhones[strings.ToLower(e164)] {
		return sid
	}
	return firstNonEmpty(e164, sid, strings.TrimSpace(raw.ID))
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

// signalDesktopAliasIndex holds precomputed O(1) contact and unambiguous 1:1
// alias lookups built once per ImportFromDB pass.
type signalDesktopAliasIndex struct {
	byServiceIDLower map[string]signalDesktopIdentity
	byE164           map[string]signalDesktopIdentity
	unique           map[string]string
	ambiguousPhones  map[string]bool
	dmConvOverride   map[string]string
}

func newSignalDesktopAliasIndex(byServiceID, byE164 map[string]signalDesktopIdentity, unique map[string]string, ambiguousPhones map[string]bool) *signalDesktopAliasIndex {
	lower := make(map[string]signalDesktopIdentity, len(byServiceID))
	for sid, ident := range byServiceID {
		key := strings.ToLower(strings.TrimSpace(sid))
		if key != "" {
			lower[key] = ident
		}
	}
	return &signalDesktopAliasIndex{
		byServiceIDLower: lower,
		byE164:           byE164,
		unique:           unique,
		ambiguousPhones:  ambiguousPhones,
		dmConvOverride:   map[string]string{},
	}
}

// signalDesktopPreferPhoneSender preserves an existing canonical E.164 phone
// number while upgrading a stored ACI to its resolved E.164 phone number once
// available.
func signalDesktopPreferPhoneSender(existingSender, incomingSender string, aliasIdx *signalDesktopAliasIndex) string {
	existingResolved := strings.TrimSpace(signalDesktopResolveIdentity(existingSender, aliasIdx).Address)
	incomingResolved := strings.TrimSpace(signalDesktopResolveIdentity(incomingSender, aliasIdx).Address)
	if strings.HasPrefix(existingResolved, "+") {
		return existingResolved
	}
	if strings.HasPrefix(incomingResolved, "+") {
		return incomingResolved
	}
	return firstNonEmpty(strings.TrimSpace(existingSender), strings.TrimSpace(incomingSender))
}

// signalDesktopUniqueAliasMap computes unambiguous bidirectional 1:1 alias
// pairs across Desktop's byServiceID/byE164 maps and persisted
// signal_account_aliases. If any address connects to multiple distinct peers
// (e.g. two ACIs resolving to the same phone number), none of the ambiguous
// endpoints are expanded.
func signalDesktopUniqueAliasMap(byServiceID, byE164 map[string]signalDesktopIdentity, persisted [][2]string, observed ...[][2]string) (map[string]string, map[string]bool) {
	verifiedEdges := map[string]map[string]string{}
	allPeers := map[string]map[string]string{}
	addTo := func(graph map[string]map[string]string, a, b string) {
		aTrim, bTrim := strings.TrimSpace(a), strings.TrimSpace(b)
		if aTrim == "" || bTrim == "" || strings.EqualFold(aTrim, bTrim) {
			return
		}
		aKey, bKey := strings.ToLower(aTrim), strings.ToLower(bTrim)
		if graph[aKey] == nil {
			graph[aKey] = map[string]string{}
		}
		graph[aKey][bKey] = bTrim
		if graph[bKey] == nil {
			graph[bKey] = map[string]string{}
		}
		graph[bKey][aKey] = aTrim
	}
	addVerified := func(a, b string) {
		addTo(verifiedEdges, a, b)
		addTo(allPeers, a, b)
	}
	for sid, ident := range byServiceID {
		addVerified(sid, ident.Address)
	}
	for e164, ident := range byE164 {
		addVerified(e164, ident.Address)
	}
	for _, pair := range persisted {
		addVerified(pair[0], pair[1])
	}
	// Observed pairs (Desktop message-level pairs and live
	// signal_observed_phone_acis) participate in ambiguity detection without
	// being promoted into verified aliases.
	for _, group := range observed {
		for _, pair := range group {
			addTo(allPeers, pair[0], pair[1])
		}
	}
	ambiguousPhones := map[string]bool{}
	for k, peers := range allPeers {
		if len(peers) > 1 && strings.HasPrefix(k, "+") {
			ambiguousPhones[k] = true
		}
	}
	unique := make(map[string]string, len(verifiedEdges))
	for k, peers := range verifiedEdges {
		if len(peers) != 1 || len(allPeers[k]) != 1 {
			continue
		}
		var peerKey, peerVal string
		for pk, pv := range peers {
			peerKey, peerVal = pk, pv
		}
		if len(verifiedEdges[peerKey]) == 1 && len(allPeers[peerKey]) == 1 {
			unique[k] = peerVal
		}
	}
	return unique, ambiguousPhones
}

func signalDesktopAccountAliases(addr string, aliasIdx *signalDesktopAliasIndex) []string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil
	}
	peer := ""
	if aliasIdx != nil {
		peer = strings.TrimSpace(aliasIdx.unique[strings.ToLower(addr)])
	}
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		key := strings.ToLower(v)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, v)
	}
	if strings.HasPrefix(peer, "+") {
		add(peer)
		add(addr)
	} else {
		add(addr)
		add(peer)
	}
	return out
}

func signalDesktopResolveIdentity(value string, aliasIdx *signalDesktopAliasIndex) signalDesktopIdentity {
	value = strings.TrimSpace(value)
	if value == "" {
		return signalDesktopIdentity{}
	}
	if aliasIdx != nil {
		if identity, ok := aliasIdx.byE164[value]; ok {
			return identity
		}
		if identity, ok := aliasIdx.byServiceIDLower[strings.ToLower(value)]; ok {
			if identAddr := strings.TrimSpace(identity.Address); identAddr != "" && !strings.EqualFold(identAddr, value) {
				if !strings.EqualFold(aliasIdx.unique[strings.ToLower(value)], identAddr) {
					return signalDesktopIdentity{Address: value, Name: identity.Name}
				}
			}
			return identity
		}
	}
	return signalDesktopIdentity{Address: value, Name: value}
}

func signalDesktopMessageTimestamp(row signalDesktopMessageRow) int64 {
	if row.SentAt > 0 {
		return row.SentAt
	}
	return row.ReceivedAt
}

// signalDesktopCanUpdateStoredOutgoing reports whether a Desktop import row
// with original sender importSender may match and update an existing stored
// outgoing row. An identified stored row requires positive ownership from the
// Desktop import itself so a senderless import never overwrites another
// account's message.
func signalDesktopCanUpdateStoredOutgoing(storedSender, importSender string, aliasIdx *signalDesktopAliasIndex) bool {
	storedSender = strings.TrimSpace(storedSender)
	importSender = strings.TrimSpace(importSender)
	if storedSender == "" {
		return true
	}
	if importSender == "" {
		return false
	}
	return signalDesktopSameAccount(storedSender, importSender, aliasIdx)
}

func findUniqueOwnedSignalDesktopFallback(
	store *db.Store,
	conversationID, importSender string,
	sentTimestampMS int64,
	aliasIdx *signalDesktopAliasIndex,
) (*db.Message, int) {
	importSender = strings.TrimSpace(importSender)
	if store == nil || importSender == "" || sentTimestampMS <= 0 || strings.TrimSpace(conversationID) == "" {
		return nil, 0
	}
	candidates, err := store.GetSignalCompositeFallbacksBySentTimestamp(conversationID, sentTimestampMS)
	if err != nil {
		return nil, 0
	}
	prefix := "signal:" + strconv.FormatInt(sentTimestampMS, 10) + ":"
	ownerAliases := signalDesktopAccountAliases(importSender, aliasIdx)
	var match *db.Message
	for _, cand := range candidates {
		if cand == nil || !cand.IsFromMe || cand.SourcePlatform != "signal" || !strings.HasPrefix(cand.MessageID, prefix) {
			continue
		}
		if strings.TrimSpace(cand.SenderNumber) == "" {
			suffix := strings.TrimPrefix(cand.MessageID, prefix)
			hashMatches := false
			for _, alias := range ownerAliases {
				if v2keys.SignalCompositeHashMatchesSeed(conversationID, alias, sentTimestampMS, suffix) {
					hashMatches = true
					break
				}
			}
			if !hashMatches {
				continue
			}
		} else if !signalDesktopSameAccount(cand.SenderNumber, importSender, aliasIdx) {
			continue
		}
		if match != nil {
			return nil, 2
		}
		match = cand
	}
	if match == nil {
		return nil, 0
	}
	return match, 1
}

// signalDesktopSameAccount reports whether two Signal sender identifiers are
// compatible with the same account (either empty, equal, or connected by an
// unambiguous bidirectional 1:1 alias).
func signalDesktopSameAccount(a, b string, aliasIdx *signalDesktopAliasIndex) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" || strings.EqualFold(a, b) {
		return true
	}
	if aliasIdx == nil {
		return false
	}
	return strings.EqualFold(aliasIdx.unique[strings.ToLower(a)], b)
}

func signalDesktopReplyToIDWithAliases(store *db.Store, conversationID, quoteJSON string, aliasIdx *signalDesktopAliasIndex, myAddress string, skippedToSurvivor map[string]string) string {
	id, _, _ := signalDesktopReplyTargetWithAliases(store, conversationID, quoteJSON, aliasIdx, myAddress, skippedToSurvivor)
	return id
}

func signalDesktopReplyTargetWithAliases(store *db.Store, conversationID, quoteJSON string, aliasIdx *signalDesktopAliasIndex, myAddress string, skippedToSurvivor map[string]string) (string, []string, bool) {
	quoteJSON = strings.TrimSpace(quoteJSON)
	if quoteJSON == "" || quoteJSON == "null" {
		return "", nil, false
	}
	var quote signalDesktopQuote
	if err := json.Unmarshal([]byte(quoteJSON), &quote); err != nil {
		return "", nil, false
	}
	if quote.ID == 0 {
		return "", nil, false
	}
	quoteACI := strings.TrimSpace(quote.AuthorAci)
	quoteAuthor := strings.TrimSpace(quote.Author)
	rawAuthor := firstNonEmpty(quoteACI, quoteAuthor)
	if rawAuthor == "" {
		return "", nil, false
	}
	var unique map[string]string
	if aliasIdx != nil {
		unique = aliasIdx.unique
	}
	expandUnique := func(addr string) []string {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return nil
		}
		peer := strings.TrimSpace(unique[strings.ToLower(addr)])
		if peer == "" || strings.EqualFold(peer, addr) {
			return []string{addr}
		}
		if strings.HasPrefix(peer, "+") {
			return []string{peer, addr}
		}
		return []string{addr, peer}
	}
	author := rawAuthor
	if peer := strings.TrimSpace(unique[strings.ToLower(rawAuthor)]); peer != "" && strings.HasPrefix(peer, "+") {
		author = peer
	}
	mine := strings.TrimSpace(myAddress) != "" && (strings.EqualFold(author, myAddress) ||
		strings.EqualFold(rawAuthor, myAddress) ||
		strings.EqualFold(unique[strings.ToLower(author)], myAddress) ||
		strings.EqualFold(unique[strings.ToLower(rawAuthor)], myAddress))
	id, _ := signalDesktopMessageIDs(conversationID, author, quote.ID, "", mine)
	ids := []string{id}
	authors := []string{author}
	if quoteACI != "" {
		authors = append(authors, quoteACI)
		// Only include quote.Author alongside an explicit ACI when the phone
		// mapping is unambiguous (otherwise preserve the distinct explicit ACI).
		if quoteAuthor != "" && (strings.EqualFold(quoteAuthor, quoteACI) ||
			strings.EqualFold(unique[strings.ToLower(quoteACI)], quoteAuthor)) {
			authors = append(authors, quoteAuthor)
		}
	} else if quoteAuthor != "" {
		authors = append(authors, quoteAuthor)
	}
	if mine {
		// Some Note to Self messages are stored as received, and outgoing rows
		// may carry either the phone number or unambiguous ACI alias of myAddress.
		// Prefer verified account-specific numeric and composite fallback IDs
		// before falling back to senderless local:<hash> aliases.
		received, _ := signalDesktopMessageIDs(conversationID, author, quote.ID, "", false)
		tsStr := strconv.FormatInt(quote.ID, 10)
		ids = []string{"signal:" + tsStr}
		seenAuthor := map[string]bool{}
		seenSeed := map[string]bool{}
		var altReceivedIDs []string
		addCandidate := func(candidate string) {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				return
			}
			key := strings.ToLower(candidate)
			if !seenAuthor[key] {
				seenAuthor[key] = true
				authors = append(authors, candidate)
				if !strings.EqualFold(candidate, author) {
					altReceived, _ := signalDesktopMessageIDs(conversationID, candidate, quote.ID, "", false)
					altReceivedIDs = append(altReceivedIDs, altReceived)
				}
			}
			variants := []string{candidate}
			if lower := strings.ToLower(candidate); lower != candidate {
				variants = append(variants, lower)
			}
			if upper := strings.ToUpper(candidate); upper != candidate {
				variants = append(variants, upper)
			}
			for _, v := range variants {
				if seenSeed[v] {
					continue
				}
				seenSeed[v] = true
				ids = append(ids, "signal:"+tsStr+":"+v2keys.SignalIncomingSourceID(conversationID, v, quote.ID))
			}
		}
		seedCandidates := append([]string{}, authors...)
		seedCandidates = append(seedCandidates, expandUnique(myAddress)...)
		for _, candidate := range seedCandidates {
			addCandidate(candidate)
		}
		if ownerAddr := firstNonEmpty(myAddress, author); ownerAddr != "" {
			fb, fbCount := findUniqueOwnedSignalDesktopFallback(store, conversationID, ownerAddr, quote.ID, aliasIdx)
			if fbCount > 1 {
				return "", nil, false
			}
			if fbCount == 1 && fb != nil {
				ids = append(ids, fb.MessageID)
			}
		}
		ids = append(ids, id, received)
		ids = append(ids, altReceivedIDs...)
	} else {
		// Also check outgoing numeric, author-hashed composite fallback, and
		// deterministic local IDs for explicitly identified historical authors
		// (expanding only through unambiguous bidirectional 1:1 aliases across
		// Desktop and persisted signal_account_aliases). Because mine is false,
		// SignalQuotedMessageID enforces a positive matching sender and never
		// matches senderless rows.
		tsStr := strconv.FormatInt(quote.ID, 10)
		ids = append(ids, "signal:"+tsStr)
		expanded := make([]string, 0, len(authors)*2)
		for _, cand := range authors {
			expanded = append(expanded, expandUnique(cand)...)
		}
		seenAuthor := map[string]bool{}
		seenSeed := map[string]bool{}
		for _, candidate := range expanded {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			if key := strings.ToLower(candidate); !seenAuthor[key] {
				seenAuthor[key] = true
				authors = append(authors, candidate)
			}
			variants := []string{candidate}
			if lower := strings.ToLower(candidate); lower != candidate {
				variants = append(variants, lower)
			}
			if upper := strings.ToUpper(candidate); upper != candidate {
				variants = append(variants, upper)
			}
			for _, v := range variants {
				if seenSeed[v] {
					continue
				}
				seenSeed[v] = true
				ids = append(ids, "signal:"+tsStr+":"+v2keys.SignalIncomingSourceID(conversationID, v, quote.ID))
			}
		}
		localOutID, _ := signalDesktopMessageIDs(conversationID, author, quote.ID, "", true)
		ids = append(ids, localOutID)
	}
	if len(skippedToSurvivor) > 0 {
		for _, cand := range append([]string(nil), ids...) {
			if surv := strings.TrimSpace(skippedToSurvivor[cand]); surv != "" {
				ids = append(ids, surv)
			}
		}
	}
	stored, err := store.SignalQuotedMessageIDWithExplicitACI(conversationID, ids, authors, quoteACI, mine, quote.ID)
	if err != nil {
		return "", nil, false
	}
	return stored, authors, mine
}

func signalDesktopStoredReactions(reactionsJSON string, aliasIdx *signalDesktopAliasIndex) (string, error) {
	reactionsJSON = strings.TrimSpace(reactionsJSON)
	if reactionsJSON == "" || reactionsJSON == "null" {
		return "", nil
	}
	var items []signalDesktopReaction
	if err := json.Unmarshal([]byte(reactionsJSON), &items); err != nil {
		return "", err
	}
	if len(items) == 0 {
		return "", nil
	}
	byEmoji := map[string]*signalStoredReaction{}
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
		actor := signalDesktopResolveIdentity(item.FromID, aliasIdx).Address
		if actor == "" {
			actor = strings.TrimSpace(item.FromID)
		}
		if actor != "" {
			entry.Actors = appendUnique(entry.Actors, actor)
		}
	}
	if len(byEmoji) == 0 {
		return "", nil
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
		return "", err
	}
	return string(data), nil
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
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return "[Photo]"
	case strings.HasPrefix(mimeType, "video/"):
		return "[Video]"
	case strings.HasPrefix(mimeType, "audio/"):
		return "[Audio]"
	default:
		return "[Attachment]"
	}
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

func findSignalDesktopMissingEditPlaceholder(
	store *db.Store,
	msg *db.Message,
	importSender string,
	explicitACI string,
	aliasIdx *signalDesktopAliasIndex,
) *db.Message {
	if store == nil || msg == nil || msg.TimestampMS <= 0 || strings.TrimSpace(msg.ConversationID) == "" {
		return nil
	}
	candidates, err := store.GetAllMessagesByConversationAtTimestamp(msg.ConversationID, msg.TimestampMS)
	if err != nil {
		return nil
	}
	importSender = strings.TrimSpace(importSender)
	normTargetACI := strings.ToLower(strings.TrimSpace(explicitACI))
	if strings.HasPrefix(normTargetACI, "+") {
		normTargetACI = ""
	}
	if normTargetACI == "" && !msg.IsFromMe {
		if s := strings.ToLower(strings.TrimSpace(msg.SenderNumber)); s != "" && !strings.HasPrefix(s, "+") {
			normTargetACI = s
		}
	}
	var matched *db.Message
	for _, cand := range candidates {
		if cand == nil || !strings.HasPrefix(strings.TrimSpace(cand.MessageID), "signal:missing-edit:") {
			continue
		}
		if cand.IsFromMe != msg.IsFromMe {
			continue
		}
		aciMatched := false
		if phACI, aErr := store.SignalMessageAuthorACI(cand.MessageID); aErr != nil {
			return nil
		} else if phACI != "" {
			if msg.IsFromMe || normTargetACI == "" || !strings.EqualFold(phACI, normTargetACI) {
				continue
			}
			aciMatched = true
		}
		candSender := strings.TrimSpace(cand.SenderNumber)
		if !aciMatched && candSender != "" {
			// Require positive ownership from the Desktop import's own sender
			// (never a sender borrowed from an existing stored row) before
			// consuming an identified placeholder.
			if importSender == "" || !signalDesktopSameAccount(candSender, importSender, aliasIdx) {
				continue
			}
		}
		if matched != nil {
			return nil
		}
		matched = cand
	}
	return matched
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
