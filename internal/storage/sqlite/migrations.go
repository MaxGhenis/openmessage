package sqlite

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"time"
)

const applicationID = 0x4F4D5347 // OMSG

// ErrMigrationChecksumMismatch indicates that an applied migration no longer
// matches the SQL embedded in this build.
var ErrMigrationChecksumMismatch = errors.New("sqlite migration checksum mismatch")

type migrationArguments func() ([]any, error)

type migration struct {
	version        int
	name           string
	upSQL          string
	checksumSHA256 string
	arguments      migrationArguments
}

type appliedMigration struct {
	version        int
	name           string
	checksumSHA256 string
}

//go:embed migrations/0001_storage_shell.sql
var migration0001SQL string

//go:embed migrations/0002_identity_graph.sql
var migration0002SQL string

//go:embed migrations/0003_attachments.sql
var migration0003SQL string

//go:embed migrations/0004_messages_inbox.sql
var migration0004SQL string

//go:embed migrations/0005_outbox.sql
var migration0005SQL string

//go:embed migrations/0006_outbox_attachments.sql
var migration0006SQL string

//go:embed migrations/0007_reactions_read.sql
var migration0007SQL string

//go:embed migrations/0008_message_attachments.sql
var migration0008SQL string

//go:embed migrations/0009_outbox_send_again.sql
var migration0009SQL string

//go:embed migrations/0010_reactions.sql
var migration0010SQL string

//go:embed migrations/0011_read_path_indexes.sql
var migration0011SQL string

//go:embed migrations/0012_outbox_expiry.sql
var migration0012SQL string

var embeddedMigrations = []migration{
	newMigration(1, "storage_shell", migration0001SQL, newStorageShellArguments),
	newMigration(2, "identity_graph", migration0002SQL, nil),
	newMigration(3, "attachments", migration0003SQL, nil),
	newMigration(4, "messages_inbox", migration0004SQL, nil),
	newMigration(5, "outbox", migration0005SQL, nil),
	newMigration(6, "outbox_attachments", migration0006SQL, nil),
	newMigration(7, "reactions_read", migration0007SQL, nil),
	newMigration(8, "message_attachments", migration0008SQL, nil),
	newMigration(9, "outbox_send_again", migration0009SQL, nil),
	newMigration(10, "reactions", migration0010SQL, nil),
	newMigration(11, "read_path_indexes", migration0011SQL, nil),
	newMigration(12, "outbox_expiry", migration0012SQL, nil),
}

func newMigration(
	version int,
	name string,
	upSQL string,
	arguments migrationArguments,
) migration {
	sum := sha256.Sum256([]byte(upSQL))
	return migration{
		version:        version,
		name:           name,
		upSQL:          upSQL,
		checksumSHA256: hex.EncodeToString(sum[:]),
		arguments:      arguments,
	}
}

// runMigrations applies every pending migration, one transaction each, with
// foreign-key enforcement off.
//
// SQLite ignores PRAGMA foreign_keys inside a transaction, and with
// enforcement on, DROP TABLE runs an implicit DELETE that fires every child's
// ON DELETE action. A table rebuild of a parent (CREATE new, INSERT SELECT,
// DROP old, RENAME new) would then cascade-delete its children, or fail on a
// NO ACTION child, and foreign_key_check would still pass because the orphans
// are gone. So the runner follows SQLite's documented procedure for schema
// changes (https://www.sqlite.org/lang_altertable.html#otheralter): it runs
// the migrations on a dedicated connection whose enforcement it turned off
// before BEGIN. Each migration is checked with foreign_key_check, and for FKs
// whose parent table no longer exists, before its COMMIT.
//
// For migration authors, this means:
//   - Rebuild a table in the documented order: CREATE the new table, copy
//     rows into it, DROP the old one, RENAME the new one, recreate indexes.
//     Child rows survive because nothing cascades.
//   - Don't rely on ON DELETE CASCADE or SET NULL. They don't fire, so a
//     migration that deletes parent rows must delete or repoint the children
//     itself. If it doesn't, the orphans fail the check and the migration
//     rolls back, so a missing FK action fails loudly instead of an FK
//     action deleting rows silently.
func runMigrations(ctx context.Context, db *sql.DB, migrations []migration) error {
	if err := validateMigrationList(migrations); err != nil {
		return err
	}
	return withForeignKeysOff(ctx, db, func(conn *sql.Conn) error {
		return applyPendingMigrations(ctx, conn, migrations)
	})
}

// withForeignKeysOff runs fn on a dedicated connection with foreign-key
// enforcement off. Afterwards the connection is closed rather than returned to
// the pool, so nothing fn left on it (enforcement off, TEMP tables, other
// connection pragmas, a raw BEGIN left open) reaches later queries. fn must
// finish every *sql.Tx it begins: database/sql holds a connection with an
// open Tx until the Tx ends, so closing would block.
func withForeignKeysOff(ctx context.Context, db *sql.DB, fn func(*sql.Conn) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("pin migration connection: %w", err)
	}
	defer func() {
		// Raw closes the driver connection instead of pooling it when f
		// returns driver.ErrBadConn.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}()

	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return fmt.Errorf("disable sqlite foreign keys on migration connection: %w", err)
	}
	var enabled int
	if err := conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&enabled); err != nil {
		return fmt.Errorf("read sqlite foreign_keys on migration connection: %w", err)
	}
	if enabled != 0 {
		return fmt.Errorf("disable sqlite foreign keys on migration connection: still %d", enabled)
	}
	return fn(conn)
}

func applyPendingMigrations(ctx context.Context, conn *sql.Conn, migrations []migration) error {
	for {
		done, err := applyNextMigration(ctx, conn, migrations)
		if err != nil || done {
			return err
		}
	}
}

// applyNextMigration validates the ledger and applies the next pending
// migration in one transaction. It reports done when nothing was pending or
// it applied the last migration.
func applyNextMigration(ctx context.Context, conn *sql.Conn, migrations []migration) (bool, error) {
	// storeDSN configures writable transactions as BEGIN IMMEDIATE. Reading
	// and validating the ledger after BeginTx prevents concurrent Open calls
	// from both deciding that the same migration is pending.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin migration transaction: %w", err)
	}
	// A no-op after Commit. Otherwise it ends the Tx on every early return or
	// panic, which withForeignKeysOff needs in order to close the connection.
	defer tx.Rollback()

	applied, ledgerExists, err := readAppliedMigrations(ctx, tx)
	if err != nil {
		return false, err
	}
	if err := validateDatabaseState(ctx, tx, ledgerExists, applied, migrations); err != nil {
		return false, err
	}

	if len(applied) == len(migrations) {
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit migration verification: %w", err)
		}
		return true, nil
	}

	next := migrations[len(applied)]
	if err := applyMigration(ctx, tx, next); err != nil {
		return false, fmt.Errorf("apply migration %04d %q: %w", next.version, next.name, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit migration %04d %q: %w", next.version, next.name, err)
	}
	return len(applied)+1 == len(migrations), nil
}

func validateMigrationList(migrations []migration) error {
	seenNames := make(map[string]struct{}, len(migrations))
	for i, migration := range migrations {
		wantVersion := i + 1
		if migration.version != wantVersion {
			return fmt.Errorf(
				"invalid embedded migration order: index %d has version %d, want %d",
				i,
				migration.version,
				wantVersion,
			)
		}
		if strings.TrimSpace(migration.name) == "" {
			return fmt.Errorf("invalid embedded migration %04d: name is empty", migration.version)
		}
		if _, exists := seenNames[migration.name]; exists {
			return fmt.Errorf("invalid embedded migration %04d: duplicate name %q", migration.version, migration.name)
		}
		seenNames[migration.name] = struct{}{}
		if strings.TrimSpace(migration.upSQL) == "" {
			return fmt.Errorf("invalid embedded migration %04d %q: SQL is empty", migration.version, migration.name)
		}

		sum := sha256.Sum256([]byte(migration.upSQL))
		checksum := hex.EncodeToString(sum[:])
		if migration.checksumSHA256 != checksum {
			return fmt.Errorf("invalid embedded migration %04d %q: checksum is stale", migration.version, migration.name)
		}
	}
	return nil
}

func readAppliedMigrations(
	ctx context.Context,
	tx *sql.Tx,
) ([]appliedMigration, bool, error) {
	var ledgerExists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM sqlite_schema
			WHERE type = 'table' AND name = 'schema_migrations'
		)
	`).Scan(&ledgerExists); err != nil {
		return nil, false, fmt.Errorf("inspect migration ledger: %w", err)
	}
	if !ledgerExists {
		return nil, false, nil
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT version, name, checksum_sha256
		FROM schema_migrations
		ORDER BY version
	`)
	if err != nil {
		return nil, true, fmt.Errorf("read migration ledger: %w", err)
	}
	defer rows.Close()

	var applied []appliedMigration
	for rows.Next() {
		var migration appliedMigration
		if err := rows.Scan(
			&migration.version,
			&migration.name,
			&migration.checksumSHA256,
		); err != nil {
			return nil, true, fmt.Errorf("scan migration ledger: %w", err)
		}
		applied = append(applied, migration)
	}
	if err := rows.Err(); err != nil {
		return nil, true, fmt.Errorf("iterate migration ledger: %w", err)
	}
	return applied, true, nil
}

// validateDatabaseState is the owner's (migrating open's) compatibility rule.
// A blank database is acceptable because the owner provisions it; otherwise
// it is classifyLedger with a minimum of one, the same rule the read-only
// client applies with MinClientReadSchemaVersion, so the two cannot drift.
func validateDatabaseState(
	ctx context.Context,
	tx *sql.Tx,
	ledgerExists bool,
	applied []appliedMigration,
	migrations []migration,
) error {
	if !ledgerExists {
		return validateBlankDatabase(ctx, tx)
	}
	userVersion, gotApplicationID, err := readVersionPragmas(ctx, tx)
	if err != nil {
		return err
	}
	_, err = classifyLedger(ledgerSnapshot{
		ledgerExists:  true,
		applied:       applied,
		userVersion:   userVersion,
		applicationID: gotApplicationID,
	}, migrations, 1)
	return err
}

// ledgerSnapshot is everything the schema-compatibility rule reads from a
// store, captured inside one read transaction.
type ledgerSnapshot struct {
	ledgerExists  bool
	applied       []appliedMigration
	userVersion   int
	applicationID int
}

// classifyLedger is the pure schema-compatibility rule shared by the owner
// (validateDatabaseState, minVersion 1) and the read-only client
// (OpenReadOnly, MinClientReadSchemaVersion). It accepts only a ledger that is
// a contiguous, name- and checksum-matching prefix of known whose last version
// equals user_version, with this lineage's application_id, and returns that
// version. Every other state returns a schemaError whose class is
// ErrSchemaNewer (ledger longer than known), ErrSchemaTooOld (valid prefix
// below minVersion), or ErrLedgerMismatch (anything else).
func classifyLedger(snapshot ledgerSnapshot, known []migration, minVersion int) (int, error) {
	if !snapshot.ledgerExists {
		return 0, schemaErrorf(ErrLedgerMismatch, "database has no migration ledger")
	}
	applied := snapshot.applied
	if len(applied) == 0 {
		return 0, schemaErrorf(ErrLedgerMismatch, "migration ledger exists without migration 0001")
	}
	latest := applied[len(applied)-1].version
	if len(applied) > len(known) {
		return latest, schemaErrorf(
			ErrSchemaNewer,
			"database schema version %d is newer than supported version %d",
			latest,
			len(known),
		)
	}

	for i, recorded := range applied {
		expectedVersion := i + 1
		if recorded.version != expectedVersion {
			return 0, schemaErrorf(
				ErrLedgerMismatch,
				"migration ledger is not contiguous: got version %d at position %d, want %d",
				recorded.version,
				i,
				expectedVersion,
			)
		}
		expected := known[i]
		if recorded.name != expected.name {
			return 0, schemaErrorf(
				ErrLedgerMismatch,
				"migration %04d name mismatch: recorded %q, embedded %q",
				recorded.version,
				recorded.name,
				expected.name,
			)
		}
		if recorded.checksumSHA256 != expected.checksumSHA256 {
			return 0, schemaErrorf(
				ErrLedgerMismatch,
				"migration %04d %q: %w: recorded %s, embedded %s",
				recorded.version,
				recorded.name,
				ErrMigrationChecksumMismatch,
				recorded.checksumSHA256,
				expected.checksumSHA256,
			)
		}
	}

	if snapshot.userVersion != latest {
		return 0, schemaErrorf(
			ErrLedgerMismatch,
			"sqlite user_version mismatch: got %d, migration ledger is at %d",
			snapshot.userVersion,
			latest,
		)
	}
	if snapshot.applicationID != applicationID {
		return 0, schemaErrorf(
			ErrLedgerMismatch,
			"sqlite application_id mismatch: got %#x, want %#x",
			snapshot.applicationID,
			applicationID,
		)
	}
	if latest < minVersion {
		return latest, schemaErrorf(
			ErrSchemaTooOld,
			"database schema version %d is older than the minimum version %d this reader supports",
			latest,
			minVersion,
		)
	}
	return latest, nil
}

func readVersionPragmas(ctx context.Context, tx *sql.Tx) (userVersion, applicationID int, err error) {
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&userVersion); err != nil {
		return 0, 0, fmt.Errorf("read sqlite user_version: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&applicationID); err != nil {
		return 0, 0, fmt.Errorf("read sqlite application_id: %w", err)
	}
	return userVersion, applicationID, nil
}

func validateBlankDatabase(ctx context.Context, tx *sql.Tx) error {
	var objectName string
	err := tx.QueryRowContext(ctx, `
		SELECT name
		FROM sqlite_schema
		WHERE name NOT LIKE 'sqlite_%'
		ORDER BY name
		LIMIT 1
	`).Scan(&objectName)
	switch {
	case err == nil:
		return fmt.Errorf("database has object %q but no migration ledger", objectName)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("inspect blank sqlite schema: %w", err)
	}

	var userVersion int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&userVersion); err != nil {
		return fmt.Errorf("read sqlite user_version: %w", err)
	}
	if userVersion != 0 {
		return fmt.Errorf("database has user_version %d but no migration ledger", userVersion)
	}

	var gotApplicationID int
	if err := tx.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&gotApplicationID); err != nil {
		return fmt.Errorf("read sqlite application_id: %w", err)
	}
	if gotApplicationID != 0 {
		return fmt.Errorf("database has application_id %#x but no migration ledger", gotApplicationID)
	}
	return nil
}

func applyMigration(ctx context.Context, tx *sql.Tx, migration migration) error {
	var arguments []any
	if migration.arguments != nil {
		var err error
		arguments, err = migration.arguments()
		if err != nil {
			return fmt.Errorf("prepare migration arguments: %w", err)
		}
	}

	started := time.Now()
	if _, err := tx.ExecContext(ctx, migration.upSQL, arguments...); err != nil {
		return fmt.Errorf("execute SQL: %w", err)
	}
	if err := checkForeignKeys(ctx, tx); err != nil {
		return err
	}
	if err := checkForeignKeyParentsExist(ctx, tx); err != nil {
		return err
	}
	executionMS := time.Since(started).Milliseconds()
	appliedAtMS := time.Now().UnixMilli()
	if appliedAtMS <= 0 {
		return fmt.Errorf("current Unix time is not positive")
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO schema_migrations (
			version,
			name,
			checksum_sha256,
			applied_at_ms,
			app_version,
			execution_ms
		) VALUES (?, ?, ?, ?, ?, ?)
	`,
		migration.version,
		migration.name,
		migration.checksumSHA256,
		appliedAtMS,
		currentAppVersion(),
		executionMS,
	); err != nil {
		return fmt.Errorf("record migration ledger row: %w", err)
	}

	if _, err := tx.ExecContext(
		ctx,
		fmt.Sprintf("PRAGMA user_version = %d", migration.version),
	); err != nil {
		return fmt.Errorf("set sqlite user_version: %w", err)
	}
	return nil
}

func checkForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("run sqlite foreign_key_check: %w", err)
	}

	if rows.Next() {
		var table string
		var rowID sql.NullInt64
		var parent string
		var foreignKeyID int
		if err := rows.Scan(&table, &rowID, &parent, &foreignKeyID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan sqlite foreign_key_check result: %w", err)
		}
		_ = rows.Close()
		return fmt.Errorf(
			"sqlite foreign_key_check failed: table=%q rowid=%v parent=%q foreign_key=%d",
			table,
			rowID,
			parent,
			foreignKeyID,
		)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate sqlite foreign_key_check: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close sqlite foreign_key_check: %w", err)
	}
	return nil
}

// checkForeignKeyParentsExist fails if any foreign key in the main schema
// names a parent table that doesn't exist there. foreign_key_check reports
// such a key only for child rows that hold a non-NULL value, so a migration
// that drops a parent table with no surviving child rows would otherwise
// pass. Both lookups name the main schema so a TEMP table of the same name
// can't stand in for a child or a parent.
func checkForeignKeyParentsExist(ctx context.Context, tx *sql.Tx) error {
	var child, parent string
	err := tx.QueryRowContext(ctx, `
		SELECT child.name, fk."table"
		FROM main.sqlite_schema AS child
		JOIN pragma_foreign_key_list(child.name, 'main') AS fk
		WHERE child.type = 'table'
		  AND NOT EXISTS (
			SELECT 1
			FROM main.sqlite_schema AS parent
			WHERE parent.type = 'table'
			  AND lower(parent.name) = lower(fk."table")
		  )
		ORDER BY child.name, fk.id
		LIMIT 1
	`).Scan(&child, &parent)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("inspect sqlite foreign key parents: %w", err)
	default:
		return fmt.Errorf("sqlite foreign key on table %q references missing table %q", child, parent)
	}
}

func newStorageShellArguments() ([]any, error) {
	id, err := randomStoreInstanceID()
	if err != nil {
		return nil, err
	}
	createdAtMS := time.Now().UnixMilli()
	if createdAtMS <= 0 {
		return nil, fmt.Errorf("current Unix time is not positive")
	}
	return []any{
		sql.Named("store_instance_id", id),
		sql.Named("created_at_ms", createdAtMS),
	}, nil
}

func randomStoreInstanceID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate store instance ID: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func currentAppVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok &&
		info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}
