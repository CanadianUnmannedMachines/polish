package firstrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Real `uiautomator dump`s of Opera 104.4's first-run flow on a Pixel 7 Pro
// (Android 16), in the order the screens appear.
var operaScreens = []struct {
	file string
	rule string // built-in rule expected to fire; "" = none
	do   string
}{
	{"1-welcome-terms.xml", "opera-welcome-terms", "tap 540,2172"},
	{"2-default-browser.xml", "opera-skip", "tap 975,192"},
	{"3-notifications.xml", "opera-skip", "tap 975,192"},
	{"4-data-consent.xml", "opera-data-customize", "tap 283,2172"},
	{"5-data-customize.xml", "opera-data-deselect-all", "tap 1016,181"},
	{"6-data-deselected.xml", "opera-data-confirm", "tap 540,2172"},
	{"7-setup-start-browsing.xml", "opera-start-browsing", "tap 540,2172"},
	{"8-browser.xml", "", ""},
}

func readDump(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "opera104", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBuiltinRulesOnOperaScreens(t *testing.T) {
	rules := Builtin().For("com.opera.browser")
	for _, s := range operaScreens {
		nodes, err := ParseDump(readDump(t, s.file))
		if err != nil {
			t.Fatalf("%s: %v", s.file, err)
		}
		r, n := Find(rules, nodes)
		got := ""
		if r != nil {
			got = r.Name
		}
		if got != s.rule {
			t.Errorf("%s: rule %q, want %q (node %s)", s.file, got, s.rule, n.Describe())
		}
	}
	// Opera's rules must never fire for another browser.
	nodes, _ := ParseDump(readDump(t, "1-welcome-terms.xml"))
	if r, _ := Find(Builtin().For("com.android.chrome"), nodes); r != nil {
		t.Errorf("Chrome rules matched Opera's screen: %s", r.Name)
	}
	// Nor must the consent screen ever be answered with "Allow".
	for _, r := range rules {
		if strings.Contains(r.Match.ID, "allow_button") || r.Match.Text == "Allow" {
			t.Errorf("rule %s accepts data collection", r.Name)
		}
	}
}

// phone simulates a device walking through screens: every input command
// moves to the next screen and is recorded.
type phone struct {
	mu      sync.Mutex
	screens []string
	i       int
	inputs  []string
	stdout  bool // supports `uiautomator dump /dev/stdout`
	stuck   bool // inputs have no effect
	files   []string
}

func (p *phone) Shell(ctx context.Context, cmd string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case cmd == stdoutDump:
		if !p.stdout {
			return "ERROR: could not create file /dev/stdout\n", errors.New("exit status 1")
		}
		return p.screens[p.i] + "UI hierchary dumped to: /dev/stdout\n", nil
	case strings.HasPrefix(cmd, "uiautomator dump /data/local/tmp/"):
		p.files = append(p.files, cmd)
		return p.screens[p.i], nil
	case strings.HasPrefix(cmd, "input "):
		p.inputs = append(p.inputs, cmd)
		if !p.stuck && p.i < len(p.screens)-1 {
			p.i++
		}
		return "", nil
	}
	return "", errors.New("unexpected command " + cmd)
}

func operaPhone(t *testing.T) *phone {
	p := &phone{stdout: true}
	for _, s := range operaScreens {
		p.screens = append(p.screens, readDump(t, s.file))
	}
	return p
}

func fastSkipper(rules []Rule) *Skipper {
	return &Skipper{Rules: rules, Poll: time.Millisecond, Settle: time.Millisecond, MaxDuration: 5 * time.Second}
}

func TestSkipperWalksOperaFirstRun(t *testing.T) {
	p := operaPhone(t)
	var seen []string
	sk := fastSkipper(Builtin().For("com.opera.browser"))
	sk.OnAction = func(a Action) { seen = append(seen, a.Rule) }
	actions, err := sk.Run(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, s := range operaScreens {
		if s.rule != "" {
			want = append(want, s.rule+": "+s.do)
		}
	}
	var got []string
	for _, a := range actions {
		got = append(got, a.Rule+": "+a.Do)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("actions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(seen) != len(actions) {
		t.Errorf("OnAction called %d times for %d actions", len(seen), len(actions))
	}
	if len(p.files) != 0 {
		t.Errorf("dumped to a file although /dev/stdout works: %v", p.files)
	}
}

func TestSkipperFileFallback(t *testing.T) {
	p := operaPhone(t)
	p.stdout = false
	actions, err := fastSkipper(Builtin().For("com.opera.browser")).Run(context.Background(), p)
	if err != nil || len(actions) != 7 {
		t.Fatalf("actions=%d err=%v", len(actions), err)
	}
	if len(p.files) == 0 || !strings.Contains(p.files[0], "rm -f") {
		t.Errorf("fallback dump does not clean up: %v", p.files)
	}
}

func TestSkipperStuck(t *testing.T) {
	p := operaPhone(t)
	p.stuck = true
	_, err := fastSkipper(Builtin().For("com.opera.browser")).Run(context.Background(), p)
	if !errors.Is(err, ErrStuck) {
		t.Fatalf("err = %v, want ErrStuck", err)
	}
	if len(p.inputs) != 3 {
		t.Errorf("tapped %d times, want 3", len(p.inputs))
	}
}

func TestSkipperStopsOnCancel(t *testing.T) {
	p := operaPhone(t)
	p.i = len(p.screens) - 1 // no first-run screens: polls until cancelled
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		fastSkipper(Builtin().For("com.opera.browser")).Run(ctx, p)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("skipper ignored cancellation")
	}
}

func TestRulesFile(t *testing.T) {
	extra, err := ParseRules([]byte(`
com.opera.browser:
  - name: opera-skip
    match: { text: "Not now" }
    action: back
"*":
  - name: dismiss-anr
    match: { id: "android:id/aerr_wait" }
`))
	if err != nil {
		t.Fatal(err)
	}
	rules := Merge(extra, Builtin()).For("com.opera.browser")
	if rules[0].Name != "opera-skip" || rules[0].Action != "back" || rules[0].Match.Package != "com.opera.browser" {
		t.Errorf("override not first: %+v", rules[0])
	}
	n := 0
	for _, r := range rules {
		if r.Name == "opera-skip" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("opera-skip present %d times", n)
	}
	last := rules[len(rules)-1]
	if last.Name != "android-notification-permission-deny" && last.Name != "dismiss-anr" {
		t.Errorf("* rules not last: %s", last.Name)
	}

	for _, bad := range []string{
		"p:\n  - name: x\n    match: {}\n",
		"p:\n  - name: x\n    match: {text: a}\n    action: swipe\n",
		"p:\n  - match: {text: a}\n",
		"p:\n  - name: x\n    match: {text_regex: '('}\n",
		"p:\n  - name: x\n    match: {text: a}\n  - name: x\n    match: {text: b}\n",
	} {
		if _, err := ParseRules([]byte(bad)); err == nil {
			t.Errorf("accepted invalid rules:\n%s", bad)
		}
	}
}

func TestParseDumpTrailer(t *testing.T) {
	nodes, err := ParseDump("<?xml version='1.0' ?><hierarchy rotation=\"0\"><node text=\"Hi\" bounds=\"[0,0][10,20]\" package=\"p\"><node checked=\"true\" bounds=\"[1,2][3,4]\"/></node></hierarchy>UI hierchary dumped to: /dev/stdout")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || nodes[0].Text != "Hi" || !nodes[1].Checked {
		t.Fatalf("nodes = %+v", nodes)
	}
	if x, y := nodes[0].Bounds.Center(); x != 5 || y != 10 {
		t.Errorf("center = %d,%d", x, y)
	}
	if _, err := ParseDump("ERROR: could not get idle state."); err == nil {
		t.Error("error output parsed")
	}
}
