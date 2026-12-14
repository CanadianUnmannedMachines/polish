package runner

import (
	"context"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/polish/polish/internal/adb"
	"github.com/polish/polish/internal/adb/adbtest"
)

func TestKeepAwakeRestoresPhoneOwnSettings(t *testing.T) {
	ctx := context.Background()
	r := &Runner{}
	d := adbtest.NewDevice("S1")
	d.On("settings get", "3\n60000\n", nil)
	restore, err := r.keepAwake(ctx, d, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	restore()
	if last := d.CallLog()[len(d.CallLog())-1]; !strings.Contains(last, "screen_off_timeout 60000") {
		t.Fatalf("restore = %q", last)
	}

	// A restore that never happened leaves the keep-awake values behind; the
	// next run must still restore the phone's own settings.
	d.On("settings get", adb.AwakeStayOn+"\n"+adb.AwakeScreenTimeout+"\n", nil)
	restore, err = r.keepAwake(ctx, d, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	restore()
	last := d.CallLog()[len(d.CallLog())-1]
	if !strings.Contains(last, "stay_on_while_plugged_in 3") || !strings.Contains(last, "screen_off_timeout 60000") {
		t.Errorf("restore after leftover = %q", last)
	}
}

func TestBuildURL(t *testing.T) {
	got, err := BuildURL("https://t.example/suite/index.html?suite=full&b=2#frag", 8090, 42)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(got)
	q := u.Query()
	if q.Get("cb") != "http://127.0.0.1:8090/cb/42" || q.Get("suite") != "full" || q.Get("b") != "2" || u.Fragment != "frag" {
		t.Errorf("BuildURL = %s", got)
	}
	got, _ = BuildURL("https://t.example/", 8090, 1)
	if got != "https://t.example/?cb=http%3A%2F%2F127.0.0.1%3A8090%2Fcb%2F1" {
		t.Errorf("BuildURL without query = %s", got)
	}
}
