package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// RunRepair handles "openmessage repair google-idspace ...",
// "openmessage repair whatsapp-lid ...", and
// "openmessage repair tmp-placeholders ...".
//
// A repair rewrites the store, so --apply refuses to run while the daemon
// holds the instance lock or answers on its API, and copies the store files
// aside first.
func RunRepair(logger zerolog.Logger, args ...string) error {
	target := ""
	if len(args) > 0 {
		target = args[0]
	}
	switch target {
	case "google-idspace":
		return runRepairGoogleIDSpace(context.Background(), logger, args[1:], os.Stdout, os.Stderr)
	case "whatsapp-lid":
		return runRepairWhatsAppLID(context.Background(), logger, args[1:], os.Stdout, os.Stderr)
	case "tmp-placeholders":
		return runRepairTmpPlaceholders(logger, args[1:], os.Stdout, os.Stderr)
	default:
		fmt.Fprintln(os.Stderr, "Usage: openmessage repair google-idspace --since <RFC3339|unix-ms> [--account google-primary] [--apply] [--json] [--report path]")
		fmt.Fprintln(os.Stderr, "       openmessage repair whatsapp-lid [--account whatsapp-primary] [--session path|''] [--desktop-db path|''] [--desktop-lid-db path|''] [--apply] [--json] [--report path]")
		fmt.Fprintln(os.Stderr, "       openmessage repair tmp-placeholders [--include-corroborated-sends] [--apply] [--json] [--report path]")
		return errors.New("repair: unknown target")
	}
}

type repairOutput struct {
	OK         bool                        `json:"ok"`
	Applied    bool                        `json:"applied"`
	BackupDir  string                      `json:"backup_dir,omitempty"`
	ReportPath string                      `json:"report_path,omitempty"`
	Report     *ingest.IDSpaceRepairReport `json:"report,omitempty"`
	Error      string                      `json:"error,omitempty"`
}

func runRepairGoogleIDSpace(ctx context.Context, logger zerolog.Logger, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("repair google-idspace", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		sinceFlag  string
		accountID  string
		apply      bool
		asJSON     bool
		reportPath string
		skipProbe  bool
		reference  string
	)
	fs.StringVar(&sinceFlag, "since", "", "row creation time from which rows are suspect (RFC3339 or unix milliseconds)")
	fs.StringVar(&reference, "reference", "", "path to a copy of store.sqlite3 taken before --since; restores titles/rosters overwritten by re-keyed conversation events")
	fs.StringVar(&accountID, "account", "google-primary", "v2 account id")
	fs.BoolVar(&apply, "apply", false, "apply the plan (default: dry run)")
	fs.BoolVar(&asJSON, "json", false, "write the report as JSON to stdout")
	fs.StringVar(&reportPath, "report", "", "also write the JSON report to this path")
	fs.BoolVar(&skipProbe, "skip-daemon-probe", false, "do not probe the daemon API before applying (tests only)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	sinceMS, err := parseSinceMS(sinceFlag)
	if err != nil {
		return err
	}

	dataDir := app.DefaultDataDir()
	if err := validateRepairReportPath(reportPath, dataDir, reference); err != nil {
		return err
	}
	store, storePath, release, err := openRepairStore(dataDir, "openmessage repair google-idspace", apply, skipProbe)
	if err != nil {
		return err
	}
	defer release()
	messages, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		return err
	}

	var referenceStore *sqlite.Store
	if reference != "" {
		if _, err := os.Stat(reference); err != nil {
			return fmt.Errorf("reference store %q: %w", reference, err)
		}
		var closeReference func()
		referenceStore, closeReference, err = openReferenceCopy(reference)
		if err != nil {
			return fmt.Errorf("open reference store: %w", err)
		}
		defer closeReference()
	}

	report, err := ingest.PlanGoogleIDSpaceRepair(ctx, store, messages, ingest.IDSpaceRepairOptions{
		AccountID: accountID,
		SinceMS:   sinceMS,
		Now:       time.Now,
		Reference: referenceStore,
	})
	if err != nil {
		return err
	}
	output := repairOutput{OK: true, Report: &report}

	if apply && len(report.Steps) > 0 {
		backupDir, err := backupRepairStore(dataDir, storePath)
		if err != nil {
			return err
		}
		output.BackupDir = backupDir
		if err := ingest.ApplyGoogleIDSpaceRepair(ctx, store, report, time.Now()); err != nil {
			return err
		}
		output.Applied = true
		logger.Info().Str("backup_dir", backupDir).Int("steps", len(report.Steps)).Msg("applied google id-space repair")
	}

	if reportPath != "" {
		if err := writeRepairReport(reportPath, output); err != nil {
			return err
		}
		output.ReportPath = reportPath
	}
	if asJSON {
		return json.NewEncoder(stdout).Encode(output)
	}
	writeRepairSummary(stdout, output)
	return nil
}

type tmpPlaceholderRepairOutput struct {
	OK         bool                         `json:"ok"`
	Applied    bool                         `json:"applied"`
	BackupDir  string                       `json:"backup_dir,omitempty"`
	ReportPath string                       `json:"report_path,omitempty"`
	Candidates []db.HistoricalTmpRepairPair `json:"candidates,omitempty"`
	Removed    int                          `json:"removed"`
	Error      string                       `json:"error,omitempty"`
}

func runRepairTmpPlaceholders(logger zerolog.Logger, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("repair tmp-placeholders", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		apply                 bool
		asJSON                bool
		reportPath            string
		skipProbe             bool
		includeSendWindowBool bool
	)
	fs.BoolVar(&apply, "apply", false, "apply the planned tmp_ placeholder repair (default: dry run)")
	fs.BoolVar(&asJSON, "json", false, "write the report as JSON to stdout")
	fs.StringVar(&reportPath, "report", "", "also write the JSON report to this path")
	fs.BoolVar(&skipProbe, "skip-daemon-probe", false, "do not probe the daemon API before applying (tests only)")
	fs.BoolVar(&includeSendWindowBool, "include-corroborated-sends", false, "also match unique pre-upgrade send-window pairs corroborated by outgoing_send_keys/scheduled_messages")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	dataDir := app.DefaultDataDir()
	dbPath := filepath.Join(dataDir, "messages.db")
	if err := validateRepairReportPath(reportPath, dataDir, dbPath); err != nil {
		return err
	}
	if err := ensureStoreNotTruncated(dbPath); err != nil {
		return fmt.Errorf("legacy store %q: %w", dbPath, err)
	}

	var (
		store     *db.Store
		lock      *instanceLock
		backupDir string
		err       error
	)
	if apply {
		if !skipProbe && daemonAnswers(defaultBackendProbeURL()) {
			return errors.New("the OpenMessage daemon is answering on its API; quit the app (park the watchdog first) before applying")
		}
		commit, _ := buildRevision()
		lock, err = acquireInstanceLock(filepath.Join(dataDir, instanceLockName), instanceLockRecord{
			PID:       os.Getpid(),
			Process:   "openmessage repair tmp-placeholders",
			StartedAt: time.Now().UTC().Format(time.RFC3339),
			Commit:    commit,
		})
		if err != nil {
			if errors.Is(err, errInstanceLockHeld) {
				return fmt.Errorf("another OpenMessage process holds the instance lock; quit the app before applying: %w", err)
			}
			return err
		}
		defer lock.Close()
		backupDir, err = createUniqueBackupDir(filepath.Join(dataDir, "repair-backups"))
		if err != nil {
			return fmt.Errorf("create backup dir before repair: %w", err)
		}
		if cerr := snapshotRepairStore(dbPath, backupDir); cerr != nil {
			return fmt.Errorf("back up legacy store before repair: %w", cerr)
		}
		store, err = db.New(dbPath)
		if err != nil {
			return fmt.Errorf("open legacy store: %w", clientStoreOpenError(err))
		}
		defer store.Close()
	} else {
		tmpDir, merr := os.MkdirTemp("", "openmessage-repair-tmp-")
		if merr != nil {
			return merr
		}
		defer os.RemoveAll(tmpDir)
		if cerr := snapshotRepairStore(dbPath, tmpDir); cerr != nil {
			return fmt.Errorf("copy legacy store for dry run: %w", cerr)
		}
		store, err = db.New(filepath.Join(tmpDir, filepath.Base(dbPath)))
		if err != nil {
			return fmt.Errorf("open legacy store snapshot: %w", err)
		}
		defer store.Close()
	}

	candidates, err := store.PlanTmpPlaceholderRepair(includeSendWindowBool)
	if err != nil {
		return err
	}
	output := tmpPlaceholderRepairOutput{
		OK:         true,
		Applied:    apply,
		BackupDir:  backupDir,
		Candidates: candidates,
		ReportPath: reportPath,
	}
	if apply && len(candidates) > 0 {
		removed, rerr := store.ApplyTmpPlaceholderRepair(candidates)
		if rerr != nil {
			return rerr
		}
		output.Removed = removed
		logger.Info().Str("backup_dir", backupDir).Int("removed", removed).Msg("applied tmp placeholder repair plan")
	}
	if reportPath != "" {
		if werr := writeRepairReport(reportPath, output); werr != nil {
			return werr
		}
	}
	if asJSON {
		return json.NewEncoder(stdout).Encode(output)
	}
	mode := "DRY RUN"
	if output.Applied {
		mode = "APPLIED"
	}
	fmt.Fprintf(stdout, "%s: matched %d tmp_ placeholder(s), removed %d\n", mode, len(output.Candidates), output.Removed)
	for _, c := range output.Candidates {
		if c.Kind != "" {
			fmt.Fprintf(stdout, "- [%s] conv=%s tmp=%s -> canon=%s ts=%d\n", c.Kind, c.ConversationID, c.PlaceholderID, c.CanonicalID, c.TimestampMS)
		} else {
			fmt.Fprintf(stdout, "- conv=%s tmp=%s -> canon=%s ts=%d\n", c.ConversationID, c.PlaceholderID, c.CanonicalID, c.TimestampMS)
		}
	}
	if output.BackupDir != "" {
		fmt.Fprintf(stdout, "backup: %s\n", output.BackupDir)
	}
	return nil
}

// openRepairStore opens the v2 store a repair plans over. Only an exclusive
// owner migrates the store: with apply it first checks the daemon is down and
// takes the instance lock, which release frees. A dry run may run beside the
// app, and a migration's write lock would stall the daemon's writes, so it
// opens the store without migrating.
func openRepairStore(dataDir, process string, apply, skipProbe bool) (*sqlite.Store, string, func(), error) {
	storePath := filepath.Join(dataDir, "v2", "store.sqlite3")
	if err := ensureStoreNotTruncated(storePath); err != nil {
		return nil, "", nil, fmt.Errorf("v2 store %q: %w", storePath, err)
	}
	var lock *instanceLock
	if apply {
		if !skipProbe && daemonAnswers(defaultBackendProbeURL()) {
			return nil, "", nil, errors.New("the OpenMessage daemon is answering on its API; quit the app (park the watchdog first) before applying")
		}
		commit, _ := buildRevision()
		var err error
		lock, err = acquireInstanceLock(filepath.Join(dataDir, instanceLockName), instanceLockRecord{
			PID:       os.Getpid(),
			Process:   process,
			StartedAt: time.Now().UTC().Format(time.RFC3339),
			Commit:    commit,
		})
		if err != nil {
			if errors.Is(err, errInstanceLockHeld) {
				return nil, "", nil, fmt.Errorf("another OpenMessage process holds the instance lock; quit the app before applying: %w", err)
			}
			return nil, "", nil, err
		}
	}
	var store *sqlite.Store
	var err error
	if apply {
		store, err = sqlite.Open(storePath)
	} else {
		store, err = sqlite.OpenWithoutMigrating(storePath)
	}
	if err != nil {
		if lock != nil {
			lock.Close()
		}
		return nil, "", nil, fmt.Errorf("open v2 store: %w", clientStoreOpenError(err))
	}
	return store, storePath, func() {
		store.Close()
		if lock != nil {
			lock.Close()
		}
	}, nil
}

// backupRepairStore snapshots the store transactionally to v2/repair-backups/<stamp>/.
func backupRepairStore(dataDir, storePath string) (string, error) {
	backupDir, err := createUniqueBackupDir(filepath.Join(dataDir, "v2", "repair-backups"))
	if err != nil {
		return "", fmt.Errorf("create v2 repair backup dir: %w", err)
	}
	if err := snapshotRepairStore(storePath, backupDir); err != nil {
		return "", fmt.Errorf("back up v2 store before repair: %w", err)
	}
	return backupDir, nil
}

var repairNow = time.Now

func createUniqueBackupDir(parentDir string) (string, error) {
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return "", err
	}
	stamp := repairNow().UTC().Format("20060102-150405")
	dir := filepath.Join(parentDir, stamp)
	err := os.Mkdir(dir, 0o700)
	if err == nil {
		return dir, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return os.MkdirTemp(parentDir, stamp+"-")
}

// ensureStoreNotTruncated mirrors compact's preflight guard so SQLite never
// opens a truncated main file (< 1 page) and deletes a non-empty WAL beside it.
func ensureStoreNotTruncated(storePath string) error {
	info, err := os.Stat(storePath)
	if err != nil {
		return err
	}
	if info.Size() < minSQLiteFileBytes {
		return errTruncatedStore
	}
	return nil
}

// snapshotRepairStore takes a transactionally consistent SQLite snapshot of
// storePath inside destDir via VACUUM INTO so WAL checkpoints cannot tear the copy.
func snapshotRepairStore(storePath, destDir string) error {
	if err := ensureStoreNotTruncated(storePath); err != nil {
		return err
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return err
	}
	destPath := filepath.Join(destDir, filepath.Base(storePath))
	if err := vacuumInto(context.Background(), storePath, destPath); err != nil {
		return err
	}
	return os.Chmod(destPath, 0o600)
}

func resolvePathThroughSymlinks(path string) (string, error) {
	return resolvePathThroughSymlinksDepth(path, 0)
}

func resolvePathThroughSymlinksDepth(path string, depth int) (string, error) {
	vol := filepath.VolumeName(path)
	rest := path[len(vol):]
	var cur string
	if strings.HasPrefix(rest, string(filepath.Separator)) || strings.HasPrefix(rest, "/") {
		cur = vol + string(filepath.Separator)
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			cur = resolved
		}
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		if resolved, rerr := filepath.EvalSymlinks(cwd); rerr == nil {
			cur = resolved
		} else {
			cur = cwd
		}
	}
	return walkSegmentsResolvingSymlinks(cur, rest, depth)
}

func walkSegmentsResolvingSymlinks(cur, rest string, depth int) (string, error) {
	for _, seg := range strings.FieldsFunc(rest, func(r rune) bool {
		return r == filepath.Separator || r == '/'
	}) {
		switch seg {
		case "", ".":
			continue
		case "..":
			if resolved, err := filepath.EvalSymlinks(cur); err == nil {
				cur = resolved
			}
			if parent := filepath.Dir(cur); parent != "" {
				cur = parent
			}
		default:
			next := filepath.Join(cur, seg)
			if resolved, err := filepath.EvalSymlinks(next); err == nil {
				cur = resolved
			} else if depth < 40 {
				if info, lerr := os.Lstat(next); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
					if target, rerr := os.Readlink(next); rerr == nil {
						if filepath.IsAbs(target) {
							resolvedTarget, derr := resolvePathThroughSymlinksDepth(target, depth+1)
							if derr != nil {
								return "", derr
							}
							cur = resolvedTarget
						} else {
							resolvedTarget, derr := walkSegmentsResolvingSymlinks(cur, target, depth+1)
							if derr != nil {
								return "", derr
							}
							cur = resolvedTarget
						}
						continue
					}
				}
				cur = next
			} else {
				cur = next
			}
		}
	}
	return filepath.Clean(cur), nil
}

func validateRepairReportPath(reportPath, dataDir string, extraStorePaths ...string) error {
	if strings.TrimSpace(reportPath) == "" {
		return nil
	}
	resolvedReport, err := resolvePathThroughSymlinks(reportPath)
	if err != nil {
		return fmt.Errorf("resolve --report path %q: %w", reportPath, err)
	}
	reportInfo, reportStatErr := os.Stat(resolvedReport)

	bases := []string{
		filepath.Join(dataDir, "messages.db"),
		filepath.Join(dataDir, "v2", "store.sqlite3"),
	}
	for _, extra := range extraStorePaths {
		if strings.TrimSpace(extra) != "" {
			bases = append(bases, extra)
		}
	}
	for _, base := range bases {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			candidate := base + suffix
			resolvedCandidate, cerr := resolvePathThroughSymlinks(candidate)
			if cerr == nil && resolvedCandidate == resolvedReport {
				return fmt.Errorf("--report path %q must not point to store file %q", reportPath, candidate)
			}
			if reportStatErr == nil {
				if candInfo, stErr := os.Stat(candidate); stErr == nil && os.SameFile(reportInfo, candInfo) {
					return fmt.Errorf("--report path %q must not point to store file %q", reportPath, candidate)
				}
			}
		}
	}
	return nil
}

func writeRepairReport(path string, output any) error {
	if err := validateRepairReportPath(path, app.DefaultDataDir()); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, payload, 0o600)
}

func writeRepairSummary(w io.Writer, output repairOutput) {
	r := output.Report
	mode := "DRY RUN"
	if output.Applied {
		mode = "APPLIED"
	}
	fmt.Fprintf(w, "%s: account %s, rows created since %s\n", mode, r.AccountID, time.UnixMilli(r.SinceMS).Local().Format(time.RFC3339))
	fmt.Fprintf(w, "candidate rows: %d in %d conversations\n", r.CandidateRows, len(r.Groups))
	fmt.Fprintf(w, "moves: %d  deletes: %d  rebinds: %d  mints: %d  drops: %d  restored: %d  ambiguous: %d\n",
		r.Moves, r.Deletes, r.Rebinds, r.Mints, r.Drops, r.Restored, r.Ambiguous)
	for _, restore := range r.Restores {
		fmt.Fprintf(w, "~ %-26s %s rid=%s title %q -> restored %q peers %v -> %v target=%s",
			restore.Verdict, restore.ConversationID, restore.RemoteConversationID, restore.LiveTitle, restore.ReferenceTitle,
			restore.LivePeers, restore.ReferencePeers, restore.TargetConversationID)
		if restore.Detail != "" {
			fmt.Fprintf(w, " [%s]", restore.Detail)
		}
		fmt.Fprintln(w)
	}
	for _, group := range r.Groups {
		fmt.Fprintf(w, "- %-26s %s rid=%s title=%q rows=%d senders=%v peers=%v",
			group.Verdict, group.ConversationID, group.RemoteConversationID, group.Title, group.Rows, group.Senders, group.Peers)
		if group.TargetConversationID != "" {
			fmt.Fprintf(w, " -> %s %q (moved %d, deleted %d)", group.TargetConversationID, group.TargetTitle, group.Moved, group.Deleted)
		} else if group.Deleted > 0 {
			fmt.Fprintf(w, " (deleted %d duplicates)", group.Deleted)
		}
		if group.Detail != "" {
			fmt.Fprintf(w, " [%s]", group.Detail)
		}
		fmt.Fprintln(w)
	}
	if output.BackupDir != "" {
		fmt.Fprintf(w, "backup: %s\n", output.BackupDir)
	}
}

func parseSinceMS(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("--since is required (RFC3339 or unix milliseconds)")
	}
	if ms, err := strconv.ParseInt(value, 10, 64); err == nil {
		if ms <= 0 {
			return 0, errors.New("--since must be positive")
		}
		return ms, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return 0, fmt.Errorf("--since %q is neither unix milliseconds nor RFC3339: %w", value, err)
	}
	return parsed.UnixMilli(), nil
}

func daemonAnswers(probeURL string) bool {
	client := &http.Client{Timeout: 750 * time.Millisecond}
	response, err := client.Get(probeURL)
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode == http.StatusOK
}

// openReferenceCopy opens a copy of the reference snapshot, migrated to this
// build's schema, and returns a func that closes it and removes the copy. The
// snapshot is often older than the build, and migrating it in place would
// rewrite the user's backup.
func openReferenceCopy(reference string) (*sqlite.Store, func(), error) {
	dir, err := os.MkdirTemp("", "openmessage-repair-reference-")
	if err != nil {
		return nil, nil, err
	}
	if err := copyStoreFiles(reference, dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, fmt.Errorf("copy reference store: %w", err)
	}
	store, err := sqlite.Open(filepath.Join(dir, filepath.Base(reference)))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	return store, func() {
		_ = store.Close()
		_ = os.RemoveAll(dir)
	}, nil
}

func copyStoreFiles(storePath, backupDir string) error {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		source := storePath + suffix
		payload, err := os.ReadFile(source)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(backupDir, filepath.Base(source)), payload, 0o600); err != nil {
			return err
		}
	}
	return nil
}
