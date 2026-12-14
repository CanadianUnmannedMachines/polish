package adb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	adbexec "github.com/pgaskin/go-adb/adblib/adbexec/v2"
)

// Quote shell-quotes args for the device shell.
func Quote(args ...string) string { return adbexec.Quote(args...) }

// Props is the subset of getprop that polish uses.
type Props struct {
	Model          string
	AndroidRelease string
	SDKInt         int
}

var propLine = regexp.MustCompile(`^\[([^\]]+)\]: \[(.*)\]$`)

// GetProps reads device properties with a single getprop call.
func GetProps(ctx context.Context, d Device) (Props, error) {
	out, err := d.Shell(ctx, "getprop")
	if err != nil {
		return Props{}, err
	}
	m := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if sm := propLine.FindStringSubmatch(strings.TrimSpace(l)); sm != nil {
			m[sm[1]] = sm[2]
		}
	}
	p := Props{Model: m["ro.product.model"], AndroidRelease: m["ro.build.version.release"]}
	p.SDKInt, _ = strconv.Atoi(m["ro.build.version.sdk"])
	if p.SDKInt == 0 {
		return p, fmt.Errorf("getprop: ro.build.version.sdk missing")
	}
	return p, nil
}

// InstallError is a failed package install. Code is the INSTALL_* code if one
// was reported.
type InstallError struct {
	Code   string
	Output string
}

func (e *InstallError) Error() string {
	if e.Code != "" {
		return "install failed: " + e.Code + ": " + strings.TrimSpace(e.Output)
	}
	return "install failed: " + strings.TrimSpace(e.Output)
}

var installCode = regexp.MustCompile(`INSTALL_[A-Z_]+`)

// ParseInstallFailure extracts an InstallError from pm output, or nil if the
// output reports success.
func ParseInstallFailure(out string) *InstallError {
	if strings.Contains(out, "Success") && !strings.Contains(out, "Failure") {
		return nil
	}
	return &InstallError{Code: installCode.FindString(out), Output: out}
}

var sessionID = regexp.MustCompile(`\[(\d+)\]`)

// RemoteTmp is where APKs are staged before installation.
const RemoteTmp = "/data/local/tmp/polish"

const cleanupTimeout = 30 * time.Second

// InstallMultiple installs split APKs as one package, equivalent to
// `adb install-multiple -r -t -d <apks>`: the files are pushed, then a pm
// install session is created, written and committed.
func InstallMultiple(ctx context.Context, d Device, stageName string, apks []string) error {
	if len(apks) == 0 {
		return fmt.Errorf("no apks to install")
	}
	dir := path.Join(RemoteTmp, sanitize(stageName))
	if _, err := d.Shell(ctx, "rm -rf "+Quote(dir)+" && mkdir -p "+Quote(dir)); err != nil {
		return fmt.Errorf("prepare %s: %w", dir, err)
	}
	defer func() {
		// Best-effort cleanup, even if ctx was cancelled.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		d.Shell(cctx, "rm -rf "+Quote(dir))
	}()

	type staged struct {
		name, remote string
		size         int64
	}
	var files []staged
	var total int64
	for i, local := range apks {
		st, err := os.Stat(local)
		if err != nil {
			return err
		}
		name := fmt.Sprintf("%d_%s", i, sanitize(filepath.Base(local)))
		remote := path.Join(dir, name)
		if err := d.Push(ctx, local, remote); err != nil {
			return err
		}
		files = append(files, staged{name, remote, st.Size()})
		total += st.Size()
	}

	out, err := d.Shell(ctx, fmt.Sprintf("pm install-create -r -t -d -S %d", total))
	m := sessionID.FindStringSubmatch(out)
	if err != nil || m == nil {
		if ie := ParseInstallFailure(out); ie != nil && ie.Code != "" {
			return ie
		}
		return fmt.Errorf("pm install-create: %v: %s", err, strings.TrimSpace(out))
	}
	sid := m[1]
	committed := false
	defer func() {
		if !committed {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			d.Shell(cctx, "pm install-abandon "+sid)
		}
	}()
	for _, f := range files {
		out, err := d.Shell(ctx, fmt.Sprintf("pm install-write -S %d %s %s %s", f.size, sid, Quote(f.name), Quote(f.remote)))
		if err != nil || !strings.Contains(out, "Success") {
			if ie := ParseInstallFailure(out); ie != nil && ie.Code != "" {
				return ie
			}
			return fmt.Errorf("pm install-write %s: %v: %s", f.name, err, strings.TrimSpace(out))
		}
	}
	out, _ = d.Shell(ctx, "pm install-commit "+sid)
	committed = true // a commit attempt consumes the session either way
	if ie := ParseInstallFailure(out); ie != nil {
		return ie
	}
	return nil
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func sanitize(s string) string { return unsafeChars.ReplaceAllString(s, "_") }

var versionCodeRe = regexp.MustCompile(`versionCode=(\d+)`)

// InstalledVersionCode returns the installed versionCode of pkg, or 0 if it is
// not installed.
func InstalledVersionCode(ctx context.Context, d Device, pkg string) (int64, error) {
	out, err := d.Shell(ctx, "dumpsys package "+Quote(pkg))
	if err != nil {
		return 0, err
	}
	// Restrict to the "Packages:" section so a library's version isn't used.
	if i := strings.Index(out, "Package ["+pkg+"]"); i >= 0 {
		out = out[i:]
	} else {
		return 0, nil
	}
	m := versionCodeRe.FindStringSubmatch(out)
	if m == nil {
		return 0, nil
	}
	return strconv.ParseInt(m[1], 10, 64)
}

// Values KeepAwake writes while a test runs.
const (
	// stay_on_while_plugged_in bitmask: AC|USB|wireless|dock.
	AwakeStayOn = "15"
	// screen_off_timeout in ms (the maximum int).
	AwakeScreenTimeout = "2147483647"
)

// AwakeState is a phone's screen-sleep configuration, as read before
// KeepAwake changed it. "null" means the setting was unset.
type AwakeState struct {
	StayOn        string // settings global stay_on_while_plugged_in
	ScreenTimeout string // settings system screen_off_timeout
}

// IsAwake reports whether s holds the values KeepAwake writes, i.e. a
// previous run's restore never happened.
func (s AwakeState) IsAwake() bool {
	return s.StayOn == AwakeStayOn && s.ScreenTimeout == AwakeScreenTimeout
}

// KeepAwake stops the screen from sleeping and returns the settings it
// replaced, for RestoreAwake.
func KeepAwake(ctx context.Context, d Device) (AwakeState, error) {
	out, err := d.Shell(ctx, "settings get global stay_on_while_plugged_in; settings get system screen_off_timeout")
	if err != nil {
		return AwakeState{}, fmt.Errorf("read sleep settings: %w", err)
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return AwakeState{}, fmt.Errorf("read sleep settings: unexpected output %q", strings.TrimSpace(out))
	}
	prev := AwakeState{StayOn: f[0], ScreenTimeout: f[1]}
	_, err = d.Shell(ctx, "settings put global stay_on_while_plugged_in "+AwakeStayOn+
		"; settings put system screen_off_timeout "+AwakeScreenTimeout)
	if err != nil {
		return prev, fmt.Errorf("disable screen sleep: %w", err)
	}
	return prev, nil
}

// RestoreAwake puts back the settings KeepAwake replaced.
func RestoreAwake(ctx context.Context, d Device, s AwakeState) error {
	_, err := d.Shell(ctx, putSetting("global", "stay_on_while_plugged_in", s.StayOn)+
		"; "+putSetting("system", "screen_off_timeout", s.ScreenTimeout))
	return err
}

func putSetting(ns, key, val string) string {
	if val == "" || val == "null" {
		return "settings delete " + ns + " " + key
	}
	return "settings put " + ns + " " + key + " " + Quote(val)
}

// Wake turns the screen on and dismisses the keyguard. Dismissing only
// works without a secure lock screen (PIN, pattern, password): set the
// test phones' lock screen to None or Swipe. It returns an error if the
// screen is still off afterwards.
func Wake(ctx context.Context, d Device) error {
	if _, err := d.Shell(ctx, "input keyevent KEYCODE_WAKEUP"); err != nil {
		return fmt.Errorf("screen on: %w", err)
	}
	if _, err := d.Shell(ctx, "wm dismiss-keyguard"); err != nil {
		return fmt.Errorf("dismiss keyguard: %w", err)
	}
	out, err := d.Shell(ctx, "dumpsys power")
	if err == nil && strings.Contains(out, "mWakefulness=") && !strings.Contains(out, "mWakefulness=Awake") {
		return errors.New("screen is still off after KEYCODE_WAKEUP")
	}
	return nil
}

func ForceStop(ctx context.Context, d Device, pkg string) error {
	_, err := d.Shell(ctx, "am force-stop "+Quote(pkg))
	return err
}

// DeviceEpoch returns the device clock as "seconds.millis", the form logcat
// -T accepts.
func DeviceEpoch(ctx context.Context, d Device) (string, error) {
	out, err := d.Shell(ctx, "date +%s")
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(out)
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		return "", fmt.Errorf("unexpected date output %q", s)
	}
	return s + ".000", nil
}

// StartURL opens url in pkg (or pkg/activity) with a VIEW intent. The
// application_id extra makes Chromium browsers reuse one tab for polish
// instead of opening a new tab per run.
func StartURL(ctx context.Context, d Device, pkg, activity, url string) error {
	args := []string{"am", "start", "-a", "android.intent.action.VIEW", "-d", url,
		"--es", "com.android.browser.application_id", "polish"}
	if activity != "" {
		comp := activity
		if !strings.Contains(comp, "/") {
			comp = pkg + "/" + activity
		}
		args = append(args, "-n", comp)
	} else {
		args = append(args, "-p", pkg)
	}
	out, err := d.Shell(ctx, Quote(args...))
	if err != nil {
		return err
	}
	if strings.Contains(out, "Error:") || strings.Contains(out, "Exception") {
		return fmt.Errorf("am start: %s", strings.TrimSpace(out))
	}
	return nil
}
