// Package ui serves the server-rendered results pages.
package ui

import (
	"bytes"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/polish/polish/internal/api"
	"github.com/polish/polish/internal/config"
	"github.com/polish/polish/internal/store"
)

//go:embed templates/*.html static/*
var files embed.FS

type UI struct {
	Cfg   *config.Config
	Store *store.Store
	API   *api.API
	Log   *slog.Logger

	pages map[string]*template.Template
}

var funcs = template.FuncMap{
	"statusClass": func(s string) string { return "st-" + strings.ReplaceAll(s, "_", "-") },
	"statusLabel": func(s string) string { return strings.ReplaceAll(s, "_", " ") },
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		d := time.Since(t)
		switch {
		case d < time.Minute:
			return "just now"
		case d < time.Hour:
			return fmt.Sprintf("%dm ago", int(d.Minutes()))
		case d < 48*time.Hour:
			return fmt.Sprintf("%dh ago", int(d.Hours()))
		}
		return t.Format("2006-01-02")
	},
	"ts": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.Format("2006-01-02 15:04:05")
	},
	"ms": func(v int64) string {
		if v == 0 {
			return ""
		}
		return time.UnixMilli(v).Format("15:04:05.000")
	},
	"dur": func(d time.Duration) string {
		if d == 0 {
			return "—"
		}
		return d.String()
	},
	"durms": func(v float64) string {
		if v < 1000 {
			return strconv.FormatFloat(v, 'f', 0, 64) + " ms"
		}
		return strconv.FormatFloat(v/1000, 'f', 2, 64) + " s"
	},
	"pretty": func(s string) string {
		if s == "" {
			return ""
		}
		var b bytes.Buffer
		if json.Indent(&b, []byte(s), "", "  ") != nil {
			return s
		}
		return b.String()
	},
	"q":      url.QueryEscape,
	"mul100": func(p float64) float64 { return p * 100 },
	"path":   url.PathEscape,
	"pct": func(a, b int) int {
		if b == 0 {
			return 0
		}
		return a * 100 / b
	},
}

func (u *UI) parse() error {
	u.pages = map[string]*template.Template{}
	pages, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		return err
	}
	for _, p := range pages {
		name := strings.TrimSuffix(strings.TrimPrefix(p, "templates/"), ".html")
		if name == "layout" {
			continue
		}
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(files, "templates/layout.html", p)
		if err != nil {
			return fmt.Errorf("template %s: %w", p, err)
		}
		u.pages[name] = t
	}
	return nil
}

func (u *UI) Register(mux *http.ServeMux) error {
	if err := u.parse(); err != nil {
		return err
	}
	static, _ := fs.Sub(files, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	mux.HandleFunc("GET /{$}", u.matrix)
	mux.HandleFunc("GET /runs/{id}", u.run)
	mux.HandleFunc("GET /browsers/{pkg}", u.browser)
	mux.HandleFunc("POST /browsers/{pkg}/retest", u.retest)
	mux.HandleFunc("GET /tests", u.testHistory)
	mux.HandleFunc("GET /chrome-map", u.chromeMap)
	mux.HandleFunc("GET /devices", u.devices)
	mux.HandleFunc("GET /batches/{id}", u.batch)
	mux.HandleFunc("POST /batches/{id}/cancel", u.cancelBatch)
	return nil
}

type page struct {
	Title   string
	Nav     string
	Refresh bool
	Flash   string
	Error   string
	Data    any
}

func (u *UI) render(w http.ResponseWriter, name string, p page) {
	t, ok := u.pages[name]
	if !ok {
		http.Error(w, "no template "+name, http.StatusInternalServerError)
		return
	}
	var b bytes.Buffer
	if err := t.Execute(&b, p); err != nil {
		if u.Log != nil {
			u.Log.Error("render", "page", name, "err", err)
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	b.WriteTo(w)
}

func (u *UI) fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if errors.Is(err, sql.ErrNoRows) {
		code = http.StatusNotFound
	}
	http.Error(w, err.Error(), code)
}

// ------------------------------------------------------------------ matrix

type matrixRow struct {
	AV     store.AppVersion
	Chrome string
	Cells  []*Cell
}

type matrixData struct {
	Devices  []store.Device
	Rows     []matrixRow
	Packages []store.Package
	Package  string
	Status   string
	Statuses []string
}

var allStatuses = []string{
	store.StatusPassed, store.StatusFailed, store.StatusCrashed, store.StatusHung, store.StatusTimeout,
	store.StatusUnsupportedOS, store.StatusInstallFailed, store.StatusError, store.StatusQueued,
	store.StatusInstalling, store.StatusLaunched, store.StatusRunning, store.StatusCancelled,
}

func (u *UI) buildMatrix(r *http.Request, pkg, status string, limit int) (matrixData, bool, error) {
	ctx := r.Context()
	d := matrixData{Package: pkg, Status: status, Statuses: allStatuses}
	var err error
	if d.Devices, err = u.Store.ListDevices(ctx); err != nil {
		return d, false, err
	}
	if d.Packages, err = u.Store.ListPackages(ctx); err != nil {
		return d, false, err
	}
	avs, err := u.Store.ListAppVersions(ctx, pkg, limit)
	if err != nil {
		return d, false, err
	}
	ids := make([]int64, len(avs))
	for i, a := range avs {
		ids[i] = a.ID
	}
	stats, err := u.Store.LatestBatchStats(ctx, ids)
	if err != nil {
		return d, false, err
	}
	cm, err := u.Store.ListChromeMap(ctx)
	if err != nil {
		return d, false, err
	}
	chrome := map[string]string{}
	for _, m := range cm {
		chrome[m.Package+"@"+strconv.FormatInt(m.VersionCode, 10)] = m.ChromeVersion
	}
	byKey := map[string]*Cell{}
	active := false
	for _, s := range stats {
		c := NewCell(s)
		byKey[strconv.FormatInt(s.AppVersionID, 10)+"/"+s.Serial] = c
		active = active || s.Active > 0
	}
	for _, a := range avs {
		row := matrixRow{AV: a, Chrome: chrome[a.Package+"@"+strconv.FormatInt(a.VersionCode, 10)]}
		match := status == ""
		for _, dev := range d.Devices {
			c := byKey[strconv.FormatInt(a.ID, 10)+"/"+dev.Serial]
			row.Cells = append(row.Cells, c)
			if c != nil && c.Has(status) {
				match = true
			}
		}
		if match {
			d.Rows = append(d.Rows, row)
		}
	}
	return d, active, nil
}

func (u *UI) matrix(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d, active, err := u.buildMatrix(r, q.Get("package"), q.Get("status"), 60)
	if err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "matrix", page{Title: "Results", Nav: "matrix", Refresh: active, Data: d})
}

// -------------------------------------------------------------------- run

type runData struct {
	Run     store.Run
	AV      store.AppVersion
	Tests   []store.TestResult
	Logs    []store.LogEntry
	Errors  []store.LogEntry
	Crashes []store.Crash
	Events  []store.Event
	Counts  map[string]int
}

func (u *UI) run(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	d := runData{Counts: map[string]int{}}
	if d.Run, err = u.Store.GetRun(ctx, id); err != nil {
		u.fail(w, err)
		return
	}
	if d.AV, err = u.Store.AppVersion(ctx, d.Run.AppVersionID); err != nil {
		u.fail(w, err)
		return
	}
	if d.Tests, err = u.Store.ListTestResults(ctx, id); err != nil {
		u.fail(w, err)
		return
	}
	for _, t := range d.Tests {
		d.Counts[t.Status]++
	}
	logs, err := u.Store.ListLogs(ctx, id)
	if err != nil {
		u.fail(w, err)
		return
	}
	for _, l := range logs {
		if l.Level == "error" || l.Level == "uncaught" || l.Level == "unhandledrejection" || l.Stack != "" {
			d.Errors = append(d.Errors, l)
		}
	}
	d.Logs = logs
	if d.Crashes, err = u.Store.ListCrashes(ctx, id); err != nil {
		u.fail(w, err)
		return
	}
	if d.Events, err = u.Store.ListEvents(ctx, id); err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "run", page{Title: fmt.Sprintf("Run %d", id), Nav: "matrix", Refresh: d.Run.Active(), Data: d})
}

// ---------------------------------------------------------------- browser

type browserData struct {
	Package     string
	Name        string
	Versions    []VersionRow
	Devices     []store.Device
	Recent      []store.Run
	Repetitions int
}

func (u *UI) browser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pkg := r.PathValue("pkg")
	avs, err := u.Store.ListAppVersions(ctx, pkg, 100)
	if err != nil {
		u.fail(w, err)
		return
	}
	if len(avs) == 0 {
		http.Error(w, "unknown package", http.StatusNotFound)
		return
	}
	d := browserData{Package: pkg, Name: avs[0].BrowserName, Repetitions: 1}
	if u.Cfg != nil {
		d.Repetitions = u.Cfg.RepetitionsFor(pkg)
	}
	outcomes, err := u.Store.VersionOutcomes(ctx, pkg)
	if err != nil {
		u.fail(w, err)
		return
	}
	// Newest first by version code for the comparison.
	sort.SliceStable(avs, func(i, j int) bool { return avs[i].VersionCode > avs[j].VersionCode })
	for _, a := range avs {
		c, _ := u.Store.ChromeVersionFor(ctx, a.Package, a.VersionCode)
		o := outcomes[a.ID]
		d.Versions = append(d.Versions, VersionRow{AV: a, Chrome: c, O: o,
			Pass: NewRate(o.Passed, o.Completed()), Crash: NewRate(o.Crashed, o.Completed())})
	}
	CompareVersions(d.Versions)
	if d.Devices, err = u.Store.ListDevices(ctx); err != nil {
		u.fail(w, err)
		return
	}
	if d.Recent, err = u.Store.ListRuns(ctx, store.RunFilter{Package: pkg, Limit: 30}); err != nil {
		u.fail(w, err)
		return
	}
	active := false
	for _, run := range d.Recent {
		active = active || run.Active()
	}
	q := r.URL.Query()
	u.render(w, "browser", page{Title: d.Name, Nav: "matrix", Refresh: active, Flash: q.Get("flash"), Error: q.Get("error"), Data: d})
}
func (u *UI) retest(w http.ResponseWriter, r *http.Request) {
	pkg := r.PathValue("pkg")
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	code, _ := strconv.ParseInt(r.PostForm.Get("version_code"), 10, 64)
	repeat, _ := strconv.Atoi(r.PostForm.Get("repeat"))
	req := api.RetestRequest{
		Package: pkg, VersionCode: code, Devices: r.PostForm["devices"],
		Reinstall: r.PostForm.Get("reinstall") != "", Reason: strings.TrimSpace(r.PostForm.Get("reason")), Repeat: repeat,
	}
	res, _, err := u.API.Retest(r, req)
	dest := "/browsers/" + url.PathEscape(pkg) + "?"
	if err != nil {
		dest += "error=" + url.QueryEscape(err.Error())
	} else {
		msg := fmt.Sprintf("Queued %d run(s) in batch %s", len(res.RunIDs), res.BatchID)
		if len(res.Skipped) > 0 {
			var sk []string
			for s, why := range res.Skipped {
				sk = append(sk, s+": "+why)
			}
			sort.Strings(sk)
			msg += "; skipped " + strings.Join(sk, "; ")
		}
		dest = "/batches/" + url.PathEscape(res.BatchID) + "?flash=" + url.QueryEscape(msg)
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

type batchData struct {
	ID       string
	Device   string
	Rows     []BatchRow
	Total    store.Outcomes
	TotalRow BatchRow
	Flaky    []flakyRow
	Crashes  map[string]int
	Problems []store.Run
	Recent   []store.Run
	ETA      time.Duration
}

type flakyRow struct {
	store.TestStat
	Fail Rate
}

func (u *UI) batch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	device := r.URL.Query().Get("device")
	d := batchData{ID: id, Device: device}
	rows, err := u.Store.BatchStats(ctx, id)
	if err != nil {
		u.fail(w, err)
		return
	}
	var total store.DeviceOutcome
	for _, row := range rows {
		if device != "" && row.Serial != device {
			continue
		}
		d.Rows = append(d.Rows, NewBatchRow(row))
		t := &total.Outcomes
		t.Runs += row.Runs
		t.Passed += row.Passed
		t.Failed += row.Failed
		t.Crashed += row.Crashed
		t.Hung += row.Hung
		t.Timeout += row.Timeout
		t.Unsupported += row.Unsupported
		t.InstallFailed += row.InstallFailed
		t.Error += row.Error
		t.Cancelled += row.Cancelled
		t.Active += row.Active
		// Devices run in parallel: the batch ends when the slowest does.
		if eta := row.ETA(); eta > d.ETA {
			d.ETA = eta
		}
		total.Package, total.BrowserName, total.VersionName = row.Package, row.BrowserName, row.VersionName
	}
	d.Total = total.Outcomes
	d.TotalRow = NewBatchRow(total)
	flaky, err := u.Store.TestFlakiness(ctx, id, device, 200)
	if err != nil {
		u.fail(w, err)
		return
	}
	for _, f := range flaky {
		d.Flaky = append(d.Flaky, flakyRow{f, NewRate(f.Fail, f.Runs)})
	}
	if d.Crashes, err = u.Store.BatchCrashKinds(ctx, id); err != nil {
		u.fail(w, err)
		return
	}
	if d.Problems, err = u.Store.ListRuns(ctx, store.RunFilter{BatchID: id, Device: device, Problems: true, Limit: 200}); err != nil {
		u.fail(w, err)
		return
	}
	if d.Recent, err = u.Store.ListRuns(ctx, store.RunFilter{BatchID: id, Device: device, Limit: 20}); err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "batch", page{Title: "Batch " + id, Nav: "matrix", Refresh: d.Total.Active > 0,
		Flash: r.URL.Query().Get("flash"), Error: r.URL.Query().Get("error"), Data: d})
}

func (u *UI) cancelBatch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	r.ParseForm()
	device := r.PostForm.Get("device")
	n, err := u.Store.CancelBatch(r.Context(), id, device, "cancelled by user")
	dest := "/batches/" + url.PathEscape(id) + "?"
	if device != "" {
		dest += "device=" + url.QueryEscape(device) + "&"
	}
	if err != nil {
		dest += "error=" + url.QueryEscape(err.Error())
	} else {
		dest += "flash=" + url.QueryEscape(fmt.Sprintf("Cancelled %d queued run(s); runs already in progress will finish.", n))
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

// ----------------------------------------------------------- test history

func (u *UI) testHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	suite, name := q.Get("suite"), q.Get("name")
	hist, err := u.Store.TestHistory(r.Context(), suite, name, 300)
	if err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "test", page{Title: name, Nav: "matrix", Data: map[string]any{"Suite": suite, "Name": name, "History": hist}})
}

func (u *UI) chromeMap(w http.ResponseWriter, r *http.Request) {
	m, err := u.Store.ListChromeMap(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "chromemap", page{Title: "Chrome versions", Nav: "chrome", Data: m})
}

func (u *UI) devices(w http.ResponseWriter, r *http.Request) {
	d, err := u.Store.ListDevices(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	type row struct {
		store.Device
		Queue int
	}
	var rows []row
	for _, dev := range d {
		q := 0
		if u.API != nil && u.API.Devices != nil {
			q = u.API.Devices.QueueLen(dev.Serial)
		}
		rows = append(rows, row{dev, q})
	}
	u.render(w, "devices", page{Title: "Devices", Nav: "devices", Data: rows})
}
