package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	moderncsqlite "modernc.org/sqlite"
)

const (
	sqliteTooBigCode               = 18
	sqliteConstraintCode           = 19
	sqliteMismatchCode             = 20
	sqliteConstraintForeignKeyCode = 787
	sqliteConstraintPrimaryKeyCode = 1555
)

type rowScanner interface {
	Scan(dest ...any) error
}

func mapConstraintError(err error) error {
	if !isSQLiteConstraint(err) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrConstraintViolation, err)
}

func isSQLiteConstraint(err error) bool {
	code, ok := sqliteErrorCode(err)
	return ok && code&0xff == sqliteConstraintCode
}

func isSQLiteErrorCode(err error, want int) bool {
	code, ok := sqliteErrorCode(err)
	return ok && code == want
}

func sqliteErrorCode(err error) (int, bool) {
	var sqliteErr *moderncsqlite.Error
	if !errors.As(err, &sqliteErr) {
		return 0, false
	}
	return sqliteErr.Code(), true
}

func notFound(entity, id string) error {
	return fmt.Errorf("%s %q: %w", entity, id, ErrNotFound)
}

func collectRows[T any](rows *sql.Rows, scan func(rowScanner) (T, error)) ([]T, error) {
	defer rows.Close()

	items := make([]T, 0)
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const accountColumns = `
	account_id,
	bridge_key,
	remote_account_id,
	display_name,
	mode,
	enabled,
	config_json,
	created_at_ms,
	updated_at_ms`

// UpsertAccount inserts an account or updates the row with the same account ID.
// The original creation timestamp is retained on update.
func (s *Store) UpsertAccount(account Account) error {
	_, err := s.db.ExecContext(context.Background(), `
		INSERT INTO accounts (
			account_id,
			bridge_key,
			remote_account_id,
			display_name,
			mode,
			enabled,
			config_json,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET
			bridge_key = excluded.bridge_key,
			remote_account_id = excluded.remote_account_id,
			display_name = excluded.display_name,
			mode = excluded.mode,
			enabled = excluded.enabled,
			config_json = excluded.config_json,
			updated_at_ms = MAX(accounts.updated_at_ms, excluded.updated_at_ms)
	`,
		account.AccountID,
		account.BridgeKey,
		account.RemoteAccountID,
		account.DisplayName,
		account.Mode,
		account.Enabled,
		account.ConfigJSON,
		account.CreatedAtMS,
		max(account.UpdatedAtMS, account.CreatedAtMS),
	)
	if err != nil {
		return fmt.Errorf("upsert account %q: %w", account.AccountID, mapConstraintError(err))
	}
	return nil
}

// EnsureAccount inserts account when no row has its account ID and returns the
// stored row. An existing account is returned unchanged: its bridge key,
// display name, mode, enabled flag, and config belong to whichever bootstrap
// created it (live adapter registration or the migration), and v2 reads derive
// each conversation's platform from the bridge key.
func (s *Store) EnsureAccount(account Account) (Account, error) {
	_, err := s.db.ExecContext(context.Background(), `
		INSERT INTO accounts (`+accountColumns+`
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id) DO NOTHING
	`,
		account.AccountID,
		account.BridgeKey,
		account.RemoteAccountID,
		account.DisplayName,
		account.Mode,
		account.Enabled,
		account.ConfigJSON,
		account.CreatedAtMS,
		max(account.UpdatedAtMS, account.CreatedAtMS),
	)
	if err != nil {
		return Account{}, fmt.Errorf("ensure account %q: %w", account.AccountID, mapConstraintError(err))
	}
	return s.GetAccount(account.AccountID)
}

// GetAccount returns the account with accountID.
func (s *Store) GetAccount(accountID string) (Account, error) {
	account, err := scanAccount(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+accountColumns+" FROM accounts WHERE account_id = ?",
		accountID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, notFound("account", accountID)
	}
	if err != nil {
		return Account{}, fmt.Errorf("get account %q: %w", accountID, err)
	}
	return account, nil
}

// ListAccounts returns all accounts in stable ID order.
func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+accountColumns+" FROM accounts ORDER BY account_id",
	)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	accounts, err := collectRows(rows, scanAccount)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	return accounts, nil
}

func scanAccount(row rowScanner) (Account, error) {
	var account Account
	err := row.Scan(
		&account.AccountID,
		&account.BridgeKey,
		&account.RemoteAccountID,
		&account.DisplayName,
		&account.Mode,
		&account.Enabled,
		&account.ConfigJSON,
		&account.CreatedAtMS,
		&account.UpdatedAtMS,
	)
	return account, err
}

const deviceColumns = `
	device_id,
	account_id,
	remote_device_id,
	kind,
	display_name,
	state,
	is_current,
	last_seen_at_ms,
	created_at_ms,
	updated_at_ms`

// upsertDeviceSQL leaves account_id out of the DO UPDATE SET. account_id is
// part of the parent key read_cursors(account_id, device_id) references, so
// assigning it, even to the same value, makes SQLite scan the device's read
// cursors for FK children on every conflict. The WHERE keeps a device from
// moving between accounts: the old SET moved a device that had no read cursors
// without complaint, and failed the read_cursors foreign key for one that had.
const upsertDeviceSQL = `
		INSERT INTO devices (
			device_id,
			account_id,
			remote_device_id,
			kind,
			display_name,
			state,
			is_current,
			last_seen_at_ms,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET
			remote_device_id = excluded.remote_device_id,
			kind = excluded.kind,
			display_name = excluded.display_name,
			state = excluded.state,
			is_current = excluded.is_current,
			last_seen_at_ms = excluded.last_seen_at_ms,
			updated_at_ms = MAX(devices.updated_at_ms, excluded.updated_at_ms)
		WHERE devices.account_id = excluded.account_id
	`

// UpsertDevice inserts a device or updates the row with the same device ID.
// The original creation timestamp is retained on update. A device ID that
// already belongs to another account is left unchanged and the write fails
// with ErrCrossAccountDevice.
func (s *Store) UpsertDevice(device Device) error {
	result, err := s.db.ExecContext(context.Background(), upsertDeviceSQL,
		device.DeviceID,
		device.AccountID,
		device.RemoteDeviceID,
		device.Kind,
		device.DisplayName,
		device.State,
		device.IsCurrent,
		device.LastSeenAtMS,
		device.CreatedAtMS,
		max(device.UpdatedAtMS, device.CreatedAtMS),
	)
	if err != nil {
		return fmt.Errorf("upsert device %q: %w", device.DeviceID, mapConstraintError(err))
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("upsert device %q: rows affected: %w", device.DeviceID, err)
	}
	if affected == 0 {
		return fmt.Errorf(
			"upsert device %q for account %q: %w: %w",
			device.DeviceID,
			device.AccountID,
			ErrConstraintViolation,
			ErrCrossAccountDevice,
		)
	}
	return nil
}

// EnsureLocalInstallationDevice returns the account's local installation
// device and inserts device only when the account has none. It never adds a
// local device next to an existing one, whatever that one's ID: a migrated
// store already holds the account's current local device under a derived ID,
// and devices_current_local_uq allows one current local device per account.
// The result is the row GetLocalInstallationDevice resolves, which is also the
// device ingest advances read cursors for.
func (s *Store) EnsureLocalInstallationDevice(ctx context.Context, device Device) (Device, error) {
	if device.Kind != DeviceKindLocalInstallation {
		return Device{}, fmt.Errorf(
			"ensure local installation device %q: kind %q is not %q",
			device.DeviceID,
			device.Kind,
			DeviceKindLocalInstallation,
		)
	}
	// One statement, so the existence check and the insert see the same
	// snapshot; SQLite serializes writers.
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO devices (`+deviceColumns+`
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1
			FROM devices
			WHERE account_id = ? AND kind = 'local_installation'
		)
	`,
		device.DeviceID,
		device.AccountID,
		device.RemoteDeviceID,
		device.Kind,
		device.DisplayName,
		device.State,
		device.IsCurrent,
		device.LastSeenAtMS,
		device.CreatedAtMS,
		max(device.UpdatedAtMS, device.CreatedAtMS),
		device.AccountID,
	)
	if err != nil {
		return Device{}, fmt.Errorf(
			"ensure local installation device %q for account %q: %w",
			device.DeviceID,
			device.AccountID,
			mapConstraintError(err),
		)
	}
	return s.GetLocalInstallationDevice(ctx, device.AccountID)
}

// GetDevice returns the device with deviceID.
func (s *Store) GetDevice(deviceID string) (Device, error) {
	device, err := scanDevice(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+deviceColumns+" FROM devices WHERE device_id = ?",
		deviceID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, notFound("device", deviceID)
	}
	if err != nil {
		return Device{}, fmt.Errorf("get device %q: %w", deviceID, err)
	}
	return device, nil
}

// ListDevices returns the devices for an account in stable ID order.
func (s *Store) ListDevices(accountID string) ([]Device, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+deviceColumns+" FROM devices WHERE account_id = ? ORDER BY device_id",
		accountID,
	)
	if err != nil {
		return nil, fmt.Errorf("list devices for account %q: %w", accountID, err)
	}
	devices, err := collectRows(rows, scanDevice)
	if err != nil {
		return nil, fmt.Errorf("list devices for account %q: %w", accountID, err)
	}
	return devices, nil
}

func scanDevice(row rowScanner) (Device, error) {
	var device Device
	err := row.Scan(
		&device.DeviceID,
		&device.AccountID,
		&device.RemoteDeviceID,
		&device.Kind,
		&device.DisplayName,
		&device.State,
		&device.IsCurrent,
		&device.LastSeenAtMS,
		&device.CreatedAtMS,
		&device.UpdatedAtMS,
	)
	return device, err
}

const identityColumns = `
	identity_id,
	account_id,
	kind,
	canonical_value,
	raw_value,
	display_name,
	is_self,
	metadata_json,
	created_at_ms,
	updated_at_ms`

// UpsertIdentity inserts an identity or updates the row with the same account,
// kind, and canonical value. A natural-key conflict retains the existing
// identity ID and creation timestamp.
func (s *Store) UpsertIdentity(identity Identity) error {
	_, err := s.db.ExecContext(context.Background(), `
		INSERT INTO identities (
			identity_id,
			account_id,
			kind,
			canonical_value,
			raw_value,
			display_name,
			is_self,
			metadata_json,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, kind, canonical_value) DO UPDATE SET
			raw_value = excluded.raw_value,
			display_name = excluded.display_name,
			is_self = excluded.is_self,
			metadata_json = excluded.metadata_json,
			updated_at_ms = MAX(identities.updated_at_ms, excluded.updated_at_ms)
	`,
		identity.IdentityID,
		identity.AccountID,
		identity.Kind,
		identity.CanonicalValue,
		identity.RawValue,
		identity.DisplayName,
		identity.IsSelf,
		identity.MetadataJSON,
		identity.CreatedAtMS,
		max(identity.UpdatedAtMS, identity.CreatedAtMS),
	)
	if err != nil {
		return fmt.Errorf("upsert identity %q: %w", identity.IdentityID, mapConstraintError(err))
	}
	return nil
}

// GetIdentity returns the identity with identityID.
func (s *Store) GetIdentity(identityID string) (Identity, error) {
	identity, err := scanIdentity(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+identityColumns+" FROM identities WHERE identity_id = ?",
		identityID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, notFound("identity", identityID)
	}
	if err != nil {
		return Identity{}, fmt.Errorf("get identity %q: %w", identityID, err)
	}
	return identity, nil
}

// GetIdentityByCanonical returns an identity by its account-scoped natural key.
func (s *Store) GetIdentityByCanonical(
	accountID string,
	kind IdentityKind,
	canonicalValue string,
) (Identity, error) {
	identity, err := scanIdentity(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+identityColumns+`
		 FROM identities
		 WHERE account_id = ? AND kind = ? AND canonical_value = ?`,
		accountID,
		kind,
		canonicalValue,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, fmt.Errorf(
			"identity for account %q, kind %q, canonical value %q: %w",
			accountID,
			kind,
			canonicalValue,
			ErrNotFound,
		)
	}
	if err != nil {
		return Identity{}, fmt.Errorf(
			"get identity for account %q, kind %q, canonical value %q: %w",
			accountID,
			kind,
			canonicalValue,
			err,
		)
	}
	return identity, nil
}

// ListIdentities returns an account's identities in stable ID order.
func (s *Store) ListIdentities(accountID string) ([]Identity, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+identityColumns+" FROM identities WHERE account_id = ? ORDER BY identity_id",
		accountID,
	)
	if err != nil {
		return nil, fmt.Errorf("list identities for account %q: %w", accountID, err)
	}
	identities, err := collectRows(rows, scanIdentity)
	if err != nil {
		return nil, fmt.Errorf("list identities for account %q: %w", accountID, err)
	}
	return identities, nil
}

// ListSelfIdentities returns the account's own identities.
func (s *Store) ListSelfIdentities(accountID string) ([]Identity, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+identityColumns+" FROM identities WHERE account_id = ? AND is_self = 1 ORDER BY identity_id",
		accountID,
	)
	if err != nil {
		return nil, fmt.Errorf("list self identities for account %q: %w", accountID, err)
	}
	identities, err := collectRows(rows, scanIdentity)
	if err != nil {
		return nil, fmt.Errorf("list self identities for account %q: %w", accountID, err)
	}
	return identities, nil
}

func scanIdentity(row rowScanner) (Identity, error) {
	var identity Identity
	err := row.Scan(
		&identity.IdentityID,
		&identity.AccountID,
		&identity.Kind,
		&identity.CanonicalValue,
		&identity.RawValue,
		&identity.DisplayName,
		&identity.IsSelf,
		&identity.MetadataJSON,
		&identity.CreatedAtMS,
		&identity.UpdatedAtMS,
	)
	return identity, err
}

const personColumns = `
	person_id,
	display_name,
	sort_name,
	merged_into_person_id,
	created_at_ms,
	updated_at_ms`

// CreatePerson creates a person. Names are not used as a deduplication key.
func (s *Store) CreatePerson(person Person) error {
	_, err := s.db.ExecContext(context.Background(), `
		INSERT INTO people (
			person_id,
			display_name,
			sort_name,
			merged_into_person_id,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?)
	`,
		person.PersonID,
		person.DisplayName,
		person.SortName,
		person.MergedIntoPersonID,
		person.CreatedAtMS,
		person.UpdatedAtMS,
	)
	if err != nil {
		return fmt.Errorf("create person %q: %w", person.PersonID, mapConstraintError(err))
	}
	return nil
}

// GetPerson returns the person with personID.
func (s *Store) GetPerson(personID string) (Person, error) {
	person, err := scanPerson(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+personColumns+" FROM people WHERE person_id = ?",
		personID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Person{}, notFound("person", personID)
	}
	if err != nil {
		return Person{}, fmt.Errorf("get person %q: %w", personID, err)
	}
	return person, nil
}

// ListPeople returns all people in stable ID order.
func (s *Store) ListPeople() ([]Person, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+personColumns+" FROM people ORDER BY person_id",
	)
	if err != nil {
		return nil, fmt.Errorf("list people: %w", err)
	}
	people, err := collectRows(rows, scanPerson)
	if err != nil {
		return nil, fmt.Errorf("list people: %w", err)
	}
	return people, nil
}

func scanPerson(row rowScanner) (Person, error) {
	var person Person
	err := row.Scan(
		&person.PersonID,
		&person.DisplayName,
		&person.SortName,
		&person.MergedIntoPersonID,
		&person.CreatedAtMS,
		&person.UpdatedAtMS,
	)
	return person, err
}

const personIdentityColumns = `
	identity_id,
	person_id,
	provenance,
	confidence,
	is_primary,
	linked_at_ms`

// LinkIdentityToPerson creates a one-owner identity link.
func (s *Store) LinkIdentityToPerson(link PersonIdentity) error {
	_, err := s.db.ExecContext(context.Background(), `
		INSERT INTO person_identities (
			identity_id,
			person_id,
			provenance,
			confidence,
			is_primary,
			linked_at_ms
		) VALUES (?, ?, ?, ?, ?, ?)
	`,
		link.IdentityID,
		link.PersonID,
		link.Provenance,
		link.Confidence,
		link.IsPrimary,
		link.LinkedAtMS,
	)
	if err == nil {
		return nil
	}
	if isSQLiteErrorCode(err, sqliteConstraintPrimaryKeyCode) {
		return fmt.Errorf(
			"link identity %q to person %q: %w: %w: %w",
			link.IdentityID,
			link.PersonID,
			ErrDuplicateIdentityLink,
			ErrConstraintViolation,
			err,
		)
	}
	return fmt.Errorf(
		"link identity %q to person %q: %w",
		link.IdentityID,
		link.PersonID,
		mapConstraintError(err),
	)
}

// GetPersonIdentity returns the link owned by identityID.
func (s *Store) GetPersonIdentity(identityID string) (PersonIdentity, error) {
	link, err := scanPersonIdentity(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+personIdentityColumns+" FROM person_identities WHERE identity_id = ?",
		identityID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return PersonIdentity{}, notFound("person identity link", identityID)
	}
	if err != nil {
		return PersonIdentity{}, fmt.Errorf("get person identity link %q: %w", identityID, err)
	}
	return link, nil
}

// ListPersonIdentities returns a person's links in stable identity ID order.
func (s *Store) ListPersonIdentities(personID string) ([]PersonIdentity, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+personIdentityColumns+`
		 FROM person_identities
		 WHERE person_id = ?
		 ORDER BY identity_id`,
		personID,
	)
	if err != nil {
		return nil, fmt.Errorf("list identity links for person %q: %w", personID, err)
	}
	links, err := collectRows(rows, scanPersonIdentity)
	if err != nil {
		return nil, fmt.Errorf("list identity links for person %q: %w", personID, err)
	}
	return links, nil
}

// GetPersonForIdentity resolves identityID to its linked person.
func (s *Store) GetPersonForIdentity(identityID string) (Person, error) {
	person, err := scanPerson(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+prefixedPersonColumns("p")+`
		 FROM person_identities AS pi
		 JOIN people AS p ON p.person_id = pi.person_id
		 WHERE pi.identity_id = ?`,
		identityID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Person{}, notFound("person for identity", identityID)
	}
	if err != nil {
		return Person{}, fmt.Errorf("get person for identity %q: %w", identityID, err)
	}
	return person, nil
}

func scanPersonIdentity(row rowScanner) (PersonIdentity, error) {
	var link PersonIdentity
	err := row.Scan(
		&link.IdentityID,
		&link.PersonID,
		&link.Provenance,
		&link.Confidence,
		&link.IsPrimary,
		&link.LinkedAtMS,
	)
	return link, err
}

func prefixedPersonColumns(alias string) string {
	return alias + `.person_id,
	` + alias + `.display_name,
	` + alias + `.sort_name,
	` + alias + `.merged_into_person_id,
	` + alias + `.created_at_ms,
	` + alias + `.updated_at_ms`
}

const conversationColumns = `
	conversation_id,
	account_id,
	remote_conversation_id,
	kind,
	title,
	remote_revision,
	notification_mode,
	is_favorite,
	archived_at_ms,
	tab_id,
	last_message_at_ms,
	metadata_json,
	created_at_ms,
	updated_at_ms`

const upsertConversationSQL = `
		INSERT INTO conversations (
			conversation_id,
			account_id,
			remote_conversation_id,
			kind,
			title,
			remote_revision,
			notification_mode,
			is_favorite,
			archived_at_ms,
			tab_id,
			last_message_at_ms,
			metadata_json,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, remote_conversation_id) DO UPDATE SET
			kind = excluded.kind,
			title = excluded.title,
			remote_revision = excluded.remote_revision,
			last_message_at_ms = MAX(conversations.last_message_at_ms, excluded.last_message_at_ms),
			metadata_json = excluded.metadata_json,
			updated_at_ms = MAX(conversations.updated_at_ms, excluded.updated_at_ms)
	`

// UpsertConversation inserts a conversation or updates the row with the same
// account and remote conversation ID. A natural-key conflict retains the
// existing conversation ID and creation timestamp, and the notification mode,
// favorite flag, archive state and tab: the person sets those through the setters
// below, and a caller's copy of the row can be older than their last change.
// The last message time never goes down: a send can raise it after the caller
// read the row.
func (s *Store) UpsertConversation(conversation Conversation) error {
	if _, err := s.execConversationUpsert(upsertConversationSQL, conversation); err != nil {
		return err
	}
	return nil
}

// UpsertOwnedConversation is UpsertConversation for a caller that owns the
// conversation ID. It inserts the row, or updates the row holding the natural
// key only when that row has the same conversation ID. If the natural key
// belongs to a different conversation it writes nothing and fails with
// ErrConversationIdentityConflict; UpsertConversation would instead rewrite
// that row's title, kind, and recency in place.
func (s *Store) UpsertOwnedConversation(conversation Conversation) error {
	affected, err := s.execConversationUpsert(
		upsertConversationSQL+"WHERE conversations.conversation_id = excluded.conversation_id",
		conversation,
	)
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf(
			"upsert conversation %q: natural key (%q, %q): %w: %w",
			conversation.ConversationID,
			conversation.AccountID,
			conversation.RemoteConversationID,
			ErrConstraintViolation,
			ErrConversationIdentityConflict,
		)
	}
	return nil
}

func (s *Store) execConversationUpsert(statement string, conversation Conversation) (int64, error) {
	result, err := s.db.ExecContext(context.Background(), statement,
		conversation.ConversationID,
		conversation.AccountID,
		conversation.RemoteConversationID,
		conversation.Kind,
		conversation.Title,
		conversation.RemoteRevision,
		conversation.NotificationMode,
		conversation.IsFavorite,
		conversation.ArchivedAtMS,
		conversation.TabID,
		conversation.LastMessageAtMS,
		conversation.MetadataJSON,
		conversation.CreatedAtMS,
		max(conversation.UpdatedAtMS, conversation.CreatedAtMS),
	)
	if err != nil {
		return 0, fmt.Errorf(
			"upsert conversation %q: %w",
			conversation.ConversationID,
			mapConstraintError(err),
		)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("upsert conversation %q: rows affected: %w", conversation.ConversationID, err)
	}
	return affected, nil
}

// SetConversationNotificationMode stores which messages may notify. The mode
// also decides whether a later message brings an archived chat back (archived
// in internal/v2read/map.go), so this settles the archive time first: changing
// the mode never moves a chat into Archive or out of it.
func (s *Store) SetConversationNotificationMode(conversationID string, mode NotificationMode) error {
	return s.updateConversations(`notification_mode = ?, archived_at_ms = CASE
		WHEN notification_mode = 'all' AND EXISTS (
			SELECT 1 FROM messages
			WHERE messages.conversation_id = conversations.conversation_id
				AND occurred_at_ms > archived_at_ms AND direction = 'incoming'
		) THEN NULL
		ELSE MAX(archived_at_ms, last_message_at_ms)
	END`, mode, conversationID)
}

// SetConversationFavorite adds the conversation to the favorites or removes it.
func (s *Store) SetConversationFavorite(conversationID string, favorite bool) error {
	return s.updateConversations("is_favorite = ?", favorite, conversationID)
}

// SetConversationArchived archives the conversation or brings it back.
func (s *Store) SetConversationArchived(conversationID string, archived bool) error {
	return s.SetConversationsArchived([]string{conversationID}, archived)
}

// SetConversationsArchived archives the conversations or brings them back to
// Recent, all or none. Either way they leave their custom tab. The archive time
// is the time of the last message, which readers compare with later messages,
// and the time now only when there is none.
func (s *Store) SetConversationsArchived(conversationIDs []string, archived bool) error {
	if !archived {
		return s.SetConversationsTab(conversationIDs, "")
	}
	return s.updateConversations("tab_id = '', archived_at_ms = COALESCE(NULLIF(last_message_at_ms, 0), ?)", time.Now().UnixMilli(), conversationIDs...)
}

// SetConversationsTab files the conversations under a custom tab, or puts them
// in Recent when tabID is empty, all or none. Archived ones leave Archive.
func (s *Store) SetConversationsTab(conversationIDs []string, tabID string) error {
	return s.updateConversations("tab_id = ?, archived_at_ms = NULL", tabID, conversationIDs...)
}

// ClearConversationsTab puts every conversation in a custom tab back in Recent.
func (s *Store) ClearConversationsTab(tabID string) error {
	_, err := s.db.ExecContext(context.Background(),
		"UPDATE conversations SET tab_id = '', updated_at_ms = MAX(updated_at_ms, ?) WHERE tab_id = ?",
		time.Now().UnixMilli(), tabID,
	)
	if err != nil {
		return fmt.Errorf("clear conversations tab %q: %w", tabID, err)
	}
	return nil
}

// updateConversations makes the assignment, which has one placeholder, for
// value, in every listed conversation. It writes nothing and returns
// ErrNotFound when one of them doesn't exist.
func (s *Store) updateConversations(assignment string, value any, conversationIDs ...string) error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("update conversations: begin: %w", err)
	}
	defer tx.Rollback()
	for _, conversationID := range conversationIDs {
		result, err := tx.ExecContext(ctx,
			"UPDATE conversations SET "+assignment+", updated_at_ms = MAX(updated_at_ms, ?) WHERE conversation_id = ?",
			value, time.Now().UnixMilli(), conversationID,
		)
		if err != nil {
			return fmt.Errorf("update conversation %q: %w", conversationID, mapConstraintError(err))
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("update conversation %q: rows affected: %w", conversationID, err)
		}
		if affected == 0 {
			return notFound("conversation", conversationID)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("update conversations: commit: %w", err)
	}
	return nil
}

// GetConversation returns the conversation with conversationID.
func (s *Store) GetConversation(conversationID string) (Conversation, error) {
	conversation, err := scanConversation(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+conversationColumns+" FROM conversations WHERE conversation_id = ?",
		conversationID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, notFound("conversation", conversationID)
	}
	if err != nil {
		return Conversation{}, fmt.Errorf("get conversation %q: %w", conversationID, err)
	}
	return conversation, nil
}

// GetConversationByRemote returns a conversation by the same account-scoped
// natural key used by UpsertConversation.
func (s *Store) GetConversationByRemote(
	accountID string,
	remoteConversationID string,
) (Conversation, error) {
	conversation, err := scanConversation(s.db.QueryRowContext(
		context.Background(),
		"SELECT "+conversationColumns+`
		 FROM conversations
		 WHERE account_id = ? AND remote_conversation_id = ?`,
		accountID,
		remoteConversationID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, fmt.Errorf(
			"conversation for account %q and remote ID %q: %w",
			accountID,
			remoteConversationID,
			ErrNotFound,
		)
	}
	if err != nil {
		return Conversation{}, fmt.Errorf(
			"get conversation for account %q and remote ID %q: %w",
			accountID,
			remoteConversationID,
			err,
		)
	}
	return conversation, nil
}

// ListConversationsByRecency returns an account's conversations from newest to
// oldest, with conversation ID as a deterministic tie-breaker.
func (s *Store) ListConversationsByRecency(accountID string) ([]Conversation, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+conversationColumns+`
		 FROM conversations
		 WHERE account_id = ?
		 ORDER BY last_message_at_ms DESC, conversation_id`,
		accountID,
	)
	if err != nil {
		return nil, fmt.Errorf("list conversations for account %q by recency: %w", accountID, err)
	}
	conversations, err := collectRows(rows, scanConversation)
	if err != nil {
		return nil, fmt.Errorf("list conversations for account %q by recency: %w", accountID, err)
	}
	return conversations, nil
}

// newestConversationsQuery reads the newest limit conversations in one
// statement over conversations_recency_idx (archived_at_ms, last_message_at_ms
// DESC, conversation_id). Unarchived conversations are its archived_at_ms IS
// NULL prefix, already in recency order, so that arm stops after limit rows.
// Those with an archive time, also ones a new message brought back, are the
// archived_at_ms >= 0 range (the column's CHECK makes that every non-NULL
// value; IS NOT NULL would plan as a table scan without statistics); the range
// is ordered by archive time first, so that arm reads and sorts all of them.
// The read is therefore bounded by the limit plus their count, not the table.
const newestConversationsQuery = `
	SELECT * FROM (
		SELECT ` + conversationColumns + `
		FROM conversations
		WHERE archived_at_ms IS NULL
		ORDER BY last_message_at_ms DESC, conversation_id
		LIMIT ?
	)
	UNION ALL
	SELECT * FROM (
		SELECT ` + conversationColumns + `
		FROM conversations
		WHERE archived_at_ms >= 0
		ORDER BY last_message_at_ms DESC, conversation_id
		LIMIT ?
	)
	ORDER BY last_message_at_ms DESC, conversation_id
	LIMIT ?
`

// conversationsByRecencyQuery is ListConversationsByRecencyAllAccounts in one
// statement. UNION drops a favorite that is already among the newest. Finding
// the favorites reads only conversations_favorite_idx and their own rows.
const conversationsByRecencyQuery = `
	SELECT * FROM (` + newestConversationsQuery + `)
	UNION
	SELECT ` + conversationColumns + `
	FROM conversations
	WHERE is_favorite = 1
	ORDER BY last_message_at_ms DESC, conversation_id
`

// ListConversationsByRecencyAllAccounts returns the newest limit conversations
// across every account and every favorite older than those, archived ones
// included, so it can return more than limit. They are newest first, with
// conversation ID as a deterministic tie-breaker. A limit of 0 or less returns
// none.
func (s *Store) ListConversationsByRecencyAllAccounts(limit int) ([]Conversation, error) {
	if limit <= 0 {
		return []Conversation{}, nil
	}
	rows, err := s.db.QueryContext(
		context.Background(), conversationsByRecencyQuery, limit, limit, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list conversations across accounts: %w", err)
	}
	conversations, err := collectRows(rows, scanConversation)
	if err != nil {
		return nil, fmt.Errorf("list conversations across accounts: %w", err)
	}
	return conversations, nil
}

// SearchConversationsByName returns conversations whose title, or whose
// participants' display names or canonical addresses, contain query as a
// case-insensitive substring — newest first, at most limit rows. The account
// owner is in nearly every conversation, so they count only in one that holds
// nobody else (a note to self). It is the bounded v2 counterpart of the legacy
// metadata search: the match runs in SQL so callers map only the hits instead
// of every conversation.
func (s *Store) SearchConversationsByName(query string, limit int) ([]Conversation, error) {
	if limit <= 0 || strings.TrimSpace(query) == "" {
		return []Conversation{}, nil
	}
	pattern := "%" + escapeLikePattern(query) + "%"
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+conversationColumns+`
		 FROM conversations
		 WHERE title LIKE ? ESCAPE '\'
		    OR conversation_id IN (
		        SELECT cp.conversation_id
		        FROM conversation_participants cp
		        JOIN identities i ON i.identity_id = cp.identity_id
		        WHERE (cp.display_name LIKE ? ESCAPE '\'
		           OR i.display_name LIKE ? ESCAPE '\'
		           OR i.canonical_value LIKE ? ESCAPE '\')
		          AND (i.is_self = 0 OR NOT EXISTS (
		              SELECT 1
		              FROM conversation_participants other
		              JOIN identities oi ON oi.identity_id = other.identity_id
		              WHERE other.conversation_id = cp.conversation_id AND oi.is_self = 0
		          ))
		    )
		 ORDER BY last_message_at_ms DESC, conversation_id
		 LIMIT ?`,
		pattern, pattern, pattern, pattern, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("search conversations by name: %w", err)
	}
	conversations, err := collectRows(rows, scanConversation)
	if err != nil {
		return nil, fmt.Errorf("search conversations by name: %w", err)
	}
	return conversations, nil
}

// escapeLikePattern makes user text match literally inside a LIKE pattern
// that declares '\' as its escape character.
func escapeLikePattern(text string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text)
}

func scanConversation(row rowScanner) (Conversation, error) {
	var conversation Conversation
	err := row.Scan(
		&conversation.ConversationID,
		&conversation.AccountID,
		&conversation.RemoteConversationID,
		&conversation.Kind,
		&conversation.Title,
		&conversation.RemoteRevision,
		&conversation.NotificationMode,
		&conversation.IsFavorite,
		&conversation.ArchivedAtMS,
		&conversation.TabID,
		&conversation.LastMessageAtMS,
		&conversation.MetadataJSON,
		&conversation.CreatedAtMS,
		&conversation.UpdatedAtMS,
	)
	return conversation, err
}

const participantColumns = `
	account_id,
	conversation_id,
	identity_id,
	role,
	display_name,
	is_active,
	joined_at_ms,
	left_at_ms`

// ReplaceConversationParticipants atomically replaces every typed participant
// row for a conversation. Empty account and conversation IDs in an input row
// are filled from the target conversation; contradictory IDs are rejected.
func (s *Store) ReplaceConversationParticipants(
	conversationID string,
	participants []ConversationParticipant,
) error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("replace participants for conversation %q: begin transaction: %w", conversationID, err)
	}
	defer tx.Rollback()

	var conversationAccountID string
	var conversationKind ConversationKind
	var conversationRemoteID string
	var bridgeKey string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT c.account_id, c.kind, COALESCE(c.remote_conversation_id, ''), COALESCE(a.bridge_key, '')
		 FROM conversations c
		 JOIN accounts a ON a.account_id = c.account_id
		 WHERE c.conversation_id = ?`,
		conversationID,
	).Scan(&conversationAccountID, &conversationKind, &conversationRemoteID, &bridgeKey); errors.Is(err, sql.ErrNoRows) {
		return notFound("conversation", conversationID)
	} else if err != nil {
		return fmt.Errorf("replace participants for conversation %q: read account: %w", conversationID, err)
	}

	isGoogle := bridgeKey == "google_messages" || bridgeKey == "google"
	var oldPeers map[string]struct{}
	if isGoogle {
		var err error
		oldPeers, err = activePeerIdentityIDsTx(ctx, tx, conversationAccountID, conversationID)
		if err != nil {
			return fmt.Errorf("replace participants for conversation %q: read existing peers: %w", conversationID, err)
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM conversation_participants WHERE conversation_id = ?`,
		conversationID,
	); err != nil {
		return fmt.Errorf("replace participants for conversation %q: delete existing rows: %w", conversationID, err)
	}

	for i, participant := range participants {
		if participant.ConversationID != "" && participant.ConversationID != conversationID {
			return invalidParticipantError(
				nil,
				"participant %d names conversation %q while replacing %q",
				i,
				participant.ConversationID,
				conversationID,
			)
		}

		accountID := participant.AccountID
		if accountID == "" {
			accountID = conversationAccountID
		}
		if accountID != conversationAccountID {
			return invalidParticipantError(
				ErrCrossAccountParticipant,
				"participant %d account %q does not match conversation account %q",
				i,
				accountID,
				conversationAccountID,
			)
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO conversation_participants (
				account_id,
				conversation_id,
				identity_id,
				role,
				display_name,
				is_active,
				joined_at_ms,
				left_at_ms
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`,
			accountID,
			conversationID,
			participant.IdentityID,
			participant.Role,
			participant.DisplayName,
			participant.IsActive,
			participant.JoinedAtMS,
			participant.LeftAtMS,
		); err != nil {
			if isSQLiteErrorCode(err, sqliteConstraintForeignKeyCode) {
				specific, classifyErr := classifyParticipantForeignKey(
					ctx,
					tx,
					conversationAccountID,
					participant.IdentityID,
				)
				if classifyErr != nil {
					return fmt.Errorf(
						"replace participants for conversation %q: classify participant %d constraint: %w",
						conversationID,
						i,
						classifyErr,
					)
				}
				return invalidParticipantConstraintError(
					specific,
					err,
					"insert participant %d identity %q",
					i,
					participant.IdentityID,
				)
			}
			if isSQLiteConstraint(err) {
				return invalidParticipantConstraintError(
					nil,
					err,
					"insert participant %d identity %q",
					i,
					participant.IdentityID,
				)
			}
			return fmt.Errorf(
				"replace participants for conversation %q: insert participant %d: %w",
				conversationID,
				i,
				err,
			)
		}
	}

	if isGoogle && len(oldPeers) > 0 {
		newPeers, err := activePeerIdentityIDsTx(ctx, tx, conversationAccountID, conversationID)
		if err != nil {
			return fmt.Errorf("replace participants for conversation %q: read updated peers: %w", conversationID, err)
		}
		if googleRosterInvalidatesPendingSends(conversationKind, oldPeers, newPeers) {
			type pendingOutboxRow struct {
				outboxID          string
				expectedTargetRaw sql.NullString
			}
			pendingRows, err := tx.QueryContext(ctx, `
				SELECT outbox_id, expected_target_json
				FROM outbox
				WHERE account_id = ? AND conversation_id = ?
				  AND kind IN ('text', 'media', 'reaction')
				  AND (
				      state IN ('queued', 'not_dispatched')
				      OR (state = 'dispatching' AND transport_called_at_ms IS NULL)
				  )
			`, conversationAccountID, conversationID)
			if err != nil {
				return fmt.Errorf("replace participants for conversation %q: list pending google sends: %w", conversationID, err)
			}
			var pending []pendingOutboxRow
			for pendingRows.Next() {
				var row pendingOutboxRow
				if err := pendingRows.Scan(&row.outboxID, &row.expectedTargetRaw); err != nil {
					pendingRows.Close()
					return fmt.Errorf("replace participants for conversation %q: scan pending google send: %w", conversationID, err)
				}
				pending = append(pending, row)
			}
			if err := pendingRows.Err(); err != nil {
				pendingRows.Close()
				return fmt.Errorf("replace participants for conversation %q: iterate pending google sends: %w", conversationID, err)
			}
			pendingRows.Close()

			learnedSelfIDs, selfErr := selfIdentityIDsTx(ctx, tx, conversationAccountID)
			if selfErr != nil {
				return fmt.Errorf("replace participants for conversation %q: read self identities: %w", conversationID, selfErr)
			}
			nowMS := time.Now().UnixMilli()
			for _, row := range pending {
				if row.expectedTargetRaw.Valid && strings.TrimSpace(row.expectedTargetRaw.String) != "" {
					raw := row.expectedTargetRaw.String
					if target, parseErr := ParseExpectedTarget(&raw); parseErr == nil && target.NamesPeople() {
						filteredPeers, filterErr := activePeerIdentityIDsForExpectedTargetTx(
							ctx,
							tx,
							conversationAccountID,
							conversationID,
							target,
						)
						if filterErr != nil {
							return fmt.Errorf("replace participants for conversation %q: read filtered peers: %w", conversationID, filterErr)
						}
						if expectedTargetMatchesCurrent(target, conversationKind, conversationRemoteID, filteredPeers, learnedSelfIDs) {
							continue
						}
					}
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE outbox
					SET state = 'rejected',
						error_class = 'recipient_mismatch',
						error_code = 'google_roster_changed',
						error_detail = 'google conversation peer roster cleared or replaced while send was queued',
						next_attempt_at_ms = NULL,
						lease_owner = NULL,
						lease_token = NULL,
						lease_expires_at_ms = NULL,
						transport_called_at_ms = NULL,
						updated_at_ms = MAX(updated_at_ms, ?)
					WHERE outbox_id = ?
					  AND (
					      state IN ('queued', 'not_dispatched')
					      OR (state = 'dispatching' AND transport_called_at_ms IS NULL)
					  )
				`, nowMS, row.outboxID); err != nil {
					return fmt.Errorf("replace participants for conversation %q: invalidate pending google send %q: %w", conversationID, row.outboxID, err)
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		if isSQLiteErrorCode(err, sqliteConstraintForeignKeyCode) {
			return fmt.Errorf(
				"%w: %w: commit participant replacement: %w",
				ErrInvalidConversationParticipant,
				ErrConstraintViolation,
				err,
			)
		}
		return fmt.Errorf("replace participants for conversation %q: commit: %w", conversationID, err)
	}
	return nil
}

func activePeerIdentityIDsTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID, conversationID string,
) (map[string]struct{}, error) {
	return activePeerIdentityIDsForExpectedTargetTx(ctx, tx, accountID, conversationID, nil)
}

func activePeerIdentityIDsForExpectedTargetTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID, conversationID string,
	target *ExpectedTarget,
) (map[string]struct{}, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.identity_id, i.kind, i.canonical_value
		FROM conversation_participants p
		JOIN identities i
		  ON i.account_id = p.account_id AND i.identity_id = p.identity_id
		WHERE p.account_id = ? AND p.conversation_id = ?
		  AND p.is_active = 1 AND i.is_self = 0
	`, accountID, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var excludeIDs, excludeKeys, excludePhoneCanonicals map[string]struct{}
	if target != nil {
		if len(target.SelfIdentityIDs) > 0 {
			excludeIDs = make(map[string]struct{}, len(target.SelfIdentityIDs))
			for _, id := range target.SelfIdentityIDs {
				excludeIDs[id] = struct{}{}
			}
		}
		if len(target.SelfKeys) > 0 {
			excludeKeys = make(map[string]struct{}, len(target.SelfKeys))
			excludePhoneCanonicals = make(map[string]struct{}, len(target.SelfKeys))
			for _, k := range target.SelfKeys {
				excludeKeys[k] = struct{}{}
				if kind, canonical, ok := strings.Cut(k, "\x1f"); ok {
					canonical = strings.TrimSpace(canonical)
					if (kind == "e164" || kind == "phone") && canonical != "" {
						excludePhoneCanonicals[canonical] = struct{}{}
					}
				}
			}
		}
	}

	peers := map[string]struct{}{}
	for rows.Next() {
		var id, kind, canonical string
		if err := rows.Scan(&id, &kind, &canonical); err != nil {
			return nil, err
		}
		if _, skip := excludeIDs[id]; skip {
			continue
		}
		trimmedCanonical := strings.TrimSpace(canonical)
		if _, skip := excludeKeys[kind+"\x1f"+trimmedCanonical]; skip {
			continue
		}
		if (kind == "e164" || kind == "phone") && trimmedCanonical != "" {
			if _, skip := excludePhoneCanonicals[trimmedCanonical]; skip {
				continue
			}
		}
		peers[id] = struct{}{}
	}
	return peers, rows.Err()
}

func selfIdentityIDsTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
) (map[string]struct{}, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT identity_id
		FROM identities
		WHERE account_id = ? AND is_self = 1
	`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	selfIDs := map[string]struct{}{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		selfIDs[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return selfIDs, nil
}

// PendingExpectedSelfExclusions returns the union of verified SelfIdentityIDs
// and SelfKeys recorded on pending outbox rows for a conversation. Live ingest
// uses this to recognize an unflagged owner identity without displacing a
// verified direct thread binding.
func (s *Store) PendingExpectedSelfExclusions(
	accountID, conversationID string,
) (map[string]struct{}, map[string]struct{}, error) {
	rows, err := s.db.Query(`
		SELECT expected_target_json
		FROM outbox
		WHERE account_id = ? AND conversation_id = ?
		  AND kind IN ('text', 'media', 'reaction')
		  AND state IN ('queued', 'not_dispatched', 'dispatching')
		  AND expected_target_json IS NOT NULL
	`, accountID, conversationID)
	if err != nil {
		return nil, nil, fmt.Errorf("load pending expected self exclusions for conversation %q: %w", conversationID, err)
	}
	defer rows.Close()

	var selfIDs, selfKeys map[string]struct{}
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			return nil, nil, fmt.Errorf("scan pending expected self exclusions for conversation %q: %w", conversationID, err)
		}
		if !raw.Valid || strings.TrimSpace(raw.String) == "" {
			continue
		}
		text := raw.String
		target, parseErr := ParseExpectedTarget(&text)
		if parseErr != nil || target == nil {
			continue
		}
		if len(target.SelfIdentityIDs) > 0 {
			if selfIDs == nil {
				selfIDs = make(map[string]struct{}, len(target.SelfIdentityIDs))
			}
			for _, id := range target.SelfIdentityIDs {
				selfIDs[id] = struct{}{}
			}
		}
		if len(target.SelfKeys) > 0 {
			if selfKeys == nil {
				selfKeys = make(map[string]struct{}, len(target.SelfKeys))
			}
			for _, key := range target.SelfKeys {
				selfKeys[key] = struct{}{}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate pending expected self exclusions for conversation %q: %w", conversationID, err)
	}
	return selfIDs, selfKeys, nil
}

func googleRosterInvalidatesPendingSends(
	kind ConversationKind,
	oldPeers, newPeers map[string]struct{},
) bool {
	if len(oldPeers) == 0 {
		return false
	}
	if len(newPeers) == 0 {
		return true
	}
	if kind == ConversationKindGroup {
		for id := range oldPeers {
			if _, ok := newPeers[id]; ok {
				return false
			}
		}
		return true
	}
	if len(oldPeers) != len(newPeers) {
		return true
	}
	for id := range oldPeers {
		if _, ok := newPeers[id]; !ok {
			return true
		}
	}
	return false
}

// ListParticipants returns typed participant rows in stable identity ID order.
func (s *Store) ListParticipants(conversationID string) ([]ConversationParticipant, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+participantColumns+`
		 FROM conversation_participants
		 WHERE conversation_id = ?
		 ORDER BY identity_id`,
		conversationID,
	)
	if err != nil {
		return nil, fmt.Errorf("list participants for conversation %q: %w", conversationID, err)
	}
	participants, err := collectRows(rows, scanConversationParticipant)
	if err != nil {
		return nil, fmt.Errorf("list participants for conversation %q: %w", conversationID, err)
	}
	return participants, nil
}

func scanConversationParticipant(row rowScanner) (ConversationParticipant, error) {
	var participant ConversationParticipant
	err := row.Scan(
		&participant.AccountID,
		&participant.ConversationID,
		&participant.IdentityID,
		&participant.Role,
		&participant.DisplayName,
		&participant.IsActive,
		&participant.JoinedAtMS,
		&participant.LeftAtMS,
	)
	return participant, err
}

func classifyParticipantForeignKey(
	ctx context.Context,
	tx *sql.Tx,
	conversationAccountID string,
	identityID string,
) (error, error) {
	var identityAccountID string
	err := tx.QueryRowContext(
		ctx,
		`SELECT account_id FROM identities WHERE identity_id = ?`,
		identityID,
	).Scan(&identityAccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrOrphanParticipantIdentity, nil
	}
	if err != nil {
		return nil, err
	}
	if identityAccountID != conversationAccountID {
		return ErrCrossAccountParticipant, nil
	}
	return nil, nil
}

func invalidParticipantConstraintError(
	specific error,
	cause error,
	format string,
	args ...any,
) error {
	detail := fmt.Sprintf(format, args...)
	if specific == nil {
		return fmt.Errorf(
			"%w: %w: %s: %w",
			ErrInvalidConversationParticipant,
			ErrConstraintViolation,
			detail,
			cause,
		)
	}
	return fmt.Errorf(
		"%w: %w: %w: %s: %w",
		ErrInvalidConversationParticipant,
		ErrConstraintViolation,
		specific,
		detail,
		cause,
	)
}

func invalidParticipantError(specific error, format string, args ...any) error {
	detail := fmt.Sprintf(format, args...)
	if specific == nil {
		return fmt.Errorf(
			"%w: %w: %s",
			ErrInvalidConversationParticipant,
			ErrConstraintViolation,
			detail,
		)
	}
	return fmt.Errorf(
		"%w: %w: %w: %s",
		ErrInvalidConversationParticipant,
		ErrConstraintViolation,
		specific,
		detail,
	)
}
