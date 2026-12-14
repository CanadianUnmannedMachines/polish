// Package api is the JSON API used by the CLI and the UI.
package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/polish/polish/internal/devices"
	"github.com/polish/polish/internal/store"
)

type API struct {
	Store   *store.Store
	Devices *devices.Manager
}

func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/retest", a.retest)
	mux.HandleFunc("GET /api/runs", a.listRuns)
	mux.HandleFunc("GET /api/runs/{id}", a.getRun)
	mux.HandleFunc("GET /api/chrome-map", a.chromeMap)
	mux.HandleFunc("GET /api/devices", a.devices)
	mux.HandleFunc("GET /api/batches/{id}", a.batch)
	mux.HandleFunc("POST /api/batches/{id}/cancel", a.cancelBatch)
}

// MaxRepeat caps iterations per device for one request.
const MaxRepeat = 100000

// RetestRequest re-runs one browser version.
type RetestRequest struct {
	Package     string   `json:"package"`
	VersionCode int64    `json:"version_code,omitempty"` // default: latest known
	Devices     []string `json:"devices,omitempty"`      // default: all eligible
	Reinstall   bool     `json:"reinstall,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Repeat      int      `json:"repeat,omitempty"` // iterations per device (default 1)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (a *API) retest(w http.ResponseWriter, r *http.Request) {
	var req RetestRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	res, code, err := a.Retest(r, req)
	if err != nil {
		writeJSON(w, code, map[string]any{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

// Retest schedules a retest and returns the HTTP status to use.
func (a *API) Retest(r *http.Request, req RetestRequest) (devices.ScheduleResult, int, error) {
	ctx := r.Context()
	if req.Package == "" {
		return devices.ScheduleResult{}, http.StatusBadRequest, errors.New("package is required")
	}
	var av store.AppVersion
	var err error
	if req.VersionCode != 0 {
		av, err = a.Store.AppVersionByCode(ctx, req.Package, req.VersionCode)
	} else {
		av, err = a.Store.LatestAppVersion(ctx, req.Package)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return devices.ScheduleResult{}, http.StatusNotFound, errors.New("no such package/version has been detected")
	}
	if err != nil {
		return devices.ScheduleResult{}, http.StatusInternalServerError, err
	}
	if req.Repeat < 0 || req.Repeat > MaxRepeat {
		return devices.ScheduleResult{}, http.StatusBadRequest, fmt.Errorf("repeat must be between 1 and %d", MaxRepeat)
	}
	res, err := a.Devices.Schedule(ctx, av, store.TriggerRetest, req.Reason, req.Devices, req.Reinstall, req.Repeat)
	switch {
	case errors.Is(err, devices.ErrNothingScheduled):
		return res, http.StatusConflict, err
	case err != nil:
		return res, http.StatusBadRequest, err
	}
	return res, http.StatusAccepted, nil
}

// RunJSON is the API representation of a run.
type RunJSON struct {
	ID             int64      `json:"id"`
	BatchID        string     `json:"batch_id"`
	Package        string     `json:"package"`
	Browser        string     `json:"browser"`
	VersionName    string     `json:"version_name"`
	VersionCode    int64      `json:"version_code"`
	ChromeVersion  string     `json:"chrome_version,omitempty"`
	Device         string     `json:"device"`
	DeviceName     string     `json:"device_name"`
	AndroidRelease string     `json:"android_release"`
	SDKInt         int        `json:"sdk_int"`
	Trigger        string     `json:"trigger"`
	Reason         string     `json:"reason,omitempty"`
	Status         string     `json:"status"`
	Detail         string     `json:"detail,omitempty"`
	Total          int        `json:"total"`
	Passed         int        `json:"passed"`
	Failed         int        `json:"failed"`
	Skipped        int        `json:"skipped"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

func tp(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func ToJSON(r store.Run) RunJSON {
	return RunJSON{
		ID: r.ID, BatchID: r.BatchID, Package: r.Package, Browser: r.BrowserName, VersionName: r.VersionName,
		VersionCode: r.VersionCode, ChromeVersion: r.ChromeVersion, Device: r.DeviceSerial, DeviceName: r.DeviceName(),
		AndroidRelease: r.AndroidRelease, SDKInt: r.SDKInt, Trigger: r.Trigger, Reason: r.Reason,
		Status: r.Status, Detail: r.Detail, Total: r.Total, Passed: r.Passed, Failed: r.Failed, Skipped: r.Skipped,
		CreatedAt: r.CreatedAt, StartedAt: tp(r.StartedAt), FinishedAt: tp(r.FinishedAt),
	}
}

func (a *API) listRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	runs, err := a.Store.ListRuns(r.Context(), store.RunFilter{
		Package: q.Get("package"), Status: q.Get("status"), Device: q.Get("device"), BatchID: q.Get("batch"), Limit: limit,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]RunJSON, 0, len(runs))
	for _, r := range runs {
		out = append(out, ToJSON(r))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) getRun(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ctx := r.Context()
	run, err := a.Store.GetRun(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, errors.New("no such run"))
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	tests, _ := a.Store.ListTestResults(ctx, id)
	logs, _ := a.Store.ListLogs(ctx, id)
	crashes, _ := a.Store.ListCrashes(ctx, id)
	writeJSON(w, http.StatusOK, map[string]any{
		"run": ToJSON(run), "env": json.RawMessage(orNull(run.Env)), "tests": tests, "logs": logs, "crashes": crashes,
	})
}

func orNull(s string) string {
	if s == "" {
		return "null"
	}
	return s
}

func (a *API) chromeMap(w http.ResponseWriter, r *http.Request) {
	m, err := a.Store.ListChromeMap(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (a *API) devices(w http.ResponseWriter, r *http.Request) {
	d, err := a.Store.ListDevices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (a *API) batch(w http.ResponseWriter, r *http.Request) {
	st, err := a.Store.BatchStats(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (a *API) cancelBatch(w http.ResponseWriter, r *http.Request) {
	n, err := a.Store.CancelBatch(r.Context(), r.PathValue("id"), r.URL.Query().Get("device"), "cancelled by user")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"cancelled": n})
}
