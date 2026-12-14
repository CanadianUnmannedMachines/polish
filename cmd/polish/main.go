// Command polish continuously tests Android browser builds on real devices.
//
//	polish serve  [-config polish.yaml] [-ignore-existing]
//	polish retest -package com.opera.browser [-version-code N] [-device SERIAL,...] [-reinstall] [-reason "..."]
//	polish runs   [-package P] [-status S] [-limit N]
//	polish firstrun -package P [-dry-run] [-launch URL]   (develop first-run rules)
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/polish/polish/internal/adb"
	"github.com/polish/polish/internal/api"
	"github.com/polish/polish/internal/apkinfo"
	"github.com/polish/polish/internal/callback"
	"github.com/polish/polish/internal/config"
	"github.com/polish/polish/internal/devices"
	"github.com/polish/polish/internal/firstrun"
	"github.com/polish/polish/internal/runner"
	"github.com/polish/polish/internal/store"
	"github.com/polish/polish/internal/ui"
	"github.com/polish/polish/internal/watcher"
)

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  polish serve  [-config polish.yaml] [-ignore-existing] [-debug]
  polish retest -package PKG [-version-code N] [-device SERIAL[,SERIAL]] [-reinstall] [-reason TEXT] [-repeat N] [-server URL]
  polish runs   [-package PKG] [-status STATUS] [-limit N] [-server URL]
  polish firstrun -package PKG [-device SERIAL] [-launch URL] [-dry-run] [-rules FILE] [-adb ADDR]`)
	os.Exit(2)
}

// firstRun dumps a phone's screen and shows which first-run rule matches
// (-dry-run), or runs the skipper exactly as a test run would. The dump is
// taken the same way polish does it (streamed, never stored on the phone).
func firstRun(args []string) error {
	fs := flag.NewFlagSet("firstrun", flag.ExitOnError)
	pkg := fs.String("package", "", "package under test (selects its rules)")
	serial := fs.String("device", "", "device serial (default: the only connected device)")
	launch := fs.String("launch", "", "open this URL in the package first, as a test run does")
	dry := fs.Bool("dry-run", false, "only dump the screen and show what would be tapped")
	rulesFile := fs.String("rules", "", "extra rules file (same format as first_run.rules_file)")
	addr := fs.String("adb", "localhost:5037", "adb server address")
	maxDur := fs.Duration("max", 90*time.Second, "give up after this long")
	fs.Parse(args)
	if *pkg == "" {
		return errors.New("-package is required")
	}
	rules, err := firstrun.Load(*rulesFile)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	host := adb.NewServerHost(*addr)
	if *serial == "" {
		devs, err := host.Devices(ctx)
		if err != nil {
			return err
		}
		var online []string
		for _, d := range devs {
			if d.State == "device" {
				online = append(online, d.Serial)
			}
		}
		if len(online) != 1 {
			return fmt.Errorf("pass -device: %d devices online %v", len(online), online)
		}
		*serial = online[0]
	}
	dev := host.Device(*serial)
	if *launch != "" {
		if err := adb.ForceStop(ctx, dev, *pkg); err != nil {
			return err
		}
		if err := adb.StartURL(ctx, dev, *pkg, "", *launch); err != nil {
			return err
		}
		time.Sleep(2 * time.Second)
	}
	sk := &firstrun.Skipper{Rules: rules.For(*pkg), MaxDuration: *maxDur,
		Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	if *dry {
		nodes, err := sk.Dump(ctx, dev)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if n.Text != "" || n.Desc != "" || n.Clickable {
				fmt.Printf("%-9s %s  class=%s pkg=%s\n", map[bool]string{true: "clickable", false: ""}[n.Clickable], n.Describe(), n.Class, n.Package)
			}
		}
		if r, n := firstrun.Find(sk.Rules, nodes); r != nil {
			fmt.Printf("\nwould apply rule %s (%s) to %s\n", r.Name, r.Action, n.Describe())
		} else {
			fmt.Println("\nno rule matches this screen")
		}
		return nil
	}
	actions, err := sk.Run(ctx, dev)
	for _, a := range actions {
		fmt.Println(a.At.Format("15:04:05"), a)
	}
	if err == nil && len(actions) == 0 {
		fmt.Println("no first-run screens found")
	}
	return err
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "retest":
		err = retest(os.Args[2:])
	case "runs":
		err = runs(os.Args[2:])
	case "firstrun":
		err = firstRun(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "polish:", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "polish.yaml", "config file")
	debug := fs.Bool("debug", false, "debug logging")
	ignoreExisting := fs.Bool("ignore-existing", false,
		"record builds already in the drop folder without testing them (first-time setup); later drops are tested as usual")
	fs.Parse(args)

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	rulesFile := cfg.FirstRun.RulesFile
	if rulesFile != "" && !filepath.IsAbs(rulesFile) {
		rulesFile = filepath.Join(filepath.Dir(*cfgPath), rulesFile) // relative to the config file
	}
	firstRunRules, err := firstrun.Load(rulesFile)
	if err != nil {
		return err
	}
	if cfg.FirstRun.Enabled {
		log.Info("first-run screen skipping on", "rules_for", firstRunRules.Packages())
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer st.Close()

	host := adb.NewServerHost(cfg.AdbServerAddr)
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = host.Ping(pctx)
	cancel()
	if err != nil {
		return err
	}

	reg := runner.NewRegistry()
	run := &runner.Runner{Cfg: cfg, Store: st, Registry: reg, Log: log, FirstRunRules: firstRunRules}
	mgr := &devices.Manager{Host: host, Store: st, Cfg: cfg, Exec: run, Log: log}
	if err := mgr.Resume(ctx); err != nil {
		return err
	}

	// HTTP: callbacks, API, UI.
	mux := http.NewServeMux()
	mux.Handle("/cb/{runID}", &callback.Handler{Store: st, Registry: reg, Log: log})
	a := &api.API{Store: st, Devices: mgr}
	a.Register(mux)
	if err := (&ui.UI{Cfg: cfg, Store: st, API: a, Log: log}).Register(mux); err != nil {
		return err
	}
	srv := &http.Server{Addr: cfg.ListenAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 3)
	go func() {
		log.Info("listening", "addr", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	go func() { mgr.Run(ctx) }()

	// With -ignore-existing, folders present now are recorded (so they show
	// up in the UI and can be re-tested) but get no runs. Once recorded they
	// are known, so the flag only matters the first time.
	var ignore map[string]bool
	if *ignoreExisting {
		if ignore, err = watcher.Existing(cfg.WatchRoot); err != nil {
			return fmt.Errorf("list existing drops: %w", err)
		}
		log.Info("ignoring builds already in the drop folder", "folders", len(ignore))
	}

	drops := make(chan watcher.Drop)
	w := &watcher.Watcher{
		Root: cfg.WatchRoot, Interval: cfg.PollInterval.D(), StablePolls: cfg.StablePolls, Log: log,
		Known: func(ctx context.Context, d watcher.Drop) (bool, error) {
			return st.HasAppVersion(ctx, d.Package, d.VersionCode)
		},
	}
	go func() { w.Run(ctx, drops) }()
	log.Info("watching drop folder", "root", cfg.WatchRoot, "layout", "<package>/<version_name>/<version_code>/*.apk")

	for {
		select {
		case <-ctx.Done():
			log.Info("shutting down")
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			srv.Shutdown(sctx)
			// Give runners a moment to record that they were interrupted.
			time.Sleep(time.Second)
			return nil
		case err := <-errc:
			return err
		case d := <-drops:
			if err := handleDrop(ctx, cfg, st, mgr, log, d, !ignore[d.Dir]); err != nil {
				log.Error("new build", "dir", d.Dir, "err", err)
			}
		}
	}
}

func handleDrop(ctx context.Context, cfg *config.Config, st *store.Store, mgr *devices.Manager, log *slog.Logger, d watcher.Drop, test bool) error {
	info, err := apkinfo.Read(d.Dir, d.Package, d.VersionName, d.VersionCode)
	if err != nil {
		return err
	}
	for _, w := range info.Warnings {
		log.Warn("apk info", "dir", d.Dir, "warning", w)
	}
	browser, known := cfg.Browser(info.Package)
	if !known {
		log.Warn("package not in config `browsers`; testing it as a plain browser", "package", info.Package)
	}
	av, created, err := st.InsertAppVersion(ctx, store.AppVersion{
		Package: info.Package, BrowserName: browser.Name, VersionName: info.VersionName,
		VersionCode: info.VersionCode, MinSDK: info.MinSDK, Path: d.Dir,
	})
	if err != nil {
		return err
	}
	if !created {
		log.Info("build already known", "package", av.Package, "version_code", av.VersionCode)
		return nil
	}
	if !test {
		log.Info("existing build recorded, not tested", "browser", av.BrowserName, "version", av.VersionName, "version_code", av.VersionCode)
		return nil
	}
	log.Info("new build", "browser", av.BrowserName, "version", av.VersionName, "version_code", av.VersionCode, "min_sdk", av.MinSDK, "apks", len(info.APKs))
	_, err = mgr.Schedule(ctx, av, store.TriggerNewVersion, "", nil, false, cfg.RepetitionsFor(av.Package))
	return err
}

// ------------------------------------------------------------------ client

func defaultServer() string {
	if s := os.Getenv("POLISH_SERVER"); s != "" {
		return s
	}
	return "http://localhost:8090"
}

func retest(args []string) error {
	fs := flag.NewFlagSet("retest", flag.ExitOnError)
	server := fs.String("server", defaultServer(), "polish server URL (or $POLISH_SERVER)")
	pkg := fs.String("package", "", "package name, e.g. com.opera.browser (required)")
	code := fs.Int64("version-code", 0, "versionCode to test (default: latest detected)")
	devs := fs.String("device", "", "comma-separated device serials (default: all)")
	reinstall := fs.Bool("reinstall", false, "reinstall even if the version is already installed")
	reason := fs.String("reason", "", "why this retest is being run, shown in the UI")
	repeat := fs.Int("repeat", 1, "iterations per device (e.g. 1000 to measure flakiness)")
	fs.Parse(args)
	if *pkg == "" {
		return errors.New("-package is required")
	}
	req := api.RetestRequest{Package: *pkg, VersionCode: *code, Reinstall: *reinstall, Reason: *reason, Repeat: *repeat}
	if *devs != "" {
		for _, d := range strings.Split(*devs, ",") {
			if d = strings.TrimSpace(d); d != "" {
				req.Devices = append(req.Devices, d)
			}
		}
	}
	body, _ := json.Marshal(req)
	resp, err := http.Post(strings.TrimRight(*server, "/")+"/api/retest", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(out)))
	}
	var res devices.ScheduleResult
	if err := json.Unmarshal(out, &res); err != nil {
		return err
	}
	fmt.Printf("queued %d run(s) in batch %s\n", len(res.RunIDs), res.BatchID)
	for serial, why := range res.Skipped {
		fmt.Printf("  skipped %s: %s\n", serial, why)
	}
	fmt.Printf("follow progress: %s/batches/%s\n", strings.TrimRight(*server, "/"), res.BatchID)
	return nil
}

func runs(args []string) error {
	fs := flag.NewFlagSet("runs", flag.ExitOnError)
	server := fs.String("server", defaultServer(), "polish server URL (or $POLISH_SERVER)")
	pkg := fs.String("package", "", "filter by package")
	status := fs.String("status", "", "filter by status")
	limit := fs.Int("limit", 30, "maximum runs")
	fs.Parse(args)
	u := fmt.Sprintf("%s/api/runs?limit=%d&package=%s&status=%s", strings.TrimRight(*server, "/"), *limit, url.QueryEscape(*pkg), url.QueryEscape(*status))
	resp, err := http.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s: %s", resp.Status, b)
	}
	var list []api.RunJSON
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN\tBROWSER\tVERSION\tCHROME\tANDROID\tDEVICE\tSTATUS\tTESTS\tTRIGGER\tDETAIL")
	for _, r := range list {
		tests := ""
		if r.Total > 0 {
			tests = fmt.Sprintf("%d/%d", r.Passed, r.Total)
		}
		detail := r.Detail
		if len(detail) > 70 {
			detail = detail[:67] + "..."
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Browser, r.VersionName, r.ChromeVersion,
			r.AndroidRelease, r.DeviceName, r.Status, tests, r.Trigger, detail)
	}
	return tw.Flush()
}
