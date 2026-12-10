package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"
)

type Store struct {
	db               *sql.DB
	ftsEnabled       bool
	filePath         string
	maintDSN         string
	beforeVacuumHook func(context.Context, *sql.Conn) error
	afterVacuumHook  func(context.Context, *sql.Conn) error
	// afterReclaimBeginHook runs in ReclaimFreePages once its transaction has
	// begun. Tests cancel the pass's context here.
	afterReclaimBeginHook               func(context.Context) error
	onEnsureMessageIngestSeqBeforeBegin func()
	path                                string
	// logger reports what the store recovers from without returning an error,
	// such as a search index query that fails. The zero value logs nothing.
	logger zerolog.Logger

	// The message count the search router last read, and when (see
	// searchedMessageCount).
	messageCountMu     sync.Mutex
	messageCount       int
	messageCountReadAt time.Time
}

// SetLogger sets where the store reports errors it recovers from. Call it
// before the store is shared.
func (s *Store) SetLogger(logger zerolog.Logger) {
	s.logger = logger
}

type Conversation struct {
	ConversationID     string
	Name               string
	IsGroup            bool
	Participants       string // JSON array
	LastMessageTS      int64
	UnreadCount        int
	SourcePlatform     string `json:"source_platform,omitempty"`  // sms, gchat, imessage, whatsapp, signal, telegram
	DisplayProtocol    string `json:"display_protocol,omitempty"` // display-only SMS/RCS protocol detail
	LastMessagePreview string `json:"last_message_preview,omitempty"`
	UnifiedID          string `json:"unified_id,omitempty"`
	UnifiedName        string `json:"unified_name,omitempty"`
	IsFavorite         bool   `json:"is_favorite,omitempty"`
	NotificationMode   string `json:"notification_mode,omitempty"` // all, mentions, muted
	Tab                string `json:"tab,omitempty"`               // "" = Recent (inbox), "archive", or a custom tab id
}

type Message struct {
	MessageID       string
	ConversationID  string
	SenderName      string
	SenderNumber    string
	Body            string
	TimestampMS     int64
	Status          string
	IsFromMe        bool
	MentionsMe      bool   `json:"mentions_me,omitempty"`
	MediaID         string `json:",omitempty"`
	MimeType        string `json:",omitempty"`
	DecryptionKey   string `json:"-"`          // hex-encoded, never exposed in API
	Reactions       string `json:",omitempty"` // JSON array of {emoji, count}
	ReplyToID       string `json:",omitempty"`
	SourcePlatform  string `json:"source_platform,omitempty"` // sms, gchat, imessage, whatsapp, signal, telegram
	SourceID        string `json:"source_id,omitempty"`       // platform-specific original ID for dedup
	Transcript      string `json:"transcript,omitempty"`
	TranscribedAtMS int64  `json:"transcribed_at_ms,omitempty"`
	TranscriptModel string `json:"transcript_model,omitempty"`
	FromHistorySync bool   `json:"-"`
	Edited          bool   `json:"edited,omitempty"`

	// MediaUnavailable is why the attachment cannot be downloaded: a
	// download attempt found its platform client has no copy. Empty when it
	// can be. Set by v2 reads only; not a legacy-store column.
	MediaUnavailable string `json:"media_unavailable,omitempty"`

	// MediaVersion changes when the attachment points at different transport
	// media, such as a media ID that arrived after its message. A client
	// that showed a failed load can fetch again when it changes. Set by v2
	// reads only; not a legacy-store column.
	MediaVersion string `json:"media_version,omitempty"`

	// SentAtMS records the transport dispatch timestamp for scheduled v2 sends
	// when later than TimestampMS. Set by v2 reads only; not a legacy-store column.
	SentAtMS int64 `json:"sent_at_ms,omitempty"`
}

type Contact struct {
	ContactID string
	Name      string
	Number    string
}

type ContactAvatar struct {
	AvatarID        string
	SourcePlatform  string
	ParticipantID   string
	ContactID       string
	PhoneNumber     string
	DisplayName     string
	MimeType        string
	ImageData       []byte
	ImageHash       string
	UpdatedAtMS     int64
	LastCheckedAtMS int64
}

type ContactAvatarCandidate struct {
	SourcePlatform string
	ParticipantID  string
	ContactID      string
	PhoneNumber    string
	DisplayName    string
	Source         string
}

// UnifiedContact maps a person across messaging platforms.
type UnifiedContact struct {
	UnifiedID   string `json:"unified_id"`
	DisplayName string `json:"display_name"`
	Identifiers string `json:"identifiers"` // JSON: [{"platform":"sms","value":"+1234"},{"platform":"gchat","value":"user@gmail.com"}]
}

type Draft struct {
	DraftID        string
	ConversationID string
	Body           string
	CreatedAt      int64
}

const defaultBusyTimeoutMS = 5000

func New(dsn string) (*Store, error) {
	db, err := sql.Open("sqlite", withJournalSizeLimit(withImmediateWriteTransactions(dsn)))
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// modernc.org/sqlite requires single connection to avoid "malformed" errors
	db.SetMaxOpenConns(1)
	if err := createWithIncrementalAutoVacuum(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("set WAL mode: %w", err)
	}
	if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		db.Close()
		return nil, fmt.Errorf("enable foreign keys: %w", err)
	}
	// The daemon (serve) and one-shot CLI commands (read/status/send/import)
	// open the same DB concurrently. Without a busy timeout, a second writer
	// gets an immediate SQLITE_BUSY and the write is lost; wait-and-retry
	// instead so concurrent writes serialize rather than drop.
	if _, err := db.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d", defaultBusyTimeoutMS)); err != nil {
		db.Close()
		return nil, fmt.Errorf("set busy timeout: %w", err)
	}
	// NORMAL is the recommended durability level under WAL: safe across app
	// crashes (only an OS crash/power loss can lose the last transaction) and
	// markedly faster on the write-heavy live-sync path.
	if _, err := db.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("set synchronous mode: %w", err)
	}
	openedFile := mainDatabaseFile(db)
	openedPath := openedFile
	if openedPath == "" {
		openedPath = dsn
	}
	s := &Store{
		db:       db,
		path:     openedPath,
		filePath: openedFile,
		maintDSN: sqliteMaintenanceDSNFromPath(openedFile),
	}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// OpenMaintenance opens an existing legacy store for read-write maintenance
// (such as openmessage compact) without running migrations, deduplication, or
// schema changes. The path is URI-encoded with mode=rw so characters such as
// '?' or '#' in directory names are treated literally and a missing file is
// never created.
func OpenMaintenance(path string) (*Store, error) {
	dsn := sqliteMaintenanceDSN(path)
	database, err := sql.Open("sqlite", withJournalSizeLimit(withImmediateWriteTransactions(dsn)))
	if err != nil {
		return nil, fmt.Errorf("open db for maintenance: %w", err)
	}
	database.SetMaxOpenConns(1)
	if _, err := database.Exec("PRAGMA foreign_keys=ON"); err != nil {
		database.Close()
		return nil, fmt.Errorf("enable foreign keys: %w", err)
	}
	if _, err := database.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d", defaultBusyTimeoutMS)); err != nil {
		database.Close()
		return nil, fmt.Errorf("set busy timeout: %w", err)
	}
	if _, err := database.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		database.Close()
		return nil, fmt.Errorf("set synchronous mode: %w", err)
	}
	openedFile := mainDatabaseFile(database)
	if openedFile == "" {
		openedFile = path
	}
	return &Store{
		db:       database,
		path:     openedFile,
		filePath: openedFile,
		maintDSN: sqliteMaintenanceDSNFromPath(openedFile),
	}, nil
}

// FilePath returns the store's resolved filesystem path, or empty for
// in-memory/temporary stores.
func (s *Store) FilePath() string {
	if s == nil {
		return ""
	}
	return s.filePath
}

func mainDatabaseFile(database *sql.DB) string {
	rows, err := database.Query("PRAGMA database_list")
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			continue
		}
		if name == "main" {
			return file
		}
	}
	return ""
}

func sqliteMaintenanceDSN(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=rw"}).String()
}

func sqliteMaintenanceDSNFromPath(path string) string {
	if path == "" || path == ":memory:" {
		return ""
	}
	return sqliteMaintenanceDSN(path)
}

// withImmediateWriteTransactions makes modernc.org/sqlite start each writable
// database/sql transaction with BEGIN IMMEDIATE, so the transaction takes the
// write lock, waiting under busy_timeout, before its first statement. A
// deferred transaction that reads before it writes can't wait: when another
// process holds the write lock, or committed after the read, its first write
// fails at once with SQLITE_BUSY. Saving a message reads the stored body
// before it writes, and the daemon shares this file with CLI and MCP
// processes. An empty DSN, SQLite's private temporary database, stays empty:
// the driver reads options only after a file name, so "?_txlock=immediate"
// would name a file.
func withImmediateWriteTransactions(dsn string) string {
	if dsn == "" || hasQueryParam(dsn, "_txlock") {
		return dsn
	}
	return withDSNOption(dsn, "_txlock=immediate")
}

// JournalSizeLimitBytes caps the WAL file that a checkpoint leaves behind.
// After a checkpoint SQLite writes its WAL from the start again but never
// shrinks the file, so without a limit the file keeps the largest size it
// ever reached for as long as any process keeps the store open
// (messages.db-wal stood at 1 GB on 2026-11-03). Once a checkpoint has copied
// every frame back and no reader still needs them, the next write starts the
// WAL over, and with this limit set its commit truncates the file to the
// limit (or to that one transaction, if larger).
const JournalSizeLimitBytes = 64 << 20

// withJournalSizeLimit sets journal_size_limit through the DSN. The pragma
// holds per connection, and the driver applies DSN pragmas to every
// connection the pool opens, including one that replaces a dropped
// connection; a PRAGMA run once after sql.Open reaches only the first. An
// empty DSN stays empty, as in withImmediateWriteTransactions.
func withJournalSizeLimit(dsn string) string {
	if dsn == "" || hasJournalSizeLimitPragma(dsn) {
		return dsn
	}
	return withDSNOption(dsn, fmt.Sprintf("_pragma=journal_size_limit(%d)", JournalSizeLimitBytes))
}

func hasQueryParam(dsn, key string) bool {
	idx := strings.IndexByte(dsn, '?')
	if idx < 0 {
		return false
	}
	q, err := url.ParseQuery(dsn[idx+1:])
	if err != nil {
		return false
	}
	_, ok := q[key]
	return ok
}

func hasJournalSizeLimitPragma(dsn string) bool {
	idx := strings.IndexByte(dsn, '?')
	if idx < 0 {
		return false
	}
	q, err := url.ParseQuery(dsn[idx+1:])
	if err != nil {
		return false
	}
	for _, pragma := range q["_pragma"] {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(pragma)), "journal_size_limit") {
			return true
		}
	}
	return false
}

func withDSNOption(dsn, option string) string {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + option
}

// createWithIncrementalAutoVacuum gives a store that has no pages yet
// incremental auto-vacuum, so ReclaimFreePages can return the pages that
// deleted rows free without rewriting the file. SQLite fixes the mode when
// it writes the file's first page, and the switch to WAL writes it, so this
// must run first. An existing store keeps its mode until Compact rewrites it.
func createWithIncrementalAutoVacuum(db *sql.DB) error {
	var pages int64
	if err := db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		return fmt.Errorf("read page count: %w", err)
	}
	if pages > 0 {
		return nil
	}
	if _, err := db.Exec("PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
		return fmt.Errorf("set incremental auto-vacuum: %w", err)
	}
	return nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// Path returns the data source name the store was opened with: the database
// file path for every on-disk store the app opens.
func (s *Store) Path() string {
	return s.path
}

// SeedDemo populates the database with fake data for screenshots/demos.
func (s *Store) SeedDemo() error {
	inserts := `
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv3','Weekend Hiking Group',1,'[{"name":"Emily Park","number":"+13105550107"},{"name":"David Kim","number":"+14085550108"},{"name":"Alex Thompson","number":"+17185550110"}]',1738960200000,0,'sms');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv1','Sarah Chen',0,'[{"name":"Sarah Chen","number":"+14155550105"}]',1738958400000,0,'sms');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv2','Marcus Johnson',0,'[{"name":"Marcus Johnson","number":"+12125550106"}]',1738956600000,2,'sms');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv4','Emily Park',0,'[{"name":"Emily Park","number":"+13105550107"}]',1738951200000,0,'sms');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv5','Lisa Rodriguez',0,'[{"name":"Lisa Rodriguez","number":"+12025550109"}]',1738947600000,1,'sms');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv6','David Kim',0,'[{"name":"David Kim","number":"+14085550108"}]',1738944000000,0,'sms');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv7','Rachel Green',0,'[{"name":"Rachel Green","number":"+16505550111"}]',1738940400000,0,'sms');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv8','Alex Thompson',0,'[{"name":"Alex Thompson","number":"+17185550110"}]',1738936800000,0,'sms');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m3a','conv3','Emily Park','+13105550107','Anyone up for a hike this Saturday? Weather looks amazing',1738951200000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m3b','conv3','David Kim','+14085550108','I''m in! Lands End or Battery to Bluffs?',1738953000000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m3c','conv3','Alex Thompson','+17185550110','Lands End! The wildflowers should be gorgeous right now',1738955400000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m3d','conv3','Emily Park','+13105550107','Lands End it is! 9am at the trailhead?',1738957800000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m3e','conv3','David Kim','+14085550108','Perfect. I''ll bring coffee for everyone',1738960200000,'delivered',0,'','','','','','sms','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m1a','conv1','Sarah Chen','+14155550105','Hey! Are you free for dinner tonight?',1738951200000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m1b','conv1','Me','+15551234567','Yes! What did you have in mind?',1738952100000,'delivered',1,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m1c','conv1','Sarah Chen','+14155550105','There is a new Thai place on Valencia that just opened. Heard great things about their pad see ew',1738953000000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m1d','conv1','Me','+15551234567','That sounds perfect! What time works for you?',1738954800000,'delivered',1,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m1e','conv1','Sarah Chen','+14155550105','How about 7:30? I can make a reservation',1738956600000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m1f','conv1','Me','+15551234567','Perfect, see you there!',1738958400000,'delivered',1,'','','','','','sms','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m2a','conv2','Marcus Johnson','+12125550106','Quick update on the project - we hit our Q1 milestone early!',1738944000000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m2b','conv2','Me','+15551234567','That is awesome news! The team did a great job.',1738945800000,'delivered',1,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m2c','conv2','Marcus Johnson','+12125550106','Agreed. Want to hop on a call Monday to discuss next steps?',1738947600000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m2d','conv2','Marcus Johnson','+12125550106','Also, I sent over the slide deck to review when you get a chance',1738956600000,'delivered',0,'','','','','','sms','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m4a','conv4','Emily Park','+13105550107','Thanks for the book recommendation! I am already halfway through it',1738940400000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m4b','conv4','Me','+15551234567','Glad you are enjoying it! The second half gets even better',1738951200000,'delivered',1,'','','','','','sms','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m5a','conv5','Lisa Rodriguez','+12025550109','Are we still on for coffee tomorrow morning?',1738936800000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m5b','conv5','Me','+15551234567','Absolutely! Blue Bottle at 10?',1738938600000,'delivered',1,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m5c','conv5','Lisa Rodriguez','+12025550109','Sounds great! I have some exciting news to share',1738947600000,'delivered',0,'','','','','','sms','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m6a','conv6','Me','+15551234567','Hey, did you see the Warriors game last night?',1738933200000,'delivered',1,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m6b','conv6','David Kim','+14085550108','Incredible comeback! Curry was unreal in the 4th quarter',1738936800000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m6c','conv6','Me','+15551234567','We should catch the next home game together',1738944000000,'delivered',1,'','','','','','sms','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m7a','conv7','Rachel Green','+16505550111','Just landed! Flight was smooth. Thanks for the ride to the airport',1738929600000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m7b','conv7','Me','+15551234567','Anytime! Have an amazing trip',1738940400000,'delivered',1,'','','','','','sms','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m8a','conv8','Alex Thompson','+17185550110','Found that restaurant we were talking about - it is called Nopa',1738929600000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m8b','conv8','Me','+15551234567','Nice find! Let us go next week',1738936800000,'delivered',1,'','','','','','sms','');

INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('wa1','Jordan Rivera',0,'[{"name":"Jordan Rivera","number":"+14695550142"}]',1738959600000,0,'whatsapp');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('conv9','Jordan Rivera',0,'[{"name":"Jordan Rivera","number":"+14695550142"}]',1738959000000,0,'sms');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('wa2','Weekend Plans',1,'[{"name":"Mia Torres","number":"+12025550112"},{"name":"Noah Patel","number":"+13105550113"}]',1738957200000,0,'whatsapp');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('wa3','Mia Torres',0,'[{"name":"Mia Torres","number":"+12025550112"}]',1738950000000,0,'whatsapp');

-- Large WhatsApp group: exercises the group-members panel (member count,
-- "You" pinned first, alphabetical sort, number-only members last, filter
-- input above 8 members). Participant order is deliberately scrambled so the
-- UI sort is observable.
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('wa4','Dolores Park Picnic',1,'[{"name":"Noah Patel","number":"+13105550113"},{"name":"+14155550123","number":"+14155550123"},{"name":"Mia Torres","number":"+12025550112"},{"name":"Me","number":"+15551234567","is_me":true},{"name":"Sarah Chen","number":"+14155550105"},{"name":"Rachel Green","number":"+16505550111"},{"name":"David Kim","number":"+14085550108"},{"name":"+12065550188","number":"+12065550188"},{"name":"Emily Park","number":"+13105550107"},{"name":"Marcus Johnson","number":"+12125550106"},{"name":"Alex Thompson","number":"+17185550110"},{"name":"Lisa Rodriguez","number":"+12025550109"}]',1738930800000,0,'whatsapp');

-- Signal conversations. Signal contacts are keyed by ACI (account identifier)
-- UUID rather than phone number — participants.number holds the ACI. Some
-- contacts overlap with SMS/WhatsApp (Jordan Rivera) so the sidebar
-- demonstrates the people-first grouping across all three platforms.
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('signal:a1a98e48-1111-4000-a000-000000000001','Jordan Rivera',0,'[{"name":"Jordan Rivera","number":"a1a98e48-1111-4000-a000-000000000001"}]',1738958700000,0,'signal');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('signal:b2b98e48-2222-4000-a000-000000000002','Priya Shah',0,'[{"name":"Priya Shah","number":"b2b98e48-2222-4000-a000-000000000002"}]',1738946400000,1,'signal');
INSERT OR IGNORE INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform) VALUES('signal-group:c3c98e48-3333-4000-a000-000000000003','Climbing Crew',1,'[{"name":"Jordan Rivera","number":"a1a98e48-1111-4000-a000-000000000001"},{"name":"Priya Shah","number":"b2b98e48-2222-4000-a000-000000000002"},{"name":"Theo Nakamura","number":"d4d98e48-4444-4000-a000-000000000004"}]',1738935600000,0,'signal');

-- Jordan Rivera — Signal thread. Narrative: moved the sensitive part of the
-- conversation (early draft of a job offer letter) onto Signal. Back-and-forth
-- about timing and a redacted excerpt.
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig1a','signal:a1a98e48-1111-4000-a000-000000000001','Jordan Rivera','a1a98e48-1111-4000-a000-000000000001','hey, moving this to Signal — don''t want the offer draft floating in a backed-up thread',1738940400000,'delivered',0,'','','','','','signal','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig1b','signal:a1a98e48-1111-4000-a000-000000000001','Me','+15551234567','Good call. What''s the number looking like?',1738941000000,'delivered',1,'','','','','','signal','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig1c','signal:a1a98e48-1111-4000-a000-000000000001','Jordan Rivera','a1a98e48-1111-4000-a000-000000000001','base is 185, equity is a real number this time. signing happens before Friday if you''re good',1738941720000,'delivered',0,'','','','','','signal','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig1d','signal:a1a98e48-1111-4000-a000-000000000001','Me','+15551234567','ok, I''ll read it tonight and come back tomorrow morning',1738942200000,'delivered',1,'','','','','','signal','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig1e','signal:a1a98e48-1111-4000-a000-000000000001','Jordan Rivera','a1a98e48-1111-4000-a000-000000000001','perfect. and obviously: keep the number off any thread we don''t trust',1738955400000,'delivered',0,'','','','','','signal','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig1f','signal:a1a98e48-1111-4000-a000-000000000001','Me','+15551234567','100%. on here and nowhere else.',1738958700000,'delivered',1,'','','','','','signal','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig2a','signal:b2b98e48-2222-4000-a000-000000000002','Priya Shah','b2b98e48-2222-4000-a000-000000000002','hey can we talk about the draft on here?',1738944000000,'delivered',0,'','','','','','signal','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig2b','signal:b2b98e48-2222-4000-a000-000000000002','Priya Shah','b2b98e48-2222-4000-a000-000000000002','got a few notes that are probably sensitive',1738946400000,'delivered',0,'','','','','','signal','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig3a','signal-group:c3c98e48-3333-4000-a000-000000000003','Theo Nakamura','d4d98e48-4444-4000-a000-000000000004','anyone up for Mission Cliffs tomorrow?',1738932000000,'delivered',0,'','','','','','signal','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig3b','signal-group:c3c98e48-3333-4000-a000-000000000003','Priya Shah','b2b98e48-2222-4000-a000-000000000002','in! 6pm?',1738933200000,'delivered',0,'','','','','','signal','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('sig3c','signal-group:c3c98e48-3333-4000-a000-000000000003','Jordan Rivera','a1a98e48-1111-4000-a000-000000000001','I can do 6:30',1738935600000,'delivered',0,'','','','','','signal','');

-- Jordan Rivera — WhatsApp thread. Casual side of the relationship: photos
-- from a Lisbon trip, where they're eating tonight, asking about dessert.
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa1a','wa1','Jordan Rivera','+14695550142','just landed! Lisbon was unreal',1738867200000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa1b','wa1','Jordan Rivera','+14695550142','the Alfama photo is for you specifically',1738867500000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa1c','wa1','Me','+15551234567','that light 😍 welcome back. dinner this week?',1738871100000,'delivered',1,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa1d','wa1','Jordan Rivera','+14695550142','thursday works. you pick the place',1738876800000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa1e','wa1','Me','+15551234567','Nopa. 7:30. they have that short-rib thing you liked',1738884600000,'delivered',1,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa1f','wa1','Jordan Rivera','+14695550142','sold. sending you the menu in case WhatsApp is easier than their pdf',1738955400000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa1g','wa1','Jordan Rivera','+14695550142','also: want me to bring dessert or are we doing their olive oil cake situation?',1738959600000,'delivered',0,'','','','','','whatsapp','');

-- Jordan Rivera — SMS thread. Day-of logistics that hop to SMS because it
-- works when someone's on airplane wifi / data-only / just faster. Short,
-- transactional.
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m9a','conv9','Jordan Rivera','+14695550142','we still on for 7:30?',1738950000000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m9b','conv9','Me','+15551234567','yes. running 10 min late',1738951200000,'delivered',1,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m9c','conv9','Jordan Rivera','+14695550142','no rush, just got a table',1738952400000,'delivered',0,'','','','','','sms','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('m9d','conv9','Me','+15551234567','walking up now',1738959000000,'delivered',1,'','','','','','sms','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa2a','wa2','Mia Torres','+12025550112','Should we do brunch or dinner Saturday?',1738951200000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa2b','wa2','Noah Patel','+13105550113','Brunch! That new place on 14th has a great patio',1738953000000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa2c','wa2','Me','+15551234567','I am in for brunch. 11am?',1738957200000,'delivered',1,'','','','','','whatsapp','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa3a','wa3','Mia Torres','+12025550112','Hey, can you send me that article you mentioned?',1738944000000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa3b','wa3','Me','+15551234567','Just sent it! Let me know what you think',1738950000000,'delivered',1,'','','','','','whatsapp','');

INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa4a','wa4','Mia Torres','+12025550112','Picnic is on for Sunday, usual spot by the palm trees',1738926000000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa4b','wa4','+14155550123','+14155550123','I can bring a cooler and blankets',1738928400000,'delivered',0,'','','','','','whatsapp','');
INSERT OR IGNORE INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id) VALUES('wa4c','wa4','Me','+15551234567','I will grab tacos on my way over',1738930800000,'delivered',1,'','','','','','whatsapp','');

INSERT OR IGNORE INTO contacts VALUES('c1','Sarah Chen','+14155550105');
INSERT OR IGNORE INTO contacts VALUES('c2','Marcus Johnson','+12125550106');
INSERT OR IGNORE INTO contacts VALUES('c3','Emily Park','+13105550107');
INSERT OR IGNORE INTO contacts VALUES('c4','David Kim','+14085550108');
INSERT OR IGNORE INTO contacts VALUES('c5','Lisa Rodriguez','+12025550109');
INSERT OR IGNORE INTO contacts VALUES('c6','Alex Thompson','+17185550110');
INSERT OR IGNORE INTO contacts VALUES('c7','Rachel Green','+16505550111');
INSERT OR IGNORE INTO contacts VALUES('c8','Jordan Rivera','+14695550142');
INSERT OR IGNORE INTO contacts VALUES('c9','Mia Torres','+12025550112');
INSERT OR IGNORE INTO contacts VALUES('c10','Noah Patel','+13105550113');
INSERT OR IGNORE INTO contacts VALUES('c11','Priya Shah','b2b98e48-2222-4000-a000-000000000002');
INSERT OR IGNORE INTO contacts VALUES('c12','Theo Nakamura','d4d98e48-4444-4000-a000-000000000004');

-- Unified identity for Jordan Rivera: SMS phone + WhatsApp phone (same number)
-- + Signal ACI. This is what enables the people-first sidebar to collapse
-- all three conversations into a single row with route tabs in the thread,
-- which is the feature we're showing off in launch screenshots/GIFs.
INSERT OR IGNORE INTO unified_contacts (unified_id, display_name, identifiers) VALUES(
  'u-jordan',
  'Jordan Rivera',
  '[{"platform":"sms","value":"+14695550142"},{"platform":"whatsapp","value":"+14695550142"},{"platform":"signal","value":"a1a98e48-1111-4000-a000-000000000001"}]'
);

INSERT OR IGNORE INTO drafts VALUES('draft1','conv3','Count me in for Saturday! Lands End trail looks clear — 62°F and sunny. Want me to bring snacks?',1738961000000);
	`
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(inserts); err != nil {
		return err
	}
	// The inserts bypass the save path, so the search index learns of them
	// here. Demo stores are small; a rebuild is exact whatever they held.
	if s.ftsEnabled {
		if err := rebuildSearchIndexTx(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) migrate() error {
	var hadAliasesTable bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'outgoing_tmp_aliases')`).Scan(&hadAliasesTable); err != nil {
		return fmt.Errorf("check outgoing_tmp_aliases table: %w", err)
	}
	hadMessagesTable, err := s.hasTable("messages")
	if err != nil {
		return err
	}
	hadIngestSeqCol := false
	if hadMessagesTable {
		hadIngestSeqCol, err = s.hasColumn("messages", "ingest_seq")
		if err != nil {
			return err
		}
	}
	schema := `
	CREATE TABLE IF NOT EXISTS conversations (
		conversation_id TEXT PRIMARY KEY,
		name TEXT NOT NULL DEFAULT '',
		is_group INTEGER NOT NULL DEFAULT 0,
		participants TEXT NOT NULL DEFAULT '[]',
		last_message_ts INTEGER NOT NULL DEFAULT 0,
		unread_count INTEGER NOT NULL DEFAULT 0,
		notification_mode TEXT NOT NULL DEFAULT 'all',
		tab TEXT NOT NULL DEFAULT ''
	);

	CREATE TABLE IF NOT EXISTS tabs (
		tab_id TEXT PRIMARY KEY,
		name TEXT NOT NULL DEFAULT '',
		position INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS messages (
		message_id TEXT PRIMARY KEY,
		conversation_id TEXT NOT NULL DEFAULT '',
		sender_name TEXT NOT NULL DEFAULT '',
		sender_number TEXT NOT NULL DEFAULT '',
		body TEXT NOT NULL DEFAULT '',
		timestamp_ms INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT '',
		is_from_me INTEGER NOT NULL DEFAULT 0,
		mentions_me INTEGER NOT NULL DEFAULT 0,
		media_id TEXT NOT NULL DEFAULT '',
		mime_type TEXT NOT NULL DEFAULT '',
		decryption_key TEXT NOT NULL DEFAULT '',
		reactions TEXT NOT NULL DEFAULT '',
		reply_to_id TEXT NOT NULL DEFAULT '',
		edited INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS db_sequences (
		name TEXT PRIMARY KEY,
		next_value INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS message_ingest_seq (
		message_id TEXT PRIMARY KEY,
		ingest_seq INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_message_ingest_seq_seq ON message_ingest_seq(ingest_seq);

	CREATE INDEX IF NOT EXISTS idx_messages_conv_ts ON messages(conversation_id, timestamp_ms);
	CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(timestamp_ms DESC);
	-- Person/phone lookups (get_person_messages, --phone, metadata search JOIN)
	-- filter on sender_number; without this they full-scan the messages table.
	CREATE INDEX IF NOT EXISTS idx_messages_sender ON messages(sender_number);

	CREATE TABLE IF NOT EXISTS contacts (
		contact_id TEXT PRIMARY KEY,
		name TEXT NOT NULL DEFAULT '',
		number TEXT NOT NULL DEFAULT ''
	);

	CREATE TABLE IF NOT EXISTS contact_avatars (
		avatar_id TEXT PRIMARY KEY,
		source_platform TEXT NOT NULL,
		participant_id TEXT NOT NULL DEFAULT '',
		contact_id TEXT NOT NULL DEFAULT '',
		phone_number TEXT NOT NULL DEFAULT '',
		display_name TEXT NOT NULL DEFAULT '',
		mime_type TEXT NOT NULL DEFAULT 'image/jpeg',
		image_data BLOB,
		image_hash TEXT NOT NULL DEFAULT '',
		updated_at_ms INTEGER NOT NULL DEFAULT 0,
		last_checked_at_ms INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS drafts (
		draft_id TEXT PRIMARY KEY,
		conversation_id TEXT NOT NULL,
		body TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS outgoing_send_keys (
		idempotency_key TEXT PRIMARY KEY,
		conversation_id TEXT NOT NULL DEFAULT '',
		message_id TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS outgoing_tmp_aliases (
		wire_tmp_id TEXT PRIMARY KEY,
		local_message_id TEXT NOT NULL,
		echoed_message_id TEXT NOT NULL DEFAULT '',
		expected_remote_id TEXT NOT NULL DEFAULT '',
		conversation_id TEXT NOT NULL DEFAULT '',
		match_kind TEXT NOT NULL DEFAULT '',
		provisional_msg_json TEXT NOT NULL DEFAULT '',
		after_seq INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0,
		matched_at INTEGER NOT NULL DEFAULT 0
	);
	`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	// Migrate existing DBs: add columns if missing (ignore errors if they already exist)
	for _, col := range []string{
		"ALTER TABLE messages ADD COLUMN mentions_me INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE messages ADD COLUMN media_id TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE messages ADD COLUMN mime_type TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE messages ADD COLUMN decryption_key TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE messages ADD COLUMN reactions TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE messages ADD COLUMN reply_to_id TEXT NOT NULL DEFAULT ''",
		// Multi-source support
		"ALTER TABLE messages ADD COLUMN source_platform TEXT NOT NULL DEFAULT 'sms'",
		"ALTER TABLE messages ADD COLUMN source_id TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE messages ADD COLUMN transcript TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE messages ADD COLUMN transcribed_at INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE messages ADD COLUMN transcript_model TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE messages ADD COLUMN from_history_sync INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE messages ADD COLUMN ingest_seq INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE messages ADD COLUMN edited INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE conversations ADD COLUMN source_platform TEXT NOT NULL DEFAULT 'sms'",
		"ALTER TABLE conversations ADD COLUMN display_protocol TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE conversations ADD COLUMN notification_mode TEXT NOT NULL DEFAULT 'all'",
		"ALTER TABLE conversations ADD COLUMN is_favorite INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE conversations ADD COLUMN tab TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE conversations ADD COLUMN subject_state TEXT NOT NULL DEFAULT ''",
	} {
		s.db.Exec(col) // ignore "duplicate column" errors
	}
	if hadAliasesTable {
		for _, col := range []string{
			"ALTER TABLE outgoing_tmp_aliases ADD COLUMN expected_remote_id TEXT NOT NULL DEFAULT ''",
			"ALTER TABLE outgoing_tmp_aliases ADD COLUMN conversation_id TEXT NOT NULL DEFAULT ''",
			"ALTER TABLE outgoing_tmp_aliases ADD COLUMN match_kind TEXT NOT NULL DEFAULT ''",
			"ALTER TABLE outgoing_tmp_aliases ADD COLUMN provisional_msg_json TEXT NOT NULL DEFAULT ''",
			"ALTER TABLE outgoing_tmp_aliases ADD COLUMN after_seq INTEGER NOT NULL DEFAULT 0",
			"ALTER TABLE outgoing_tmp_aliases ADD COLUMN matched_at INTEGER NOT NULL DEFAULT 0",
		} {
			s.db.Exec(col) // ignore "duplicate column" errors
		}
	}
	if _, err := s.db.Exec(`UPDATE messages SET source_platform = 'sms' WHERE IFNULL(source_platform, '') = ''`); err != nil {
		return fmt.Errorf("normalize blank message source platform: %w", err)
	}
	if _, err := s.db.Exec(`UPDATE conversations SET source_platform = 'sms' WHERE IFNULL(source_platform, '') = ''`); err != nil {
		return fmt.Errorf("normalize blank conversation source platform: %w", err)
	}

	// Unified contacts table
	s.db.Exec(`CREATE TABLE IF NOT EXISTS unified_contacts (
		unified_id TEXT PRIMARY KEY,
		display_name TEXT NOT NULL DEFAULT '',
		identifiers TEXT NOT NULL DEFAULT '[]'
	)`)

	// Index for dedup on import
	s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_source ON messages(source_platform, source_id) WHERE source_id != ''`)
	// Orders Signal rows by the identity dedupeSignalMessages groups them by,
	// so its check on every open scans this index instead of sorting every
	// Signal message.
	s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_signal_identity ON messages(conversation_id, sender_number, timestamp_ms) WHERE source_platform = 'signal' AND timestamp_ms > 0`)
	s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_outgoing_send_keys_updated ON outgoing_send_keys(updated_at)`)
	if hadAliasesTable {
		var echoedIdxSQL string
		if err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_outgoing_tmp_aliases_echoed'`).Scan(&echoedIdxSQL); err == nil {
			if !strings.Contains(strings.ToUpper(echoedIdxSQL), "UNIQUE") {
				if _, err := s.db.Exec(`
					DELETE FROM outgoing_tmp_aliases
					WHERE echoed_message_id != ''
					  AND wire_tmp_id NOT IN (
						SELECT (
							SELECT b.wire_tmp_id
							FROM outgoing_tmp_aliases b
							WHERE b.echoed_message_id = a.echoed_message_id
							ORDER BY CASE WHEN b.match_kind = 'exact' THEN 0 ELSE 1 END,
							         b.matched_at DESC, b.created_at DESC, b.rowid DESC
							LIMIT 1
						)
						FROM outgoing_tmp_aliases a
						WHERE a.echoed_message_id != ''
						GROUP BY a.echoed_message_id
					)
				`); err != nil {
					return err
				}
				if _, err := s.db.Exec(`DROP INDEX IF EXISTS idx_outgoing_tmp_aliases_echoed`); err != nil {
					return err
				}
			}
		}
	}
	if _, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_outgoing_tmp_aliases_local ON outgoing_tmp_aliases(local_message_id);
		CREATE INDEX IF NOT EXISTS idx_outgoing_tmp_aliases_created ON outgoing_tmp_aliases(created_at);
		CREATE INDEX IF NOT EXISTS idx_outgoing_tmp_aliases_expected ON outgoing_tmp_aliases(expected_remote_id) WHERE expected_remote_id != '';
		CREATE UNIQUE INDEX IF NOT EXISTS idx_outgoing_tmp_aliases_echoed ON outgoing_tmp_aliases(echoed_message_id) WHERE echoed_message_id != '';
	`); err != nil {
		return err
	}

	// Index for platform-filtered conversation queries
	s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_conversations_platform ON conversations(source_platform)`)

	// Index for the contacts.number = messages.sender_number JOIN in metadata search
	s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_contacts_number ON contacts(number)`)

	if _, err := s.db.Exec(`
		DROP INDEX IF EXISTS idx_contact_avatars_source_participant;
		DROP INDEX IF EXISTS idx_contact_avatars_source_contact;
		DROP INDEX IF EXISTS idx_contact_avatars_source_phone_only;
		CREATE INDEX IF NOT EXISTS idx_contact_avatars_source_participant
			ON contact_avatars(source_platform, participant_id)
			WHERE participant_id != '';
		CREATE INDEX IF NOT EXISTS idx_contact_avatars_source_contact
			ON contact_avatars(source_platform, contact_id)
			WHERE contact_id != '';
		CREATE UNIQUE INDEX IF NOT EXISTS idx_contact_avatars_source_phone_only
			ON contact_avatars(source_platform, phone_number)
			WHERE participant_id = '' AND contact_id = '' AND phone_number != '';
		CREATE INDEX IF NOT EXISTS idx_contact_avatars_source_phone
			ON contact_avatars(source_platform, phone_number);
	`); err != nil {
		return err
	}

	// Scheduled ("send later") messages.
	s.db.Exec(`CREATE TABLE IF NOT EXISTS scheduled_messages (
		id TEXT PRIMARY KEY,
		conversation_id TEXT NOT NULL DEFAULT '',
		body TEXT NOT NULL DEFAULT '',
		reply_to_id TEXT NOT NULL DEFAULT '',
		send_at INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'pending',
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0,
		sent_message_id TEXT NOT NULL DEFAULT '',
		media_data BLOB,
		media_filename TEXT NOT NULL DEFAULT '',
		media_mime TEXT NOT NULL DEFAULT ''
	)`)
	s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_scheduled_due ON scheduled_messages(status, send_at)`)
	// Add media columns to scheduled_messages on already-created DBs.
	s.db.Exec(`ALTER TABLE scheduled_messages ADD COLUMN media_data BLOB`)
	s.db.Exec(`ALTER TABLE scheduled_messages ADD COLUMN media_filename TEXT NOT NULL DEFAULT ''`)
	s.db.Exec(`ALTER TABLE scheduled_messages ADD COLUMN media_mime TEXT NOT NULL DEFAULT ''`)
	// Per-person CRM metadata (tags, reach-out cadence, cached relationship
	// summary), keyed by a normalized person key. See contact_meta.go.
	s.db.Exec(`CREATE TABLE IF NOT EXISTS contact_meta (
		person_key TEXT PRIMARY KEY,
		display_name TEXT NOT NULL DEFAULT '',
		tags TEXT NOT NULL DEFAULT '[]',
		reach_out_days INTEGER NOT NULL DEFAULT 0,
		summary TEXT NOT NULL DEFAULT '',
		summary_at INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL DEFAULT 0
	)`)
	s.db.Exec(`CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL DEFAULT 0
	)`)
	s.db.Exec(`CREATE TABLE IF NOT EXISTS read_receipt_cursors (
		conversation_id TEXT PRIMARY KEY,
		last_message_ts INTEGER NOT NULL DEFAULT 0,
		last_message_id TEXT NOT NULL DEFAULT '',
		last_message_rowid INTEGER NOT NULL DEFAULT 0,
		backdated_floor_rowid INTEGER NOT NULL DEFAULT 0,
		acked_ids_at_ts TEXT NOT NULL DEFAULT '',
		pending_since_ts INTEGER NOT NULL DEFAULT 0,
		pending_since_rowid INTEGER NOT NULL DEFAULT 0,
		pending_max_rowid INTEGER NOT NULL DEFAULT 0,
		suppressed_rowid INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL DEFAULT 0
	)`)
	s.db.Exec(`ALTER TABLE read_receipt_cursors ADD COLUMN last_message_rowid INTEGER NOT NULL DEFAULT 0`)
	s.db.Exec(`ALTER TABLE read_receipt_cursors ADD COLUMN backdated_floor_rowid INTEGER NOT NULL DEFAULT 0`)
	s.db.Exec(`ALTER TABLE read_receipt_cursors ADD COLUMN acked_ids_at_ts TEXT NOT NULL DEFAULT ''`)
	s.db.Exec(`ALTER TABLE read_receipt_cursors ADD COLUMN pending_since_ts INTEGER NOT NULL DEFAULT 0`)
	s.db.Exec(`ALTER TABLE read_receipt_cursors ADD COLUMN pending_since_rowid INTEGER NOT NULL DEFAULT 0`)
	s.db.Exec(`ALTER TABLE read_receipt_cursors ADD COLUMN pending_max_rowid INTEGER NOT NULL DEFAULT 0`)
	s.db.Exec(`ALTER TABLE read_receipt_cursors ADD COLUMN suppressed_rowid INTEGER NOT NULL DEFAULT 0`)

	if err := s.ensureMessageIngestSeq(hadMessagesTable, hadIngestSeqCol); err != nil {
		return err
	}

	seededVal, seededOK, err := s.GetSetting(settingLegacyWhatsAppReadReceiptSuppressionSeeded)
	if err != nil {
		return err
	}
	if !seededOK || seededVal != "1" {
		if !hadMessagesTable {
			if err := markLegacyWhatsAppReadReceiptSuppressionSeeded(s.db); err != nil {
				return err
			}
		} else if err := s.seedLegacyWhatsAppReadReceiptSuppression(); err != nil {
			return err
		}
	}

	if err := s.enableFTS(); err != nil {
		return err
	}

	// After enableFTS, so the cleanup deletes the search index entries of the
	// rows it removes. A failed cleanup rolls back whole; it never blocks
	// opening the store.
	s.dedupeSignalMessages()

	return nil
}

func (s *Store) hasTable(table string) (bool, error) {
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`, table).Scan(&exists)
	return exists, err
}

func (s *Store) hasColumn(table, column string) (bool, error) {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) enableFTS() error {
	if err := s.rebuildFTS(); err != nil {
		if !isRecoverableFTSError(err) {
			return nil
		}
		if recoverErr := s.recoverFTS(); recoverErr != nil {
			return fmt.Errorf("recover messages search index: %w", recoverErr)
		}
	}
	return nil
}

const (
	searchIndexVersion = 3
	searchIndexTable   = "messages_fts_v2"
)

// messages_fts_v2 is an external-content FTS5 trigram index backed directly by
// messages(rowid). It creates no _content shadow table (storing zero duplicate
// plaintext bodies) and supports O(1) rowid-keyed incremental updates/deletes.
const searchIndexDDL = `CREATE VIRTUAL TABLE IF NOT EXISTS ` + searchIndexTable + ` USING fts5(
	message_id UNINDEXED,
	body,
	content='messages',
	content_rowid='rowid',
	tokenize='trigram'
)`

const searchIndexStateDDL = `CREATE TABLE IF NOT EXISTS search_index_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	version INTEGER NOT NULL DEFAULT 0,
	dirty INTEGER NOT NULL DEFAULT 0
)`

var searchIndexDirtyTriggers = []string{
	`CREATE TRIGGER IF NOT EXISTS trg_messages_search_index_insert
	AFTER INSERT ON messages
	BEGIN
		UPDATE search_index_state SET dirty = 1 WHERE id = 1 AND dirty = 0;
	END`,
	`CREATE TRIGGER IF NOT EXISTS trg_messages_search_index_update
	AFTER UPDATE OF message_id, body, status ON messages
	BEGIN
		UPDATE search_index_state SET dirty = 1 WHERE id = 1 AND dirty = 0;
	END`,
	`CREATE TRIGGER IF NOT EXISTS trg_messages_search_index_delete_v3
	AFTER DELETE ON messages
	BEGIN
		UPDATE search_index_state SET dirty = 1 WHERE id = 1 AND dirty = 0;
	END`,
}

// rebuildFTS ensures the external-content FTS table, its sync-state metadata,
// and its dirty triggers exist and are synchronized with messages. On a healthy
// store it executes only a single read-only metadata+shadow+count check (zero
// autocommit DDL and zero write locks). When out of sync or missing tables,
// creation, repopulation, and clean-marking happen atomically inside one write
// transaction.
func (s *Store) rebuildFTS() error {
	if inSync, err := searchIndexInSync(s.db); err == nil && inSync {
		s.ftsEnabled = true
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("rebuild messages search index: %w", err)
	}
	defer tx.Rollback()
	// Check BEFORE creating missing triggers/state: if a trigger was dropped
	// while a legacy writer edited messages, recreating it first would certify
	// stale postings as clean.
	if inSync, err := searchIndexInSync(tx); err == nil && inSync {
		s.ftsEnabled = true
		return tx.Commit()
	}
	if _, err := tx.Exec(searchIndexStateDDL); err != nil {
		return fmt.Errorf("create messages search index state: %w", err)
	}
	for _, stmt := range searchIndexDirtyTriggers {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("create messages search index trigger: %w", err)
		}
	}
	if err := rebuildSearchIndexTx(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.ftsEnabled = true
	return nil
}

// searchIndexInSync reports whether the search index was built at
// searchIndexVersion, has not been dirtied by an unsynced writer, has all
// required FTS5 shadow tables, triggers, and valid FTS5 format version (4),
// and indexes as many documents as messages holds rows. Everything is read in
// one statement so all checks come from one snapshot.
func searchIndexInSync(q interface {
	QueryRow(string, ...any) *sql.Row
}) (bool, error) {
	var inSync bool
	if err := q.QueryRow(`
		SELECT
			COALESCE((SELECT version = ? AND dirty = 0 FROM search_index_state WHERE id = 1), 0)
			AND (SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN (
				'`+searchIndexTable+`',
				'`+searchIndexTable+`_data',
				'`+searchIndexTable+`_idx',
				'`+searchIndexTable+`_docsize',
				'`+searchIndexTable+`_config'
			)) = 5
			AND (SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (
				'trg_messages_search_index_insert',
				'trg_messages_search_index_update',
				'trg_messages_search_index_delete_v3'
			)) = 3
			AND EXISTS (SELECT 1 FROM `+searchIndexTable+`_config WHERE k = 'version' AND v = 4)
			AND (SELECT count(*) FROM `+searchIndexTable+`_docsize) = (SELECT count(*) FROM messages)
			AND (SELECT count(*) FROM (SELECT 1 FROM `+searchIndexTable+` WHERE `+searchIndexTable+` MATCH '"___"' LIMIT 1)) >= 0
	`, searchIndexVersion).Scan(&inSync); err != nil {
		return false, fmt.Errorf("count messages search index: %w", err)
	}
	return inSync, nil
}

// searchIndexClean reports whether search_index_state marks the search index as
// built at searchIndexVersion and not dirtied by an unsynced writer.
func searchIndexClean(q interface {
	QueryRow(string, ...any) *sql.Row
}) (bool, error) {
	var clean bool
	if err := q.QueryRow(
		`SELECT COALESCE((SELECT version = ? AND dirty = 0 FROM search_index_state WHERE id = 1), 0)`,
		searchIndexVersion,
	).Scan(&clean); err != nil {
		return false, fmt.Errorf("check messages search index state: %w", err)
	}
	return clean, nil
}

func markSearchIndexCleanTx(tx *sql.Tx) error {
	_, err := tx.Exec(`UPDATE search_index_state SET dirty = 0 WHERE id = 1 AND version = ?`, searchIndexVersion)
	return err
}

func sqliteTableExistsTx(tx *sql.Tx, name string) bool {
	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&exists); err != nil {
		return false
	}
	return exists == 1
}

// legacyFTSExistsTx reports whether the legacy v0.2.9 messages_fts virtual
// table is present in sqlite_master. We never drop it (a running v0.2.9 daemon
// still writes to it inside message transactions), and we scrub edits/deletes
// from it on a best-effort basis so revoked/deleted plaintext does not linger
// in messages_fts_content while damaged legacy artifacts can never block open.
func legacyFTSExistsTx(tx *sql.Tx) bool {
	return sqliteTableExistsTx(tx, "messages_fts")
}

// scrubLegacyFTSByWhereTx removes rows matching `messages WHERE <where>` from
// the legacy messages_fts table (including rows with NULL message_id), falling
// back directly to messages_fts_content when the virtual table cannot be opened
// (for example when messages_fts_config is missing).
func scrubLegacyFTSByWhereTx(tx *sql.Tx, where string, args ...any) {
	doubleArgs := append(append([]any{}, args...), args...)
	if legacyFTSExistsTx(tx) {
		if _, err := tx.Exec(`
			DELETE FROM messages_fts
			WHERE message_id IN (SELECT message_id FROM messages WHERE `+where+`)
				OR (message_id IS NULL AND EXISTS (SELECT 1 FROM messages WHERE message_id IS NULL AND (`+where+`)))
		`, doubleArgs...); err == nil {
			return
		}
	}
	if sqliteTableExistsTx(tx, "messages_fts_content") {
		_, _ = tx.Exec(`
			DELETE FROM messages_fts_content
			WHERE c0 IN (SELECT message_id FROM messages WHERE `+where+`)
				OR (c0 IS NULL AND EXISTS (SELECT 1 FROM messages WHERE message_id IS NULL AND (`+where+`)))
		`, doubleArgs...)
	}
}

// scrubLegacyFTSMessageTx removes a single message_id from legacy messages_fts,
// falling back to messages_fts_content if the legacy virtual table is damaged.
func scrubLegacyFTSMessageTx(tx *sql.Tx, messageID string) bool {
	if legacyFTSExistsTx(tx) {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, messageID); err == nil {
			return true
		}
	}
	if sqliteTableExistsTx(tx, "messages_fts_content") {
		_, _ = tx.Exec(`DELETE FROM messages_fts_content WHERE c0 = ?`, messageID)
	}
	return false
}

// scrubLegacyFTSOrphansTx removes orphaned/revoked rows from legacy
// messages_fts (or messages_fts_content if the virtual table is damaged),
// using a correlated NOT EXISTS so NULL message IDs never disable cleanup.
func scrubLegacyFTSOrphansTx(tx *sql.Tx) {
	if legacyFTSExistsTx(tx) {
		if _, err := tx.Exec(`
			DELETE FROM messages_fts
			WHERE message_id IS NULL
				OR NOT EXISTS (SELECT 1 FROM messages m WHERE m.message_id = messages_fts.message_id)
		`); err == nil {
			return
		}
	}
	if sqliteTableExistsTx(tx, "messages_fts_content") {
		_, _ = tx.Exec(`
			DELETE FROM messages_fts_content
			WHERE c0 IS NULL
				OR NOT EXISTS (SELECT 1 FROM messages m WHERE m.message_id = messages_fts_content.c0)
		`)
	}
}

// dropCorruptSearchIndexTx removes searchIndexTable and its shadow tables even
// when a missing _config shadow table would otherwise make SQLite reject
// `DROP TABLE` with "vtable constructor failed".
func dropCorruptSearchIndexTx(tx *sql.Tx) error {
	if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + searchIndexTable); err != nil {
		if !isRecoverableFTSError(err) {
			return err
		}
		// Recreate minimal FTS5 config metadata so SQLite's vtable destructor
		// can drop the virtual table cleanly inside the same transaction.
		for _, repairStmt := range []string{
			`CREATE TABLE IF NOT EXISTS ` + searchIndexTable + `_config(k PRIMARY KEY, v) WITHOUT ROWID`,
			`INSERT OR REPLACE INTO ` + searchIndexTable + `_config(k, v) VALUES('version', 4)`,
			`DROP TABLE IF EXISTS ` + searchIndexTable,
		} {
			if _, repairErr := tx.Exec(repairStmt); repairErr != nil {
				return repairErr
			}
		}
	}
	for _, suffix := range []string{"_data", "_idx", "_content", "_docsize", "_config"} {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + searchIndexTable + suffix); err != nil {
			return err
		}
	}
	return nil
}

// rebuildSearchIndexTx repopulates the external-content search index from
// messages inside tx, so no reader, and no later open after a crash, sees it
// empty or half built.
func rebuildSearchIndexTx(tx *sql.Tx) error {
	if err := dropCorruptSearchIndexTx(tx); err != nil {
		return fmt.Errorf("rebuild messages search index: %w", err)
	}
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS trg_messages_search_index_delete`,
		`DROP TRIGGER IF EXISTS trg_messages_search_index_delete_v2`,
		searchIndexDDL,
		`INSERT INTO ` + searchIndexTable + `(` + searchIndexTable + `) VALUES('rebuild')`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("rebuild messages search index: %w", err)
		}
	}
	// Best-effort scrub of any orphaned/revoked rows in the legacy v0.2.9
	// messages_fts table (or messages_fts_content if damaged) without dropping
	// messages_fts so concurrent v0.2.9 writers keep working.
	scrubLegacyFTSOrphansTx(tx)
	if _, err := tx.Exec(`
		INSERT INTO search_index_state (id, version, dirty) VALUES (1, ?, 0)
		ON CONFLICT(id) DO UPDATE SET version = excluded.version, dirty = 0
	`, searchIndexVersion); err != nil {
		return fmt.Errorf("record messages search index state: %w", err)
	}
	return nil
}

// recoverFTS serializes marker invalidation, corrupt artifact removal, and
// full repopulation inside a single write transaction so no concurrent opener
// or reader can ever observe an empty replacement table paired with a clean
// marker.
func (s *Store) recoverFTS() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Check BEFORE creating missing triggers/state so a missing trigger always
	// forces a full rebuild.
	if inSync, syncErr := searchIndexInSync(tx); syncErr == nil && inSync {
		s.ftsEnabled = true
		return tx.Commit()
	}
	if _, err := tx.Exec(searchIndexStateDDL); err != nil {
		return fmt.Errorf("create messages search index state: %w", err)
	}
	for _, stmt := range searchIndexDirtyTriggers {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("create messages search index trigger: %w", err)
		}
	}
	if _, err := tx.Exec(`UPDATE search_index_state SET version = 0, dirty = 1 WHERE id = 1`); err != nil {
		return err
	}
	if err := rebuildSearchIndexTx(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.ftsEnabled = true
	return nil
}

func isRecoverableFTSError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "messages_fts") ||
		strings.Contains(msg, "fts5:") ||
		strings.Contains(msg, "vtable constructor failed") ||
		strings.Contains(msg, "invalid fts5 file format") ||
		strings.Contains(msg, "database disk image is malformed")
}

// raiseIngestSeqAboveCursors raises next_seq above stored cursor floors when an
// offline VACUUM/compaction shrank MAX(rowid) below already-recorded cursors.
func raiseIngestSeqAboveCursors(execer interface {
	QueryRow(string, ...any) *sql.Row
	Exec(string, ...any) (sql.Result, error)
}) error {
	var maxRowIDScaled, maxCursorFloor, curNextSeq int64
	if err := execer.QueryRow(`
		SELECT
			COALESCE((SELECT MAX(rowid) << 10 FROM messages), 0),
			MAX(
				COALESCE((SELECT MAX(last_message_rowid) FROM read_receipt_cursors), 0),
				COALESCE((SELECT MAX(backdated_floor_rowid) FROM read_receipt_cursors), 0),
				COALESCE((SELECT MAX(suppressed_rowid) FROM read_receipt_cursors), 0),
				COALESCE((SELECT MAX(pending_since_rowid) FROM read_receipt_cursors), 0),
				COALESCE((SELECT MAX(pending_max_rowid) FROM read_receipt_cursors), 0)
			),
			COALESCE((SELECT next_seq FROM read_receipt_ingest_state WHERE id = 1), 0)
	`).Scan(&maxRowIDScaled, &maxCursorFloor, &curNextSeq); err == nil &&
		maxCursorFloor > maxRowIDScaled && maxCursorFloor > curNextSeq {
		_, err = execer.Exec(
			`UPDATE read_receipt_ingest_state SET next_seq = MAX(next_seq, ?) WHERE id = 1`,
			maxCursorFloor,
		)
		return err
	}
	return nil
}

func (s *Store) ensureMessageIngestSeq(hadMessagesTable, hadIngestSeqCol bool) error {
	var hasDeleteTrigger bool
	if err := s.db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'trigger' AND name = 'messages_record_delete_seq_v2')`,
	).Scan(&hasDeleteTrigger); err != nil {
		return err
	}
	if hasDeleteTrigger {
		return raiseIngestSeqAboveCursors(s.db)
	}
	if s.onEnsureMessageIngestSeqBeforeBegin != nil {
		s.onEnsureMessageIngestSeqBeforeBegin()
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Recheck inside the write transaction (BEGIN IMMEDIATE on file stores) so two
	// processes opening an older revision never both scale sequences.
	if err := tx.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'trigger' AND name = 'messages_record_delete_seq_v2')`,
	).Scan(&hasDeleteTrigger); err != nil {
		return err
	}
	if hasDeleteTrigger {
		if err := raiseIngestSeqAboveCursors(tx); err != nil {
			return err
		}
		return tx.Commit()
	}

	if _, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS read_receipt_ingest_state (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			next_seq INTEGER NOT NULL DEFAULT 0
		)
	`); err != nil {
		return err
	}
	var prevSeq int64
	_ = tx.QueryRow(`SELECT COALESCE((SELECT next_seq FROM read_receipt_ingest_state WHERE id = 1), 0)`).Scan(&prevSeq)
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO read_receipt_ingest_state (id, next_seq) VALUES (1, 0)
	`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TRIGGER IF EXISTS messages_record_delete_seq`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TRIGGER IF EXISTS messages_assign_ingest_seq`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_messages_conv_ingest_seq`); err != nil {
		return err
	}
	if hadIngestSeqCol {
		prevSeq <<= 10
		var hasScaledSeqs bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM messages WHERE ingest_seq > 0 LIMIT 1)`).Scan(&hasScaledSeqs); err != nil {
			return err
		}
		if hasScaledSeqs {
			if _, err := tx.Exec(`UPDATE messages SET ingest_seq = (ingest_seq << 10) WHERE ingest_seq > 0`); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`
			UPDATE read_receipt_cursors
			   SET last_message_rowid = (last_message_rowid << 10),
			       backdated_floor_rowid = CASE
				       WHEN backdated_floor_rowid > 0 THEN (backdated_floor_rowid << 10)
				       ELSE (last_message_rowid << 10)
			       END,
			       suppressed_rowid = (suppressed_rowid << 10),
			       pending_since_rowid = (pending_since_rowid << 10),
			       pending_max_rowid = (pending_max_rowid << 10)
			 WHERE last_message_rowid > 0
			    OR backdated_floor_rowid > 0
			    OR suppressed_rowid > 0
			    OR pending_since_rowid > 0
			    OR pending_max_rowid > 0
		`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`
		UPDATE read_receipt_cursors
		   SET backdated_floor_rowid = last_message_rowid
		 WHERE last_message_rowid > 0 AND backdated_floor_rowid = 0
	`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE read_receipt_ingest_state
		   SET next_seq = MAX(
			   ?,
			   COALESCE((SELECT MAX(last_message_rowid) FROM read_receipt_cursors), 0),
			   COALESCE((SELECT MAX(backdated_floor_rowid) FROM read_receipt_cursors), 0),
			   COALESCE((SELECT MAX(suppressed_rowid) FROM read_receipt_cursors), 0),
			   COALESCE((SELECT MAX(pending_since_rowid) FROM read_receipt_cursors), 0),
			   COALESCE((SELECT MAX(pending_max_rowid) FROM read_receipt_cursors), 0),
			   COALESCE((SELECT MAX(ingest_seq) FROM messages WHERE ingest_seq > (rowid << 10)), 0)
		   )
		 WHERE id = 1
	`, prevSeq); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		CREATE TRIGGER IF NOT EXISTS messages_record_delete_seq_v2 AFTER DELETE ON messages
		BEGIN
			UPDATE read_receipt_ingest_state
			   SET next_seq = MAX(
				   next_seq,
				   CASE WHEN OLD.ingest_seq > 0 THEN OLD.ingest_seq ELSE (OLD.rowid << 10) END
			   )
			 WHERE id = 1;
		END
	`); err != nil {
		return err
	}
	// Normal inserts leave ingest_seq=0 so they avoid extra writes/index work;
	// scaling rowid by 1024 lets reused rowids allocate a single bump and stop
	// firing once the next rowid exceeds next_seq.
	if _, err := tx.Exec(`
		CREATE TRIGGER IF NOT EXISTS messages_assign_ingest_seq AFTER INSERT ON messages
		WHEN NEW.ingest_seq = 0 AND (NEW.rowid << 10) <= COALESCE((SELECT next_seq FROM read_receipt_ingest_state WHERE id = 1), 0)
		BEGIN
			UPDATE read_receipt_ingest_state
			   SET next_seq = next_seq + 1
			 WHERE id = 1;
			UPDATE messages
			   SET ingest_seq = (SELECT next_seq FROM read_receipt_ingest_state WHERE id = 1)
			 WHERE rowid = NEW.rowid;
		END
	`); err != nil {
		return err
	}
	return tx.Commit()
}
