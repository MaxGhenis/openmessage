package migration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/whatsappmedia"
)

const scheduledMediaMaxBytes int64 = 128 << 20

const legacySnapshotSuffix = ".source"

// Options names the immutable source and the staged v2 destinations. Transform
// never publishes the staged paths; the CLI owns the final atomic rename.
type Options struct {
	SourcePath      string
	TempStorePath   string
	TempBlobPath    string
	TargetPath      string
	TargetStorePath string
	Check           bool
}

type accountSpec struct {
	Platform    string
	AccountID   string
	BridgeKey   string
	DisplayName string
	Mode        sqlite.AccountMode
}

var platformAccounts = map[string]accountSpec{
	"sms": {
		Platform: "sms", AccountID: "google-primary", BridgeKey: "google_messages",
		DisplayName: "Google Messages", Mode: sqlite.AccountModeLive,
	},
	"whatsapp": {
		Platform: "whatsapp", AccountID: "whatsapp-primary", BridgeKey: "whatsmeow",
		DisplayName: "WhatsApp", Mode: sqlite.AccountModeLive,
	},
	"signal": {
		Platform: "signal", AccountID: "signal-primary", BridgeKey: "signal_cli",
		DisplayName: "Signal", Mode: sqlite.AccountModeLive,
	},
	"gchat": {
		Platform: "gchat", AccountID: "gchat-archive", BridgeKey: "gchat",
		DisplayName: "Google Chat archive", Mode: sqlite.AccountModeArchive,
	},
	"imessage": {
		Platform: "imessage", AccountID: "imessage-archive", BridgeKey: "imessage",
		DisplayName: "iMessage archive", Mode: sqlite.AccountModeArchive,
	},
}

type identityKey = v2keys.Identity

type identityCandidate struct {
	Key         identityKey
	Raw         string
	DisplayName string
	IsSelf      bool
	Priority    int
}

type participantPlan struct {
	Identity identityKey
	Name     string
}

type conversationPlan struct {
	Legacy       legacyConversation
	Account      accountSpec
	V2ID         string
	Participants []participantPlan
}

type unifiedIdentifier struct {
	Platform string `json:"platform"`
	Value    string `json:"value"`
}

type unifiedContactPlan struct {
	Legacy     legacyUnifiedContact
	PersonID   string
	Identities []identityKey
}

type legacyParticipant struct {
	Name      string `json:"name"`
	Number    string `json:"number"`
	Phone     string `json:"phone"`
	Email     string `json:"email"`
	ID        string `json:"id"`
	ContactID string `json:"contact_id"`
	IsMe      bool   `json:"is_me"`
	IsMeCamel bool   `json:"isMe"`
}

type expectedMessage struct {
	Legacy   legacyMessage
	Platform string
	Account  accountSpec
	V2ID     string
	RemoteID string
	MediaID  string
}

type reactionPlan struct {
	Row sqlite.ReactionApply
}

type scheduledBlob struct {
	OutboxID string
	Ref      blob.BlobRef
}

type transformState struct {
	baseTimestampMS int64
	accounts        map[string]accountSpec
	identities      map[identityKey]*identityCandidate
	conversations   map[string]*conversationPlan
	unified         []unifiedContactPlan

	contactIdentityKeys       map[identityKey]struct{}
	contactRowsMapped         int64
	expectedLinks             int64
	expectedParticipants      int64
	expectedHistory           map[string]expectedMessage
	expectedHistoryByPlatform map[string]map[string]struct{}
	scheduledMessages         map[string]struct{}
	expectedCursors           int64
	expectedPendingMedia      int64
	scheduledBlobs            []scheduledBlob
	reactions                 []reactionPlan
	signalVerifiedAliases     map[string][]string
}

// Transform creates and validates a complete staged v2 store using only
// repository writers. A failed validation returns both the report and an
// error wrapping ErrValidation so callers can still emit the evidence.
func Transform(ctx context.Context, options Options) (report Report, returnErr error) {
	report = Report{
		Format:            ReportFormat,
		Check:             options.Check,
		TableCounts:       map[string]TableReconciliation{},
		PlatformCounts:    map[string]PlatformReconciliation{},
		Warnings:          []string{},
		MessageCollisions: []MessageCollision{},
		SampledHashes:     []SampledHash{},
		Target: TargetReport{
			Path: options.TargetPath, DatabasePath: options.TargetStorePath,
			Counts: map[string]int64{}, MigrationChecksums: []string{},
		},
	}
	if ctx == nil {
		return report, fmt.Errorf("%w: context is nil", ErrTransform)
	}
	for name, value := range map[string]string{
		"source path": options.SourcePath, "temporary store path": options.TempStorePath,
		"temporary blob path": options.TempBlobPath, "target store path": options.TargetStorePath,
	} {
		if strings.TrimSpace(value) == "" {
			return report, fmt.Errorf("%w: %s is empty", ErrTransform, name)
		}
	}
	if err := requireAbsent(options.TempStorePath); err != nil {
		return report, fmt.Errorf("%w: temporary store: %v", ErrTransform, err)
	}
	if err := requireAbsent(options.TempBlobPath); err != nil {
		return report, fmt.Errorf("%w: temporary blob store: %v", ErrTransform, err)
	}
	tempSourcePath := options.TempStorePath + legacySnapshotSuffix
	if err := requireAbsent(tempSourcePath); err != nil {
		return report, fmt.Errorf("%w: temporary legacy snapshot: %v", ErrTransform, err)
	}
	stageParent := filepath.Dir(options.TempStorePath)
	if err := os.MkdirAll(stageParent, 0o700); err != nil {
		return report, fmt.Errorf("%w: create staged store directory: %v", ErrTransform, err)
	}
	if err := os.Chmod(stageParent, 0o700); err != nil {
		return report, fmt.Errorf("%w: secure staged store directory: %v", ErrTransform, err)
	}

	dataset, sourceReport, err := loadLegacySource(ctx, options.SourcePath, tempSourcePath)
	report.Source = sourceReport
	if err != nil {
		return report, err
	}
	report.Dropped = dataset.dropped
	report.Reactions.MessagesWithReactions = dataset.reactionsBearingMessages
	report.SignalLocalRows = dataset.signalLocalRows
	report.ReadState = ReadStateReport{
		LossyWarning:                 "legacy read state was lossy",
		ConversationsWithUnreadCount: dataset.unreadRows,
	}
	report.Schedule = scheduleReport(dataset)
	report.Media.LegacyAttachments = dataset.mediaRows

	state, err := buildTransformState(dataset, &report)
	if err != nil {
		return report, fmt.Errorf("%w: plan transform: %v", ErrSource, err)
	}
	target, err := sqlite.Open(options.TempStorePath)
	if err != nil {
		return report, fmt.Errorf("%w: initialize merged v2 schema: %v", ErrTransform, err)
	}
	targetOpen := true
	defer func() {
		if targetOpen {
			if closeErr := target.Close(); closeErr != nil && returnErr == nil {
				returnErr = fmt.Errorf("%w: close staged v2 store: %v", ErrTransform, closeErr)
			}
		}
	}()
	blobs, err := blob.New(options.TempBlobPath)
	if err != nil {
		return report, fmt.Errorf("%w: initialize staged blob store: %v", ErrTransform, err)
	}

	clockMS := state.baseTimestampMS
	now := func() time.Time { return time.UnixMilli(clockMS) }
	messageRepository, err := sqlite.NewMessageRepository(target, now)
	if err != nil {
		return report, fmt.Errorf("%w: initialize message importer: %v", ErrTransform, err)
	}
	reactionRepository, err := sqlite.NewReactionRepository(target, now)
	if err != nil {
		return report, fmt.Errorf("%w: initialize reaction importer: %v", ErrTransform, err)
	}
	outboxRepository, err := sqlite.NewOutboxRepository(target, now)
	if err != nil {
		return report, fmt.Errorf("%w: initialize outbox importer: %v", ErrTransform, err)
	}

	if err := writeAccounts(target, state); err != nil {
		return report, fmt.Errorf("%w: %v", ErrTransform, err)
	}
	if err := writeIdentities(target, state); err != nil {
		return report, fmt.Errorf("%w: %v", ErrTransform, err)
	}
	if err := writePeople(target, state); err != nil {
		return report, fmt.Errorf("%w: %v", ErrTransform, err)
	}
	if err := writeConversations(target, state); err != nil {
		return report, fmt.Errorf("%w: %v", ErrTransform, err)
	}
	if err := writeHistory(ctx, messageRepository, dataset, state, &clockMS, &report); err != nil {
		return report, fmt.Errorf("%w: %v", ErrTransform, err)
	}
	if err := writeReactions(ctx, reactionRepository, state, &report); err != nil {
		return report, fmt.Errorf("%w: %v", ErrTransform, err)
	}
	// Warnings render after reaction planning and writing, which contribute
	// degradation counters just like participant planning does.
	appendRequiredWarnings(&report)
	if err := writeScheduled(
		ctx, messageRepository, outboxRepository, blobs, dataset, state, &clockMS, &report,
	); err != nil {
		return report, fmt.Errorf("%w: %v", ErrTransform, err)
	}
	if err := writeReadCursors(target, dataset, state, &report); err != nil {
		return report, fmt.Errorf("%w: %v", ErrTransform, err)
	}

	storeID, err := target.StoreInstanceID()
	if err != nil {
		return report, fmt.Errorf("%w: read staged store ID: %v", ErrTransform, err)
	}
	report.Target.StoreInstanceID = storeID
	if err := target.Close(); err != nil {
		return report, fmt.Errorf("%w: close staged v2 store: %v", ErrTransform, err)
	}
	targetOpen = false
	if err := checkpointAndSyncSQLite(ctx, options.TempStorePath); err != nil {
		return report, fmt.Errorf("%w: finalize staged v2 database: %v", ErrTransform, err)
	}

	if err := validateTarget(ctx, options, dataset, state, &report); err != nil {
		return report, err
	}
	report.OK = true
	return report, nil
}

func buildTransformState(dataset legacyDataset, report *Report) (*transformState, error) {
	state := &transformState{
		baseTimestampMS: minLegacyTimestamp(dataset),
		accounts:        map[string]accountSpec{}, identities: map[identityKey]*identityCandidate{},
		conversations:             map[string]*conversationPlan{},
		contactIdentityKeys:       map[identityKey]struct{}{},
		expectedHistory:           map[string]expectedMessage{},
		expectedHistoryByPlatform: map[string]map[string]struct{}{},
		scheduledMessages:         map[string]struct{}{},
	}

	for _, legacy := range dataset.conversations {
		account, err := accountForPlatform(normalizeLegacyPlatform(legacy.Platform))
		if err != nil {
			return nil, err
		}
		state.accounts[account.Platform] = account
		plan := &conversationPlan{
			Legacy: legacy, Account: account,
			V2ID: v2keys.DeriveID("conversation", account.AccountID, legacy.ID),
		}
		// A real legacy store carries conversations with an empty-string or
		// malformed participants column. Those are unparseable JSON, but the
		// conversation itself (and its messages) is fine — migrate it with no
		// participants rather than aborting the whole cutover on a degraded
		// roster. Empty is silent; malformed is counted for the operator.
		var participants []legacyParticipant
		if trimmed := strings.TrimSpace(legacy.ParticipantsJSON); trimmed != "" {
			if err := json.Unmarshal([]byte(trimmed), &participants); err != nil {
				participants = nil
				report.Dropped.MalformedParticipants++
			}
		}
		seen := map[identityKey]bool{}
		for index, participant := range participants {
			value := firstNonEmpty(
				participant.Number, participant.Phone, participant.Email,
				participant.ID, participant.ContactID,
			)
			if strings.TrimSpace(value) == "" {
				// Never key an identity by display name. A conversation-scoped
				// synthetic value preserves the participant without merging names.
				if strings.TrimSpace(participant.Name) == "" {
					continue
				}
				value = fmt.Sprintf("legacy-participant:%s:%d", legacy.ID, index)
			}
			key, err := addIdentity(
				state, account, value, participant.Name,
				participant.IsMe || participant.IsMeCamel || strings.EqualFold(strings.TrimSpace(value), "me"), 10,
			)
			if err != nil {
				return nil, fmt.Errorf("conversation %q participant %d: %w", legacy.ID, index, err)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			plan.Participants = append(plan.Participants, participantPlan{Identity: key, Name: participant.Name})
		}
		state.expectedParticipants += int64(len(plan.Participants))
		state.conversations[legacy.ID] = plan
	}

	state.signalVerifiedAliases = verifiedSignalAliasMap(dataset)
	displacedSignalSenders, _ := signalCollisionOwnership(dataset.messages, state.signalVerifiedAliases)
	for _, message := range dataset.messages {
		account, _ := accountForPlatform(normalizeLegacyPlatform(message.Platform))
		state.accounts[account.Platform] = account
		if strings.TrimSpace(message.SenderNumber) != "" {
			isSelf := message.IsFromMe
			if isSelf && account.Platform == "signal" {
				if _, displaced := displacedSignalSenders[strings.ToLower(strings.TrimSpace(message.SenderNumber))]; displaced {
					isSelf = false
				}
			}
			if _, err := addIdentity(
				state, account, message.SenderNumber, message.SenderName, isSelf, 20,
			); err != nil {
				return nil, fmt.Errorf("message %q sender: %w", message.ID, err)
			}
		}
	}

	planLegacyReactions(dataset, state, displacedSignalSenders, report)

	if len(dataset.contacts) > 0 {
		account, _ := accountForPlatform("sms")
		state.accounts[account.Platform] = account
		for _, contact := range dataset.contacts {
			if strings.TrimSpace(contact.Number) == "" {
				report.Warnings = append(report.Warnings,
					fmt.Sprintf("contact %s had no number and could not produce an identity", contact.ID))
				continue
			}
			key, err := addIdentity(state, account, contact.Number, contact.Name, false, 30)
			if err != nil {
				return nil, fmt.Errorf("contact %q: %w", contact.ID, err)
			}
			state.contactIdentityKeys[key] = struct{}{}
			state.contactRowsMapped++
		}
	}

	identityOwners := map[identityKey]string{}
	for _, legacy := range dataset.unified {
		if strings.TrimSpace(legacy.ID) == "" {
			return nil, fmt.Errorf("unified contact has an empty ID")
		}
		plan := unifiedContactPlan{
			Legacy:   legacy,
			PersonID: v2keys.DeriveID("person", "", legacy.ID),
		}
		var identifiers []unifiedIdentifier
		if err := json.Unmarshal([]byte(legacy.IdentifiersJSON), &identifiers); err != nil {
			return nil, fmt.Errorf("unified contact %q identifiers JSON: %w", legacy.ID, err)
		}
		seen := map[identityKey]bool{}
		for index, identifier := range identifiers {
			if strings.TrimSpace(identifier.Value) == "" {
				return nil, fmt.Errorf("unified contact %q identifier %d is empty", legacy.ID, index)
			}
			account, err := accountForPlatform(normalizeLegacyPlatform(identifier.Platform))
			if err != nil {
				return nil, fmt.Errorf("unified contact %q identifier %d: %w", legacy.ID, index, err)
			}
			state.accounts[account.Platform] = account
			key, err := addIdentity(state, account, identifier.Value, legacy.DisplayName, false, 40)
			if err != nil {
				return nil, fmt.Errorf("unified contact %q identifier %d: %w", legacy.ID, index, err)
			}
			if seen[key] {
				continue
			}
			if owner, exists := identityOwners[key]; exists && owner != legacy.ID {
				return nil, fmt.Errorf(
					"explicit identity %q is owned by both unified contacts %q and %q",
					key.Canonical, owner, legacy.ID,
				)
			}
			identityOwners[key] = legacy.ID
			seen[key] = true
			plan.Identities = append(plan.Identities, key)
			state.expectedLinks++
		}
		state.unified = append(state.unified, plan)
	}
	// Materialize both endpoints of every verified Signal alias pair (and
	// propagate IsSelf to a verified self alias) so live v2 workers can always
	// resolve phone <-> ACI alias lookups in either direction after migration.
	if len(state.signalVerifiedAliases) > 0 {
		signalAccount, _ := accountForPlatform("signal")
		type aliasSeed struct {
			value       string
			displayName string
			isSelf      bool
		}
		var seeds []aliasSeed
		for key, candidate := range state.identities {
			if key.AccountID != signalAccount.AccountID {
				continue
			}
			for _, alias := range state.signalVerifiedAliases[strings.ToLower(strings.TrimSpace(key.Canonical))] {
				seeds = append(seeds, aliasSeed{
					value:       alias,
					displayName: candidate.DisplayName,
					isSelf:      candidate.IsSelf,
				})
			}
		}
		for _, seed := range seeds {
			state.accounts[signalAccount.Platform] = signalAccount
			if _, err := addIdentity(state, signalAccount, seed.value, seed.displayName, seed.isSelf, 15); err != nil {
				return nil, fmt.Errorf("verified signal alias %q: %w", seed.value, err)
			}
		}
	}
	return state, nil
}

type legacyReaction struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

func planLegacyReactions(dataset legacyDataset, state *transformState, displacedSignalSenders map[string]struct{}, report *Report) {
	ownNumbers := map[string]map[string]struct{}{}
	addOwn := func(platform, actor string) {
		actor = strings.TrimSpace(actor)
		if actor == "" {
			return
		}
		if ownNumbers[platform] == nil {
			ownNumbers[platform] = map[string]struct{}{}
		}
		norm := normalizeLegacyReactionActor(platform, actor)
		if platform == "signal" {
			norm = strings.ToLower(norm)
		}
		ownNumbers[platform][norm] = struct{}{}
	}
	// For Signal, collect canonical non-displaced outgoing sender groups so an
	// unverified phone + unrelated ACI without a verified alias never both claim
	// SelfReactorKey ('self') and drop one another's reactions on the same message.
	signalOwnCanonical := func(raw string) string {
		lower := strings.ToLower(strings.TrimSpace(raw))
		if lower == "" {
			return ""
		}
		if !strings.HasPrefix(lower, "+") {
			for _, alias := range state.signalVerifiedAliases[lower] {
				if aLower := strings.ToLower(strings.TrimSpace(alias)); strings.HasPrefix(aLower, "+") {
					return aLower
				}
			}
		}
		return lower
	}
	signalOwnMaxTS := map[string]int64{}
	signalOwnMembers := map[string][]string{}
	for _, message := range dataset.messages {
		platform, number := normalizeLegacyPlatform(message.Platform), strings.TrimSpace(message.SenderNumber)
		if !message.IsFromMe {
			continue
		}
		if platform == "signal" {
			if number == "" {
				continue
			}
			lower := strings.ToLower(number)
			if _, displaced := displacedSignalSenders[lower]; displaced {
				continue
			}
			if isE164(number) || isSignalACI(number) {
				canon := signalOwnCanonical(number)
				if message.TimestampMS > signalOwnMaxTS[canon] {
					signalOwnMaxTS[canon] = message.TimestampMS
				}
				signalOwnMembers[canon] = append(signalOwnMembers[canon], number)
				for _, alias := range state.signalVerifiedAliases[lower] {
					if _, displaced := displacedSignalSenders[strings.ToLower(strings.TrimSpace(alias))]; !displaced {
						signalOwnMembers[canon] = append(signalOwnMembers[canon], alias)
					}
				}
			}
			continue
		}
		if isE164(number) {
			addOwn(platform, number)
		}
	}
	// Only elect a single verified Signal self group into ownNumbers["signal"]
	// so distinct unverified phone/ACI senders preserve separate identity-keyed
	// reactions until verified alias or active-account evidence links them.
	if len(signalOwnMembers) == 1 {
		for _, members := range signalOwnMembers {
			for _, m := range members {
				addOwn("signal", m)
			}
		}
	} else if len(signalOwnMembers) > 1 {
		var bestCanon string
		var bestTS int64 = -1
		tie := false
		for canon, ts := range signalOwnMaxTS {
			if ts > bestTS {
				bestTS = ts
				bestCanon = canon
				tie = false
			} else if ts == bestTS {
				tie = true
			}
		}
		if !tie && bestCanon != "" {
			for _, m := range signalOwnMembers[bestCanon] {
				addOwn("signal", m)
			}
		}
	}
	remoteByLegacyID := buildLegacyRemoteIDMap(dataset.messages, state.signalVerifiedAliases)
	for _, message := range dataset.messages {
		raw := strings.TrimSpace(message.Reactions)
		if raw == "" || raw == "null" || raw == "[]" {
			continue
		}
		var entries []legacyReaction
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			report.Dropped.MalformedReactions++
			continue
		}
		conversation := state.conversations[message.ConversationID]
		if conversation == nil {
			continue
		}
		remoteID := remoteByLegacyID[message.ID]
		if remoteID == "" {
			remoteID = deriveRemoteMessageID(message)
		}
		messageID := v2keys.DeriveID("message", conversation.Account.AccountID,
			message.ConversationID+"\x1f"+remoteID)
		seen := map[string]struct{}{}
		messageMalformed, messageUnmappable := false, false
		before := len(state.reactions)
		for entryIndex, entry := range entries {
			emoji := strings.TrimSpace(entry.Emoji)
			if emoji == "" {
				messageMalformed = true
				continue
			}
			actors := entry.Actors
			if len(actors) == 0 && entry.Count > 0 {
				actors = []string{""}
				report.Reactions.ActorlessCountCollapsed += int64(max(entry.Count-1, 0))
			}
			report.Reactions.RowsPlannable += int64(len(actors))
			if len(entry.Actors) > 0 && entry.Count > len(entry.Actors) {
				report.Reactions.ActorCountSurplusDropped += int64(entry.Count - len(entry.Actors))
			}
			for _, actor := range actors {
				actor = strings.TrimSpace(actor)
				row := sqlite.ReactionApply{
					AccountID: conversation.Account.AccountID, ConversationID: conversation.V2ID,
					MessageID: messageID, Emoji: emoji, OccurredAtMS: message.TimestampMS + int64(entryIndex),
				}
				platform := conversation.Account.Platform
				normalizedActor := normalizeLegacyReactionActor(platform, actor)
				switch {
				case strings.EqualFold(actor, "me") || isOwnReactionActor(platform, actor, normalizedActor, ownNumbers[platform]):
					row.ReactorKey, row.ReactorIsSelf, row.ReactorLabel = sqlite.SelfReactorKey, true, sqlite.SelfReactorLabel
					if platform == "signal" && normalizedActor != "" && !strings.EqualFold(actor, "me") {
						if key, err := addIdentity(state, conversation.Account, normalizedActor, "", true, 5); err == nil {
							id := identityID(key)
							row.ReactorIdentityID = &id
						}
					}
				case actor == "":
					row.ReactorKey = "anon:" + emoji
				default:
					// Live ingest resolves non-self Google participant numbers and
					// WhatsApp/Signal actor tokens through this exact IdentityKey path;
					// using it here makes a post-cutover frame hit the seeded PK.
					key, err := addIdentity(state, conversation.Account, normalizedActor, "", false, 5)
					if err != nil {
						messageUnmappable = true
						continue
					}
					id := identityID(key)
					row.ReactorKey, row.ReactorIdentityID, row.ReactorLabel = id, &id, ""
				}
				if _, exists := seen[row.ReactorKey]; exists {
					report.Reactions.DuplicateRowsDropped++
					continue
				}
				seen[row.ReactorKey] = struct{}{}
				state.reactions = append(state.reactions, reactionPlan{Row: row})
			}
		}
		if messageMalformed {
			report.Dropped.MalformedReactions++
		}
		if messageUnmappable {
			report.Dropped.UnmappableReactions++
		}
		if len(state.reactions) > before {
			report.Reactions.MessagesSeeded++
			report.Reactions.RowsSeeded += int64(len(state.reactions) - before)
		} else if !messageMalformed && !messageUnmappable {
			report.Reactions.MessagesFullyDeduplicated++
		}
	}
}

func isE164(value string) bool {
	if len(value) < 2 || value[0] != '+' {
		return false
	}
	for _, char := range value[1:] {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func normalizeLegacyReactionActor(platform, actor string) string {
	actor = strings.TrimSpace(actor)
	// Cross-reference whatsAppIdentity in whatsappdecoder.go: canonical user
	// JIDs become E.164 before IdentityKey on live ingest.
	if platform == "whatsapp" {
		const suffix = "@s.whatsapp.net"
		if strings.HasSuffix(strings.ToLower(actor), suffix) {
			user := actor[:len(actor)-len(suffix)]
			allDigits := user != ""
			for _, char := range user {
				if char < '0' || char > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return "+" + user
			}
		}
	}
	return actor
}

func isOwnReactionActor(platform, raw, normalized string, own map[string]struct{}) bool {
	if platform == "signal" {
		normalized = strings.ToLower(normalized)
	}
	if _, ok := own[normalized]; ok {
		return true
	}
	if platform == "whatsapp" {
		user := strings.SplitN(strings.TrimSpace(raw), "@", 2)[0]
		_, ok := own["+"+user]
		return ok
	}
	return false
}

func writeReactions(
	ctx context.Context,
	repository *sqlite.ReactionRepository,
	state *transformState,
	report *Report,
) error {
	rows := make([]sqlite.ReactionApply, 0, len(state.reactions))
	for _, planned := range state.reactions {
		rows = append(rows, planned.Row)
	}
	seeded, err := repository.SeedReactions(ctx, rows)
	if err != nil {
		return fmt.Errorf("seed legacy reactions: %w", err)
	}
	if seeded != report.Reactions.RowsSeeded {
		report.Reactions.SeedConflicts += report.Reactions.RowsSeeded - seeded
		report.Warnings = append(report.Warnings, fmt.Sprintf("reaction seeding inserted %d of %d planned rows; validation will diagnose message-key collisions", seeded, report.Reactions.RowsSeeded))
	}
	return nil
}

func writeAccounts(target *sqlite.Store, state *transformState) error {
	platforms := sortedAccountPlatforms(state.accounts)
	for _, platform := range platforms {
		account := state.accounts[platform]
		if err := target.UpsertAccount(sqlite.Account{
			AccountID: account.AccountID, BridgeKey: account.BridgeKey,
			DisplayName: account.DisplayName, Mode: account.Mode, Enabled: true,
			ConfigJSON: "{}", CreatedAtMS: state.baseTimestampMS, UpdatedAtMS: state.baseTimestampMS,
		}); err != nil {
			return fmt.Errorf("upsert %s account: %w", platform, err)
		}
		deviceID := v2keys.DeriveID("device", account.AccountID, account.AccountID+"\x1flocal")
		if err := target.UpsertDevice(sqlite.Device{
			DeviceID: deviceID, AccountID: account.AccountID,
			Kind: sqlite.DeviceKindLocalInstallation, DisplayName: "OpenMessage",
			State: sqlite.DeviceStateActive, IsCurrent: true,
			CreatedAtMS: state.baseTimestampMS, UpdatedAtMS: state.baseTimestampMS,
		}); err != nil {
			return fmt.Errorf("upsert %s migration device: %w", platform, err)
		}
	}
	return nil
}

func writeIdentities(target *sqlite.Store, state *transformState) error {
	keys := make([]identityKey, 0, len(state.identities))
	for key := range state.identities {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return identityID(keys[i]) < identityID(keys[j]) })
	for _, key := range keys {
		candidate := state.identities[key]
		metaJSON := "{}"
		if key.AccountID == "signal-primary" {
			if aliases := state.signalVerifiedAliases[strings.ToLower(strings.TrimSpace(key.Canonical))]; len(aliases) > 0 {
				if encoded, err := json.Marshal(map[string][]string{"signal_aliases": aliases}); err == nil {
					metaJSON = string(encoded)
				}
			}
		}
		if err := target.UpsertIdentity(sqlite.Identity{
			IdentityID: identityID(key), AccountID: key.AccountID,
			Kind: sqlite.IdentityKind(key.Kind), CanonicalValue: key.Canonical,
			RawValue: candidate.Raw, DisplayName: candidate.DisplayName,
			IsSelf: candidate.IsSelf, MetadataJSON: metaJSON,
			CreatedAtMS: state.baseTimestampMS, UpdatedAtMS: state.baseTimestampMS,
		}); err != nil {
			return fmt.Errorf("upsert identity %q: %w", key.Canonical, err)
		}
	}
	return nil
}

func writePeople(target *sqlite.Store, state *transformState) error {
	for _, plan := range state.unified {
		if err := target.CreatePerson(sqlite.Person{
			PersonID: plan.PersonID, DisplayName: plan.Legacy.DisplayName,
			SortName:    strings.ToLower(strings.TrimSpace(plan.Legacy.DisplayName)),
			CreatedAtMS: state.baseTimestampMS, UpdatedAtMS: state.baseTimestampMS,
		}); err != nil {
			return fmt.Errorf("create person for unified contact %q: %w", plan.Legacy.ID, err)
		}
		for index, key := range plan.Identities {
			if err := target.LinkIdentityToPerson(sqlite.PersonIdentity{
				IdentityID: identityID(key), PersonID: plan.PersonID,
				Provenance: sqlite.IdentityProvenanceExplicit, Confidence: 1,
				IsPrimary: index == 0, LinkedAtMS: state.baseTimestampMS,
			}); err != nil {
				return fmt.Errorf("link unified contact %q identity %q: %w", plan.Legacy.ID, key.Canonical, err)
			}
		}
	}
	return nil
}

func writeConversations(target *sqlite.Store, state *transformState) error {
	ids := make([]string, 0, len(state.conversations))
	for id := range state.conversations {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, legacyID := range ids {
		plan := state.conversations[legacyID]
		createdAt, lastMessageAt := conversationTimes(plan.Legacy, state.baseTimestampMS)
		kind := sqlite.ConversationKindDirect
		if plan.Legacy.IsGroup {
			kind = sqlite.ConversationKindGroup
		}
		notification := sqlite.NotificationMode(strings.ToLower(strings.TrimSpace(plan.Legacy.NotificationMode)))
		switch notification {
		case sqlite.NotificationModeAll, sqlite.NotificationModeMentions, sqlite.NotificationModeMuted:
		default:
			notification = sqlite.NotificationModeAll
		}
		var archivedAt *int64
		if strings.EqualFold(strings.TrimSpace(plan.Legacy.Tab), "archive") {
			value := lastMessageAt
			if value == 0 {
				value = createdAt
			}
			archivedAt = &value
		}
		if err := target.UpsertConversation(sqlite.Conversation{
			ConversationID: plan.V2ID, AccountID: plan.Account.AccountID,
			RemoteConversationID: v2keys.NormalizeRemoteConversationID(plan.Account.Platform, plan.Legacy.ID),
			Kind:                 kind, Title: plan.Legacy.Name, NotificationMode: notification,
			IsFavorite: plan.Legacy.IsFavorite, ArchivedAtMS: archivedAt,
			LastMessageAtMS: lastMessageAt, MetadataJSON: "{}",
			CreatedAtMS: createdAt, UpdatedAtMS: maxInt64(createdAt, lastMessageAt),
		}); err != nil {
			return fmt.Errorf("upsert conversation %q: %w", legacyID, err)
		}
		participants := make([]sqlite.ConversationParticipant, 0, len(plan.Participants))
		for _, participant := range plan.Participants {
			participants = append(participants, sqlite.ConversationParticipant{
				AccountID: plan.Account.AccountID, ConversationID: plan.V2ID,
				IdentityID: identityID(participant.Identity), Role: sqlite.ParticipantRoleMember,
				DisplayName: participant.Name, IsActive: true,
			})
		}
		if err := target.ReplaceConversationParticipants(plan.V2ID, participants); err != nil {
			return fmt.Errorf("replace conversation %q participants: %w", legacyID, err)
		}
	}
	return nil
}

func writeHistory(
	ctx context.Context,
	repository *sqlite.MessageRepository,
	dataset legacyDataset,
	state *transformState,
	clockMS *int64,
	report *Report,
) error {
	remoteByLegacyID := buildLegacyRemoteIDMap(dataset.messages, state.signalVerifiedAliases)
	collisionGroups := map[string][]string{}
	for _, legacy := range dataset.messages {
		conversation := state.conversations[legacy.ConversationID]
		remoteID := remoteByLegacyID[legacy.ID]
		messageID := v2keys.DeriveID(
			"message", conversation.Account.AccountID,
			legacy.ConversationID+"\x1f"+remoteID,
		)
		collisionKey := conversation.Account.AccountID + "\x1f" + conversation.V2ID + "\x1f" + remoteID
		collisionGroups[collisionKey] = append(collisionGroups[collisionKey], legacy.ID)
		state.expectedHistory[messageID] = expectedMessage{
			Legacy: legacy, Platform: conversation.Account.Platform, Account: conversation.Account,
			V2ID: messageID, RemoteID: remoteID, MediaID: legacy.MediaID,
		}
		if state.expectedHistoryByPlatform[conversation.Account.Platform] == nil {
			state.expectedHistoryByPlatform[conversation.Account.Platform] = map[string]struct{}{}
		}
		state.expectedHistoryByPlatform[conversation.Account.Platform][messageID] = struct{}{}

		var senderID *string
		preserveSignalSender := legacy.IsFromMe && conversation.Account.Platform == "signal" &&
			strings.TrimSpace(legacy.SenderNumber) != ""
		if (!legacy.IsFromMe || preserveSignalSender) && strings.TrimSpace(legacy.SenderNumber) != "" {
			key, err := v2keys.IdentityKey(
				conversation.Account.AccountID,
				conversation.Account.Platform,
				legacy.SenderNumber,
			)
			if err != nil {
				return fmt.Errorf("message %q sender identity: %w", legacy.ID, err)
			}
			value := identityID(key)
			senderID = &value
		}
		var replyTo *string
		var value string
		if conversation.Account.Platform == "whatsapp" {
			value = strings.TrimSpace(dataset.whatsappReplyQuoteStanzas[legacy.ID])
		}
		if value == "" && strings.TrimSpace(legacy.ReplyToID) != "" {
			value = remoteByLegacyID[legacy.ReplyToID]
			if value == "" {
				value = stripPlatformPrefix(legacy.ReplyToID)
			}
		}
		if strings.TrimSpace(value) != "" {
			replyTo = &value
		}
		direction := sqlite.MessageDirectionIncoming
		if legacy.IsFromMe {
			direction = sqlite.MessageDirectionOutgoing
		}
		msgState := sqlite.MessageStateActive
		if legacy.Edited || dataset.signalDesktopEdited[legacy.ID] {
			msgState = sqlite.MessageStateEdited
		}
		var legacySendStatus *string
		if legacy.IsFromMe {
			if status := strings.TrimSpace(legacy.Status); status != "" {
				legacySendStatus = &status
			}
		}
		isPlaceholderSignal := strings.HasPrefix(legacy.ID, "signal:missing-edit:") ||
			strings.HasPrefix(strings.TrimSpace(legacy.SourceID), "received:")
		var signalAuthorACI *string
		if conversation.Account.Platform == "signal" && !legacy.IsFromMe && !isPlaceholderSignal {
			if aci := strings.ToLower(strings.TrimSpace(dataset.signalMessageAuthorACIs[legacy.ID])); aci != "" && !strings.HasPrefix(aci, "+") {
				signalAuthorACI = &aci
			}
		}
		var (
			signalEditTimesMS  []int64
			signalLastEditAtMS *int64
		)
		if conversation.Account.Platform == "signal" && !isPlaceholderSignal {
			appliedEditTimes := collectLegacySignalEditTimes(legacy.SignalEditTimes, dataset.signalDesktopEditTS[legacy.ID])
			if len(appliedEditTimes) > 0 {
				last := appliedEditTimes[len(appliedEditTimes)-1]
				signalLastEditAtMS = &last
			}
			signalEditTimesMS = appliedEditTimes
			if hist := dataset.signalDesktopEditHistory[legacy.ID]; len(hist) > 0 {
				seen := make(map[int64]bool, len(signalEditTimesMS)+len(hist))
				merged := make([]int64, 0, len(signalEditTimesMS)+len(hist))
				for _, ts := range signalEditTimesMS {
					if ts > 0 && !seen[ts] {
						seen[ts] = true
						merged = append(merged, ts)
					}
				}
				for _, ts := range hist {
					if ts > 0 && !seen[ts] {
						seen[ts] = true
						merged = append(merged, ts)
					}
				}
				sort.Slice(merged, func(i, j int) bool { return merged[i] < merged[j] })
				signalEditTimesMS = merged
			}
		}
		projection := sqlite.MessageProjection{
			Message: sqlite.Message{
				MessageID: messageID, ConversationID: conversation.V2ID,
				AccountID: conversation.Account.AccountID, RemoteMessageID: remoteID,
				SenderIdentityID: senderID, Direction: direction, Body: legacy.Body,
				ReplyToRemoteID: replyTo, LegacySendStatus: legacySendStatus,
				SignalAuthorACI: signalAuthorACI, SignalLastEditAtMS: signalLastEditAtMS,
				State: msgState, OccurredAtMS: legacy.TimestampMS,
			},
			SignalEditTimesMS: signalEditTimesMS,
		}
		if strings.TrimSpace(legacy.MediaID) != "" {
			attachment, err := packLegacyAttachment(legacy, report)
			if err != nil {
				return fmt.Errorf("message %q attachment: %w", legacy.ID, err)
			}
			projection.Attachments = []sqlite.MessageAttachment{attachment}
		}
		*clockMS = legacy.TimestampMS
		if err := repository.ImportMessage(ctx, projection); err != nil {
			return fmt.Errorf("import message %q: %w", legacy.ID, err)
		}
	}

	for key, ids := range collisionGroups {
		if len(ids) < 2 {
			continue
		}
		parts := strings.Split(key, "\x1f")
		sort.Strings(ids)
		report.MessageCollisions = append(report.MessageCollisions, MessageCollision{
			AccountID: parts[0], ConversationID: legacyConversationIDForV2(state, parts[1]),
			RemoteMessageID: parts[2], LegacyMessageIDs: ids,
		})
	}
	sort.Slice(report.MessageCollisions, func(i, j int) bool {
		left, right := report.MessageCollisions[i], report.MessageCollisions[j]
		return left.AccountID+left.ConversationID+left.RemoteMessageID <
			right.AccountID+right.ConversationID+right.RemoteMessageID
	})
	return nil
}

func collectLegacySignalEditTimes(rawCSV string, desktopEditTS int64) []int64 {
	seen := make(map[int64]struct{})
	add := func(ts int64) {
		if ts > 0 {
			seen[ts] = struct{}{}
		}
	}
	for _, part := range strings.Split(rawCSV, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if ts, err := strconv.ParseInt(part, 10, 64); err == nil {
			add(ts)
		}
	}
	add(desktopEditTS)
	if len(seen) == 0 {
		return nil
	}
	times := make([]int64, 0, len(seen))
	for ts := range seen {
		times = append(times, ts)
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	return times
}

func writeScheduled(
	ctx context.Context,
	messages *sqlite.MessageRepository,
	outbox *sqlite.OutboxRepository,
	blobs *blob.BlobStore,
	dataset legacyDataset,
	state *transformState,
	clockMS *int64,
	report *Report,
) error {
	// Resolve a provably unique Signal self sender identity (if one exists) so
	// migrated pending Signal schedules preserve intended-account ownership;
	// if ownership is missing or ambiguous across distinct self accounts,
	// leave SenderIdentityID nil so dispatch refuses auto-send and requires
	// fresh submission under the active account.
	provableSignalSelfID := func(accountID string) *string {
		var selfKeys []identityKey
		for key, cand := range state.identities {
			if key.AccountID == accountID && cand.IsSelf && strings.TrimSpace(key.Canonical) != "" {
				selfKeys = append(selfKeys, key)
			}
		}
		if len(selfKeys) == 0 {
			return nil
		}
		sort.Slice(selfKeys, func(i, j int) bool { return identityID(selfKeys[i]) < identityID(selfKeys[j]) })
		// Verify all self keys belong to one Signal account (either 1 key, or
		// a single verified bidirectional cross-kind alias pair).
		if len(selfKeys) > 2 {
			return nil
		}
		if len(selfKeys) == 2 {
			a := strings.ToLower(strings.TrimSpace(selfKeys[0].Canonical))
			b := strings.ToLower(strings.TrimSpace(selfKeys[1].Canonical))
			if a != b {
				aliasOK := false
				for _, al := range state.signalVerifiedAliases[a] {
					if strings.EqualFold(al, b) {
						aliasOK = true
						break
					}
				}
				if !aliasOK {
					return nil
				}
			}
		}
		chosen := ""
		for _, key := range selfKeys {
			if key.Kind == "e164" {
				chosen = identityID(key)
				break
			}
		}
		if chosen == "" {
			for _, key := range selfKeys {
				if key.Kind == "signal_aci" {
					chosen = identityID(key)
					break
				}
			}
		}
		if chosen == "" {
			chosen = identityID(selfKeys[0])
		}
		return &chosen
	}

	remoteByLegacyID := buildLegacyRemoteIDMap(dataset.messages, state.signalVerifiedAliases)
	for _, scheduled := range dataset.scheduled {
		conversation := state.conversations[scheduled.ConversationID]
		switch scheduled.Status {
		case "sent", "failed", "canceled":
			continue
		case "pending", "sending":
		default:
			return fmt.Errorf("scheduled message %q has unsupported status %q", scheduled.ID, scheduled.Status)
		}
		createdAt := scheduled.CreatedAtMS
		if createdAt <= 0 {
			createdAt = state.baseTimestampMS
		}
		requestID := v2keys.DeriveID("transport_request", conversation.Account.AccountID, scheduled.ID)
		localMessageID := v2keys.DeriveID(
			"message", conversation.Account.AccountID,
			scheduled.ConversationID+"\x1f"+requestID,
		)
		var replyTo *string
		if strings.TrimSpace(scheduled.ReplyToID) != "" {
			value := remoteByLegacyID[scheduled.ReplyToID]
			if value == "" {
				value = stripPlatformPrefix(scheduled.ReplyToID)
			}
			if strings.TrimSpace(value) != "" {
				replyTo = &value
			}
		}
		var schedSenderID *string
		if conversation.Account.Platform == "signal" {
			schedSenderID = provableSignalSelfID(conversation.Account.AccountID)
		}
		message := sqlite.Message{
			MessageID: localMessageID, ConversationID: conversation.V2ID,
			AccountID: conversation.Account.AccountID, RemoteMessageID: requestID,
			SenderIdentityID: schedSenderID,
			Direction:        sqlite.MessageDirectionOutgoing, Body: scheduled.Body,
			ReplyToRemoteID: replyTo, State: sqlite.MessageStateActive,
			OccurredAtMS: createdAt,
		}
		*clockMS = createdAt
		state.scheduledMessages[localMessageID] = struct{}{}
		if scheduled.Status == "sending" {
			sendingStatus := "sending"
			message.LegacySendStatus = &sendingStatus
			if err := messages.ImportMessage(ctx, sqlite.MessageProjection{Message: message}); err != nil {
				return fmt.Errorf("import ambiguous sending message %q: %w", scheduled.ID, err)
			}
			continue
		}

		item := sqlite.NewOutboxItem{
			OutboxID:  v2keys.DeriveID("outbox", conversation.Account.AccountID, scheduled.ID),
			AccountID: conversation.Account.AccountID, ConversationID: conversation.V2ID,
			IdempotencyKey: scheduled.ID, LocalMessageID: localMessageID,
			TransportRequestID: requestID, ScheduledForMS: scheduled.SendAtMS,
		}
		if strings.TrimSpace(scheduled.MediaFilename) == "" {
			payloadHash, err := textPayloadHash(scheduled.Body, scheduled.ReplyToID)
			if err != nil {
				return fmt.Errorf("hash scheduled text %q: %w", scheduled.ID, err)
			}
			item.Kind = sqlite.OutboxKindText
			item.Operation = "send_text"
			item.PayloadHash = payloadHash
			if _, disposition, err := outbox.EnqueueOutgoingMessage(ctx, item, message); err != nil {
				return fmt.Errorf("enqueue scheduled text %q: %w", scheduled.ID, err)
			} else if disposition != sqlite.EnqueueInserted {
				return fmt.Errorf("enqueue scheduled text %q returned disposition %q", scheduled.ID, disposition)
			}
			continue
		}

		mime := strings.TrimSpace(scheduled.MediaMIME)
		if mime == "" {
			mime = "application/octet-stream"
		}
		ref, err := blobs.Put(ctx, bytes.NewReader(scheduled.MediaData), mime, scheduledMediaMaxBytes)
		if err != nil {
			return fmt.Errorf("store scheduled media %q: %w", scheduled.ID, err)
		}
		if ref.Size <= 0 {
			return fmt.Errorf("scheduled media %q is empty", scheduled.ID)
		}
		payloadHash, err := mediaPayloadHash(
			ref.Hash, ref.Size, mime, scheduled.MediaFilename, scheduled.Body, scheduled.ReplyToID,
		)
		if err != nil {
			return fmt.Errorf("hash scheduled media %q: %w", scheduled.ID, err)
		}
		item.Kind = sqlite.OutboxKindMedia
		item.Operation = "send_media"
		item.PayloadHash = payloadHash
		if _, disposition, err := outbox.EnqueueOutgoingMediaMessage(
			ctx, item, message, sqlite.OutboxAttachment{
				BlobHash: ref.Hash, SizeBytes: ref.Size, MIME: mime,
				Filename: scheduled.MediaFilename,
			},
		); err != nil {
			return fmt.Errorf("enqueue scheduled media %q: %w", scheduled.ID, err)
		} else if disposition != sqlite.EnqueueInserted {
			return fmt.Errorf("enqueue scheduled media %q returned disposition %q", scheduled.ID, disposition)
		}
		state.expectedPendingMedia++
		state.scheduledBlobs = append(state.scheduledBlobs, scheduledBlob{
			OutboxID: item.OutboxID,
			Ref:      ref,
		})
	}
	return nil
}

func writeReadCursors(
	target *sqlite.Store,
	dataset legacyDataset,
	state *transformState,
	report *Report,
) error {
	type messagePosition struct {
		ID string
		At int64
	}
	byConversation := map[string][]messagePosition{}
	for _, expected := range state.expectedHistory {
		byConversation[expected.Legacy.ConversationID] = append(
			byConversation[expected.Legacy.ConversationID],
			messagePosition{ID: expected.V2ID, At: expected.Legacy.TimestampMS},
		)
	}
	ids := make([]string, 0, len(state.conversations))
	for id := range state.conversations {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, legacyID := range ids {
		conversation := state.conversations[legacyID]
		positions := byConversation[legacyID]
		sort.Slice(positions, func(i, j int) bool {
			if positions[i].At != positions[j].At {
				return positions[i].At < positions[j].At
			}
			return positions[i].ID < positions[j].ID
		})
		unread := conversation.Legacy.UnreadCount
		if unread < 0 {
			unread = 0
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("conversation %s had a negative unread_count; treated as zero", legacyID))
		}
		var lastReadID *string
		lastReadAt := int64(0)
		index := int64(len(positions)) - unread - 1
		if index >= 0 && index < int64(len(positions)) {
			value := positions[index].ID
			lastReadID = &value
			lastReadAt = positions[index].At
		}
		deviceID := v2keys.DeriveID(
			"device", conversation.Account.AccountID,
			conversation.Account.AccountID+"\x1flocal",
		)
		updatedAt := state.baseTimestampMS
		if len(positions) > 0 {
			updatedAt = maxInt64(updatedAt, positions[len(positions)-1].At)
		}
		if err := target.UpsertReadCursor(sqlite.ReadCursor{
			AccountID: conversation.Account.AccountID, DeviceID: deviceID,
			ConversationID: conversation.V2ID, LastReadMessageID: lastReadID,
			LastReadAtMS: lastReadAt, UpdatedAtMS: updatedAt,
		}); err != nil {
			return fmt.Errorf("upsert read cursor for conversation %q: %w", legacyID, err)
		}
		state.expectedCursors++
	}
	report.ReadState.CursorsCreated = state.expectedCursors
	return nil
}

func packLegacyAttachment(message legacyMessage, report *Report) (sqlite.MessageAttachment, error) {
	attachment := sqlite.MessageAttachment{
		Ordinal: 0, RemoteID: message.MediaID, MIME: strings.TrimSpace(message.MIME),
		State: "pending",
	}
	if attachment.MIME == "" {
		attachment.MIME = "application/octet-stream"
	}
	platform := normalizeLegacyPlatform(message.Platform)
	var payload any
	switch platform {
	case "sms":
		payload = struct {
			Version       int    `json:"v"`
			MediaID       string `json:"media_id"`
			DecryptionKey string `json:"decryption_key"`
		}{1, message.MediaID, message.DecryptionKey}
	case "whatsapp":
		if !whatsappmedia.IsLocalMediaRef(message.MediaID) {
			report.Media.WhatsAppUnresolvable++
			return attachment, nil
		}
		if _, err := whatsappmedia.DecodeLocalMediaRef(message.MediaID); err != nil {
			report.Media.WhatsAppUnresolvable++
			return attachment, nil
		}
		payload = struct {
			Version  int    `json:"v"`
			Kind     string `json:"kind"`
			LocalRef string `json:"local_ref"`
		}{1, "local", message.MediaID}
	case "signal":
		const (
			remotePrefix = "signalatt:"
			localPrefix  = "signallocal:"
		)
		switch {
		case strings.HasPrefix(message.MediaID, localPrefix):
			encoded := strings.TrimSpace(strings.TrimPrefix(message.MediaID, localPrefix))
			decoded, err := base64.RawURLEncoding.DecodeString(encoded)
			if err != nil || strings.TrimSpace(string(decoded)) == "" {
				// Symmetric with the WhatsApp unresolvable path: one corrupt
				// attachment ref in years of history must not abort the whole
				// migration. The message migrates; the attachment stays pending
				// with an empty remote_ref and is counted as unresolvable.
				report.Media.SignalUnresolvable++
				return attachment, nil
			}
			report.Media.SignalLocalAttachments++
			payload = struct {
				Version int    `json:"v"`
				Kind    string `json:"kind"`
				Path    string `json:"path"`
			}{1, "local", strings.TrimSpace(string(decoded))}
		default:
			attachmentID := strings.TrimSpace(message.MediaID)
			if strings.HasPrefix(attachmentID, remotePrefix) {
				attachmentID = strings.TrimSpace(strings.TrimPrefix(attachmentID, remotePrefix))
			}
			if attachmentID == "" {
				report.Media.SignalUnresolvable++
				return attachment, nil
			}
			payload = struct {
				Version        int    `json:"v"`
				Kind           string `json:"kind"`
				AttachmentID   string `json:"att_id"`
				ConversationID string `json:"conversation_id"`
			}{1, "remote", attachmentID, message.ConversationID}
		}
	case "gchat", "imessage":
		report.Media.UnsupportedArchiveAttachments++
		return attachment, nil
	default:
		return attachment, fmt.Errorf("unsupported platform %q", platform)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return attachment, err
	}
	attachment.RemoteRef = encoded
	return attachment, nil
}

func addIdentity(
	state *transformState,
	account accountSpec,
	raw string,
	displayName string,
	isSelf bool,
	priority int,
) (identityKey, error) {
	key, err := v2keys.IdentityKey(account.AccountID, account.Platform, raw)
	if err != nil {
		return identityKey{}, err
	}
	candidate, exists := state.identities[key]
	if !exists {
		state.identities[key] = &identityCandidate{
			Key: key, Raw: strings.TrimSpace(raw), DisplayName: strings.TrimSpace(displayName),
			IsSelf: isSelf, Priority: priority,
		}
		return key, nil
	}
	candidate.IsSelf = candidate.IsSelf || isSelf
	if strings.TrimSpace(displayName) != "" && (candidate.DisplayName == "" || priority > candidate.Priority) {
		candidate.DisplayName = strings.TrimSpace(displayName)
		candidate.Priority = priority
	}
	return key, nil
}

func identityID(key identityKey) string {
	return v2keys.DeriveID("identity", key.AccountID, key.Kind+"\x1f"+key.Canonical)
}

func isPositiveDecimalTimestamp(raw string) bool {
	ts, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && ts > 0 && strconv.FormatInt(ts, 10) == raw
}

func signalOutgoingCollisionTimestamp(m legacyMessage) (tsStr string, isCompositeFallback bool, ok bool) {
	if !m.IsFromMe || normalizeLegacyPlatform(m.Platform) != "signal" {
		return "", false, false
	}
	remoteID := strings.TrimSpace(rawRemoteMessageID(m))
	if rawTS, suffix, cutOK := strings.Cut(remoteID, ":"); cutOK && isPositiveDecimalTimestamp(rawTS) && v2keys.IsSignalIncomingSourceID(suffix) {
		return rawTS, true, true
	}
	if suffix, cutOK := strings.CutPrefix(remoteID, "local:"); cutOK && v2keys.IsSignalIncomingSourceID(suffix) && m.TimestampMS > 0 {
		return strconv.FormatInt(m.TimestampMS, 10), false, true
	}
	if isPositiveDecimalTimestamp(remoteID) {
		return remoteID, false, true
	}
	return "", false, false
}

// signalCollisionOwnership identifies cross-account Signal outgoing collisions
// sharing a timestamp. Every colliding row preserves its explicit sender
// identity (preventing cross-account alias overwrites during ingest), while
// displaced senders are marked non-self based on authoritative composite
// fallbacks or account activity recency using authoritative send timestamps
// (failing closed on ambiguous ties).
func signalCollisionOwnership(messages []legacyMessage, verifiedAliases map[string][]string) (map[string]struct{}, map[string]struct{}) {
	// Collapse independently verified same-account aliases into equivalence
	// classes using union-find with a deterministic representative (preferring
	// E.164 over UUID/ACI, then lexicographically smaller) so reciprocal
	// phone<->ACI evidence never cycles or splits one account into competing
	// owners. Never infer aliases solely from message composite hashes.
	ufParent := map[string]string{}
	var ufFind func(string) string
	ufFind = func(x string) string {
		x = strings.ToLower(strings.TrimSpace(x))
		p, ok := ufParent[x]
		if !ok || p == x {
			return x
		}
		root := ufFind(p)
		ufParent[x] = root
		return root
	}
	preferAliasRep := func(a, b string) string {
		aPhone := strings.HasPrefix(a, "+")
		bPhone := strings.HasPrefix(b, "+")
		if aPhone != bPhone {
			if aPhone {
				return a
			}
			return b
		}
		if a <= b {
			return a
		}
		return b
	}
	ufUnion := func(a, b string) {
		ra, rb := ufFind(a), ufFind(b)
		if ra == "" || rb == "" || ra == rb {
			return
		}
		rep := preferAliasRep(ra, rb)
		if rep == ra {
			ufParent[rb] = ra
		} else {
			ufParent[ra] = rb
		}
	}
	for senderLower, aliases := range verifiedAliases {
		for _, alias := range aliases {
			ufUnion(senderLower, strings.ToLower(strings.TrimSpace(alias)))
		}
	}
	canonicalSender := func(s string) string {
		return ufFind(s)
	}

	maxTSBySender := map[string]int64{}
	sendersByTS := map[string]map[string]struct{}{}
	fallbackSendersByTS := map[string]map[string]struct{}{}
	establishedFallbackOwners := map[string]struct{}{}
	msgIDsByTS := map[string][]string{}
	rawSendersByCanon := map[string]map[string]struct{}{}

	for _, m := range messages {
		if !m.IsFromMe || normalizeLegacyPlatform(m.Platform) != "signal" {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(rawRemoteMessageID(m)), "received:") {
			continue
		}
		rawLower := strings.ToLower(strings.TrimSpace(m.SenderNumber))
		if rawLower == "" {
			continue
		}
		sender := canonicalSender(rawLower)
		if rawSendersByCanon[sender] == nil {
			rawSendersByCanon[sender] = map[string]struct{}{}
		}
		rawSendersByCanon[sender][rawLower] = struct{}{}
		tsStr, isFallback, ok := signalOutgoingCollisionTimestamp(m)
		verifiedFB := false
		if ok && isFallback {
			// Only accept a composite fallback as ownership or recency evidence
			// when its hash cryptographically matches the stored sender or one
			// of its independently verified aliases; mismatched hashes must
			// never displace the legitimate account.
			_, suffix, hasSep := strings.Cut(strings.TrimSpace(rawRemoteMessageID(m)), ":")
			parsedTS, parseErr := strconv.ParseInt(tsStr, 10, 64)
			if hasSep && parseErr == nil && parsedTS > 0 {
				verifiedFB = signalCompositeHashMatchesSenderOrAlias(m.ConversationID, m.SenderNumber, parsedTS, suffix, verifiedAliases)
			}
		}
		if !isFallback || verifiedFB {
			activityTS := m.TimestampMS
			if ok {
				if parsedTS, err := strconv.ParseInt(tsStr, 10, 64); err == nil && parsedTS > 0 {
					activityTS = parsedTS
				}
			}
			if activityTS > maxTSBySender[sender] {
				maxTSBySender[sender] = activityTS
			}
		}
		if !ok {
			continue
		}
		if sendersByTS[tsStr] == nil {
			sendersByTS[tsStr] = map[string]struct{}{}
		}
		sendersByTS[tsStr][sender] = struct{}{}
		msgIDsByTS[tsStr] = append(msgIDsByTS[tsStr], m.ID)
		if isFallback && verifiedFB {
			if fallbackSendersByTS[tsStr] == nil {
				fallbackSendersByTS[tsStr] = map[string]struct{}{}
			}
			fallbackSendersByTS[tsStr][sender] = struct{}{}
		}
	}

	// Collect authoritative fallback timestamps per sender across genuine
	// multi-account collisions so contradictory cross-group evidence can be
	// reconciled without marking every participating account displaced.
	maxFallbackTS := map[string]int64{}
	collidingSenders := map[string]struct{}{}
	for tsStr, senders := range sendersByTS {
		if len(senders) < 2 {
			continue
		}
		tsVal, _ := strconv.ParseInt(tsStr, 10, 64)
		for sender := range senders {
			collidingSenders[sender] = struct{}{}
		}
		for sender := range fallbackSendersByTS[tsStr] {
			establishedFallbackOwners[sender] = struct{}{}
			if tsVal > maxFallbackTS[sender] {
				maxFallbackTS[sender] = tsVal
			}
		}
	}

	displacedSenders := map[string]struct{}{}
	markDisplaced := func(canon string) {
		displacedSenders[canon] = struct{}{}
		for raw := range rawSendersByCanon[canon] {
			displacedSenders[raw] = struct{}{}
		}
	}
	preserveMsgIDs := map[string]struct{}{}
	for tsStr, senders := range sendersByTS {
		if len(senders) < 2 {
			continue
		}
		for _, id := range msgIDsByTS[tsStr] {
			preserveMsgIDs[id] = struct{}{}
		}
	}

	// Infer the single active account globally across all provably distinct
	// outgoing accounts (colliding accounts OR multiple distinct same-kind
	// E.164/ACI outgoing senders even at distinct timestamps, without falsely
	// displacing an unaliased phone+ACI pair from a single account):
	// highest authoritative outgoing send timestamp wins, breaking ties by
	// established composite-fallback ownership and latest fallback timestamp,
	// and failing closed on ties.
	electionSenders := map[string]struct{}{}
	for sender := range collidingSenders {
		electionSenders[sender] = struct{}{}
	}
	var e164Senders, aciSenders []string
	for sender := range rawSendersByCanon {
		if strings.HasPrefix(sender, "+") {
			e164Senders = append(e164Senders, sender)
		} else {
			aciSenders = append(aciSenders, sender)
		}
	}
	if len(e164Senders) >= 2 {
		for _, sender := range e164Senders {
			electionSenders[sender] = struct{}{}
		}
	}
	if len(aciSenders) >= 2 {
		for _, sender := range aciSenders {
			electionSenders[sender] = struct{}{}
		}
	}
	if len(electionSenders) >= 2 {
		var bestSendTS int64 = -1
		var bestHasFB bool
		var bestFBTS int64 = -1
		var winners []string
		for sender := range electionSenders {
			sTS := maxTSBySender[sender]
			_, hasFB := establishedFallbackOwners[sender]
			fbTS := maxFallbackTS[sender]
			better := sTS > bestSendTS ||
				(sTS == bestSendTS && hasFB && !bestHasFB) ||
				(sTS == bestSendTS && hasFB == bestHasFB && fbTS > bestFBTS)
			equal := sTS == bestSendTS && hasFB == bestHasFB && fbTS == bestFBTS
			if better {
				bestSendTS = sTS
				bestHasFB = hasFB
				bestFBTS = fbTS
				winners = []string{sender}
			} else if equal {
				winners = append(winners, sender)
			}
		}
		if len(winners) == 1 {
			winner := winners[0]
			for sender := range electionSenders {
				if sender != winner {
					markDisplaced(sender)
				}
			}
		} else {
			for sender := range electionSenders {
				markDisplaced(sender)
			}
		}
	}
	if len(displacedSenders) == 0 && len(preserveMsgIDs) == 0 {
		return nil, nil
	}
	return displacedSenders, preserveMsgIDs
}

func rawRemoteMessageID(message legacyMessage) string {
	if message.SourceID != "" {
		return message.SourceID
	}
	return stripPlatformPrefix(message.ID)
}

// buildLegacyRemoteIDMap computes each legacy message's migrated
// remote_message_id while ensuring that canonicalizing ACI-hashed composite
// fallbacks to an E.164 hash never collapses two distinct messages into one
// remote ID within the same (platform, conversation).
func isSignalACI(value string) bool {
	key, err := v2keys.IdentityKey("signal-primary", "signal", value)
	return err == nil && key.Kind == "signal_aci"
}

// verifiedSignalAliasMap returns proven E.164 <-> Signal ACI alias pairs backed
// by independent evidence (explicit signal_account_aliases records or a single
// unified_contacts entry linking both Signal identifiers). Message composite
// hashes alone are never sufficient to establish an alias.
func verifiedSignalAliasMap(dataset legacyDataset) map[string][]string {
	edges := map[string]map[string]string{}
	observedPeers := map[string]map[string]struct{}{}
	canonicalPeer := func(val string) string {
		val = strings.TrimSpace(val)
		if isSignalACI(val) {
			return strings.ToLower(val)
		}
		return val
	}
	addObserved := func(a, b string) {
		aTrim := strings.TrimSpace(a)
		bTrim := strings.TrimSpace(b)
		if aTrim == "" || bTrim == "" {
			return
		}
		if !(isE164(aTrim) && isSignalACI(bTrim)) && !(isSignalACI(aTrim) && isE164(bTrim)) {
			return
		}
		aLower := strings.ToLower(aTrim)
		bLower := strings.ToLower(bTrim)
		if observedPeers[aLower] == nil {
			observedPeers[aLower] = map[string]struct{}{}
		}
		observedPeers[aLower][bLower] = struct{}{}
		if observedPeers[bLower] == nil {
			observedPeers[bLower] = map[string]struct{}{}
		}
		observedPeers[bLower][aLower] = struct{}{}
	}
	addPair := func(a, b string) {
		aTrim := strings.TrimSpace(a)
		bTrim := strings.TrimSpace(b)
		if aTrim == "" || bTrim == "" {
			return
		}
		if !(isE164(aTrim) && isSignalACI(bTrim)) && !(isSignalACI(aTrim) && isE164(bTrim)) {
			return
		}
		aLower := strings.ToLower(aTrim)
		bLower := strings.ToLower(bTrim)
		if edges[aLower] == nil {
			edges[aLower] = map[string]string{}
		}
		edges[aLower][bLower] = canonicalPeer(bTrim)
		if edges[bLower] == nil {
			edges[bLower] = map[string]string{}
		}
		edges[bLower][aLower] = canonicalPeer(aTrim)
		addObserved(aTrim, bTrim)
	}
	for _, pair := range dataset.signalAccountAliases {
		addPair(pair[0], pair[1])
	}
	for _, u := range dataset.unified {
		var ids []unifiedIdentifier
		if err := json.Unmarshal([]byte(u.IdentifiersJSON), &ids); err != nil {
			continue
		}
		e164Set := map[string]string{}
		aciSet := map[string]string{}
		for _, id := range ids {
			if normalizeLegacyPlatform(id.Platform) != "signal" {
				continue
			}
			val := strings.TrimSpace(id.Value)
			if isE164(val) {
				e164Set[strings.ToLower(val)] = val
			} else if isSignalACI(val) {
				aciSet[strings.ToLower(val)] = strings.ToLower(val)
			}
		}
		// Only accept unambiguous 1:1 E.164 <-> Signal ACI unified contact
		// links; a contact with multiple Signal phones or ACIs cannot safely
		// authorize cross-product alias equivalence.
		if len(e164Set) == 1 && len(aciSet) == 1 {
			var phone, aci string
			for _, v := range e164Set {
				phone = v
			}
			for _, v := range aciSet {
				aci = v
			}
			addPair(phone, aci)
		}
	}
	// Incorporate persisted live phone/ACI observations strictly as ambiguity
	// evidence so a conflicting (phone, ACI B) observation suppresses a
	// historical verified (phone, ACI A) alias without ever promoting unverified
	// observations into verified aliases.
	for _, pair := range dataset.signalObservedPhoneACIs {
		addObserved(pair[0], pair[1])
	}
	// Drop any ambiguous fan-out where one normalized identifier maps to
	// multiple distinct normalized peers across verified or observed evidence.
	out := make(map[string][]string, len(edges))
	for key, set := range edges {
		if len(set) != 1 || len(observedPeers[key]) != 1 {
			continue
		}
		var peerKey, peerVal string
		for k, v := range set {
			peerKey, peerVal = k, v
		}
		if len(edges[peerKey]) != 1 || len(observedPeers[peerKey]) != 1 {
			continue
		}
		out[key] = []string{peerVal}
	}
	return out
}

func buildLegacyRemoteIDMap(messages []legacyMessage, verifiedAliases map[string][]string) map[string]string {
	rawByID := make(map[string]string, len(messages))
	derivedByID := make(map[string]string, len(messages))
	counts := map[string]int{}
	keyFor := func(m legacyMessage, remoteID string) string {
		return normalizeLegacyPlatform(m.Platform) + "\x1f" + m.ConversationID + "\x1f" + remoteID
	}
	for _, m := range messages {
		raw := rawRemoteMessageID(m)
		derived := deriveRemoteMessageIDForAliases(m, verifiedAliases)
		rawByID[m.ID] = raw
		derivedByID[m.ID] = derived
		counts[keyFor(m, derived)]++
	}
	result := make(map[string]string, len(messages))
	for _, m := range messages {
		derived := derivedByID[m.ID]
		raw := rawByID[m.ID]
		if derived != raw && counts[keyFor(m, derived)] > 1 {
			result[m.ID] = raw
		} else {
			result[m.ID] = derived
		}
	}
	return result
}

func deriveRemoteMessageID(message legacyMessage) string {
	return rawRemoteMessageID(message)
}

func signalCompositeHashMatchesSeed(conversationID, seed string, ts int64, suffix string) bool {
	return v2keys.SignalCompositeHashMatchesSeed(conversationID, seed, ts, suffix)
}

func signalCompositeHashMatchesSenderOrAlias(conversationID, senderRaw string, ts int64, suffix string, verifiedAliases map[string][]string) bool {
	sender := strings.TrimSpace(senderRaw)
	if sender == "" {
		return false
	}
	if signalCompositeHashMatchesSeed(conversationID, sender, ts, suffix) {
		return true
	}
	for _, alias := range verifiedAliases[strings.ToLower(sender)] {
		if signalCompositeHashMatchesSeed(conversationID, alias, ts, suffix) {
			return true
		}
	}
	return false
}

func deriveRemoteMessageIDForAliases(message legacyMessage, verifiedAliases map[string][]string) string {
	raw := rawRemoteMessageID(message)
	// Canonicalize an ACI-hashed composite fallback ("<ts>:<40-hex>") to the
	// normalized E.164 hash (or lowercase ACI hash) ONLY when the stored suffix
	// is proven to come from the sender or a verified Signal ACI alias.
	if message.IsFromMe && normalizeLegacyPlatform(message.Platform) == "signal" {
		if rawTS, suffix, ok := strings.Cut(strings.TrimSpace(raw), ":"); ok &&
			isPositiveDecimalTimestamp(rawTS) && v2keys.IsSignalIncomingSourceID(suffix) {
			if sender := strings.TrimSpace(message.SenderNumber); sender != "" {
				if parsedTS, err := strconv.ParseInt(rawTS, 10, 64); err == nil && parsedTS > 0 {
					if isE164(sender) {
						for _, alias := range verifiedAliases[strings.ToLower(sender)] {
							if isSignalACI(alias) && signalCompositeHashMatchesSeed(message.ConversationID, alias, parsedTS, suffix) {
								if canonHash := v2keys.SignalIncomingSourceID(message.ConversationID, sender, parsedTS); canonHash != suffix {
									return rawTS + ":" + canonHash
								}
							}
						}
					} else if isSignalACI(sender) && signalCompositeHashMatchesSeed(message.ConversationID, sender, parsedTS, suffix) {
						canonSeed := strings.ToLower(sender)
						if canonHash := v2keys.SignalIncomingSourceID(message.ConversationID, canonSeed, parsedTS); canonHash != suffix {
							return rawTS + ":" + canonHash
						}
					}
				}
			}
		}
	}
	return raw
}

func stripPlatformPrefix(value string) string {
	for _, prefix := range []string{"whatsapp:", "signal:", "gchat:", "imessage:"} {
		if strings.HasPrefix(value, prefix) {
			return strings.TrimPrefix(value, prefix)
		}
	}
	return value
}

func normalizeLegacyPlatform(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "sms", "google", "google_messages":
		return "sms"
	case "wa", "whatsapp", "whatsmeow":
		return "whatsapp"
	case "signal", "signal_cli":
		return "signal"
	case "gchat", "google_chat":
		return "gchat"
	case "imessage", "apple_messages":
		return "imessage"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func accountForPlatform(platform string) (accountSpec, error) {
	account, ok := platformAccounts[normalizeLegacyPlatform(platform)]
	if !ok {
		return accountSpec{}, fmt.Errorf("unsupported legacy source_platform %q", platform)
	}
	return account, nil
}

// ConversationPlacement reports where Transform files a legacy conversation:
// the account for its stored source platform, and its remote conversation ID
// normalized for that platform. ok is false for a platform Transform rejects.
// The stored platform alone decides the account; an ID prefix does not.
func ConversationPlacement(
	sourcePlatform string,
	legacyConversationID string,
) (accountID string, remoteConversationID string, ok bool) {
	account, err := accountForPlatform(sourcePlatform)
	if err != nil {
		return "", "", false
	}
	return account.AccountID, v2keys.NormalizeRemoteConversationID(account.Platform, legacyConversationID), true
}

// Placement is an account and remote conversation ID that Transform can file a
// legacy conversation under.
type Placement struct {
	AccountID            string
	RemoteConversationID string
}

// ConversationPlacements lists every placement Transform could have given this
// legacy conversation ID: one per platform it migrates, deduplicated, in
// account ID order. A conversation's stored platform can change in the legacy
// store after migration, so a caller looking for the row a migration already
// wrote must check them all rather than recompute one from current metadata.
func ConversationPlacements(legacyConversationID string) []Placement {
	platforms := sortedAccountPlatforms(platformAccounts)
	placements := make([]Placement, 0, len(platforms))
	seen := make(map[Placement]bool, len(platforms))
	for _, platform := range platforms {
		accountID, remoteID, ok := ConversationPlacement(platform, legacyConversationID)
		if !ok {
			continue
		}
		placement := Placement{AccountID: accountID, RemoteConversationID: remoteID}
		if !seen[placement] {
			seen[placement] = true
			placements = append(placements, placement)
		}
	}
	return placements
}

func minLegacyTimestamp(dataset legacyDataset) int64 {
	minimum := int64(0)
	consider := func(value int64) {
		if value > 0 && (minimum == 0 || value < minimum) {
			minimum = value
		}
	}
	for _, conversation := range dataset.conversations {
		consider(conversation.LastMessageMS)
	}
	for _, message := range dataset.messages {
		consider(message.TimestampMS)
	}
	for _, scheduled := range dataset.scheduled {
		consider(scheduled.CreatedAtMS)
		consider(scheduled.SendAtMS)
	}
	if minimum == 0 {
		return 1
	}
	return minimum
}

func conversationTimes(conversation legacyConversation, base int64) (int64, int64) {
	created := base
	last := conversation.LastMessageMS
	if last < 0 {
		last = 0
	}
	return created, last
}

func scheduleReport(dataset legacyDataset) ScheduleReport {
	return ScheduleReport{
		LegacyTotal: int64(len(dataset.scheduled)), ByStatus: dataset.scheduleByStatus,
		PendingToOutbox:    dataset.scheduleByStatus["pending"],
		SkippedSent:        dataset.scheduleByStatus["sent"],
		SkippedCanceled:    dataset.scheduleByStatus["canceled"],
		SkippedFailed:      dataset.scheduleByStatus["failed"],
		AmbiguousSending:   dataset.scheduleByStatus["sending"],
		OptimisticOnlyRows: dataset.scheduleByStatus["sending"],
	}
}

func appendRequiredWarnings(report *Report) {
	report.Warnings = append(report.Warnings, report.ReadState.LossyWarning)
	if count := report.Dropped.MalformedReactions; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d messages had malformed reactions JSON and migrated without all reactions", count))
	}
	if count := report.Dropped.UnmappableReactions; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d messages had unmappable reaction entries and migrated without all reactions", count))
	}
	if count := report.Dropped.TranscriptBearingMessages; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d messages with transcripts were counted and dropped: merged v2 has no transcript columns", count))
	}
	if count := report.Dropped.ContactAvatars; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d contact avatars were counted and dropped", count))
	}
	if count := report.Dropped.Drafts; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d drafts were counted and dropped", count))
	}
	if count := report.Dropped.ContactMetaCRM; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("IMPORTANT: %d contact_meta CRM records (tags/cadence/summaries) were counted and dropped; export them before deleting the legacy store", count))
	}
	if count := report.Dropped.OutgoingSendKeys; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d legacy outgoing_send_keys tombstones were counted and dropped", count))
	}
	if count := report.Dropped.Tabs; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d custom tabs were counted and dropped", count))
	}
	if count := report.Dropped.MalformedMessages; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d malformed legacy messages (no message_id) were counted and dropped", count))
	}
	if count := report.Dropped.OrphanedMessages; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d messages referencing a missing conversation (already unreachable in the legacy app) were counted and dropped", count))
	}
	if count := report.Dropped.PlatformMismatchMessages; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d messages whose platform disagreed with their conversation were counted and dropped", count))
	}
	if count := report.Dropped.NonPositiveTimestampMessages; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d messages with a non-positive timestamp were counted and dropped", count))
	}
	if count := report.Dropped.UnmappableMessages; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d messages that map to an empty remote id were counted and dropped", count))
	}
	if count := report.Dropped.MalformedParticipants; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d conversations had unparseable participants and migrated with no roster", count))
	}
	if count := report.Dropped.UnmappableUnifiedContacts; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d unified contacts had unmappable identifiers and were counted and dropped", count))
	}
	if count := report.Schedule.AmbiguousSending; count > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d ambiguous in-flight scheduled sends were not auto-resent; optimistic messages were preserved for verify/SendAgain", count))
	}
}

func textPayloadHash(body, replyToMessageID string) (string, error) {
	payload, err := json.Marshal(struct {
		Body             string `json:"body"`
		ReplyToMessageID string `json:"reply_to_message_id,omitempty"`
	}{body, replyToMessageID})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func mediaPayloadHash(
	blobHash string,
	size int64,
	mime string,
	filename string,
	caption string,
	replyToMessageID string,
) (string, error) {
	payload, err := json.Marshal(struct {
		BlobHash         string `json:"blob_hash"`
		Size             int64  `json:"size"`
		MIME             string `json:"mime"`
		Filename         string `json:"filename"`
		Caption          string `json:"caption,omitempty"`
		ReplyToMessageID string `json:"reply_to_message_id,omitempty"`
	}{blobHash, size, mime, filename, caption, replyToMessageID})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func sortedAccountPlatforms(accounts map[string]accountSpec) []string {
	platforms := make([]string, 0, len(accounts))
	for platform := range accounts {
		platforms = append(platforms, platform)
	}
	sort.Slice(platforms, func(i, j int) bool {
		return accounts[platforms[i]].AccountID < accounts[platforms[j]].AccountID
	})
	return platforms
}

func legacyConversationIDForV2(state *transformState, v2ID string) string {
	for legacyID, conversation := range state.conversations {
		if conversation.V2ID == v2ID {
			return legacyID
		}
	}
	return v2ID
}

func requireAbsent(path string) error {
	_, err := os.Lstat(path)
	if err == nil {
		return fmt.Errorf("path already exists: %s", path)
	}
	if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func maxInt64(left, right int64) int64 {
	if left > right {
		return left
	}
	return right
}
