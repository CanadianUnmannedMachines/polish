package adb_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polish/polish/internal/adb"
	"github.com/polish/polish/internal/adb/adbtest"
)

func TestGetProps(t *testing.T) {
	d := adbtest.NewDevice("S1")
	p, err := adb.GetProps(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if p.SDKInt != 34 || p.AndroidRelease != "14" || p.Model != "Pixel Test" {
		t.Errorf("props = %+v", p)
	}
}

func TestParseInstallFailure(t *testing.T) {
	if e := adb.ParseInstallFailure("Success\n"); e != nil {
		t.Errorf("success parsed as failure: %v", e)
	}
	e := adb.ParseInstallFailure("Failure [INSTALL_FAILED_OLDER_SDK: Requires newer sdk version #30 (current version is #29)]")
	if e == nil || e.Code != "INSTALL_FAILED_OLDER_SDK" {
		t.Errorf("got %+v", e)
	}
}

func apkDir(t *testing.T, names ...string) []string {
	dir := t.TempDir()
	var out []string
	for _, n := range names {
		p := filepath.Join(dir, n)
		os.WriteFile(p, []byte("apk"), 0o644)
		out = append(out, p)
	}
	return out
}

func TestInstallMultipleSequence(t *testing.T) {
	d := adbtest.NewDevice("S1")
	apks := apkDir(t, "base.apk", "split_config.arm64_v8a.apk")
	if err := adb.InstallMultiple(context.Background(), d, "com.x_1", apks); err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, c := range d.CallLog() {
		switch {
		case strings.HasPrefix(c, "push "):
			seq = append(seq, "push")
		case strings.Contains(c, "pm install-create"):
			seq = append(seq, "create")
		case strings.Contains(c, "pm install-write"):
			seq = append(seq, "write")
		case strings.Contains(c, "pm install-commit"):
			seq = append(seq, "commit")
		case strings.Contains(c, "pm install-abandon"):
			seq = append(seq, "abandon")
		}
	}
	want := "push push create write write commit"
	if got := strings.Join(seq, " "); got != want {
		t.Errorf("sequence = %q, want %q\ncalls: %v", got, want, d.CallLog())
	}
	if !strings.Contains(strings.Join(d.CallLog(), "\n"), "install-create -r -t -d -S 6") {
		t.Errorf("total size not passed to install-create: %v", d.CallLog())
	}
}

func TestInstallMultipleFailure(t *testing.T) {
	d := adbtest.NewDevice("S1")
	d.On("pm install-commit", "Failure [INSTALL_FAILED_OLDER_SDK: Requires newer sdk version #35 (current version is #29)]\n", nil)
	err := adb.InstallMultiple(context.Background(), d, "com.x_1", apkDir(t, "base.apk"))
	var ie *adb.InstallError
	if !errors.As(err, &ie) || ie.Code != "INSTALL_FAILED_OLDER_SDK" {
		t.Fatalf("err = %v", err)
	}
}

func TestKeepAwakeAndRestore(t *testing.T) {
	ctx := context.Background()
	d := adbtest.NewDevice("S1")
	d.On("settings get", "null\n30000\n", nil)
	prev, err := adb.KeepAwake(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if prev.StayOn != "null" || prev.ScreenTimeout != "30000" || prev.IsAwake() {
		t.Fatalf("prev = %+v", prev)
	}
	calls := strings.Join(d.CallLog(), "\n")
	if !strings.Contains(calls, "settings put global stay_on_while_plugged_in "+adb.AwakeStayOn) ||
		!strings.Contains(calls, "settings put system screen_off_timeout "+adb.AwakeScreenTimeout) {
		t.Fatalf("keep-awake settings not written: %v", d.CallLog())
	}
	if err := adb.RestoreAwake(ctx, d, prev); err != nil {
		t.Fatal(err)
	}
	last := d.CallLog()[len(d.CallLog())-1]
	if !strings.Contains(last, "settings delete global stay_on_while_plugged_in") ||
		!strings.Contains(last, "settings put system screen_off_timeout 30000") {
		t.Errorf("restore = %q", last)
	}

	d.On("settings get", "garbage\n", nil)
	if _, err := adb.KeepAwake(ctx, d); err == nil {
		t.Error("unparseable settings output accepted")
	}
}

func TestWake(t *testing.T) {
	ctx := context.Background()
	d := adbtest.NewDevice("S1")
	if err := adb.Wake(ctx, d); err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, c := range d.CallLog() {
		seq = append(seq, strings.TrimPrefix(c, "shell "))
	}
	if got := strings.Join(seq, "|"); got != "input keyevent KEYCODE_WAKEUP|wm dismiss-keyguard|dumpsys power" {
		t.Errorf("calls = %q", got)
	}
	d.On("dumpsys power", "  mWakefulness=Asleep\n", nil)
	if err := adb.Wake(ctx, d); err == nil {
		t.Error("screen off not reported")
	}
}

func TestInstalledVersionCode(t *testing.T) {
	d := adbtest.NewDevice("S1")
	d.On("dumpsys package", "Packages:\n  Package [com.opera.browser] (abc):\n    versionCode=1000001 minSdk=28 targetSdk=34\n    versionName=100.0.0.1\n", nil)
	v, err := adb.InstalledVersionCode(context.Background(), d, "com.opera.browser")
	if err != nil || v != 1000001 {
		t.Fatalf("v=%d err=%v", v, err)
	}
	d.On("dumpsys package", "Unable to find package: com.nope\n", nil)
	if v, _ := adb.InstalledVersionCode(context.Background(), d, "com.nope"); v != 0 {
		t.Errorf("missing package returned %d", v)
	}
}

func TestStartURLQuoting(t *testing.T) {
	d := adbtest.NewDevice("S1")
	url := "https://t.example/x?a=1&cb=http%3A%2F%2F127.0.0.1%3A8090%2Fcb%2F7"
	if err := adb.StartURL(context.Background(), d, "com.android.chrome", "", url); err != nil {
		t.Fatal(err)
	}
	calls := d.CallLog()
	last := calls[len(calls)-1]
	// The device shell must not see a bare '&' (it would background the
	// command and drop the rest of the URL).
	if strings.Contains(strings.ReplaceAll(last, `\&`, ""), "&") {
		t.Errorf("URL not quoted for the shell: %s", last)
	}
	if !strings.Contains(last, "-p") || !strings.Contains(last, "com.android.chrome") {
		t.Errorf("package not restricted: %s", last)
	}
	d.On("am start", "Error: Activity not started, unable to resolve Intent\n", nil)
	if err := adb.StartURL(context.Background(), d, "com.nope", "", url); err == nil {
		t.Error("am start error not detected")
	}
}

func TestReverseStatus(t *testing.T) {
	if err := adb.ReadReverseStatus(bytes.NewReader([]byte("OKAY"))); err != nil {
		t.Error(err)
	}
	err := adb.ReadReverseStatus(bytes.NewReader([]byte("FAIL000bcannot bind")))
	if err == nil || !strings.Contains(err.Error(), "cannot bind") {
		t.Errorf("err = %v", err)
	}
}
