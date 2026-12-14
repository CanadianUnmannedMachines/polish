// Package store persists polish state in SQLite.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Run statuses.
const (
	StatusQueued        = "queued"
	StatusInstalling    = "installing"
	StatusUnsupportedOS = "unsupported_os"
	StatusInstallFailed = "install_failed"
	StatusLaunched      = "launched"
	StatusRunning       = "running"
	StatusPassed        = "passed"
	StatusFailed        = "failed"
	StatusCrashed       = "crashed"
	StatusHung          = "hung"
	StatusTimeout       = "timeout"
	StatusError         = "error"
	StatusCancelled     = "cancelled"
)

// Run triggers.
const (
	TriggerNewVersion = "new_version"
	TriggerRetest     = "retest"
)

// Active reports whether a run in status s is still queued or in progress.
func Active(s string) bool {
	switch s {
	case StatusQueued, StatusInstalling, StatusLaunched, StatusRunning:
		return true
	}
	return false
}

var activeStatusesSQL = "'queued','installing','launched','running'"

type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the database at path. Use ":memory:" for
// tests.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)"
	if path != ":memory:" {
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serialises writers and makes :memory: work.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE name = ?`, name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		b, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(b)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (name, applied_at) VALUES (?, ?)`, name, ms(time.Now())); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

// ---------------------------------------------------------------- devices

type Device struct {
	Serial         string
	Label          string
	Model          string
	AndroidRelease string
	SDKInt         int
	Online         bool
	LastSeen       time.Time
}

// Name is the label if set, otherwise the model and serial.
func (d Device) Name() string {
	if d.Label != "" {
		return d.Label
	}
	if d.Model != "" {
		return d.Model
	}
	return d.Serial
}

func (s *Store) UpsertDevice(ctx context.Context, d Device) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO devices (serial, label, model, android_release, sdk_int, online, last_seen)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (serial) DO UPDATE SET
  label = excluded.label, model = excluded.model, android_release = excluded.android_release,
  sdk_int = excluded.sdk_int, online = excluded.online, last_seen = excluded.last_seen`,
		d.Serial, d.Label, d.Model, d.AndroidRelease, d.SDKInt, d.Online, ms(d.LastSeen))
	return err
}

func (s *Store) SetDeviceOnline(ctx context.Context, serial string, online bool) error {
	q := `UPDATE devices SET online = ? WHERE serial = ?`
	args := []any{online, serial}
	if online {
		q = `UPDATE devices SET online = ?, last_seen = ? WHERE serial = ?`
		args = []any{online, ms(time.Now()), serial}
	}
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

const deviceCols = `serial, label, model, android_release, sdk_int, online, last_seen`

func scanDevice(sc interface{ Scan(...any) error }) (Device, error) {
	var d Device
	var last int64
	err := sc.Scan(&d.Serial, &d.Label, &d.Model, &d.AndroidRelease, &d.SDKInt, &d.Online, &last)
	d.LastSeen = fromMS(last)
	return d, err
}

// ListDevices returns all devices ordered by SDK level, newest first.
func (s *Store) ListDevices(ctx context.Context) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceCols+` FROM devices ORDER BY sdk_int DESC, serial`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) GetDevice(ctx context.Context, serial string) (Device, error) {
	return scanDevice(s.db.QueryRowContext(ctx, `SELECT `+deviceCols+` FROM devices WHERE serial = ?`, serial))
}

// ---------------------------------------------------------- app versions

type AppVersion struct {
	ID          int64
	Package     string
	BrowserName string
	VersionName string
	VersionCode int64
	MinSDK      int
	Path        string
	DetectedAt  time.Time
}

const avCols = `id, package, browser_name, version_name, version_code, min_sdk, path, detected_at`

func scanAV(sc interface{ Scan(...any) error }) (AppVersion, error) {
	var a AppVersion
	var det int64
	err := sc.Scan(&a.ID, &a.Package, &a.BrowserName, &a.VersionName, &a.VersionCode, &a.MinSDK, &a.Path, &det)
	a.DetectedAt = fromMS(det)
	return a, err
}

// InsertAppVersion records a new version. created is false (and the stored
// row is returned) if (package, version_code) already exists.
func (s *Store) InsertAppVersion(ctx context.Context, a AppVersion) (AppVersion, bool, error) {
	if a.DetectedAt.IsZero() {
		a.DetectedAt = time.Now()
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO app_versions (package, browser_name, version_name, version_code, min_sdk, path, detected_at)
VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (package, version_code) DO NOTHING`,
		a.Package, a.BrowserName, a.VersionName, a.VersionCode, a.MinSDK, a.Path, ms(a.DetectedAt))
	if err != nil {
		return a, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		existing, err := s.AppVersionByCode(ctx, a.Package, a.VersionCode)
		return existing, false, err
	}
	a.ID, err = res.LastInsertId()
	return a, true, err
}

func (s *Store) HasAppVersion(ctx context.Context, pkg string, code int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_versions WHERE package = ? AND version_code = ?`, pkg, code).Scan(&n)
	return n > 0, err
}

func (s *Store) AppVersion(ctx context.Context, id int64) (AppVersion, error) {
	return scanAV(s.db.QueryRowContext(ctx, `SELECT `+avCols+` FROM app_versions WHERE id = ?`, id))
}

func (s *Store) AppVersionByCode(ctx context.Context, pkg string, code int64) (AppVersion, error) {
	return scanAV(s.db.QueryRowContext(ctx, `SELECT `+avCols+` FROM app_versions WHERE package = ? AND version_code = ?`, pkg, code))
}

func (s *Store) LatestAppVersion(ctx context.Context, pkg string) (AppVersion, error) {
	return scanAV(s.db.QueryRowContext(ctx, `SELECT `+avCols+` FROM app_versions WHERE package = ? ORDER BY version_code DESC LIMIT 1`, pkg))
}

// ListAppVersions returns versions newest first, optionally for one package.
func (s *Store) ListAppVersions(ctx context.Context, pkg string, limit int) ([]AppVersion, error) {
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT ` + avCols + ` FROM app_versions`
	var args []any
	if pkg != "" {
		q += ` WHERE package = ?`
		args = append(args, pkg)
	}
	q += ` ORDER BY detected_at DESC, version_code DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppVersion
	for rows.Next() {
		a, err := scanAV(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

type Package struct {
	Package     string
	BrowserName string
	Versions    int
}

func (s *Store) ListPackages(ctx context.Context) ([]Package, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT package, MAX(browser_name), COUNT(*) FROM app_versions GROUP BY package ORDER BY MAX(browser_name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Package
	for rows.Next() {
		var p Package
		if err := rows.Scan(&p.Package, &p.BrowserName, &p.Versions); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ runs

type Run struct {
	ID            int64
	BatchID       string
	AppVersionID  int64
	DeviceSerial  string
	Trigger       string
	Reason        string
	Reinstall     bool
	Iteration     int
	Iterations    int
	Status        string
	Detail        string
	UserAgent     string
	ChromeVersion string
	Total         int
	Passed        int
	Failed        int
	Skipped       int
	Env           string
	Summary       string
	CreatedAt     time.Time
	StartedAt     time.Time
	FinishedAt    time.Time
	LastEventAt   time.Time

	// Joined fields.
	Package        string
	BrowserName    string
	VersionName    string
	VersionCode    int64
	MinSDK         int
	DeviceLabel    string
	DeviceModel    string
	AndroidRelease string
	SDKInt         int
}

func (r Run) DeviceName() string {
	return Device{Serial: r.DeviceSerial, Label: r.DeviceLabel, Model: r.DeviceModel}.Name()
}

func (r Run) Active() bool { return Active(r.Status) }

func (r Run) Duration() time.Duration {
	if r.StartedAt.IsZero() {
		return 0
	}
	end := r.FinishedAt
	if end.IsZero() {
		end = time.Now()
	}
	return end.Sub(r.StartedAt).Round(time.Second)
}

const runSelect = `
SELECT r.id, r.batch_id, r.app_version_id, r.device_serial, r.trigger, r.reason, r.reinstall, r.iteration, r.iterations, r.status, r.detail,
       r.user_agent, r.chrome_version, r.total, r.passed, r.failed, r.skipped, r.env, r.summary,
       r.created_at, r.started_at, r.finished_at, r.last_event_at,
       av.package, av.browser_name, av.version_name, av.version_code, av.min_sdk,
       COALESCE(d.label, ''), COALESCE(d.model, ''), COALESCE(d.android_release, ''), COALESCE(d.sdk_int, 0)
FROM runs r
JOIN app_versions av ON av.id = r.app_version_id
LEFT JOIN devices d ON d.serial = r.device_serial`

func scanRun(sc interface{ Scan(...any) error }) (Run, error) {
	var r Run
	var c, st, fin, last int64
	err := sc.Scan(&r.ID, &r.BatchID, &r.AppVersionID, &r.DeviceSerial, &r.Trigger, &r.Reason, &r.Reinstall, &r.Iteration, &r.Iterations, &r.Status, &r.Detail,
		&r.UserAgent, &r.ChromeVersion, &r.Total, &r.Passed, &r.Failed, &r.Skipped, &r.Env, &r.Summary,
		&c, &st, &fin, &last,
		&r.Package, &r.BrowserName, &r.VersionName, &r.VersionCode, &r.MinSDK,
		&r.DeviceLabel, &r.DeviceModel, &r.AndroidRelease, &r.SDKInt)
	r.CreatedAt, r.StartedAt, r.FinishedAt, r.LastEventAt = fromMS(c), fromMS(st), fromMS(fin), fromMS(last)
	return r, err
}

// ErrActiveRun is returned by CreateRun when the same app version already has
// a queued or in-progress run on the device.
var ErrActiveRun = errors.New("a run for this version is already queued or running on this device")

// CreateRun inserts a single queued run (one iteration).
func (s *Store) CreateRun(ctx context.Context, r Run) (int64, error) {
	r.Iterations = 1
	ids, err := s.CreateRuns(ctx, r)
	if err != nil {
		return 0, err
	}
	return ids[0], nil
}

// CreateRuns inserts r.Iterations queued runs (iterations 1..N) for one
// device in one transaction. It refuses with ErrActiveRun if the device
// already has an active run for the same version in another batch.
func (s *Store) CreateRuns(ctx context.Context, r Run) ([]int64, error) {
	if r.Iterations < 1 {
		r.Iterations = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE app_version_id = ? AND device_serial = ? AND batch_id != ? AND status IN (`+activeStatusesSQL+`)`,
		r.AppVersionID, r.DeviceSerial, r.BatchID).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, ErrActiveRun
	}
	if r.Status == "" {
		r.Status = StatusQueued
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO runs (batch_id, app_version_id, device_serial, trigger, reason, reinstall, iteration, iterations, status, detail, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	now := ms(time.Now())
	ids := make([]int64, 0, r.Iterations)
	for i := 1; i <= r.Iterations; i++ {
		res, err := stmt.ExecContext(ctx, r.BatchID, r.AppVersionID, r.DeviceSerial, r.Trigger, r.Reason, r.Reinstall && i == 1, i, r.Iterations, r.Status, r.Detail, now)
		if err != nil {
			return nil, err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, tx.Commit()
}

// CancelBatch cancels the queued runs of a batch (optionally only on one
// device). Runs already in progress finish normally.
func (s *Store) CancelBatch(ctx context.Context, batchID, serial, detail string) (int64, error) {
	if detail == "" {
		detail = "cancelled"
	}
	q := `UPDATE runs SET status = ?, detail = ?, finished_at = ? WHERE batch_id = ? AND status = ?`
	args := []any{StatusCancelled, detail, ms(time.Now()), batchID, StatusQueued}
	if serial != "" {
		q += ` AND device_serial = ?`
		args = append(args, serial)
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteEvents removes the raw callback payloads of a run (parsed tests,
// logs and crashes are kept).
func (s *Store) DeleteEvents(ctx context.Context, runID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM run_events WHERE run_id = ?`, runID)
	return err
}

func (s *Store) GetRun(ctx context.Context, id int64) (Run, error) {
	return scanRun(s.db.QueryRowContext(ctx, runSelect+` WHERE r.id = ?`, id))
}

// SetRunStatus moves an active run to a new status. Finished runs are not
// touched; ok reports whether the row changed.
func (s *Store) SetRunStatus(ctx context.Context, id int64, status, detail string) (bool, error) {
	now := ms(time.Now())
	q := `UPDATE runs SET status = ?, detail = CASE WHEN ? = '' THEN detail ELSE ? END`
	args := []any{status, detail, detail}
	switch {
	case status == StatusInstalling:
		q += `, started_at = CASE WHEN started_at = 0 THEN ? ELSE started_at END`
		args = append(args, now)
	case !Active(status):
		q += `, finished_at = ?, started_at = CASE WHEN started_at = 0 THEN ? ELSE started_at END`
		args = append(args, now, now)
	}
	q += ` WHERE id = ? AND status IN (` + activeStatusesSQL + `)`
	args = append(args, id)
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// TouchRun records that the page reported in (heartbeat tracking).
func (s *Store) TouchRun(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET last_event_at = ? WHERE id = ?`, ms(time.Now()), id)
	return err
}

func (s *Store) SetRunEnv(ctx context.Context, id int64, userAgent, chromeVersion, env string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE runs SET
  user_agent = CASE WHEN ? = '' THEN user_agent ELSE ? END,
  chrome_version = CASE WHEN ? = '' THEN chrome_version ELSE ? END,
  env = CASE WHEN ? = '' THEN env ELSE ? END
WHERE id = ?`, userAgent, userAgent, chromeVersion, chromeVersion, env, env, id)
	return err
}

// SetRunSummary stores the final summary counts. If counts are zero they are
// derived from test_results.
func (s *Store) SetRunSummary(ctx context.Context, id int64, total, passed, failed, skipped int, summary string) error {
	if total == 0 {
		if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(SUM(status = 'pass'), 0),
       COALESCE(SUM(status IN ('fail','error')), 0),
       COALESCE(SUM(status = 'skip'), 0)
FROM test_results WHERE run_id = ?`, id).Scan(&total, &passed, &failed, &skipped); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET total = ?, passed = ?, failed = ?, skipped = ?, summary = ? WHERE id = ?`,
		total, passed, failed, skipped, summary, id)
	return err
}

// RefreshRunCounts derives counts from streamed test results (used while a
// run is in progress or when it crashes before sending its result).
func (s *Store) RefreshRunCounts(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE runs SET
  total   = (SELECT COUNT(*) FROM test_results WHERE run_id = runs.id),
  passed  = (SELECT COUNT(*) FROM test_results WHERE run_id = runs.id AND status = 'pass'),
  failed  = (SELECT COUNT(*) FROM test_results WHERE run_id = runs.id AND status IN ('fail','error')),
  skipped = (SELECT COUNT(*) FROM test_results WHERE run_id = runs.id AND status = 'skip')
WHERE id = ? AND summary = ''`, id)
	return err
}

type RunFilter struct {
	Package string
	Status  string
	Device  string
	BatchID string
	// Problems limits to runs that finished without passing (cancelled
	// runs excluded).
	Problems bool
	Limit    int
}

func (s *Store) ListRuns(ctx context.Context, f RunFilter) ([]Run, error) {
	var where []string
	var args []any
	if f.Package != "" {
		where = append(where, "av.package = ?")
		args = append(args, f.Package)
	}
	if f.Status != "" {
		where = append(where, "r.status = ?")
		args = append(args, f.Status)
	}
	if f.Device != "" {
		where = append(where, "r.device_serial = ?")
		args = append(args, f.Device)
	}
	if f.BatchID != "" {
		where = append(where, "r.batch_id = ?")
		args = append(args, f.BatchID)
	}
	if f.Problems {
		where = append(where, "r.status NOT IN ('passed','cancelled',"+activeStatusesSQL+")")
	}
	q := runSelect
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	q += " ORDER BY r.id DESC LIMIT ?"
	args = append(args, f.Limit)
	return s.queryRuns(ctx, q, args...)
}

func (s *Store) queryRuns(ctx context.Context, q string, args ...any) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestRuns returns the newest run for every (app version, device) pair of
// the given app versions.
func (s *Store) LatestRuns(ctx context.Context, appVersionIDs []int64) ([]Run, error) {
	if len(appVersionIDs) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(appVersionIDs)), ",")
	args := make([]any, len(appVersionIDs))
	for i, id := range appVersionIDs {
		args[i] = id
	}
	return s.queryRuns(ctx, runSelect+`
WHERE r.id IN (SELECT MAX(id) FROM runs WHERE app_version_id IN (`+ph+`) GROUP BY app_version_id, device_serial)`, args...)
}

func (s *Store) CountActiveRuns(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE status IN (`+activeStatusesSQL+`)`).Scan(&n)
	return n, err
}

// ------------------------------------------------------- events and data

type Event struct {
	ID         int64
	RunID      int64
	Seq        int64
	Type       string
	ReceivedAt time.Time
	Payload    string
}

func (s *Store) InsertEvent(ctx context.Context, e Event) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO run_events (run_id, seq, type, received_at, payload) VALUES (?, ?, ?, ?, ?)`,
		e.RunID, e.Seq, e.Type, ms(time.Now()), e.Payload)
	return err
}

func (s *Store) ListEvents(ctx context.Context, runID int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, run_id, seq, type, received_at, payload FROM run_events WHERE run_id = ? ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var rec int64
		if err := rows.Scan(&e.ID, &e.RunID, &e.Seq, &e.Type, &rec, &e.Payload); err != nil {
			return nil, err
		}
		e.ReceivedAt = fromMS(rec)
		out = append(out, e)
	}
	return out, rows.Err()
}

type TestResult struct {
	ID           int64
	RunID        int64
	Suite        string
	Name         string
	Status       string
	DurationMS   float64
	ErrorMessage string
	ErrorStack   string
	Detail       string

	// Joined for history queries.
	Run *Run
}

func (s *Store) InsertTestResults(ctx context.Context, trs []TestResult) error {
	if len(trs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range trs {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO test_results (run_id, suite, name, status, duration_ms, error_message, error_stack, detail)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, t.RunID, t.Suite, t.Name, t.Status, t.DurationMS, t.ErrorMessage, t.ErrorStack, t.Detail); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListTestResults returns a run's tests, failures first.
func (s *Store) ListTestResults(ctx context.Context, runID int64) ([]TestResult, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, run_id, suite, name, status, duration_ms, error_message, error_stack, detail FROM test_results
WHERE run_id = ?
ORDER BY CASE status WHEN 'fail' THEN 0 WHEN 'error' THEN 0 WHEN 'skip' THEN 2 WHEN 'pass' THEN 3 ELSE 1 END, suite, name`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TestResult
	for rows.Next() {
		var t TestResult
		if err := rows.Scan(&t.ID, &t.RunID, &t.Suite, &t.Name, &t.Status, &t.DurationMS, &t.ErrorMessage, &t.ErrorStack, &t.Detail); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TestHistory returns every result of one test, newest first.
func (s *Store) TestHistory(ctx context.Context, suite, name string, limit int) ([]TestResult, error) {
	if limit <= 0 {
		limit = 300
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT t.id, t.status, t.duration_ms, t.error_message, t.error_stack, r.id
FROM test_results t JOIN runs r ON r.id = t.run_id
WHERE t.suite = ? AND t.name = ? ORDER BY t.id DESC LIMIT ?`, suite, name, limit)
	if err != nil {
		return nil, err
	}
	type row struct {
		t     TestResult
		runID int64
	}
	var tmp []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.t.ID, &r.t.Status, &r.t.DurationMS, &r.t.ErrorMessage, &r.t.ErrorStack, &r.runID); err != nil {
			rows.Close()
			return nil, err
		}
		r.t.Suite, r.t.Name, r.t.RunID = suite, name, r.runID
		tmp = append(tmp, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	runs := map[int64]*Run{}
	out := make([]TestResult, 0, len(tmp))
	for _, r := range tmp {
		run, ok := runs[r.runID]
		if !ok {
			rr, err := s.GetRun(ctx, r.runID)
			if err != nil {
				return nil, err
			}
			run = &rr
			runs[r.runID] = run
		}
		r.t.Run = run
		out = append(out, r.t)
	}
	return out, nil
}

type LogEntry struct {
	ID      int64
	RunID   int64
	TS      int64
	Level   string
	Message string
	Source  string
	Line    int
	Col     int
	Stack   string
}

func (l LogEntry) Time() time.Time { return fromMS(l.TS) }

func (s *Store) InsertLogs(ctx context.Context, logs []LogEntry) error {
	if len(logs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, l := range logs {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO run_logs (run_id, ts, level, message, source, line, col, stack) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			l.RunID, l.TS, l.Level, l.Message, l.Source, l.Line, l.Col, l.Stack); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ListLogs(ctx context.Context, runID int64) ([]LogEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, run_id, ts, level, message, source, line, col, stack FROM run_logs WHERE run_id = ? ORDER BY ts, id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogEntry
	for rows.Next() {
		var l LogEntry
		if err := rows.Scan(&l.ID, &l.RunID, &l.TS, &l.Level, &l.Message, &l.Source, &l.Line, &l.Col, &l.Stack); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------ chrome map

type ChromeMapping struct {
	Browser       string
	Package       string
	VersionName   string
	VersionCode   int64
	ChromeVersion string
	Source        string
	FirstSeen     time.Time
}

// UpsertChromeMap records the Chromium version of a browser build. A more
// precise source (full version list) replaces a less precise one.
func (s *Store) UpsertChromeMap(ctx context.Context, m ChromeMapping) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO chrome_map (package, version_name, version_code, chrome_version, source, first_seen)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (package, version_code) DO UPDATE SET
  chrome_version = excluded.chrome_version, source = excluded.source
WHERE chrome_map.source != 'userAgentData' OR excluded.source = 'userAgentData'`,
		m.Package, m.VersionName, m.VersionCode, m.ChromeVersion, m.Source, ms(time.Now()))
	return err
}

func (s *Store) ListChromeMap(ctx context.Context) ([]ChromeMapping, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT browser, package, version_name, version_code, chrome_version, source, first_seen FROM v_chrome_map ORDER BY browser, version_code DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChromeMapping
	for rows.Next() {
		var m ChromeMapping
		var fs int64
		if err := rows.Scan(&m.Browser, &m.Package, &m.VersionName, &m.VersionCode, &m.ChromeVersion, &m.Source, &fs); err != nil {
			return nil, err
		}
		m.FirstSeen = fromMS(fs)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) ChromeVersionFor(ctx context.Context, pkg string, code int64) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT chrome_version FROM chrome_map WHERE package = ? AND version_code = ?`, pkg, code).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// --------------------------------------------------------------- crashes

type Crash struct {
	ID           int64
	RunID        int64 // 0 if not attributed to a run
	DeviceSerial string
	Process      string
	Kind         string
	Signal       string
	DetectedAt   time.Time
	Excerpt      string
}

func (s *Store) InsertCrash(ctx context.Context, c Crash) error {
	var runID any
	if c.RunID != 0 {
		runID = c.RunID
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO crashes (run_id, device_serial, process, kind, signal, detected_at, excerpt) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		runID, c.DeviceSerial, c.Process, c.Kind, c.Signal, ms(c.DetectedAt), c.Excerpt)
	return err
}

// DeleteCrashes removes runID's crashes of the given kind and returns how
// many were removed.
func (s *Store) DeleteCrashes(ctx context.Context, runID int64, kind string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM crashes WHERE run_id = ? AND kind = ?`, runID, kind)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) ListCrashes(ctx context.Context, runID int64) ([]Crash, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, COALESCE(run_id, 0), device_serial, process, kind, signal, detected_at, excerpt FROM crashes WHERE run_id = ? ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Crash
	for rows.Next() {
		var c Crash
		var det int64
		if err := rows.Scan(&c.ID, &c.RunID, &c.DeviceSerial, &c.Process, &c.Kind, &c.Signal, &det, &c.Excerpt); err != nil {
			return nil, err
		}
		c.DetectedAt = fromMS(det)
		out = append(out, c)
	}
	return out, rows.Err()
}
