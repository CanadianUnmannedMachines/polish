package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// Outcomes counts run results for a group of runs.
type Outcomes struct {
	Runs          int
	Passed        int
	Failed        int
	Crashed       int
	Hung          int
	Timeout       int
	Unsupported   int
	InstallFailed int
	Error         int
	Cancelled     int
	Active        int
	AvgRunMS      float64 // mean wall time of completed runs
	FirstStarted  time.Time
	LastFinished  time.Time
}

// Completed is the number of runs where the browser actually ran the page:
// the denominator for pass/crash rates. Unsupported, install failures,
// infrastructure errors and cancellations are excluded.
func (o Outcomes) Completed() int { return o.Passed + o.Failed + o.Crashed + o.Hung + o.Timeout }

// Remaining is the number of runs still queued or running.
func (o Outcomes) Remaining() int { return o.Active }

// ETA estimates how long the remaining runs take on one device.
func (o Outcomes) ETA() time.Duration {
	if o.Active == 0 || o.AvgRunMS == 0 {
		return 0
	}
	return (time.Duration(o.AvgRunMS*float64(o.Active)) * time.Millisecond).Round(time.Minute)
}

const outcomeCols = `
COUNT(*),
SUM(r.status = 'passed'), SUM(r.status = 'failed'), SUM(r.status = 'crashed'), SUM(r.status = 'hung'),
SUM(r.status = 'timeout'), SUM(r.status = 'unsupported_os'), SUM(r.status = 'install_failed'),
SUM(r.status = 'error'), SUM(r.status = 'cancelled'), SUM(r.status IN (` + "'queued','installing','launched','running'" + `)),
COALESCE(AVG(CASE WHEN r.finished_at > 0 AND r.started_at > 0 AND r.status IN ('passed','failed','crashed','hung','timeout')
             THEN r.finished_at - r.started_at END), 0),
MIN(NULLIF(r.started_at, 0)), MAX(r.finished_at)`

func outcomeDest(o *Outcomes, first, last *sql.NullInt64) []any {
	return []any{&o.Runs, &o.Passed, &o.Failed, &o.Crashed, &o.Hung, &o.Timeout, &o.Unsupported,
		&o.InstallFailed, &o.Error, &o.Cancelled, &o.Active, &o.AvgRunMS, first, last}
}

func finishOutcome(o *Outcomes, first, last sql.NullInt64) {
	o.FirstStarted = fromMS(first.Int64)
	o.LastFinished = fromMS(last.Int64)
}

// CellStat is the aggregate of the newest batch for one (version, device).
type CellStat struct {
	AppVersionID int64
	Serial       string
	BatchID      string
	Iterations   int
	LatestRunID  int64
	LatestStatus string
	Trigger      string
	Outcomes
}

func idArgs(ids []int64) (string, []any) {
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return ph, args
}

// LatestBatchStats aggregates, for every (app version, device), the runs of
// the newest batch that ran that version on that device.
func (s *Store) LatestBatchStats(ctx context.Context, appVersionIDs []int64) ([]CellStat, error) {
	if len(appVersionIDs) == 0 {
		return nil, nil
	}
	ph, args := idArgs(appVersionIDs)
	rows, err := s.db.QueryContext(ctx, `
WITH latest AS (
  SELECT app_version_id, device_serial, MAX(id) AS max_id FROM runs
  WHERE app_version_id IN (`+ph+`) GROUP BY app_version_id, device_serial
)
SELECT r.app_version_id, r.device_serial, r.batch_id, MAX(r.iterations), l.max_id,
       (SELECT status FROM runs WHERE id = l.max_id), MAX(r.trigger), `+outcomeCols+`
FROM latest l
JOIN runs lr ON lr.id = l.max_id
JOIN runs r ON r.batch_id = lr.batch_id AND r.app_version_id = l.app_version_id AND r.device_serial = l.device_serial
GROUP BY r.app_version_id, r.device_serial, r.batch_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CellStat
	for rows.Next() {
		var c CellStat
		var first, last sql.NullInt64
		dest := append([]any{&c.AppVersionID, &c.Serial, &c.BatchID, &c.Iterations, &c.LatestRunID, &c.LatestStatus, &c.Trigger},
			outcomeDest(&c.Outcomes, &first, &last)...)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		finishOutcome(&c.Outcomes, first, last)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeviceOutcome is a batch's results on one device.
type DeviceOutcome struct {
	Serial         string
	DeviceName     string
	AndroidRelease string
	SDKInt         int
	Package        string
	BrowserName    string
	VersionName    string
	AppVersionID   int64
	Outcomes
}

// BatchStats aggregates a batch per device.
func (s *Store) BatchStats(ctx context.Context, batchID string) ([]DeviceOutcome, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT r.device_serial, COALESCE(NULLIF(d.label, ''), NULLIF(d.model, ''), r.device_serial), COALESCE(d.android_release, ''), COALESCE(d.sdk_int, 0),
       av.package, av.browser_name, av.version_name, av.id, `+outcomeCols+`
FROM runs r JOIN app_versions av ON av.id = r.app_version_id LEFT JOIN devices d ON d.serial = r.device_serial
WHERE r.batch_id = ?
GROUP BY r.device_serial, av.id
ORDER BY COALESCE(d.sdk_int, 0) DESC`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceOutcome
	for rows.Next() {
		var d DeviceOutcome
		var first, last sql.NullInt64
		dest := append([]any{&d.Serial, &d.DeviceName, &d.AndroidRelease, &d.SDKInt, &d.Package, &d.BrowserName, &d.VersionName, &d.AppVersionID},
			outcomeDest(&d.Outcomes, &first, &last)...)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		finishOutcome(&d.Outcomes, first, last)
		out = append(out, d)
	}
	return out, rows.Err()
}

// VersionOutcomes aggregates every run of each version of pkg (all devices,
// all batches, cancelled runs excluded).
func (s *Store) VersionOutcomes(ctx context.Context, pkg string) (map[int64]Outcomes, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT r.app_version_id, `+outcomeCols+`
FROM runs r JOIN app_versions av ON av.id = r.app_version_id
WHERE av.package = ? AND r.status != 'cancelled'
GROUP BY r.app_version_id`, pkg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]Outcomes{}
	for rows.Next() {
		var id int64
		var o Outcomes
		var first, last sql.NullInt64
		if err := rows.Scan(append([]any{&id}, outcomeDest(&o, &first, &last)...)...); err != nil {
			return nil, err
		}
		finishOutcome(&o, first, last)
		out[id] = o
	}
	return out, rows.Err()
}

// TestStat is the pass/fail record of one test across many runs.
type TestStat struct {
	Suite string
	Name  string
	Runs  int
	Pass  int
	Fail  int // fail + error
	Skip  int
	// Example failure message.
	Message string
}

// TestFlakiness aggregates test results over a batch (optionally one
// device), worst tests first. Only tests that failed at least once are
// returned.
func (s *Store) TestFlakiness(ctx context.Context, batchID, serial string, limit int) ([]TestStat, error) {
	if limit <= 0 {
		limit = 200
	}
	q := `
SELECT t.suite, t.name, COUNT(*), SUM(t.status = 'pass'), SUM(t.status IN ('fail','error')), SUM(t.status = 'skip'),
       COALESCE(MAX(CASE WHEN t.status IN ('fail','error') THEN t.error_message END), '')
FROM test_results t JOIN runs r ON r.id = t.run_id
WHERE r.batch_id = ?`
	args := []any{batchID}
	if serial != "" {
		q += ` AND r.device_serial = ?`
		args = append(args, serial)
	}
	q += ` GROUP BY t.suite, t.name HAVING SUM(t.status IN ('fail','error')) > 0
ORDER BY SUM(t.status IN ('fail','error')) * 1.0 / COUNT(*) DESC, t.suite, t.name LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TestStat
	for rows.Next() {
		var t TestStat
		if err := rows.Scan(&t.Suite, &t.Name, &t.Runs, &t.Pass, &t.Fail, &t.Skip, &t.Message); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// BatchCrashKinds counts crashes by kind in a batch.
func (s *Store) BatchCrashKinds(ctx context.Context, batchID string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT c.kind, COUNT(*) FROM crashes c JOIN runs r ON r.id = c.run_id WHERE r.batch_id = ? GROUP BY c.kind`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}
