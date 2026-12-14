package ui

import (
	"fmt"

	"github.com/polish/polish/internal/stats"
	"github.com/polish/polish/internal/store"
)

// Rate is k/n with a 95% Wilson interval.
type Rate struct {
	K, N   int
	P      float64
	Lo, Hi float64
}

func NewRate(k, n int) Rate {
	r := Rate{K: k, N: n}
	if n > 0 {
		r.P = float64(k) / float64(n)
		r.Lo, r.Hi = stats.Wilson(k, n, stats.Z95)
	}
	return r
}

func (r Rate) Pct() string { return fmtPct(r.P) }

// CI renders the interval, e.g. "97.9–99.3%".
func (r Rate) CI() string {
	if r.N == 0 {
		return ""
	}
	return fmtPct(r.Lo) + "–" + fmtPct(r.Hi)
}

func fmtPct(p float64) string {
	v := p * 100
	switch {
	case v == 0 || v == 100:
		return fmt.Sprintf("%.0f%%", v)
	case v < 1 || v > 99:
		return fmt.Sprintf("%.2f%%", v)
	}
	return fmt.Sprintf("%.1f%%", v)
}

// Cell is one (version, device) square of the matrix.
type Cell struct {
	store.CellStat
	Pass  Rate // passed / completed
	Crash Rate // crashed / completed
	Class string
	Label string
	Multi bool // the batch has more than one iteration
}

func NewCell(s store.CellStat) *Cell {
	c := &Cell{CellStat: s, Multi: s.Iterations > 1}
	done := s.Completed()
	c.Pass = NewRate(s.Passed, done)
	c.Crash = NewRate(s.Crashed, done)
	if !c.Multi {
		c.Class, c.Label = "st-"+dash(s.LatestStatus), s.LatestStatus
		return c
	}
	switch {
	case done == 0 && s.Active > 0:
		c.Class, c.Label = "st-running", "running"
	case done == 0:
		c.Class, c.Label = "st-"+dash(s.LatestStatus), s.LatestStatus
	case s.Passed == done:
		c.Class, c.Label = "st-passed", "passed"
	case s.Crashed > 0:
		c.Class, c.Label = "st-crashed", "flaky"
	default:
		c.Class, c.Label = "st-failed", "flaky"
	}
	if s.Passed == 0 && done > 0 {
		c.Label = "failed"
	}
	return c
}

// Has reports whether any run of the cell's batch has the given status.
func (c *Cell) Has(status string) bool {
	switch status {
	case store.StatusPassed:
		return c.Passed > 0
	case store.StatusFailed:
		return c.Failed > 0
	case store.StatusCrashed:
		return c.Crashed > 0
	case store.StatusHung:
		return c.Hung > 0
	case store.StatusTimeout:
		return c.Timeout > 0
	case store.StatusUnsupportedOS:
		return c.Unsupported > 0
	case store.StatusInstallFailed:
		return c.InstallFailed > 0
	case store.StatusError:
		return c.Error > 0
	case store.StatusCancelled:
		return c.Cancelled > 0
	}
	return store.Active(status) && c.Active > 0
}

func (c *Cell) Done() int { return c.Runs - c.Active }

func dash(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] == '_' {
			b[i] = '-'
		}
	}
	return string(b)
}

// VersionRow is one version on the browser page, compared with the previous
// (older) version.
type VersionRow struct {
	AV       store.AppVersion
	Chrome   string
	O        store.Outcomes
	Pass     Rate
	Crash    Rate
	Worse    bool    // significantly lower pass rate than the previous version
	Better   bool    // significantly higher
	P        float64 // p-value of the comparison
	Previous string  // version compared against
}

// Alpha is the significance level for flagging version regressions. It is
// strict because many versions × devices are compared.
const Alpha = 0.01

// CompareVersions fills Worse/Better comparing each version with the next
// older version that has completed runs. rows must be newest first.
func CompareVersions(rows []VersionRow) {
	for i := range rows {
		for j := i + 1; j < len(rows); j++ {
			if rows[j].Pass.N == 0 {
				continue
			}
			if rows[i].Pass.N == 0 {
				break
			}
			worse, p := stats.Regression(rows[i].Pass.K, rows[i].Pass.N, rows[j].Pass.K, rows[j].Pass.N, Alpha)
			rows[i].P, rows[i].Previous = p, rows[j].AV.VersionName
			rows[i].Worse = worse
			rows[i].Better = !worse && p < Alpha && rows[i].Pass.P > rows[j].Pass.P
			break
		}
	}
}

// BatchRow is a device's line on the batch page.
type BatchRow struct {
	store.DeviceOutcome
	Pass  Rate
	Crash Rate
	Hang  Rate
	// Bound is the 95% upper bound on the failure rate when nothing failed.
	Bound string
}

func NewBatchRow(d store.DeviceOutcome) BatchRow {
	done := d.Completed()
	b := BatchRow{DeviceOutcome: d, Pass: NewRate(d.Passed, done), Crash: NewRate(d.Crashed, done), Hang: NewRate(d.Hung+d.Timeout, done)}
	if done > 0 && d.Passed == done {
		b.Bound = "< " + fmtPct(stats.UpperBoundZeroFailures(done))
	}
	return b
}
