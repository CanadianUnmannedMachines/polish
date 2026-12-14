// Package runner executes one test run on one device: install, launch the
// test page, then wait for its result while watching for crashes.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/polish/polish/internal/adb"
	"github.com/polish/polish/internal/apkinfo"
	"github.com/polish/polish/internal/config"
	"github.com/polish/polish/internal/crash"
	"github.com/polish/polish/internal/firstrun"
	"github.com/polish/polish/internal/store"
)

type Runner struct {
	Cfg      *config.Config
	Store    *store.Store
	Registry *Registry
	Log      *slog.Logger

	// Timeouts for device operations (defaults used when zero).
	InstallTimeout time.Duration
	OpTimeout      time.Duration

	// FirstRunRules are the first-run screen rules (built-in ones if nil).
	FirstRunRules *firstrun.Rules
	// FirstRunPoll overrides the skipper's poll/settle interval (tests).
	FirstRunPoll time.Duration

	// Each phone's own screen-sleep settings, as first seen, so a restore
	// that never happened (polish killed mid-run) doesn't make the
	// keep-awake values look like the phone's own.
	awakeMu   sync.Mutex
	awakeOrig map[string]adb.AwakeState
}

// keepAwake disables screen sleep on dev and returns a func that restores
// the phone's own settings.
func (r *Runner) keepAwake(ctx context.Context, dev adb.Device, log *slog.Logger) (func(), error) {
	var prev adb.AwakeState
	err := r.op(ctx, func(c context.Context) (err error) {
		prev, err = adb.KeepAwake(c, dev)
		return err
	})
	if prev.StayOn == "" { // could not even read the settings
		return nil, err
	}
	r.awakeMu.Lock()
	if r.awakeOrig == nil {
		r.awakeOrig = map[string]adb.AwakeState{}
	}
	if orig, ok := r.awakeOrig[dev.Serial()]; ok && prev.IsAwake() {
		prev = orig
	} else if !prev.IsAwake() {
		r.awakeOrig[dev.Serial()] = prev
	}
	r.awakeMu.Unlock()
	restore := func() {
		c, cancel := r.opCtx(context.WithoutCancel(ctx))
		defer cancel()
		if err := adb.RestoreAwake(c, dev, prev); err != nil {
			log.Warn("restore screen sleep settings", "err", err)
		}
	}
	if err != nil {
		restore() // the put may have half-applied
		return nil, err
	}
	return restore, nil
}

// BuildURL appends cb=<callback> to testURL, keeping its existing query
// untouched.
func BuildURL(testURL string, port int, runID int64) (string, error) {
	u, err := url.Parse(testURL)
	if err != nil {
		return "", fmt.Errorf("test_url: %w", err)
	}
	cb := "http://127.0.0.1:" + strconv.Itoa(port) + "/cb/" + strconv.FormatInt(runID, 10)
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += "cb=" + url.QueryEscape(cb)
	return u.String(), nil
}

func (r *Runner) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

func (r *Runner) opCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	t := r.OpTimeout
	if t == 0 {
		t = time.Minute
	}
	return context.WithTimeout(ctx, t)
}

// Execute runs runID on dev. It always leaves the run in a final status
// unless ctx is cancelled (service shutdown), in which case the run is
// marked as an error.
func (r *Runner) Execute(ctx context.Context, runID int64, dev adb.Device, di store.Device) {
	log := r.log().With("run", runID, "device", di.Serial)
	status, detail := r.execute(ctx, runID, dev, di, log)
	if ctx.Err() != nil && store.Active(status) {
		status, detail = store.StatusError, "interrupted: polish stopped"
	}
	if status == "" {
		return // already finalised
	}
	// Use a fresh context so shutdown can still record the outcome.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := r.Store.SetRunStatus(fctx, runID, status, detail); err != nil {
		log.Error("set final status", "err", err)
	}
	log.Info("run finished", "status", status, "detail", detail)
	r.afterRun(fctx, runID, status, log)
}

// afterRun applies batch-level consequences of a finished iteration.
func (r *Runner) afterRun(ctx context.Context, runID int64, status string, log *slog.Logger) {
	run, err := r.Store.GetRun(ctx, runID)
	if err != nil {
		return
	}
	// Remaining iterations on this device can't do better: don't run them.
	if status == store.StatusUnsupportedOS || status == store.StatusInstallFailed {
		if n, err := r.Store.CancelBatch(ctx, run.BatchID, run.DeviceSerial, "skipped: "+status+" on iteration "+strconv.Itoa(run.Iteration)); err == nil && n > 0 {
			log.Info("skipped remaining iterations", "count", n, "reason", status)
		}
	}
	// A watched process exiting during a passing run is normal (Chromium
	// recycles spare renderers): don't count it as a crash.
	if status == store.StatusPassed {
		if n, err := r.Store.DeleteCrashes(ctx, runID, string(crash.ProcessDied)); err != nil {
			log.Warn("drop process_died records", "err", err)
		} else if n > 0 {
			log.Debug("ignored process exits in a passing run", "count", n)
		}
	}
	if status == store.StatusPassed && run.Iteration > 1 && !r.Cfg.KeepPassingEvents {
		if err := r.Store.DeleteEvents(ctx, runID); err != nil {
			log.Warn("prune raw events", "err", err)
		}
	}
}

func (r *Runner) execute(ctx context.Context, runID int64, dev adb.Device, di store.Device, log *slog.Logger) (string, string) {
	run, err := r.Store.GetRun(ctx, runID)
	if err != nil {
		return store.StatusError, "load run: " + err.Error()
	}
	if !run.Active() {
		return "", ""
	}
	av, err := r.Store.AppVersion(ctx, run.AppVersionID)
	if err != nil {
		return store.StatusError, "load app version: " + err.Error()
	}
	browser, _ := r.Cfg.Browser(av.Package)
	log = log.With("package", av.Package, "version", av.VersionName)

	// 1. Compatibility.
	if av.MinSDK > 0 && di.SDKInt > 0 && av.MinSDK > di.SDKInt {
		return store.StatusUnsupportedOS, unsupportedDetail(av.MinSDK, di)
	}

	// 2. Install.
	if _, err := r.Store.SetRunStatus(ctx, runID, store.StatusInstalling, ""); err != nil {
		return store.StatusError, err.Error()
	}
	if st, d := r.install(ctx, run, av, dev, di, browser, log); st != "" {
		return st, d
	}

	// 3. Prepare the device: screen on, unlocked, and kept awake until the
	// run is over.
	if restore, err := r.keepAwake(ctx, dev, log); err != nil {
		log.Warn("keep screen awake", "err", err)
	} else {
		defer restore()
	}
	if err := r.op(ctx, func(c context.Context) error { return adb.Wake(c, dev) }); err != nil {
		log.Warn("wake device", "err", err)
	}
	port, _ := r.Cfg.CallbackPort()
	if err := r.op(ctx, func(c context.Context) error { return dev.Reverse(c, port) }); err != nil {
		return store.StatusError, "adb reverse: " + err.Error()
	}
	launchPkg, launchActivity := av.Package, browser.Activity
	watch := []string{av.Package}
	if browser.Kind == config.KindWebViewProvider {
		launchPkg, launchActivity = r.Cfg.WebViewHost.Package, r.Cfg.WebViewHost.Activity
		watch = append(watch, launchPkg)
	}
	if err := r.op(ctx, func(c context.Context) error { return adb.ForceStop(c, dev, launchPkg) }); err != nil {
		log.Warn("force-stop", "err", err)
	}

	// 4. Watch for crashes from now on (device clock).
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	crashes := make(chan crash.Crash, 8)
	monitorDone := r.startCrashMonitor(runCtx, runID, dev, di, watch, crashes, log)
	defer func() {
		cancelRun()
		select {
		case <-monitorDone:
		case <-time.After(15 * time.Second):
			log.Warn("crash monitor did not stop in time")
		}
	}()

	notices := r.Registry.Register(runID)
	defer r.Registry.Unregister(runID)

	// 5. Launch.
	target, err := BuildURL(r.Cfg.TestURL, port, runID)
	if err != nil {
		return store.StatusError, err.Error()
	}
	if err := r.op(ctx, func(c context.Context) error { return adb.StartURL(c, dev, launchPkg, launchActivity, target) }); err != nil {
		return store.StatusError, "launch: " + err.Error()
	}
	if _, err := r.Store.SetRunStatus(ctx, runID, store.StatusLaunched, ""); err != nil {
		return store.StatusError, err.Error()
	}
	log.Info("launched test page", "url", target)

	// 6. Tap through first-run screens until the page reports in.
	frCtx, stopFirstRun := context.WithCancel(ctx)
	defer stopFirstRun()
	firstRunDone := r.startFirstRun(frCtx, runID, dev, av.Package, watch, log)

	// 7. Wait.
	status, detail := r.wait(ctx, runID, notices, crashes, stopFirstRun)
	stopFirstRun()
	<-firstRunDone

	// Close the browser so the next run starts clean. The monitor is stopped
	// first so the force-stop isn't reported as a crash.
	cancelRun()
	<-monitorDone
	if err := r.op(context.WithoutCancel(ctx), func(c context.Context) error { return adb.ForceStop(c, dev, launchPkg) }); err != nil {
		log.Warn("force-stop after run", "err", err)
	}
	return status, detail
}

func unsupportedDetail(minSDK int, di store.Device) string {
	return fmt.Sprintf("requires API %d (Android %s+); device is API %d (Android %s)",
		minSDK, androidForAPI(minSDK), di.SDKInt, di.AndroidRelease)
}

func (r *Runner) op(ctx context.Context, f func(context.Context) error) error {
	c, cancel := r.opCtx(ctx)
	defer cancel()
	return f(c)
}

// install installs av unless (on a retest) it is already installed. It
// returns a final status if the run cannot continue.
func (r *Runner) install(ctx context.Context, run store.Run, av store.AppVersion, dev adb.Device, di store.Device, browser config.Browser, log *slog.Logger) (string, string) {
	// Retests (unless asked to reinstall) and repeat iterations reuse the
	// installed build when it is the right version.
	if (run.Trigger == store.TriggerRetest && !run.Reinstall) || run.Iteration > 1 {
		var installed int64
		err := r.op(ctx, func(c context.Context) (err error) {
			installed, err = adb.InstalledVersionCode(c, dev, av.Package)
			return err
		})
		if err == nil && installed == av.VersionCode {
			log.Info("version already installed; skipping install")
			return "", ""
		}
		if err != nil {
			log.Warn("read installed version", "err", err)
		}
	}
	apks, err := apkinfo.ListAPKs(av.Path)
	if err != nil || len(apks) == 0 {
		return store.StatusInstallFailed, fmt.Sprintf("APKs not available at %s: %v", av.Path, err)
	}
	t := r.InstallTimeout
	if t == 0 {
		t = 15 * time.Minute
	}
	ictx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	start := time.Now()
	err = adb.InstallMultiple(ictx, dev, av.Package+"_"+strconv.FormatInt(av.VersionCode, 10), apks)
	if err != nil {
		var ie *adb.InstallError
		if errors.As(err, &ie) {
			if s, d := ClassifyInstallError(ie, av.MinSDK, di); s != "" {
				return s, d
			}
		}
		return store.StatusInstallFailed, err.Error()
	}
	log.Info("installed", "apks", len(apks), "took", time.Since(start).Round(time.Second))
	if browser.Kind == config.KindWebViewProvider {
		err := r.op(ctx, func(c context.Context) error {
			_, err := dev.Shell(c, "cmd webviewupdate set-webview-implementation "+adb.Quote(av.Package))
			return err
		})
		if err != nil {
			log.Warn("select WebView implementation", "err", err)
		}
	}
	return "", ""
}

// ClassifyInstallError maps install failures to run statuses.
func ClassifyInstallError(ie *adb.InstallError, minSDK int, di store.Device) (string, string) {
	switch ie.Code {
	case "INSTALL_FAILED_OLDER_SDK":
		d := "INSTALL_FAILED_OLDER_SDK: " + strings.TrimSpace(ie.Output)
		if minSDK > 0 {
			d = unsupportedDetail(minSDK, di) + " (" + d + ")"
		}
		return store.StatusUnsupportedOS, d
	case "INSTALL_FAILED_NO_MATCHING_ABIS":
		return store.StatusInstallFailed, "no matching ABI for this device: " + strings.TrimSpace(ie.Output)
	}
	return store.StatusInstallFailed, ie.Error()
}

func (r *Runner) startCrashMonitor(ctx context.Context, runID int64, dev adb.Device, di store.Device, watch []string, out chan<- crash.Crash, log *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	since, err := r.opWithResult(ctx, func(c context.Context) (string, error) { return adb.DeviceEpoch(c, dev) })
	if err != nil {
		log.Warn("crash monitor disabled: read device clock", "err", err)
		close(done)
		return done
	}
	cmd := "logcat -b crash,events,main -v threadtime -v epoch -T " + since
	stream, err := dev.StreamShell(ctx, cmd)
	if err != nil {
		log.Warn("crash monitor disabled: start logcat", "err", err)
		close(done)
		return done
	}
	mon := &crash.Monitor{
		Watch: watch,
		OnDetect: func(c crash.Crash) {
			if c.Fatal {
				select {
				case out <- c:
				default:
				}
			}
		},
		OnComplete: func(c crash.Crash) {
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			err := r.Store.InsertCrash(sctx, store.Crash{
				RunID: runID, DeviceSerial: di.Serial, Process: c.Process, Kind: string(c.Kind),
				Signal: c.Signal, DetectedAt: c.Detected, Excerpt: c.Excerpt(),
			})
			if err != nil {
				log.Error("save crash", "err", err)
			}
			log.Warn("crash recorded", "kind", c.Kind, "process", c.Process, "signal", c.Signal)
		},
	}
	go func() {
		defer close(done)
		defer stream.Close()
		if err := mon.Run(ctx, stream); err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
			log.Warn("crash monitor stopped", "err", err)
		}
	}()
	return done
}

func (r *Runner) opWithResult(ctx context.Context, f func(context.Context) (string, error)) (string, error) {
	c, cancel := r.opCtx(ctx)
	defer cancel()
	return f(c)
}

// wait blocks until the page reports a final result, a crash is confirmed,
// the page goes quiet, or the run times out.
// startFirstRun runs the first-run skipper for the launched app in the
// background. Its actions are added to the run's log.
func (r *Runner) startFirstRun(ctx context.Context, runID int64, dev adb.Device, pkg string, watch []string, log *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	var rules []firstrun.Rule
	if r.Cfg.FirstRunFor(pkg) {
		rs := r.FirstRunRules
		if rs == nil {
			rs = firstrun.Builtin()
		}
		rules = rs.For(watch...)
	}
	if len(rules) == 0 {
		close(done)
		return done
	}
	addLog := func(level, msg string) {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		r.Store.InsertLogs(c, []store.LogEntry{{RunID: runID, TS: time.Now().UnixMilli(), Level: level, Message: msg, Source: "polish first-run"}})
	}
	sk := &firstrun.Skipper{
		Rules:       rules,
		MaxDuration: r.Cfg.FirstRun.MaxDuration.D(),
		Log:         log,
		OnAction:    func(a firstrun.Action) { addLog("info", "first-run screen skipped: "+a.String()) },
	}
	if r.FirstRunPoll > 0 {
		sk.Poll, sk.Settle = r.FirstRunPoll, r.FirstRunPoll
	}
	go func() {
		defer close(done)
		if _, err := sk.Run(ctx, dev); err != nil {
			log.Warn("first-run skipper", "err", err)
			addLog("warn", "first-run skipper: "+err.Error())
		}
	}()
	return done
}

func (r *Runner) wait(ctx context.Context, runID int64, notices <-chan Notice, crashes <-chan crash.Crash, firstEvent func()) (string, string) {
	runTimeout := time.NewTimer(r.Cfg.RunTimeout.D())
	defer runTimeout.Stop()
	hbTimeout := r.Cfg.HeartbeatTimeout.D()
	heartbeat := time.NewTimer(hbTimeout)
	defer heartbeat.Stop()
	var grace <-chan time.Time
	var pending *crash.Crash
	gotEvent := false

	for {
		select {
		case <-ctx.Done():
			return store.StatusError, "interrupted: polish stopped"
		case n := <-notices:
			if !gotEvent {
				gotEvent = true
				if firstEvent != nil {
					firstEvent() // the page is up: stop looking for first-run screens
				}
				r.Store.SetRunStatus(ctx, runID, store.StatusRunning, "")
			}
			if n.Final {
				st := store.StatusFailed
				if n.Status == "pass" {
					st = store.StatusPassed
				}
				detail := ""
				if pending != nil {
					detail = "crash observed before result: " + describe(*pending)
				}
				return st, detail
			}
			if !heartbeat.Stop() {
				select {
				case <-heartbeat.C:
				default:
				}
			}
			heartbeat.Reset(hbTimeout)
		case c := <-crashes:
			if pending == nil {
				cc := c
				pending = &cc
				grace = time.After(r.Cfg.CrashGrace.D())
			} else if c.Kind != pending.Kind {
				cc := c
				pending = &cc
			}
		case <-grace:
			r.Store.RefreshRunCounts(ctx, runID)
			return store.StatusCrashed, describe(*pending)
		case <-heartbeat.C:
			r.Store.RefreshRunCounts(ctx, runID)
			if !gotEvent {
				return store.StatusHung, fmt.Sprintf("page never reported within %s (check network, first-run screens, or that the page loads polish-client.js)", hbTimeout)
			}
			return store.StatusHung, fmt.Sprintf("no heartbeat for %s", hbTimeout)
		case <-runTimeout.C:
			r.Store.RefreshRunCounts(ctx, runID)
			return store.StatusTimeout, fmt.Sprintf("no final result within %s", r.Cfg.RunTimeout.D())
		}
	}
}

func describe(c crash.Crash) string {
	s := string(c.Kind) + " in " + c.Process
	if c.Signal != "" {
		s += " (" + c.Signal + ")"
	}
	return s
}

// androidForAPI maps API levels to Android versions for messages.
func androidForAPI(api int) string {
	m := map[int]string{
		21: "5.0", 22: "5.1", 23: "6", 24: "7.0", 25: "7.1", 26: "8.0", 27: "8.1", 28: "9",
		29: "10", 30: "11", 31: "12", 32: "12L", 33: "13", 34: "14", 35: "15", 36: "16", 37: "17",
	}
	if v, ok := m[api]; ok {
		return v
	}
	return "API " + strconv.Itoa(api)
}
