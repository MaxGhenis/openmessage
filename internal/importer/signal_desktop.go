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
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/pbkdf2"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

var (
	signalDesktopLookPath = exec.LookPath
	// runSignalDesktopHelper returns the helper's stdout, the JSON export.
	// On failure the *exec.ExitError carries stderr separately.
	runSignalDesktopHelper = func(ctx context.Context, helperPath, nodePath, sqlKey string, args ...string) ([]byte, error) {
		commandArgs := append([]string{helperPath}, args...)
		cmd := exec.CommandContext(ctx, nodePath, commandArgs...)
		cmd.WaitDelay = 500 * time.Millisecond
		cmd.Stdin = strings.NewReader(sqlKey + "\n")
		return cmd.Output()
	}
	runSignalSafeStoragePassword = func(ctx context.Context, service string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "security", "find-generic-password", "-s", service, "-w")
		return cmd.Output()
	}
	runLinuxSecretCommand = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.WaitDelay = 500 * time.Millisecond
		return cmd.Output()
	}
	signalDesktopNodePathFn      = signalDesktopNodePath
	signalDesktopAddonPathFn     = signalDesktopAddonPath
	signalDesktopSQLKeyFn        = signalDesktopSQLKey
	writeSignalDesktopHelperFn   = writeSignalDesktopHelper
	tempDirAvailableBytesFn      = tempDirAvailableBytes
	signalDesktopExportDBStatFn  = os.Stat
	signalDesktopLockWaitHook    func()
	signalDesktopWriteStepHook   func(phase string)
	upsertImportedConversationFn = func(store *db.Store, c *db.Conversation) error {
		return store.UpsertImportedConversation(c)
	}
	snapshotCopyTimeout        = signalDesktopSnapshotTimeout
	isOwnedLockFileFn          = isOwnedTempDir
	openSignalImportLockFileFn = openSignalImportLockFile
	signalSnapshotWarnf        = log.Printf
)

//go:embed signal_desktop_export.cjs
var signalDesktopExportFS embed.FS

const (
	signalDesktopSnapshotTimeout      = 60 * time.Second
	signalDesktopHelperTimeout        = 30 * time.Second
	signalSnapshotFreeSpaceReserve    = 64 << 20
	signalSnapshotMinFreeSpaceReserve = 1 << 20
	signalSnapshotTempPrefix          = "openmessage-signal-db-"
	signalSnapshotMarkerFile          = ".openmessage-signal-snapshot"
	signalAttachmentPrefix            = "signallocal:"
)

// ErrSignalImportLocked is returned when SkipIfLocked or SkipIfFileLocked is set
// and another import currently holds the checked import or temp-snapshot lock.
var ErrSignalImportLocked = errors.New("Signal Desktop import lock held by another import")

// signalDesktopImportLock serializes Signal Desktop imports across all callers
// (incremental loop, periodic full rescan, MCP tool, CLI) so overlapping runs
// cannot clobber newer reactions or double-spend temp disk space.
var (
	signalDesktopImportLock  = make(chan struct{}, 1)
	signalSnapshotTempLock   = make(chan struct{}, 1)
	activeSignalSnapshotDirs sync.Map
	signalProcessAliveFn     = platformProcessAlive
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
	// When zero and Incremental is false, the importer scans full history by default.
	// Negative forces a full import even when Incremental is true.
	SinceMS int64
	// Incremental limits zero-SinceMS imports to a 5-minute overlap window before
	// the store's latest received Signal timestamp. Automatic polling sets this; manual
	// imports leave it false to import full history.
	Incremental bool
	// SkipUnchanged skips snapshotting and running Node when the archive file set
	// (db.sqlite, -wal, -journal) matches the last successful import for the same
	// store, profile set, account, and cutoff mode. Automatic polling sets this.
	SkipUnchanged bool
	// RetryFailed invalidates the SkipUnchanged cache when any previously checked
	// candidate profile failed export, allowing periodic full scans to recover
	// from transient failures (such as temp disk space exhaustion) even when all
	// profiles remain idle on disk.
	RetryFailed bool
	// SkipIfLocked returns ErrSignalImportLocked immediately instead of waiting
	// when another import holds any in-process or cross-process import/snapshot lock.
	// Background incremental daemon pollers set this so suspended CLI imports or a
	// running full rescan cannot stall other platform syncs or publishing.
	SkipIfLocked bool
	// SkipIfFileLocked returns ErrSignalImportLocked immediately instead of waiting
	// when another process holds the per-store or shared temp-snapshot file lock,
	// while still waiting under ctx for in-process Signal imports to finish.
	// Periodic full rescans set this so a concurrent 30s incremental poll does not
	// skip the full rescan while a suspended external CLI import still cannot stall it.
	SkipIfFileLocked bool
	// ResolveAccount, when set, is called after both import locks are acquired
	// and again after export before writing or caching anything. If paired is
	// false or the account changed during export, the import discards the
	// export and returns an empty ImportResult without updating SkipUnchanged
	// state; if paired is true on initial check, the returned account overrides
	// MyAddress and requires a positive profile identity match.
	ResolveAccount func() (account string, paired bool)

	mu            sync.Mutex
	lastSync      *signalDesktopSyncState
	succeededSync map[signalDesktopAccountKey]bool
}

type signalDesktopAccountKey struct {
	store   *db.Store
	account string
}

type signalSnapshotCheck struct {
	dir          string
	statOnly     bool
	exportFailed bool
	configMeta   snapshotFileMeta
	metas        [len(sqliteSnapshotSuffixes)]snapshotFileMeta
}

type signalDesktopSyncState struct {
	store              *db.Store
	supportDir         string
	myName             string
	myAddress          string
	sinceKey           int64
	candidates         []string
	checks             []signalSnapshotCheck
	missingAttachments []string
}

type signalDesktopExport struct {
	SelfNumber    string                         `json:"self_number"`
	SelfServiceID string                         `json:"self_service_id"`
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
	ID              string `json:"id"`
	ConversationID  string `json:"conversation_id"`
	Type            string `json:"type"`
	Body            string `json:"body"`
	SentAt          int64  `json:"sent_at"`
	ReceivedAt      int64  `json:"received_at"`
	Source          string `json:"source"`
	SourceServiceID string `json:"source_service_id"`
	QuoteJSON       string `json:"quote_json"`
	ReactionsJSON   string `json:"reactions_json"`
	ContentType     string `json:"content_type"`
	AttachmentPath  string `json:"attachment_path"`
	FileName        string `json:"file_name"`
	Caption         string `json:"caption"`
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

var errSignalProfileAccountMismatch = errors.New("Signal Desktop profile account mismatch")

func signalDesktopSinceKey(sinceMS int64, incremental bool) int64 {
	if sinceMS < 0 {
		return -1
	}
	if sinceMS == 0 && incremental {
		return -2
	}
	return sinceMS
}

// SweepSignalDesktopSnapshotDirs removes leftover openmessage-signal-db-*
// snapshot temp directories left in os.TempDir() by interrupted or crashed runs.
func SweepSignalDesktopSnapshotDirs() int {
	return sweepSignalDesktopSnapshotDirs(os.TempDir())
}

func sweepSignalDesktopSnapshotDirs(tmpRoot string) int {
	entries, err := os.ReadDir(tmpRoot)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if entry == nil || entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		name := entry.Name()
		pid, ok := parseSignalSnapshotDirPID(name)
		if !ok {
			continue
		}
		path := filepath.Join(tmpRoot, name)
		if _, active := activeSignalSnapshotDirs.Load(path); active {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !isOwnedTempDir(info) {
			continue
		}
		markerInfo, err := os.Lstat(filepath.Join(path, signalSnapshotMarkerFile))
		if err != nil || !markerInfo.Mode().IsRegular() || !isOwnedTempDir(markerInfo) {
			continue
		}
		if pid != os.Getpid() && signalProcessAliveFn(pid) {
			continue
		}
		if os.RemoveAll(path) == nil {
			removed++
		}
	}
	return removed
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseSignalSnapshotDirPID(name string) (int, bool) {
	if !strings.HasPrefix(name, signalSnapshotTempPrefix) {
		return 0, false
	}
	rest := strings.TrimPrefix(name, signalSnapshotTempPrefix)
	pidStr, randStr, ok := strings.Cut(rest, "-")
	if !ok || !isASCIIDigits(pidStr) || !isASCIIDigits(randStr) {
		return 0, false
	}
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func (s *SignalDesktop) ImportFromDB(store *db.Store) (*ImportResult, error) {
	return s.ImportFromDBContext(context.Background(), store)
}

func (s *SignalDesktop) ImportFromDBContext(ctx context.Context, store *db.Store) (*ImportResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tryInProcessOnce := s.SkipIfLocked
	tryFileOnce := s.SkipIfLocked || s.SkipIfFileLocked
	if tryInProcessOnce {
		select {
		case signalDesktopImportLock <- struct{}{}:
			defer func() { <-signalDesktopImportLock }()
		default:
			return nil, ErrSignalImportLocked
		}
	} else {
		if signalDesktopLockWaitHook != nil {
			signalDesktopLockWaitHook()
		}
		select {
		case signalDesktopImportLock <- struct{}{}:
			defer func() { <-signalDesktopImportLock }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fileLock, err := acquireSignalImportFileLockWithMode(ctx, store, tryFileOnce)
	if err != nil {
		return nil, err
	}
	if fileLock != nil {
		defer fileLock.Close()
	}

	explicitSupportDir := strings.TrimSpace(s.SupportDir)
	myName := strings.TrimSpace(s.MyName)
	myAddress := strings.TrimSpace(s.MyAddress)
	if s.ResolveAccount != nil {
		account, paired := s.ResolveAccount()
		if !paired {
			s.clearStoreSyncState(store)
			return &ImportResult{}, nil
		}
		myAddress = strings.TrimSpace(account)
	}
	sinceKey := signalDesktopSinceKey(s.SinceMS, s.Incremental)

	explicit, candidates, err := s.resolveProfileCandidates(myAddress)
	if err != nil {
		return nil, err
	}
	if s.isUnchangedSinceLastSync(store, explicitSupportDir, myName, myAddress, sinceKey, candidates) {
		return &ImportResult{}, nil
	}

	sinceMS := s.SinceMS
	if sinceMS < 0 {
		sinceMS = 0
	} else if sinceMS == 0 && s.Incremental && s.hasSucceededAccountSync(store, myAddress) {
		// Incremental window anchored on the latest RECEIVED ts, not the
		// latest overall ts. If we anchored on the latter, a recent user
		// outgoing would advance the window past incoming messages that
		// the live signal-cli WebSocket missed during restart gaps. Using
		// the latest incoming keeps the window covering any inbound drift
		// without paying for a full scan every poll. Only apply the cutoff
		// after this importer has succeeded once for (store, account), so a
		// live message arriving before the first poll does not defer older
		// history to the 30-minute full rescan.
		if latest, err := store.LatestReceivedTimestamp("signal"); err == nil && latest > 0 {
			sinceMS = max(0, latest-5*60*1000)
		}
	}

	supportDir, exported, checks, cacheFailure, err := s.exportMatchingDesktopProfile(ctx, explicit, candidates, myAddress, sinceMS)
	if err != nil {
		if s.SkipUnchanged && cacheFailure && ctx.Err() == nil && !errors.Is(err, ErrSignalImportLocked) && len(checks) > 0 {
			s.setLastSync(&signalDesktopSyncState{
				store:      store,
				supportDir: explicitSupportDir,
				myName:     myName,
				myAddress:  myAddress,
				sinceKey:   sinceKey,
				candidates: slices.Clone(candidates),
				checks:     checks,
			})
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.ResolveAccount != nil {
		currentAccount, paired := s.ResolveAccount()
		if !paired {
			s.clearStoreSyncState(store)
			return &ImportResult{}, nil
		}
		if !sameSignalAccount(myAddress, currentAccount) {
			return &ImportResult{}, nil
		}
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

	lastMsgIdxByConvo := make(map[string]int, len(exported.Conversations))
	latestByConversation := make(map[string]int64, len(exported.Conversations))
	for i, row := range exported.Messages {
		rawConvoID := strings.TrimSpace(row.ConversationID)
		if rawConvoID == "" {
			continue
		}
		if _, ok := byConversation[rawConvoID]; !ok {
			continue
		}
		lastMsgIdxByConvo[rawConvoID] = i
		ts := signalDesktopMessageTimestamp(row)
		if ts > latestByConversation[rawConvoID] {
			latestByConversation[rawConvoID] = ts
		}
	}

	result := &ImportResult{}
	var missingAttachments []string
	missingSeen := map[string]struct{}{}
	writtenLatestByConvo := make(map[string]int64, len(lastMsgIdxByConvo))
	writtenOrder := make([]string, 0, len(lastMsgIdxByConvo))
	ensuredConvo := make(map[string]bool, len(lastMsgIdxByConvo))
	summarizedConvo := make(map[string]bool, len(lastMsgIdxByConvo))

	upsertSummary := func(rawConvoID string, latestTS int64, includeActiveAt bool) error {
		rawConvo := byConversation[rawConvoID]
		conversationID, conversation, ok := s.openMessageConversation(rawConvo, latestTS, byServiceID, byE164, includeActiveAt)
		if !ok {
			return nil
		}
		var existing *db.Conversation
		if !ensuredConvo[rawConvoID] {
			existing, _ = store.GetConversation(conversationID)
		}
		if err := upsertImportedConversationFn(store, conversation); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("conversation %s: %v", rawConvoID, err))
			return err
		}
		if !ensuredConvo[rawConvoID] && existing == nil {
			result.ConversationsCreated++
		}
		summarizedConvo[rawConvoID] = true
		return nil
	}

	flushWrittenSummaries := func() {
		for _, rawConvoID := range writtenOrder {
			if summarizedConvo[rawConvoID] {
				continue
			}
			if err := upsertSummary(rawConvoID, writtenLatestByConvo[rawConvoID], false); db.IsBusyError(err) {
				break
			}
		}
	}

	for i, row := range exported.Messages {
		rawConvoID := strings.TrimSpace(row.ConversationID)
		rawConvo, ok := byConversation[rawConvoID]
		if !ok {
			continue
		}
		if signalDesktopWriteStepHook != nil {
			signalDesktopWriteStepHook("message")
		}
		if err := ctx.Err(); err != nil {
			flushWrittenSummaries()
			s.clearLastSyncForStore(store)
			return nil, err
		}
		func() {
			msg, missingAttachment, err := s.openMessageMessage(supportDir, rawConvo, row, byServiceID, byE164, myAddress)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
				return
			}
			if msg == nil {
				return
			}
			existing, _ := store.GetMessageByID(msg.MessageID)
			if existing == nil && msg.IsFromMe && msg.TimestampMS > 0 {
				canonID := "signal:" + strconv.FormatInt(msg.TimestampMS, 10)
				if canon, _ := store.GetMessageByID(canonID); canon != nil &&
					canon.ConversationID == msg.ConversationID &&
					canon.SourcePlatform == "signal" &&
					canon.IsFromMe {
					existing = canon
					msg.MessageID = canon.MessageID
					msg.SourceID = canon.SourceID
				}
			}
			if existing == nil {
				dropped, err := store.SignalDuplicateWouldBeDropped(msg)
				if err != nil {
					result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
					return
				}
				if dropped {
					result.MessagesDuplicate++
					return
				}
				result.MessagesImported++
			} else {
				result.MessagesDuplicate++
			}
			if shouldWatchMissingSignalAttachment(existing, missingAttachment) {
				if _, seen := missingSeen[missingAttachment]; !seen {
					missingSeen[missingAttachment] = struct{}{}
					missingAttachments = append(missingAttachments, missingAttachment)
				}
			}
			if !ensuredConvo[rawConvoID] {
				_, initialConvo, _ := s.openMessageConversation(rawConvo, msg.TimestampMS, byServiceID, byE164, false)
				created, err := store.UpsertMessageAndInsertConversationIfAbsent(msg, initialConvo)
				if err != nil {
					result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
					return
				}
				ensuredConvo[rawConvoID] = true
				if created {
					result.ConversationsCreated++
				}
			} else {
				if err := store.UpsertMessageAndAdvanceRecency(msg); err != nil {
					result.Errors = append(result.Errors, fmt.Sprintf("message %s: %v", row.ID, err))
					return
				}
			}
			if _, seen := writtenLatestByConvo[rawConvoID]; !seen {
				writtenOrder = append(writtenOrder, rawConvoID)
			}
			if msg.TimestampMS > writtenLatestByConvo[rawConvoID] {
				writtenLatestByConvo[rawConvoID] = msg.TimestampMS
			}
		}()

		if i == lastMsgIdxByConvo[rawConvoID] {
			if signalDesktopWriteStepHook != nil {
				signalDesktopWriteStepHook("conversation")
			}
			if err := ctx.Err(); err != nil {
				flushWrittenSummaries()
				s.clearLastSyncForStore(store)
				return nil, err
			}
			_ = upsertSummary(rawConvoID, latestByConversation[rawConvoID], true)
		}
	}

	if err := ctx.Err(); err != nil {
		flushWrittenSummaries()
		s.clearLastSyncForStore(store)
		return nil, err
	}
	if len(result.Errors) == 0 {
		s.markSucceededAccountSync(store, myAddress)
		if s.SkipUnchanged {
			s.setLastSync(&signalDesktopSyncState{
				store:              store,
				supportDir:         explicitSupportDir,
				myName:             myName,
				myAddress:          myAddress,
				sinceKey:           sinceKey,
				candidates:         slices.Clone(candidates),
				checks:             checks,
				missingAttachments: missingAttachments,
			})
		}
	} else {
		// Store-write error: clear cached sync state so the next poll retries.
		s.clearLastSyncForStore(store)
	}

	return result, nil
}

func normalizedSignalAccountKey(account string) string {
	return strings.ToLower(stripSignalDeviceSuffix(account))
}

func (s *SignalDesktop) hasSucceededAccountSync(store *db.Store, account string) bool {
	key := signalDesktopAccountKey{store: store, account: normalizedSignalAccountKey(account)}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.succeededSync[key]
}

func (s *SignalDesktop) markSucceededAccountSync(store *db.Store, account string) {
	key := signalDesktopAccountKey{store: store, account: normalizedSignalAccountKey(account)}
	s.mu.Lock()
	if s.succeededSync == nil {
		s.succeededSync = make(map[signalDesktopAccountKey]bool)
	}
	s.succeededSync[key] = true
	s.mu.Unlock()
}

func (s *SignalDesktop) setLastSync(state *signalDesktopSyncState) {
	s.mu.Lock()
	s.lastSync = state
	s.mu.Unlock()
}

func (s *SignalDesktop) clearLastSyncForStore(store *db.Store) {
	s.mu.Lock()
	if s.lastSync != nil && s.lastSync.store == store {
		s.lastSync = nil
	}
	s.mu.Unlock()
}

func (s *SignalDesktop) clearStoreSyncState(store *db.Store) {
	s.mu.Lock()
	if s.lastSync != nil && s.lastSync.store == store {
		s.lastSync = nil
	}
	for key := range s.succeededSync {
		if key.store == store {
			delete(s.succeededSync, key)
		}
	}
	s.mu.Unlock()
}

func (s *SignalDesktop) resolveProfileCandidates(want string) (bool, []string, error) {
	explicit := strings.TrimSpace(s.SupportDir) != "" || strings.TrimSpace(os.Getenv("OPENMESSAGES_SIGNAL_DESKTOP_DIR")) != ""
	var candidates []string
	if override := strings.TrimSpace(s.SupportDir); override != "" {
		candidates = []string{override}
	} else {
		candidates = resolveSignalDesktopSupportDirs()
	}
	if len(candidates) == 0 {
		return explicit, nil, errors.New("Signal Desktop support directory not found")
	}
	if !explicit && want == "" && len(candidates) > 1 {
		candidates = prioritizeStableSignalDir(candidates)
	}
	return explicit, candidates, nil
}

func (s *SignalDesktop) isUnchangedSinceLastSync(store *db.Store, supportDir, myName, myAddress string, sinceKey int64, candidates []string) bool {
	if !s.SkipUnchanged {
		return false
	}
	s.mu.Lock()
	prev := s.lastSync
	s.mu.Unlock()
	if prev == nil ||
		prev.store != store ||
		prev.supportDir != supportDir ||
		prev.myName != myName ||
		prev.myAddress != myAddress ||
		prev.sinceKey != sinceKey ||
		!slices.Equal(prev.candidates, candidates) {
		return false
	}
	for _, check := range prev.checks {
		if check.exportFailed && s.RetryFailed {
			return false
		}
		var cur signalSnapshotCheck
		var err error
		if check.statOnly {
			cur = statSignalProfileStatCheck(check.dir, check.exportFailed)
		} else {
			cur, err = statSignalProfileCheck(check.dir)
			cur.exportFailed = check.exportFailed
		}
		if err != nil || cur != check {
			return false
		}
	}
	for _, path := range prev.missingAttachments {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return false
		}
	}
	return true
}

func (s *SignalDesktop) exportMatchingDesktopProfile(ctx context.Context, explicit bool, candidates []string, want string, sinceMS int64) (string, *signalDesktopExport, []signalSnapshotCheck, bool, error) {
	var firstMismatchErr error
	var firstExportErr error
	requirePositiveMatch := s.ResolveAccount != nil || (!explicit && want != "")
	allowProfileFallback := !explicit && want != "" && len(candidates) > 1
	var checks []signalSnapshotCheck
	cacheFailure := false

	for _, dir := range candidates {
		if err := ctx.Err(); err != nil {
			return "", nil, nil, false, err
		}
		dbPath := filepath.Join(dir, "sql", "db.sqlite")
		if _, statErr := signalDesktopExportDBStatFn(dbPath); statErr != nil {
			if !allowProfileFallback {
				return "", nil, nil, false, fmt.Errorf("Signal Desktop database not found at %s", dbPath)
			}
			// Mark any discovered candidate whose database disappeared or failed
			// stat mid-poll as failed so full polls still retry if it returns
			// right before the fallback fingerprint check.
			checks = append(checks, statSignalProfileStatCheck(dir, true))
			continue
		}
		exported, check, hasCheck, err := s.exportDesktopArchiveWithMeta(ctx, dir, dbPath, sinceMS)
		if err != nil {
			if errors.Is(err, ErrSignalImportLocked) {
				return "", nil, nil, false, err
			}
			if ctx.Err() != nil {
				return "", nil, nil, false, ctx.Err()
			}
			if hasCheck {
				checks = append(checks, check)
				cacheFailure = true
			} else if allowProfileFallback {
				checks = append(checks, statSignalProfileStatCheck(dir, true))
			}
			if !allowProfileFallback {
				return "", nil, checks, cacheFailure, err
			}
			if firstExportErr == nil {
				firstExportErr = err
			}
			continue
		}
		if err := verifySignalDesktopIdentity(exported, want, requirePositiveMatch); err != nil {
			check.exportFailed = true
			checks = append(checks, check)
			cacheFailure = true
			if errors.Is(err, errSignalProfileAccountMismatch) {
				if !allowProfileFallback {
					return "", nil, checks, cacheFailure, err
				}
				if firstMismatchErr == nil {
					firstMismatchErr = err
				}
				continue
			}
			return "", nil, checks, cacheFailure, err
		}
		checks = append(checks, check)
		return dir, exported, checks, false, nil
	}
	if firstMismatchErr != nil {
		return "", nil, checks, cacheFailure, firstMismatchErr
	}
	if firstExportErr != nil {
		return "", nil, checks, cacheFailure, firstExportErr
	}
	return "", nil, checks, cacheFailure, fmt.Errorf("Signal Desktop database not found at %s", filepath.Join(candidates[0], "sql", "db.sqlite"))
}

func stripSignalDeviceSuffix(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	// Signal Desktop stores "<e164>.<deviceId>" or "<aci>.<deviceId>" in items.
	if dot := strings.LastIndexByte(raw, '.'); dot > 0 && dot < len(raw)-1 {
		suffix := raw[dot+1:]
		allDigits := true
		for i := 0; i < len(suffix); i++ {
			if suffix[i] < '0' || suffix[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return raw[:dot]
		}
	}
	return raw
}

func sameSignalAccount(a, b string) bool {
	aNorm := stripSignalDeviceSuffix(a)
	bNorm := stripSignalDeviceSuffix(b)
	if aNorm == "" || bNorm == "" {
		return false
	}
	return strings.EqualFold(aNorm, bNorm)
}

func verifySignalDesktopIdentity(exported *signalDesktopExport, myAddress string, requirePositiveMatch bool) error {
	want := stripSignalDeviceSuffix(myAddress)
	if exported == nil {
		if requirePositiveMatch {
			return fmt.Errorf("%w: empty Signal Desktop export", errSignalProfileAccountMismatch)
		}
		return nil
	}
	if want == "" {
		if requirePositiveMatch {
			return fmt.Errorf("%w: paired account address is empty for automatic Signal Desktop import", errSignalProfileAccountMismatch)
		}
		return nil
	}
	selfNum := stripSignalDeviceSuffix(exported.SelfNumber)
	selfUUID := stripSignalDeviceSuffix(exported.SelfServiceID)

	var selfResolvedE164 string
	var wantE164ConflictingServiceID string
	for _, convo := range exported.Conversations {
		if !strings.EqualFold(strings.TrimSpace(convo.Type), "private") {
			continue
		}
		sid := stripSignalDeviceSuffix(convo.ServiceID)
		e164 := stripSignalDeviceSuffix(convo.E164)
		if selfUUID != "" && sid != "" && strings.EqualFold(sid, selfUUID) && e164 != "" {
			selfResolvedE164 = e164
		}
		if selfUUID != "" && strings.EqualFold(e164, want) && sid != "" && !strings.EqualFold(sid, selfUUID) {
			wantE164ConflictingServiceID = sid
		}
	}

	if (selfNum != "" && strings.EqualFold(selfNum, want)) ||
		(selfUUID != "" && strings.EqualFold(selfUUID, want)) ||
		(selfResolvedE164 != "" && strings.EqualFold(selfResolvedE164, want)) {
		return nil
	}
	if selfNum != "" {
		return fmt.Errorf("%w: profile belongs to %s, expected %s", errSignalProfileAccountMismatch, selfNum, want)
	}
	if selfResolvedE164 != "" {
		return fmt.Errorf("%w: profile belongs to %s, expected %s", errSignalProfileAccountMismatch, selfResolvedE164, want)
	}
	if wantE164ConflictingServiceID != "" {
		return fmt.Errorf("%w: profile service ID %s does not match %s (%s)", errSignalProfileAccountMismatch, selfUUID, want, wantE164ConflictingServiceID)
	}
	if selfUUID != "" && !strings.HasPrefix(want, "+") {
		return fmt.Errorf("%w: profile belongs to %s, expected %s", errSignalProfileAccountMismatch, selfUUID, want)
	}
	if requirePositiveMatch {
		return fmt.Errorf("%w: unable to verify Signal Desktop profile identity (number=%q service_id=%q) against %s", errSignalProfileAccountMismatch, selfNum, selfUUID, want)
	}
	return nil
}

func (s *SignalDesktop) exportDesktopArchive(supportDir, dbPath string, sinceMS int64) (*signalDesktopExport, error) {
	exported, _, _, err := s.exportDesktopArchiveWithMeta(context.Background(), supportDir, dbPath, sinceMS)
	return exported, err
}

func preCopyFailureCheck(supportDir, dbPath string, cfgMeta snapshotFileMeta) signalSnapshotCheck {
	if metas, err := statSnapshotSet(dbPath); err == nil {
		return signalSnapshotCheck{
			dir:          supportDir,
			exportFailed: true,
			configMeta:   cfgMeta,
			metas:        metas,
		}
	}
	return statSignalProfileStatCheck(supportDir, true)
}

func (s *SignalDesktop) exportDesktopArchiveWithMeta(ctx context.Context, supportDir, dbPath string, sinceMS int64) (*signalDesktopExport, signalSnapshotCheck, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var zeroCheck signalSnapshotCheck
	if err := ctx.Err(); err != nil {
		return nil, zeroCheck, false, err
	}
	cfgMeta, err := statSnapshotFile(filepath.Join(supportDir, "config.json"))
	if err != nil {
		return nil, zeroCheck, false, err
	}
	nodePath, err := signalDesktopNodePathFn()
	if err != nil {
		return nil, zeroCheck, false, err
	}
	addonPath, err := signalDesktopAddonPathFn()
	if err != nil {
		return nil, zeroCheck, false, err
	}
	sqlKey, err := signalDesktopSQLKeyFn(filepath.Join(supportDir, "config.json"))
	if err != nil {
		if ctx.Err() != nil {
			return nil, zeroCheck, false, ctx.Err()
		}
		return nil, preCopyFailureCheck(supportDir, dbPath, cfgMeta), true, err
	}
	helperPath, cleanup, err := writeSignalDesktopHelperFn()
	if err != nil {
		return nil, zeroCheck, false, err
	}
	defer cleanup()

	// @signalapp/sqlcipher's native databaseOpen hardcodes SQLITE_OPEN_READWRITE|CREATE
	// and ignores read-only flags/URIs, so closing the live archive can checkpoint
	// and delete source -wal/-shm files. Always export from an isolated snapshot copy
	// using a dedicated snapshot deadline that starts after acquiring the snapshot lock
	// so waiting on another process or copying large archives never starves the helper.
	snapDBPath, metas, startedCopy, cleanupDB, err := snapshotSQLiteFilesAttempt(ctx, dbPath, snapshotCopyTimeout, s.SkipIfLocked, s.SkipIfLocked || s.SkipIfFileLocked)
	if err != nil {
		if errors.Is(err, ErrSignalImportLocked) || ctx.Err() != nil || !startedCopy {
			return nil, zeroCheck, false, err
		}
		return nil, signalSnapshotCheck{
			dir:          supportDir,
			exportFailed: true,
			configMeta:   cfgMeta,
			metas:        metas,
		}, true, err
	}
	defer cleanupDB()

	helperCtx, helperCancel := context.WithTimeout(ctx, signalDesktopHelperTimeout)
	defer helperCancel()

	output, err := runSignalDesktopHelper(
		helperCtx,
		helperPath,
		nodePath,
		sqlKey,
		snapDBPath,
		"--key-stdin",
		addonPath,
		strconv.FormatInt(sinceMS, 10),
	)
	if err != nil {
		if ctx.Err() != nil {
			return nil, zeroCheck, false, ctx.Err()
		}
		// Never put stdout in the error: it is the export, every message
		// body in it, and import_messages hands errors to the model
		// verbatim, without the untrusted-content preamble.
		return nil, signalSnapshotCheck{
			dir:          supportDir,
			exportFailed: true,
			configMeta:   cfgMeta,
			metas:        metas,
		}, true, fmt.Errorf("export Signal Desktop archive: %w%s", err, signalDesktopHelperStderr(err))
	}

	var exported signalDesktopExport
	if err := json.Unmarshal(output, &exported); err != nil {
		return nil, signalSnapshotCheck{
			dir:          supportDir,
			exportFailed: true,
			configMeta:   cfgMeta,
			metas:        metas,
		}, true, fmt.Errorf("decode Signal Desktop export: %w", err)
	}
	return &exported, signalSnapshotCheck{
		dir:        supportDir,
		configMeta: cfgMeta,
		metas:      metas,
	}, true, nil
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

func (s *SignalDesktop) openMessageConversation(raw signalDesktopConversationRow, latestTS int64, byServiceID, byE164 map[string]signalDesktopIdentity, includeActiveAt bool) (string, *db.Conversation, bool) {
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
	if includeActiveAt && raw.ActiveAt > lastTS {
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

func (s *SignalDesktop) openMessageMessage(supportDir string, rawConvo signalDesktopConversationRow, row signalDesktopMessageRow, byServiceID, byE164 map[string]signalDesktopIdentity, myAddress string) (*db.Message, string, error) {
	conversationID := signalDesktopConversationID(rawConvo)
	if conversationID == "" {
		return nil, "", nil
	}
	timestamp := signalDesktopMessageTimestamp(row)
	if timestamp <= 0 {
		return nil, "", nil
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
	myAddress = strings.TrimSpace(myAddress)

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
	reactionsJSON, err := signalDesktopStoredReactions(row.ReactionsJSON, byServiceID, byE164)
	if err != nil {
		return nil, "", err
	}

	messageID, sourceID := signalDesktopMessageIDs(conversationID, senderAddress, timestamp, body, isOutgoing)
	if !isOutgoing && row.SentAt <= 0 {
		// The Desktop row has no sent time, so timestamp is when it was
		// received. Signal names a message by its sender and sent timestamp;
		// a hash of the received time is not that name, and a reaction sent to
		// it would target nothing. The source ID says so. The message ID stays
		// as it was, so a re-import rewrites the row an earlier import stored
		// under the unmarked hash instead of adding a second one.
		sourceID = v2keys.SignalReceivedSourceID(conversationID, senderAddress, timestamp)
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
		Reactions:      reactionsJSON,
		ReplyToID:      replyToID,
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}

	var missingAttachment string
	if attachmentPath := strings.TrimSpace(row.AttachmentPath); attachmentPath != "" {
		fullPath := filepath.Join(supportDir, "attachments.noindex", filepath.FromSlash(attachmentPath))
		if info, err := os.Stat(fullPath); err == nil && !info.IsDir() {
			msg.MediaID = encodeSignalDesktopLocalAttachment(fullPath)
			msg.MimeType = strings.TrimSpace(row.ContentType)
		} else {
			missingAttachment = fullPath
		}
	}

	return msg, missingAttachment, nil
}

func signalDesktopNodePath() (string, error) {
	if resolved, err := signalDesktopLookPath("node"); err == nil && strings.TrimSpace(resolved) != "" {
		return resolved, nil
	}
	for _, candidate := range []string{
		"/opt/homebrew/bin/node",
		"/usr/local/bin/node",
		"/usr/bin/node",
		"/opt/local/bin/node",
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("Node.js is required for Signal Desktop history import")
}

func signalDesktopHomeDir() string {
	home, _ := os.UserHomeDir()
	return home
}

func resolveSignalDesktopSupportDirs() []string {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGES_SIGNAL_DESKTOP_DIR")); override != "" {
		return []string{override}
	}
	return signalDesktopSupportDirsForOS(runtime.GOOS, signalDesktopHomeDir(), os.Getenv("XDG_CONFIG_HOME"))
}

func signalDesktopSupportDirForOS(goos, home, xdgConfigHome string) string {
	dirs := signalDesktopSupportDirsForOS(goos, home, xdgConfigHome)
	if len(dirs) > 0 {
		return dirs[0]
	}
	return ""
}

func signalDesktopSupportDirsForOS(goos, home, xdgConfigHome string) []string {
	switch goos {
	case "linux":
		xdg := strings.TrimSpace(xdgConfigHome)
		if !filepath.IsAbs(xdg) {
			xdg = ""
		}
		var configRoots []string
		if xdg != "" {
			configRoots = append(configRoots, xdg)
		}
		if home != "" {
			configRoots = append(configRoots, filepath.Join(home, ".config"))
			for _, appDir := range signalConfigSubdirs(filepath.Join(home, ".var", "app"), "org.signal.") {
				configRoots = append(configRoots, filepath.Join(appDir, "config"))
			}
			for _, snapDir := range signalConfigSubdirs(filepath.Join(home, "snap"), "signal-desktop") {
				configRoots = append(configRoots, filepath.Join(snapDir, "current", ".config"))
			}
		}
		var candidates []string
		for _, root := range configRoots {
			candidates = append(candidates, signalConfigSubdirs(root, "Signal")...)
		}
		if ordered := existingSignalDesktopDirsNewestFirst(candidates); len(ordered) > 0 {
			return ordered
		}
		if xdg != "" {
			return []string{filepath.Join(xdg, "Signal")}
		}
		if home != "" {
			return []string{filepath.Join(home, ".config", "Signal")}
		}
		return nil
	case "darwin":
		if home == "" {
			return nil
		}
		candidates := []string{
			filepath.Join(home, "Library", "Application Support", "Signal"),
			filepath.Join(home, "Library", "Application Support", "Signal Beta"),
		}
		if ordered := existingSignalDesktopDirsNewestFirst(candidates); len(ordered) > 0 {
			return ordered
		}
		return []string{candidates[0]}
	default:
		return nil
	}
}

func signalConfigSubdirs(baseDir, prefix string) []string {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			out = append(out, filepath.Join(baseDir, entry.Name()))
		}
	}
	return out
}

func existingSignalDesktopDirsNewestFirst(candidates []string) []string {
	type weightedDir struct {
		dir string
		mod time.Time
	}
	seen := make(map[string]struct{}, len(candidates))
	var found []weightedDir
	for _, dir := range candidates {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			continue
		}
		dir = filepath.Clean(trimmed)
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		dbPath := filepath.Join(dir, "sql", "db.sqlite")
		info, err := os.Stat(dbPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		mod := info.ModTime()
		if walInfo, walErr := os.Stat(dbPath + "-wal"); walErr == nil && walInfo.Mode().IsRegular() && walInfo.Size() > 0 && walInfo.ModTime().After(mod) {
			mod = walInfo.ModTime()
		}
		found = append(found, weightedDir{dir: dir, mod: mod})
	}
	sort.Slice(found, func(i, j int) bool {
		if !found[i].mod.Equal(found[j].mod) {
			return found[i].mod.After(found[j].mod)
		}
		return found[i].dir < found[j].dir
	})
	out := make([]string, len(found))
	for i, item := range found {
		out[i] = item.dir
	}
	return out
}

type snapshotFileMeta struct {
	exists  bool
	size    int64
	modTime int64
	mode    fs.FileMode
	statErr string
	headLen int
	head    [100]byte
	tailLen int
	tail    [32]byte
}

const snapshotMaxAttempts = 5

var sqliteSnapshotSuffixes = [...]string{"", "-wal", "-journal"}

var snapshotRetryDelays = [...]time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
}

func defaultSnapshotRetryDelay(attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}
	idx := attempt - 1
	if idx >= len(snapshotRetryDelays) {
		idx = len(snapshotRetryDelays) - 1
	}
	return snapshotRetryDelays[idx]
}

// Swapped by tests.
var (
	snapshotRetryHook      func(attempt int)
	snapshotRetryDelayFn   = defaultSnapshotRetryDelay
	signalSnapshotMaxBytes int64 // Optional test/default byte cap ceiling; temp free-space checks still apply and any cap acts as an upper bound.
)

func readSnapshotSamples(f *os.File, size int64) (head [100]byte, headLen int, tail [32]byte, tailLen int, err error) {
	if size <= 0 {
		return head, 0, tail, 0, nil
	}
	wantHead := min(size, int64(len(head)))
	n, readErr := io.ReadFull(f, head[:wantHead])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return head, 0, tail, 0, readErr
	}
	headLen = n
	if size > int64(len(tail)) {
		if _, seekErr := f.Seek(-int64(len(tail)), io.SeekEnd); seekErr != nil {
			return head, 0, tail, 0, seekErr
		}
		n, readErr = io.ReadFull(f, tail[:])
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return head, 0, tail, 0, readErr
		}
		tailLen = n
	} else {
		tailLen = min(headLen, len(tail))
		copy(tail[:], head[:tailLen])
	}
	return head, headLen, tail, tailLen, nil
}

func statSnapshotFile(path string) (snapshotFileMeta, error) {
	f, info, err := openRegularFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snapshotFileMeta{}, nil
		}
		return snapshotFileMeta{}, err
	}
	head, headLen, tail, tailLen, sampleErr := readSnapshotSamples(f, info.Size())
	_ = f.Close()
	if sampleErr != nil {
		return snapshotFileMeta{}, sampleErr
	}
	return snapshotFileMeta{
		exists:  true,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		headLen: headLen,
		head:    head,
		tailLen: tailLen,
		tail:    tail,
	}, nil
}

func statSnapshotSet(dbPath string) ([len(sqliteSnapshotSuffixes)]snapshotFileMeta, error) {
	var metas [len(sqliteSnapshotSuffixes)]snapshotFileMeta
	for i, suffix := range sqliteSnapshotSuffixes {
		meta, err := statSnapshotFile(dbPath + suffix)
		if err != nil {
			return metas, err
		}
		metas[i] = meta
	}
	return metas, nil
}

func statSignalProfileCheck(dir string) (signalSnapshotCheck, error) {
	cfgMeta, err := statSnapshotFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return signalSnapshotCheck{}, err
	}
	metas, err := statSnapshotSet(filepath.Join(dir, "sql", "db.sqlite"))
	if err != nil {
		return signalSnapshotCheck{}, err
	}
	return signalSnapshotCheck{
		dir:        dir,
		configMeta: cfgMeta,
		metas:      metas,
	}, nil
}

func statSnapshotFileWithStat(path string) snapshotFileMeta {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snapshotFileMeta{}
		}
		return snapshotFileMeta{statErr: err.Error()}
	}
	return snapshotFileMeta{
		exists:  true,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		mode:    info.Mode(),
	}
}

func statSignalProfileStatCheck(dir string, exportFailed bool) signalSnapshotCheck {
	dbPath := filepath.Join(dir, "sql", "db.sqlite")
	var metas [len(sqliteSnapshotSuffixes)]snapshotFileMeta
	for i, suffix := range sqliteSnapshotSuffixes {
		metas[i] = statSnapshotFileWithStat(dbPath + suffix)
	}
	return signalSnapshotCheck{
		dir:          dir,
		statOnly:     true,
		exportFailed: exportFailed,
		configMeta:   statSnapshotFileWithStat(filepath.Join(dir, "config.json")),
		metas:        metas,
	}
}

const walHeaderBytes = 32

func snapshotSetConsistent(before, after [len(sqliteSnapshotSuffixes)]snapshotFileMeta) bool {
	if before == after {
		return true
	}
	// Accept WAL growth or same-size WAL rewrites under the same 32-byte header
	// when neither the main DB file nor the rollback journal changed; SQLite
	// ignores any partial or uncommitted trailing WAL frames past the last valid
	// commit.
	if before[0] != after[0] || before[2] != after[2] {
		return false
	}
	bWAL, aWAL := before[1], after[1]
	if !bWAL.exists || !aWAL.exists || aWAL.size < bWAL.size {
		return false
	}
	if bWAL.headLen < walHeaderBytes || aWAL.headLen < walHeaderBytes {
		return false
	}
	if !hasSQLiteWALHeader(bWAL.head[:walHeaderBytes]) || !hasSQLiteWALHeader(aWAL.head[:walHeaderBytes]) {
		return false
	}
	return bytes.Equal(bWAL.head[:walHeaderBytes], aWAL.head[:walHeaderBytes])
}

func hasSQLiteWALHeader(hdr []byte) bool {
	if len(hdr) < walHeaderBytes {
		return false
	}
	// SQLite WAL header magic: 0x377f0682 (little-endian checksums) or 0x377f0683 (big-endian checksums).
	return hdr[0] == 0x37 && hdr[1] == 0x7f && hdr[2] == 0x06 && (hdr[3] == 0x82 || hdr[3] == 0x83)
}

func snapshotSetTotalBytes(metas [len(sqliteSnapshotSuffixes)]snapshotFileMeta) (int64, error) {
	var total int64
	for _, meta := range metas {
		if !meta.exists || meta.size <= 0 {
			continue
		}
		if total > math.MaxInt64-meta.size {
			return 0, errors.New("Signal Desktop database size overflow")
		}
		total += meta.size
	}
	return total, nil
}

func configuredSnapshotMaxBytes() (int64, error) {
	if raw := strings.TrimSpace(os.Getenv("OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES")); raw != "" {
		limit, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || limit < 0 {
			return 0, fmt.Errorf("invalid OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES %q", raw)
		}
		return limit, nil
	}
	return signalSnapshotMaxBytes, nil
}

type snapshotSpaceBudget struct {
	limit      int64
	reserve    uint64
	checkSpace bool
}

func resolveSnapshotCopyLimit(tmpRoot string, metas [len(sqliteSnapshotSuffixes)]snapshotFileMeta) (int64, error) {
	budget, err := resolveSnapshotCopyBudget(tmpRoot, metas)
	if err != nil {
		return 0, err
	}
	return budget.limit, nil
}

func resolveSnapshotCopyBudget(tmpRoot string, metas [len(sqliteSnapshotSuffixes)]snapshotFileMeta) (snapshotSpaceBudget, error) {
	total, err := snapshotSetTotalBytes(metas)
	if err != nil {
		return snapshotSpaceBudget{}, err
	}
	explicitCap, err := configuredSnapshotMaxBytes()
	if err != nil {
		return snapshotSpaceBudget{}, err
	}
	if explicitCap > 0 && total > explicitCap {
		return snapshotSpaceBudget{}, fmt.Errorf("Signal Desktop database snapshot (%d bytes) exceeds temp byte budget (%d bytes)", total, explicitCap)
	}
	avail, ok, err := tempDirAvailableBytesFn(tmpRoot)
	if err != nil {
		return snapshotSpaceBudget{}, fmt.Errorf("check temp dir free space for %s: %w", tmpRoot, err)
	}
	if !ok {
		if explicitCap > 0 {
			return snapshotSpaceBudget{limit: explicitCap}, nil
		}
		return snapshotSpaceBudget{limit: -1}, nil
	}
	reserve := min(max(avail/8, uint64(signalSnapshotMinFreeSpaceReserve)), uint64(signalSnapshotFreeSpaceReserve))
	var usable uint64
	if avail > reserve {
		usable = avail - reserve
	}
	if avail <= reserve || uint64(total) > usable {
		return snapshotSpaceBudget{}, fmt.Errorf("Signal Desktop database snapshot (%d bytes) exceeds available temp space (%d bytes free)", total, avail)
	}
	limit := int64(math.MaxInt64)
	if usable <= math.MaxInt64 {
		limit = int64(usable)
	}
	if explicitCap > 0 && explicitCap < limit {
		limit = explicitCap
	}
	return snapshotSpaceBudget{
		limit:      limit,
		reserve:    reserve,
		checkSpace: true,
	}, nil
}

type snapshotSpaceGuard struct {
	tmpRoot string
	reserve uint64
	enabled bool
}

func newSnapshotSpaceGuard(tmpRoot string, budget snapshotSpaceBudget) *snapshotSpaceGuard {
	if !budget.checkSpace {
		return &snapshotSpaceGuard{}
	}
	return &snapshotSpaceGuard{
		tmpRoot: tmpRoot,
		reserve: budget.reserve,
		enabled: true,
	}
}

func (g *snapshotSpaceGuard) beforeWrite(n int) error {
	if g == nil || !g.enabled || n <= 0 {
		return nil
	}
	avail, ok, err := tempDirAvailableBytesFn(g.tmpRoot)
	if err != nil {
		return fmt.Errorf("check temp dir free space for %s: %w", g.tmpRoot, err)
	}
	if !ok {
		g.enabled = false
		return nil
	}
	pending := uint64(n)
	if avail <= g.reserve || pending > avail-g.reserve {
		return fmt.Errorf("Signal Desktop database snapshot (%d bytes free) would drop temp space below %d-byte reserve", avail, g.reserve)
	}
	return nil
}

func snapshotSQLiteFiles(ctx context.Context, dbPath string) (string, func(), error) {
	snapDB, _, cleanup, err := snapshotSQLiteFilesWithMeta(ctx, dbPath)
	return snapDB, cleanup, err
}

func snapshotSQLiteFilesWithMeta(ctx context.Context, dbPath string) (string, [len(sqliteSnapshotSuffixes)]snapshotFileMeta, func(), error) {
	return snapshotSQLiteFilesWithTimeout(ctx, dbPath, snapshotCopyTimeout)
}

func snapshotSQLiteFilesWithTimeout(ctx context.Context, dbPath string, copyTimeout time.Duration) (string, [len(sqliteSnapshotSuffixes)]snapshotFileMeta, func(), error) {
	return snapshotSQLiteFilesWithOptions(ctx, dbPath, copyTimeout, false, false)
}

func snapshotSQLiteFilesWithOptions(ctx context.Context, dbPath string, copyTimeout time.Duration, tryInProcessOnce, tryFileOnce bool) (string, [len(sqliteSnapshotSuffixes)]snapshotFileMeta, func(), error) {
	snapDB, metas, _, cleanup, err := snapshotSQLiteFilesAttempt(ctx, dbPath, copyTimeout, tryInProcessOnce, tryFileOnce)
	return snapDB, metas, cleanup, err
}

func snapshotSQLiteFilesAttempt(ctx context.Context, dbPath string, copyTimeout time.Duration, tryInProcessOnce, tryFileOnce bool) (string, [len(sqliteSnapshotSuffixes)]snapshotFileMeta, bool, func(), error) {
	var zeroMetas [len(sqliteSnapshotSuffixes)]snapshotFileMeta
	if err := ctx.Err(); err != nil {
		return "", zeroMetas, false, nil, err
	}
	if tryInProcessOnce {
		select {
		case signalSnapshotTempLock <- struct{}{}:
			defer func() { <-signalSnapshotTempLock }()
		default:
			return "", zeroMetas, false, nil, ErrSignalImportLocked
		}
	} else {
		select {
		case signalSnapshotTempLock <- struct{}{}:
			defer func() { <-signalSnapshotTempLock }()
		case <-ctx.Done():
			return "", zeroMetas, false, nil, ctx.Err()
		}
	}
	tmpRoot := os.TempDir()
	tempLock, err := acquireSignalTempSnapshotLockWithMode(ctx, tmpRoot, tryFileOnce)
	if err != nil {
		return "", zeroMetas, false, nil, err
	}
	if tempLock != nil {
		defer tempLock.Close()
	}
	copyCtx := ctx
	if copyTimeout > 0 {
		var copyCancel context.CancelFunc
		copyCtx, copyCancel = context.WithTimeout(ctx, copyTimeout)
		defer copyCancel()
	}
	before, err := statSnapshotSet(dbPath)
	if err != nil {
		return "", zeroMetas, false, nil, fmt.Errorf("stat Signal DB: %w", err)
	}
	budget, err := resolveSnapshotCopyBudget(tmpRoot, before)
	if err != nil {
		return "", zeroMetas, false, nil, err
	}

	tmpDir, err := os.MkdirTemp(tmpRoot, fmt.Sprintf("%s%d-*", signalSnapshotTempPrefix, os.Getpid()))
	if err != nil {
		return "", zeroMetas, false, nil, fmt.Errorf("create temp Signal DB dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, signalSnapshotMarkerFile), []byte("signal-snapshot\n"), 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", zeroMetas, false, nil, fmt.Errorf("create temp Signal DB marker: %w", err)
	}
	activeSignalSnapshotDirs.Store(tmpDir, struct{}{})
	cleanup := func() {
		activeSignalSnapshotDirs.Delete(tmpDir)
		_ = os.RemoveAll(tmpDir)
	}
	snapDB := filepath.Join(tmpDir, filepath.Base(dbPath))
	errBudgetExceeded := func(limit int64) error {
		return fmt.Errorf("Signal Desktop database snapshot exceeds temp byte budget (%d bytes)", limit)
	}

	startedCopy := false
	var preCopyMetas [len(sqliteSnapshotSuffixes)]snapshotFileMeta
	for attempt := 0; attempt < snapshotMaxAttempts; attempt++ {
		if err := copyCtx.Err(); err != nil {
			cleanup()
			if ctx.Err() != nil {
				return "", zeroMetas, false, nil, ctx.Err()
			}
			return "", preCopyMetas, startedCopy, nil, err
		}
		if attempt > 0 {
			for _, suffix := range sqliteSnapshotSuffixes {
				_ = os.Remove(snapDB + suffix)
			}
			delay := snapshotRetryDelayFn(attempt)
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-copyCtx.Done():
					timer.Stop()
					cleanup()
					if ctx.Err() != nil {
						return "", zeroMetas, false, nil, ctx.Err()
					}
					return "", preCopyMetas, startedCopy, nil, copyCtx.Err()
				case <-timer.C:
				}
			}
			before, err = statSnapshotSet(dbPath)
			if err != nil {
				cleanup()
				return "", preCopyMetas, startedCopy, nil, fmt.Errorf("stat Signal DB: %w", err)
			}
			budget, err = resolveSnapshotCopyBudget(tmpRoot, before)
			if err != nil {
				cleanup()
				return "", preCopyMetas, startedCopy, nil, err
			}
		}
		startedCopy = true
		preCopyMetas = before
		remainingBudget := budget.limit
		guard := newSnapshotSpaceGuard(tmpRoot, budget)
		copied, err := copyFileChecked(copyCtx, dbPath, snapDB, remainingBudget, guard.beforeWrite)
		if err != nil {
			cleanup()
			if ctx.Err() != nil {
				return "", zeroMetas, false, nil, ctx.Err()
			}
			if errors.Is(err, errSnapshotByteBudgetExceeded) {
				return "", preCopyMetas, true, nil, errBudgetExceeded(budget.limit)
			}
			return "", preCopyMetas, true, nil, fmt.Errorf("snapshot Signal DB: %w", err)
		}
		if remainingBudget >= 0 {
			remainingBudget -= copied
		}
		// Copy -wal and -journal if present, but omit -shm so SQLite rebuilds the
		// wal-index cleanly from the copied -wal bytes instead of reading a stale or
		// out-of-sync shared-memory index from a live Signal Desktop process.
		for _, suffix := range sqliteSnapshotSuffixes[1:] {
			copied, err := copyFileChecked(copyCtx, dbPath+suffix, snapDB+suffix, remainingBudget, guard.beforeWrite)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				cleanup()
				if ctx.Err() != nil {
					return "", zeroMetas, false, nil, ctx.Err()
				}
				if errors.Is(err, errSnapshotByteBudgetExceeded) {
					return "", preCopyMetas, true, nil, errBudgetExceeded(budget.limit)
				}
				return "", preCopyMetas, true, nil, fmt.Errorf("snapshot Signal DB%s: %w", suffix, err)
			}
			if remainingBudget >= 0 {
				remainingBudget -= copied
			}
		}
		if snapshotRetryHook != nil {
			snapshotRetryHook(attempt)
		}
		after, err := statSnapshotSet(dbPath)
		if err != nil {
			cleanup()
			return "", preCopyMetas, true, nil, fmt.Errorf("verify Signal DB snapshot: %w", err)
		}
		if before == after {
			return snapDB, after, true, cleanup, nil
		}
		if snapshotSetConsistent(before, after) {
			// WAL changed mid-copy (grew or was rewritten within the same size);
			// cache the pre-copy fingerprint so SkipUnchanged re-syncs any commit
			// or rewritten frame that raced with copyFile.
			return snapDB, before, true, cleanup, nil
		}
	}

	cleanup()
	return "", preCopyMetas, startedCopy, nil, errors.New("Signal Desktop database changed during snapshot")
}

var errSnapshotByteBudgetExceeded = errors.New("snapshot byte budget exceeded")

func copyFile(ctx context.Context, src, dst string, maxBytes int64) (int64, error) {
	return copyFileChecked(ctx, src, dst, maxBytes, nil)
}

func copyFileChecked(ctx context.Context, src, dst string, maxBytes int64, beforeWrite func(int) error) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	in, _, err := openRegularFile(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	buf := make([]byte, 128*1024)
	var written int64
	var copyErr error
	for {
		if err := ctx.Err(); err != nil {
			copyErr = err
			break
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if maxBytes >= 0 && int64(n) > maxBytes-written {
				copyErr = errSnapshotByteBudgetExceeded
				break
			}
			if beforeWrite != nil {
				if err := beforeWrite(n); err != nil {
					copyErr = err
					break
				}
			}
			nw, writeErr := out.Write(buf[:n])
			written += int64(nw)
			if writeErr != nil {
				copyErr = writeErr
				break
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				copyErr = readErr
			}
			break
		}
	}
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(dst)
		return written, err
	}
	return written, nil
}

func prioritizeStableSignalDir(candidates []string) []string {
	stable := make([]string, 0, 1)
	rest := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		if strings.EqualFold(filepath.Base(filepath.Clean(dir)), "Signal") {
			stable = append(stable, dir)
		} else {
			rest = append(rest, dir)
		}
	}
	return append(stable, rest...)
}

func signalDesktopOSArch(goos, goarch string) (string, bool) {
	switch goos {
	case "linux":
		if goarch == "arm64" {
			return "linux-arm64", true
		}
		return "linux-x64", true
	case "darwin":
		if goarch == "amd64" {
			return "darwin-x64", true
		}
		return "darwin-arm64", true
	default:
		return "", false
	}
}

func signalDesktopPrebuiltAddonPath(root, osArch string, withResources bool) string {
	parts := []string{root}
	if withResources {
		parts = append(parts, "resources")
	}
	parts = append(parts, "app.asar.unpacked", "node_modules", "@signalapp", "sqlcipher", "prebuilds", osArch, "@signalapp+sqlcipher.node")
	return filepath.Join(parts...)
}

func signalDesktopAddonPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGES_SIGNAL_ADDON_PATH")); override != "" {
		absOverride, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("resolve OPENMESSAGES_SIGNAL_ADDON_PATH %q: %w", override, err)
		}
		info, err := os.Stat(absOverride)
		if err != nil {
			return "", fmt.Errorf("OPENMESSAGES_SIGNAL_ADDON_PATH %q: %w", override, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("OPENMESSAGES_SIGNAL_ADDON_PATH %q is a directory", override)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("OPENMESSAGES_SIGNAL_ADDON_PATH %q is not a regular file", override)
		}
		return absOverride, nil
	}
	for _, candidate := range signalDesktopAddonPathsForOS(runtime.GOOS, runtime.GOARCH, signalDesktopHomeDir()) {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, nil
		}
	}
	if runtime.GOOS == "linux" {
		if path := linuxPathAddonCandidate(runtime.GOARCH); path != "" {
			return path, nil
		}
	}
	return "", errors.New("Signal Desktop SQLCipher addon not found")
}

func linuxPathAddonCandidate(goarch string) string {
	resolved, err := signalDesktopLookPath("signal-desktop")
	if err != nil {
		return ""
	}
	target, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return ""
	}
	osArch, ok := signalDesktopOSArch("linux", goarch)
	if !ok {
		return ""
	}
	root := filepath.Dir(target)
	for _, withResources := range []bool{true, false} {
		candidate := signalDesktopPrebuiltAddonPath(root, osArch, withResources)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func signalDesktopAddonPathsForOS(goos, goarch, home string) []string {
	osArch, ok := signalDesktopOSArch(goos, goarch)
	if !ok {
		return nil
	}
	switch goos {
	case "linux":
		roots := []string{
			"/opt/Signal",
			"/usr/lib/signal-desktop",
			"/usr/share/signal-desktop",
			"/usr/local/lib/signal-desktop",
			"/snap/signal-desktop/current/opt/Signal",
			"/snap/signal-desktop/current/usr/lib/signal-desktop",
			"/var/lib/flatpak/app/org.signal.Signal/current/active/files/extra/Signal",
			"/var/lib/flatpak/app/org.signal.Signal/current/active/files/Signal",
		}
		if home != "" {
			roots = append(roots,
				filepath.Join(home, ".local", "share", "Signal"),
				filepath.Join(home, ".local", "share", "flatpak", "app", "org.signal.Signal", "current", "active", "files", "extra", "Signal"),
				filepath.Join(home, ".local", "share", "flatpak", "app", "org.signal.Signal", "current", "active", "files", "Signal"),
			)
		}
		out := make([]string, 0, len(roots)+2)
		for _, root := range roots {
			out = append(out, signalDesktopPrebuiltAddonPath(root, osArch, true))
		}
		for _, root := range []string{"/usr/lib/signal-desktop", "/usr/share/signal-desktop"} {
			out = append(out, signalDesktopPrebuiltAddonPath(root, osArch, false))
		}
		return out
	case "darwin":
		out := []string{
			signalDesktopPrebuiltAddonPath(filepath.Join("/Applications/Signal.app", "Contents", "Resources"), osArch, false),
		}
		if home != "" {
			out = append(out, signalDesktopPrebuiltAddonPath(filepath.Join(home, "Applications", "Signal.app", "Contents", "Resources"), osArch, false))
		}
		return out
	default:
		return nil
	}
}

const linuxSecretTotalTimeout = 4 * time.Second

func signalDesktopSQLKey(configPath string) (string, error) {
	return signalDesktopSQLKeyForOS(runtime.GOOS, configPath)
}

func signalProfileDisplayName(configPath string) string {
	dirName := strings.TrimSpace(filepath.Base(filepath.Dir(configPath)))
	if dirName == "" || dirName == "." || dirName == string(filepath.Separator) {
		return ""
	}
	return dirName
}

func appendUniqueExact(items []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return items
	}
	for _, existing := range items {
		if existing == value {
			return items
		}
	}
	return append(items, value)
}

func darwinSafeStorageServices(configPath string) []string {
	var services []string
	if profile := signalProfileDisplayName(configPath); profile != "" && strings.HasPrefix(strings.ToLower(profile), "signal") && profile != "Signal" {
		services = appendUniqueExact(services, profile+" Safe Storage")
	}
	return appendUniqueExact(services, "Signal Safe Storage")
}

func signalDesktopSQLKeyForOS(goos, configPath string) (string, error) {
	rawConfig, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("read Signal config.json: %w", err)
	}
	var cfg struct {
		Key                string `json:"key"`
		EncryptedKey       string `json:"encryptedKey"`
		SafeStorageBackend string `json:"safeStorageBackend"`
	}
	if err := json.Unmarshal(rawConfig, &cfg); err != nil {
		return "", fmt.Errorf("decode Signal config.json: %w", err)
	}
	if plainKey := strings.TrimSpace(cfg.Key); plainKey != "" {
		if !looksLikeSignalHexKey(plainKey) {
			return "", errors.New("invalid Signal plaintext key format in config.json")
		}
		return plainKey, nil
	}
	encryptedKeyHex := strings.TrimSpace(cfg.EncryptedKey)
	if encryptedKeyHex == "" {
		return "", errors.New("Signal config.json is missing key or encryptedKey")
	}
	encryptedKey, err := hex.DecodeString(encryptedKeyHex)
	if err != nil {
		return "", fmt.Errorf("decode Signal encrypted key: %w", err)
	}
	if len(encryptedKey) <= 3 {
		return "", errors.New("unsupported Signal encrypted key format")
	}
	keyVersion := string(encryptedKey[:3])
	if keyVersion != "v10" && keyVersion != "v11" {
		return "", errors.New("unsupported Signal encrypted key format")
	}
	if len(encryptedKey[3:])%aes.BlockSize != 0 {
		return "", errors.New("invalid Signal encrypted key ciphertext length")
	}

	switch goos {
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var lastErr error
		for _, service := range darwinSafeStorageServices(configPath) {
			raw, err := runSignalSafeStoragePassword(ctx, service)
			if err != nil {
				lastErr = err
				continue
			}
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) == 0 {
				continue
			}
			decrypted, decErr := decryptSignalEncryptedKey(encryptedKey, trimmed, 1003)
			if decErr == nil && looksLikeSignalHexKey(decrypted) {
				return decrypted, nil
			}
		}
		if lastErr != nil {
			return "", fmt.Errorf("read Signal Safe Storage password: %w", lastErr)
		}
		return "", errors.New("unable to decrypt Signal encryptedKey")
	case "linux":
		backend := strings.TrimSpace(strings.ToLower(cfg.SafeStorageBackend))
		switch backend {
		case "", "basic_text", "gnome_libsecret", "kwallet", "kwallet5", "kwallet6":
		default:
			return "", fmt.Errorf("unsupported Signal safeStorageBackend %q", cfg.SafeStorageBackend)
		}
		// On Linux Chromium/Electron os_crypt, v10 always uses the hardcoded
		// basic_text fallback ("peanuts"), while v11 comes from libsecret/KWallet.
		if keyVersion == "v10" {
			if backend != "" && backend != "basic_text" {
				return "", fmt.Errorf("incompatible Signal v10 encryptedKey with safeStorageBackend %q", cfg.SafeStorageBackend)
			}
			decrypted, err := decryptSignalEncryptedKey(encryptedKey, []byte("peanuts"), 1)
			if err != nil || !looksLikeSignalHexKey(decrypted) {
				return "", errors.New("unable to decrypt Signal encryptedKey")
			}
			return decrypted, nil
		}
		if backend == "basic_text" {
			return "", errors.New("incompatible Signal v11 encryptedKey with basic_text safeStorageBackend")
		}
		return decryptSignalWithLinuxKeyring(encryptedKey, backend, signalProfileDisplayName(configPath))
	default:
		return "", fmt.Errorf("Signal Desktop key decryption is not supported on %s", goos)
	}
}

func lookupLinuxSecret(ctx context.Context, bin string, args ...string) ([]byte, bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	out, err := runLinuxSecretCommand(ctx, bin, args...)
	if err != nil {
		return nil, false
	}
	trimmed := bytes.TrimRight(out, "\r\n")
	return trimmed, len(trimmed) > 0
}

func decryptSignalWithLinuxKeyring(encryptedKey []byte, backend, profileName string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), linuxSecretTotalTimeout)
	defer cancel()

	var sawAnySecret bool
	trySecret := func(secret []byte) (string, bool) {
		sawAnySecret = true
		decrypted, err := decryptSignalEncryptedKey(encryptedKey, secret, 1)
		if err == nil && looksLikeSignalHexKey(decrypted) {
			return decrypted, true
		}
		return "", false
	}

	wantLibsecret := backend == "" || backend == "gnome_libsecret"
	wantKWallet := backend == "" || strings.HasPrefix(backend, "kwallet")

	if wantLibsecret && ctx.Err() == nil {
		if secretTool, err := signalDesktopLookPath("secret-tool"); err == nil && secretTool != "" {
			var apps []string
			if strings.HasPrefix(strings.ToLower(profileName), "signal") {
				apps = appendUniqueExact(apps, profileName)
			}
			for _, app := range []string{"Signal", "Signal Beta", "signal", "signal-desktop", "chromium", "chrome", "Electron"} {
				apps = appendUniqueExact(apps, app)
			}
			for _, app := range apps {
				if ctx.Err() != nil {
					break
				}
				if secret, ok := lookupLinuxSecret(ctx, secretTool, "lookup", "xdg:schema", "chrome_libsecret_os_crypt_password_v2", "application", app); ok {
					if key, matched := trySecret(secret); matched {
						return key, nil
					}
				}
			}
		}
	}

	if wantKWallet && ctx.Err() == nil {
		if kwallet, err := signalDesktopLookPath("kwallet-query"); err == nil && kwallet != "" {
			wallet := resolveKWalletName(ctx, backend)
			type kwalletEntry struct {
				folder string
				name   string
			}
			var entries []kwalletEntry
			if strings.HasPrefix(strings.ToLower(profileName), "signal") && profileName != "Signal" {
				entries = append(entries, kwalletEntry{profileName + " Keys", profileName + " Safe Storage"})
			}
			entries = append(entries,
				kwalletEntry{"Chromium Keys", "Chromium Safe Storage"},
				kwalletEntry{"Chrome Keys", "Chrome Safe Storage"},
				kwalletEntry{"Signal Keys", "Signal Safe Storage"},
				kwalletEntry{"Chrome Keys", "Signal Safe Storage"},
			)
			for _, entry := range entries {
				if ctx.Err() != nil {
					break
				}
				if secret, ok := lookupLinuxSecret(ctx, kwallet, "--folder", entry.folder, "--read-password", entry.name, wallet); ok {
					if key, matched := trySecret(secret); matched {
						return key, nil
					}
				}
			}
		}
	}

	if !sawAnySecret {
		return "", errors.New("unable to read Signal v11 encryptedKey from Linux keyring (secret-tool/kwallet-query returned no secret or keyring is locked)")
	}
	return "", errors.New("unable to decrypt Signal v11 encryptedKey with Linux keyring secrets")
}

func resolveKWalletName(ctx context.Context, backend string) string {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGE_KWALLET")); override != "" {
		return override
	}
	var rcPaths []string
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); filepath.IsAbs(xdg) {
		rcPaths = append(rcPaths, filepath.Join(xdg, "kwalletrc"))
	}
	if home := signalDesktopHomeDir(); home != "" {
		rcPaths = append(rcPaths, filepath.Join(home, ".config", "kwalletrc"))
	}
	for _, rcPath := range rcPaths {
		raw, err := os.ReadFile(rcPath)
		if err != nil {
			continue
		}
		if wallet := parseKWalletDefaultName(string(raw)); wallet != "" {
			return wallet
		}
	}
	if wallet := queryKWalletDBusName(ctx, backend); wallet != "" {
		return wallet
	}
	return "kdewallet"
}

func queryKWalletDBusName(ctx context.Context, backend string) string {
	if ctx.Err() != nil {
		return ""
	}
	services := []struct {
		dest string
		path string
	}{
		{"org.kde.kwalletd6", "/modules/kwalletd6"},
		{"org.kde.kwalletd5", "/modules/kwalletd5"},
	}
	if strings.EqualFold(strings.TrimSpace(backend), "kwallet5") {
		services[0], services[1] = services[1], services[0]
	}
	for _, tool := range []string{"qdbus6", "qdbus", "gdbus"} {
		bin, err := signalDesktopLookPath(tool)
		if err != nil || bin == "" {
			continue
		}
		for _, svc := range services {
			if ctx.Err() != nil {
				return ""
			}
			var args []string
			if tool == "gdbus" {
				args = []string{"call", "--session", "--dest", svc.dest, "--object-path", svc.path, "--method", "org.kde.KWallet.networkWallet"}
			} else {
				args = []string{svc.dest, svc.path, "org.kde.KWallet.networkWallet"}
			}
			if out, ok := lookupLinuxSecret(ctx, bin, args...); ok {
				if wallet := parseDBusStringReply(out); wallet != "" {
					return wallet
				}
			}
		}
	}
	return ""
}

func parseDBusStringReply(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		s = strings.TrimSpace(s[1 : len(s)-1])
		s = strings.TrimSpace(strings.TrimSuffix(s, ","))
	}
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		s = s[1 : len(s)-1]
	}
	return strings.TrimSpace(s)
}

func parseKWalletDefaultName(contents string) string {
	inWalletSection := false
	for _, rawLine := range strings.Split(contents, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSpace(line[1 : len(line)-1])
			inWalletSection = strings.EqualFold(section, "Wallet")
			continue
		}
		if !inWalletSection {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(key), "Default Wallet") {
			if wallet := strings.TrimSpace(val); wallet != "" {
				return wallet
			}
		}
	}
	return ""
}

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

func looksLikeSignalHexKey(value string) bool {
	if len(value) < 32 || len(value)%2 != 0 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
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

func signalDesktopStoredReactions(reactionsJSON string, byServiceID, byE164 map[string]signalDesktopIdentity) (string, error) {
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
		actor := signalDesktopResolveIdentity(item.FromID, byServiceID, byE164).Address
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

func decodeSignalDesktopLocalAttachment(mediaID string) (string, bool) {
	mediaID = strings.TrimSpace(mediaID)
	if !strings.HasPrefix(mediaID, signalAttachmentPrefix) {
		return "", false
	}
	raw := strings.TrimSpace(strings.TrimPrefix(mediaID, signalAttachmentPrefix))
	if raw == "" {
		return "", false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return "", false
	}
	localPath := strings.TrimSpace(string(decoded))
	if localPath == "" {
		return "", false
	}
	return localPath, true
}

func signalStoredMediaExists(mediaID string) bool {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return false
	}
	if !strings.HasPrefix(mediaID, signalAttachmentPrefix) {
		return true
	}
	localPath, ok := decodeSignalDesktopLocalAttachment(mediaID)
	if !ok {
		return false
	}
	info, err := os.Stat(localPath)
	return err == nil && !info.IsDir()
}

func shouldWatchMissingSignalAttachment(existing *db.Message, missingAttachment string) bool {
	if missingAttachment == "" {
		return false
	}
	if existing == nil || !signalStoredMediaExists(existing.MediaID) {
		return true
	}
	storedPath, ok := decodeSignalDesktopLocalAttachment(existing.MediaID)
	if !ok {
		return false
	}
	return filepath.Clean(storedPath) != filepath.Clean(missingAttachment)
}

var (
	errSignalImportLockBusy = errors.New("signal import lock busy")
	errSignalLockNotOwned   = errors.New("signal lock path not owned by current user")
)

type signalImportFileLock struct {
	file *os.File
}

func (l *signalImportFileLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockErr := unlockSignalImportFile(l.file)
	closeErr := l.file.Close()
	l.file = nil
	return errors.Join(unlockErr, closeErr)
}

func signalImportLockPath(store *db.Store) string {
	if store == nil {
		return ""
	}
	dbFile := strings.TrimSpace(store.FilePath())
	if dbFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(dbFile), ".signal-desktop-import.lock")
}

func signalTempSnapshotLockPath(tmpRoot string) string {
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "openmessage", ".signal-desktop-snapshot.lock")
	}
	return signalTempSnapshotFallbackLockPath(tmpRoot)
}

func signalTempSnapshotFallbackLockPath(tmpRoot string) string {
	if tmpRoot == "" {
		return ""
	}
	if uid := os.Getuid(); uid >= 0 {
		return filepath.Join(tmpRoot, fmt.Sprintf(".openmessage-signal-snapshot-%d.lock", uid))
	}
	return filepath.Join(tmpRoot, ".openmessage-signal-snapshot.lock")
}

type signalLockOpenError struct {
	err error
}

func (e *signalLockOpenError) Error() string {
	return e.err.Error()
}

func (e *signalLockOpenError) Unwrap() error {
	return e.err
}

func acquireSignalImportFileLock(ctx context.Context, store *db.Store) (io.Closer, error) {
	return acquireSignalImportFileLockWithMode(ctx, store, false)
}

func acquireSignalImportFileLockWithMode(ctx context.Context, store *db.Store, tryOnce bool) (io.Closer, error) {
	return acquireSignalLockFileWithMode(ctx, signalImportLockPath(store), "Signal import", tryOnce)
}

func acquireSignalTempSnapshotLock(ctx context.Context, tmpRoot string) (io.Closer, error) {
	return acquireSignalTempSnapshotLockWithMode(ctx, tmpRoot, false)
}

func acquireSignalTempSnapshotLockWithMode(ctx context.Context, tmpRoot string, tryOnce bool) (io.Closer, error) {
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		lockDir := filepath.Join(cacheDir, "openmessage")
		if err := os.MkdirAll(lockDir, 0o700); err == nil {
			if info, statErr := os.Lstat(lockDir); statErr == nil && info.IsDir() && isOwnedLockFileFn(info) {
				lockPath := filepath.Join(lockDir, ".signal-desktop-snapshot.lock")
				closer, lockErr := acquireSignalLockFileWithMode(ctx, lockPath, "Signal temp snapshot", tryOnce)
				if lockErr == nil {
					return closer, nil
				}
				var openErr *signalLockOpenError
				if !errors.As(lockErr, &openErr) {
					return nil, lockErr
				}
				if errors.Is(lockErr, errSignalLockNotOwned) {
					signalSnapshotWarnf("warning: falling back from shared Signal temp snapshot lock %s: %v", lockPath, lockErr)
				}
			}
		}
	}
	fallbackPath := signalTempSnapshotFallbackLockPath(tmpRoot)
	closer, err := acquireSignalLockFileWithMode(ctx, fallbackPath, "Signal temp snapshot", tryOnce)
	if errors.Is(err, errSignalLockNotOwned) {
		signalSnapshotWarnf("warning: skipping shared Signal temp snapshot lock %s: %v", fallbackPath, err)
		return nil, nil
	}
	return closer, err
}

func acquireSignalLockFile(ctx context.Context, lockPath, label string) (io.Closer, error) {
	return acquireSignalLockFileWithMode(ctx, lockPath, label, false)
}

func acquireSignalLockFileWithMode(ctx context.Context, lockPath, label string, tryOnce bool) (io.Closer, error) {
	if lockPath == "" {
		return nil, nil
	}
	f, err := openSignalImportLockFileFn(lockPath)
	if err != nil {
		return nil, &signalLockOpenError{err: fmt.Errorf("open %s lock %s: %w", label, lockPath, err)}
	}
	if f == nil {
		return nil, nil
	}
	for {
		err := tryLockSignalImportFile(f)
		if err == nil {
			return &signalImportFileLock{file: f}, nil
		}
		if !errors.Is(err, errSignalImportLockBusy) {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s %s: %w", label, lockPath, err)
		}
		if tryOnce {
			_ = f.Close()
			return nil, ErrSignalImportLocked
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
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
