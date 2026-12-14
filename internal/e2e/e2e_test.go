// Package e2e exercises the scheduler, runner, crash monitor, callback
// server and API together against fake devices and a fake browser.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polish/polish/internal/adb/adbtest"
	"github.com/polish/polish/internal/api"
	"github.com/polish/polish/internal/callback"
	"github.com/polish/polish/internal/config"
	"github.com/polish/polish/internal/devices"
	"github.com/polish/polish/internal/runner"
	"github.com/polish/polish/internal/store"
	"github.com/polish/polish/internal/ui"
)

const pkg = "com.opera.browser"

type env struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	mgr   *devices.Manager
	srv   *httptest.Server
	devs  map[string]*adbtest.Device
	av    store.AppVersion
	pages sync.Map // runID -> struct{}
}

type browserFn func(e *env, dev *adbtest.Device, runID int64)

// setup starts polish with two phones: S1 (Android 14) and S2 (Android 9).
// browser is called for each page launch.
func setup(t *testing.T, minSDK int, browser browserFn) *env {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := config.Default()
	cfg.WatchRoot = t.TempDir()
	cfg.TestURL = "https://tests.example/suite?x=1"
	cfg.RunTimeout = config.Duration(5 * time.Second)
	cfg.HeartbeatTimeout = config.Duration(1500 * time.Millisecond)
	cfg.CrashGrace = config.Duration(200 * time.Millisecond)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	s1 := adbtest.NewDevice("S1")
	s2 := adbtest.NewDevice("S2")
	s2.On("getprop", "[ro.product.model]: [Old Phone]\n[ro.build.version.release]: [9]\n[ro.build.version.sdk]: [28]\n", nil)
	devs := map[string]*adbtest.Device{"S1": s1, "S2": s2}

	reg := runner.NewRegistry()
	run := &runner.Runner{Cfg: cfg, Store: st, Registry: reg, FirstRunPoll: 20 * time.Millisecond}
	mgr := &devices.Manager{Host: &adbtest.Host{Devs: devs}, Store: st, Cfg: cfg, Exec: run, Interval: 50 * time.Millisecond}
	go mgr.Run(ctx)

	mux := http.NewServeMux()
	mux.Handle("/cb/{runID}", &callback.Handler{Store: st, Registry: reg})
	a := &api.API{Store: st, Devices: mgr}
	a.Register(mux)
	if err := (&ui.UI{Cfg: cfg, Store: st, API: a}).Register(mux); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	apkDir := filepath.Join(cfg.WatchRoot, pkg, "100.0.0.1", "1000001")
	os.MkdirAll(apkDir, 0o755)
	os.WriteFile(filepath.Join(apkDir, "base.apk"), []byte("apk"), 0o644)
	av, _, err := st.InsertAppVersion(ctx, store.AppVersion{Package: pkg, BrowserName: "Opera", VersionName: "100.0.0.1", VersionCode: 1000001, MinSDK: minSDK, Path: apkDir})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: ctx, st: st, mgr: mgr, srv: srv, devs: devs, av: av}

	// After the first install the phone reports the version as installed.
	for _, d := range devs {
		d.On("dumpsys package", "Packages:\n  Package ["+pkg+"] (x):\n    versionCode=1000001 minSdk=28\n", nil)
	}

	// Wait for both devices to come online.
	waitFor(t, 5*time.Second, func() bool {
		ds, _ := st.ListDevices(ctx)
		return len(ds) == 2
	})

	// Fake browser: react to every "am start" with the page behaviour.
	runRe := regexp.MustCompile(`cb%2F(\d+)`)
	for _, d := range devs {
		d := d
		go func() {
			seen := 0
			for ctx.Err() == nil {
				calls := d.CallLog()
				for ; seen < len(calls); seen++ {
					c := calls[seen]
					if !strings.HasPrefix(c, "shell am start") {
						continue
					}
					m := runRe.FindStringSubmatch(c)
					if m == nil {
						t.Errorf("no cb in launch: %s", c)
						continue
					}
					id, _ := strconv.ParseInt(m[1], 10, 64)
					go browser(e, d, id)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	return e
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

func (e *env) post(runID int64, msg any, ua string) {
	b, _ := json.Marshal(msg)
	req, _ := http.NewRequest("POST", fmt.Sprintf("%s/cb/%d", e.srv.URL, runID), bytes.NewReader(b))
	req.Header.Set("Content-Type", "text/plain")
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Errorf("post: %v", err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		e.t.Errorf("post %d: status %s", runID, resp.Status)
	}
}

const operaUA = "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Mobile Safari/537.36 OPR/100.0.0.1"

// passingPage reports a start message, two tests and a passing result.
func passingPage(e *env, dev *adbtest.Device, runID int64) {
	e.post(runID, map[string]any{"v": 1, "type": "start", "seq": 1, "env": map[string]any{
		"userAgent": operaUA,
		"userAgentData": map[string]any{"fullVersionList": []map[string]string{
			{"brand": "Chromium", "version": "150.0.7100.12"}, {"brand": "Opera", "version": "100.0.0.1"}}},
	}}, operaUA)
	e.post(runID, map[string]any{"v": 1, "type": "test", "seq": 2, "tests": []map[string]any{
		{"suite": "dom", "name": "query", "status": "pass", "durationMs": 3},
		{"suite": "js", "name": "at", "status": "passed", "durationMs": 1},
	}}, operaUA)
	e.post(runID, map[string]any{"v": 1, "type": "log", "seq": 3, "entries": []any{
		map[string]any{"level": "warn", "message": "deprecated API"}, "plain string entry"}}, operaUA)
	e.post(runID, map[string]any{"v": 1, "type": "result", "seq": 4, "status": "pass",
		"summary": map[string]any{"total": 2, "passed": 2, "failed": 0, "skipped": 0}}, operaUA)
}

func TestNewVersionWithRepetitions(t *testing.T) {
	e := setup(t, 29, passingPage) // minSdk 29: S2 (API 28) is unsupported
	res, err := e.mgr.Schedule(e.ctx, e.av, store.TriggerNewVersion, "", nil, false, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.RunIDs) != 6 {
		t.Fatalf("want 3 runs × 2 devices, got %d", len(res.RunIDs))
	}
	waitFor(t, 15*time.Second, func() bool {
		n, _ := e.st.CountActiveRuns(e.ctx)
		return n == 0
	})
	stats, _ := e.st.BatchStats(e.ctx, res.BatchID)
	by := map[string]store.Outcomes{}
	for _, s := range stats {
		by[s.Serial] = s.Outcomes
	}
	if o := by["S1"]; o.Passed != 3 {
		t.Errorf("S1 outcomes = %+v", o)
	}
	if o := by["S2"]; o.Unsupported != 1 || o.Cancelled != 2 {
		t.Errorf("S2 should be unsupported once and the rest skipped: %+v", o)
	}
	s2runs, _ := e.st.ListRuns(e.ctx, store.RunFilter{BatchID: res.BatchID, Device: "S2", Status: store.StatusUnsupportedOS})
	if len(s2runs) != 1 || !strings.Contains(s2runs[0].Detail, "requires API 29") {
		t.Errorf("unsupported detail: %+v", s2runs)
	}
	if e.devs["S2"].Called("shell pm install") {
		t.Error("installed on an unsupported device")
	}

	// Installed once, then reused for iterations 2 and 3.
	commits := 0
	launches := 0
	for _, c := range e.devs["S1"].CallLog() {
		if strings.HasPrefix(c, "shell pm install-commit") {
			commits++
		}
		if strings.HasPrefix(c, "shell am start") {
			launches++
		}
	}
	if commits != 1 || launches != 3 {
		t.Errorf("S1: %d installs, %d launches; want 1 and 3", commits, launches)
	}

	// Every iteration: keep awake, screen on, unlock, launch, then restore
	// the phone's own sleep settings.
	var seq []string
	for _, c := range e.devs["S1"].CallLog() {
		switch {
		case strings.HasPrefix(c, "shell settings put global stay_on_while_plugged_in 15"):
			seq = append(seq, "awake")
		case strings.HasPrefix(c, "shell input keyevent KEYCODE_WAKEUP"):
			seq = append(seq, "wake")
		case strings.HasPrefix(c, "shell wm dismiss-keyguard"):
			seq = append(seq, "unlock")
		case strings.HasPrefix(c, "shell am start"):
			seq = append(seq, "launch")
		case strings.HasPrefix(c, "shell settings put global stay_on_while_plugged_in 3"):
			seq = append(seq, "restore")
		}
	}
	want := strings.TrimSpace(strings.Repeat("awake wake unlock launch restore ", 3))
	if got := strings.Join(seq, " "); got != want {
		t.Errorf("S1 screen handling = %q, want %q", got, want)
	}

	// Chrome mapping from client hints, not the reduced UA.
	cm, _ := e.st.ListChromeMap(e.ctx)
	if len(cm) != 1 || cm[0].ChromeVersion != "150.0.7100.12" {
		t.Errorf("chrome map = %+v", cm)
	}
	// Tests and logs parsed; raw events pruned for passing iterations > 1.
	runs, _ := e.st.ListRuns(e.ctx, store.RunFilter{BatchID: res.BatchID, Device: "S1"})
	for _, r := range runs {
		if r.Total != 2 || r.Passed != 2 || r.ChromeVersion == "" {
			t.Errorf("run %d: total=%d passed=%d chrome=%q", r.ID, r.Total, r.Passed, r.ChromeVersion)
		}
		ev, _ := e.st.ListEvents(e.ctx, r.ID)
		if r.Iteration == 1 && len(ev) != 4 {
			t.Errorf("iteration 1 should keep its 4 raw events, has %d", len(ev))
		}
		if r.Iteration > 1 && len(ev) != 0 {
			t.Errorf("iteration %d raw events not pruned (%d)", r.Iteration, len(ev))
		}
		logs, _ := e.st.ListLogs(e.ctx, r.ID)
		if len(logs) != 2 {
			t.Errorf("run %d: %d logs", r.ID, len(logs))
		}
	}

	// The UI renders the matrix, batch and run pages.
	for _, path := range []string{"/", "/batches/" + res.BatchID, "/batches/" + res.BatchID + "?device=S1",
		fmt.Sprintf("/runs/%d", runs[0].ID), "/browsers/" + pkg, "/chrome-map", "/devices", "/tests?suite=dom&name=query"} {
		resp, err := http.Get(e.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		body.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("GET %s: %s\n%s", path, resp.Status, body.String())
		}
	}
}

const tombstone = `F libc    : Fatal signal 5 (SIGTRAP), code 1 (TRAP_BRKPT) in tid 4120 (CrRendererMain), pid 4100 (sandboxed_process0)
F DEBUG   : pid: 4100, tid: 4120, name: CrRendererMain  >>> com.opera.browser:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0 <<<
F DEBUG   : signal 5 (SIGTRAP), code 1 (TRAP_BRKPT), fault addr 0x7a
F DEBUG   : Abort message: '[FATAL:memory.cc(38)] Out of memory. size=268435456'`

func crashingPage(e *env, dev *adbtest.Device, runID int64) {
	e.post(runID, map[string]any{"v": 1, "type": "start", "env": map[string]any{"userAgent": operaUA}}, operaUA)
	e.post(runID, map[string]any{"v": 1, "type": "test", "suite": "mem", "name": "small alloc", "status": "pass"}, operaUA)
	for _, l := range strings.Split(tombstone, "\n") {
		dev.Logcat <- l
	}
}

func TestRendererCrash(t *testing.T) {
	e := setup(t, 0, crashingPage)
	res, err := e.mgr.Schedule(e.ctx, e.av, store.TriggerNewVersion, "", []string{"S1"}, false, 1)
	if err != nil {
		t.Fatal(err)
	}
	id := res.RunIDs[0]
	waitFor(t, 10*time.Second, func() bool {
		r, _ := e.st.GetRun(e.ctx, id)
		return !r.Active()
	})
	r, _ := e.st.GetRun(e.ctx, id)
	if r.Status != store.StatusCrashed || !strings.Contains(r.Detail, "renderer_oom") {
		t.Fatalf("run = %s %q", r.Status, r.Detail)
	}
	if r.Total != 1 || r.Passed != 1 {
		t.Errorf("partial results before the crash lost: total=%d passed=%d", r.Total, r.Passed)
	}
	waitFor(t, 5*time.Second, func() bool {
		c, _ := e.st.ListCrashes(e.ctx, id)
		return len(c) == 1
	})
	c, _ := e.st.ListCrashes(e.ctx, id)
	if c[0].Kind != "renderer_oom" || c[0].Signal != "SIGTRAP" || !strings.Contains(c[0].Excerpt, "Out of memory") {
		t.Errorf("crash = %+v", c[0])
	}
}

// recyclingPage has a spare renderer exit (non-fatal process_died) before
// it reports its result.
func recyclingPage(status string) func(*env, *adbtest.Device, int64) {
	return func(e *env, dev *adbtest.Device, runID int64) {
		e.post(runID, map[string]any{"v": 1, "type": "start", "env": map[string]any{"userAgent": operaUA}}, operaUA)
		dev.Logcat <- "I am_proc_died: [0,5003,com.opera.browser:sandboxed_process2,0,2]"
		time.Sleep(300 * time.Millisecond) // let the monitor record it
		e.post(runID, map[string]any{"v": 1, "type": "result", "status": status,
			"tests": []map[string]any{{"name": "x", "status": status}}}, operaUA)
	}
}

func TestProcessDiedIgnoredWhenPassed(t *testing.T) {
	for _, tc := range []struct {
		status      string
		wantRun     string
		wantCrashes int
	}{
		{"pass", store.StatusPassed, 0},
		{"fail", store.StatusFailed, 1}, // also proves the exit was recorded at all
	} {
		t.Run(tc.status, func(t *testing.T) {
			e := setup(t, 0, recyclingPage(tc.status))
			res, err := e.mgr.Schedule(e.ctx, e.av, store.TriggerNewVersion, "", []string{"S1"}, false, 1)
			if err != nil {
				t.Fatal(err)
			}
			id := res.RunIDs[0]
			waitFor(t, 10*time.Second, func() bool {
				r, _ := e.st.GetRun(e.ctx, id)
				return !r.Active()
			})
			// afterRun runs just after the final status is written.
			time.Sleep(200 * time.Millisecond)
			r, _ := e.st.GetRun(e.ctx, id)
			c, _ := e.st.ListCrashes(e.ctx, id)
			kinds, _ := e.st.BatchCrashKinds(e.ctx, res.BatchID)
			if r.Status != tc.wantRun || len(c) != tc.wantCrashes || kinds["process_died"] != tc.wantCrashes {
				t.Errorf("run=%s detail=%q crashes=%+v kinds=%v", r.Status, r.Detail, c, kinds)
			}
		})
	}
}

// TestFirstRunScreensSkipped: Opera shows its welcome screen on launch; the
// page only loads once polish has tapped "Next".
func TestFirstRunScreensSkipped(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "firstrun", "testdata", "opera104", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "UI hierchary dumped to: /dev/stdout\n"
	}
	e := setup(t, 0, func(e *env, dev *adbtest.Device, runID int64) {
		deadline := time.Now().Add(3 * time.Second)
		for !dev.Called("shell input tap 540 2172") && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		dev.On("uiautomator dump", read("8-browser.xml"), nil)
		passingPage(e, dev, runID)
	})
	e.devs["S1"].On("uiautomator dump", read("1-welcome-terms.xml"), nil)
	res, err := e.mgr.Schedule(e.ctx, e.av, store.TriggerNewVersion, "", []string{"S1"}, false, 1)
	if err != nil {
		t.Fatal(err)
	}
	id := res.RunIDs[0]
	waitFor(t, 10*time.Second, func() bool {
		r, _ := e.st.GetRun(e.ctx, id)
		return !r.Active()
	})
	if r, _ := e.st.GetRun(e.ctx, id); r.Status != store.StatusPassed {
		t.Fatalf("run = %s %q", r.Status, r.Detail)
	}
	logs, _ := e.st.ListLogs(e.ctx, id)
	found := false
	for _, l := range logs {
		if l.Source == "polish first-run" && strings.Contains(l.Message, "opera-welcome-terms: tap 540,2172") {
			found = true
		}
	}
	if !found {
		t.Errorf("skipped screen not in the run log: %+v", logs)
	}
	// The skipper stops once the page reports: no dumps after the run.
	n := 0
	for _, c := range e.devs["S1"].CallLog() {
		if strings.HasPrefix(c, "shell uiautomator dump") {
			n++
		}
	}
	time.Sleep(200 * time.Millisecond)
	m := 0
	for _, c := range e.devs["S1"].CallLog() {
		if strings.HasPrefix(c, "shell uiautomator dump") {
			m++
		}
	}
	if m != n {
		t.Errorf("skipper still dumping after the run (%d -> %d)", n, m)
	}
}

func silentPage(e *env, dev *adbtest.Device, runID int64) {}

func TestHungPage(t *testing.T) {
	e := setup(t, 0, silentPage)
	res, err := e.mgr.Schedule(e.ctx, e.av, store.TriggerNewVersion, "", []string{"S1"}, false, 1)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool {
		r, _ := e.st.GetRun(e.ctx, res.RunIDs[0])
		return !r.Active()
	})
	r, _ := e.st.GetRun(e.ctx, res.RunIDs[0])
	if r.Status != store.StatusHung || !strings.Contains(r.Detail, "never reported") {
		t.Errorf("run = %s %q", r.Status, r.Detail)
	}
}

func TestRetestAPI(t *testing.T) {
	e := setup(t, 0, func(e *env, dev *adbtest.Device, runID int64) {
		time.Sleep(300 * time.Millisecond) // stay active long enough to test 409
		e.post(runID, map[string]any{"status": "fail", "tests": []map[string]any{{"name": "x", "status": "fail", "error": "nope"}}}, operaUA)
	})
	post := func(body string) (*http.Response, map[string]any) {
		resp, err := http.Post(e.srv.URL+"/api/retest", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		return resp, out
	}
	resp, out := post(`{"package":"` + pkg + `","devices":["S1"],"reason":"fix #1","repeat":2}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("retest: %s %v", resp.Status, out)
	}
	resp, out = post(`{"package":"` + pkg + `","devices":["S1"]}`)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("duplicate retest: %s %v", resp.Status, out)
	}
	resp, _ = post(`{"package":"com.unknown"}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown package: %s", resp.Status)
	}
	waitFor(t, 10*time.Second, func() bool {
		n, _ := e.st.CountActiveRuns(e.ctx)
		return n == 0
	})
	runs, _ := e.st.ListRuns(e.ctx, store.RunFilter{Package: pkg})
	if len(runs) != 2 {
		t.Fatalf("want 2 retest runs, got %d", len(runs))
	}
	for _, r := range runs {
		if r.Status != store.StatusFailed || r.Trigger != store.TriggerRetest || r.Reason != "fix #1" || r.Failed != 1 {
			t.Errorf("run %d: %s trigger=%s reason=%q failed=%d", r.ID, r.Status, r.Trigger, r.Reason, r.Failed)
		}
	}
	if e.devs["S1"].Called("shell pm install") {
		t.Error("retest reinstalled although the version was already installed")
	}
}

func TestCORSPreflight(t *testing.T) {
	e := setup(t, 0, silentPage)
	req, _ := http.NewRequest("OPTIONS", e.srv.URL+"/cb/1", nil)
	req.Header.Set("Origin", "https://tests.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("preflight: %s %v", resp.Status, resp.Header)
	}
}
