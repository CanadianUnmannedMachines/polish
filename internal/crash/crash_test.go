package crash

import (
	"context"
	"strings"
	"sync"
	"testing"
)

var watch = []string{"com.android.chrome"}

func TestClassify(t *testing.T) {
	cases := []struct {
		name  string
		line  string
		kind  Kind
		proc  string
		fatal bool
		ok    bool
	}{
		{"tombstone renderer", "1765400001.100  4321  4321 F DEBUG   : pid: 4100, tid: 4120, name: CrRendererMain  >>> com.android.chrome:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0 <<<",
			NativeCrash, "com.android.chrome:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0", true, true},
		{"tombstone other app", "F DEBUG   : pid: 1, tid: 1, name: x  >>> com.other.app <<<", "", "", false, false},
		{"tombstone package prefix only", "F DEBUG   : >>> com.android.chromex <<<", "", "", false, false},
		{"java crash", "E AndroidRuntime: Process: com.android.chrome, PID: 4000", JavaCrash, "com.android.chrome", true, true},
		{"lmkd", "I lowmemorykiller: Kill 'com.android.chrome:sandboxed_process1:org.chromium.content.app.SandboxedProcessService0:1' (5001), uid 99001, oom_score_adj 200 to free 300000kB",
			LMKKill, "com.android.chrome:sandboxed_process1:org.chromium.content.app.SandboxedProcessService0:1", true, true},
		{"am_kill lmk", "I am_kill : [0,5002,com.android.chrome:privileged_process0,100,lmk]", LMKKill, "com.android.chrome:privileged_process0", true, true},
		{"am_kill other reason", "I am_kill : [0,5002,com.android.chrome:sandboxed_process0,900,empty #17]", "", "", false, false},
		{"am_proc_died", "I am_proc_died: [0,5003,com.android.chrome:sandboxed_process2,0,2]", ProcessDied, "com.android.chrome:sandboxed_process2", false, true},
		{"unrelated", "I chromium: [INFO:CONSOLE(1)] hello", "", "", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, ok := Classify(c.line, watch)
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v (%+v)", ok, c.ok, m)
			}
			if !ok {
				return
			}
			if m.Kind != c.kind || m.Process != c.proc || m.Fatal != c.fatal {
				t.Errorf("got %+v, want kind=%s proc=%s fatal=%v", m, c.kind, c.proc, c.fatal)
			}
		})
	}
}

func TestSignal(t *testing.T) {
	if s := Signal("F libc    : Fatal signal 11 (SIGSEGV), code 1 (SEGV_MAPERR)"); s != "SIGSEGV" {
		t.Errorf("Signal = %q", s)
	}
	if s := Signal("F DEBUG   : signal 5 (SIGTRAP), code 1 (TRAP_BRKPT)"); s != "SIGTRAP" {
		t.Errorf("Signal = %q", s)
	}
}

const v8OOMTombstone = `1765400010.000  4100  4120 F libc    : Fatal signal 5 (SIGTRAP), code 1 (TRAP_BRKPT), fault addr 0x7a in tid 4120 (CrRendererMain), pid 4100 (sandboxed_process0)
1765400010.200  4200  4200 F DEBUG   : *** *** *** *** *** *** *** *** *** *** *** *** *** *** *** ***
1765400010.200  4200  4200 F DEBUG   : Build fingerprint: 'google/redfin/redfin:14/UP1A/1:user/release-keys'
1765400010.200  4200  4200 F DEBUG   : pid: 4100, tid: 4120, name: CrRendererMain  >>> com.android.chrome:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0 <<<
1765400010.200  4200  4200 F DEBUG   : signal 5 (SIGTRAP), code 1 (TRAP_BRKPT), fault addr 0x7a
1765400010.200  4200  4200 F DEBUG   : Abort message: '[FATAL:v8_initializer.cc(642)] V8 process OOM (Reached heap limit).'
1765400010.201  4200  4200 F DEBUG   :     x0  0000000000000000  x1  0000000000000000
1765400010.201  4200  4200 F DEBUG   : backtrace:
1765400010.201  4200  4200 F DEBUG   :       #00 pc 0000000004a1c2f0  /data/app/~~x/com.google.android.trichromelibrary_1/base.apk (v8::internal::V8::FatalProcessOutOfMemory+412)`

func runMonitor(t *testing.T, logs string, watch []string) (detected, completed []Crash) {
	t.Helper()
	var mu sync.Mutex
	m := &Monitor{
		Watch:      watch,
		OnDetect:   func(c Crash) { mu.Lock(); detected = append(detected, c); mu.Unlock() },
		OnComplete: func(c Crash) { mu.Lock(); completed = append(completed, c); mu.Unlock() },
	}
	if err := m.Run(context.Background(), strings.NewReader(logs)); err != nil {
		t.Fatal(err)
	}
	return detected, completed
}

func TestMonitorRendererOOM(t *testing.T) {
	_, completed := runMonitor(t, v8OOMTombstone, watch)
	if len(completed) != 1 {
		t.Fatalf("want 1 crash, got %d: %+v", len(completed), completed)
	}
	c := completed[0]
	if c.Kind != RendererOOM || c.Signal != "SIGTRAP" || !c.Fatal {
		t.Errorf("crash = kind %s signal %s fatal %v", c.Kind, c.Signal, c.Fatal)
	}
	if !strings.Contains(c.Excerpt(), "Fatal signal 5") || !strings.Contains(c.Excerpt(), "backtrace") {
		t.Errorf("excerpt is missing context:\n%s", c.Excerpt())
	}
}

func TestMonitorSegvAndMerge(t *testing.T) {
	logs := `F libc    : Fatal signal 11 (SIGSEGV), code 1 (SEGV_MAPERR) in tid 4120 (CrRendererMain), pid 4100 (sandboxed_process0)
F DEBUG   : pid: 4100, tid: 4120, name: CrRendererMain  >>> com.android.chrome:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0 <<<
F DEBUG   : signal 11 (SIGSEGV), code 1 (SEGV_MAPERR), fault addr 0x0
I am_proc_died: [0,4100,com.android.chrome:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0,0,2]`
	detected, completed := runMonitor(t, logs, watch)
	if len(completed) != 1 {
		t.Fatalf("tombstone + am_proc_died should merge into one crash, got %d", len(completed))
	}
	if completed[0].Kind != NativeCrash || completed[0].Signal != "SIGSEGV" {
		t.Errorf("crash = %+v", completed[0])
	}
	if len(detected) == 0 || !detected[0].Fatal {
		t.Errorf("fatal crash not reported to OnDetect: %+v", detected)
	}
}

func TestMonitorIgnoresOtherApps(t *testing.T) {
	logs := `F DEBUG   : pid: 1, tid: 1, name: x  >>> com.other.browser:sandboxed_process0 <<<
F DEBUG   : signal 11 (SIGSEGV)
E AndroidRuntime: Process: com.other.app, PID: 77`
	_, completed := runMonitor(t, logs, watch)
	if len(completed) != 0 {
		t.Fatalf("other apps' crashes attributed: %+v", completed)
	}
}

func TestMonitorWebViewHostAndProvider(t *testing.T) {
	logs := `I lowmemorykiller: Kill 'com.google.android.webview:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0' (900), uid 99000, oom_score_adj 0`
	_, completed := runMonitor(t, logs, []string{"com.google.android.webview", "com.example.webviewshell"})
	if len(completed) != 1 || completed[0].Kind != LMKKill {
		t.Fatalf("want one lmk_kill, got %+v", completed)
	}
}

func TestProcessDiedIsNotFatal(t *testing.T) {
	logs := `I am_proc_died: [0,4100,com.android.chrome:sandboxed_process3,0,2]`
	detected, completed := runMonitor(t, logs, watch)
	if len(completed) != 1 || completed[0].Fatal {
		t.Fatalf("process_died should be recorded but not fatal: %+v", completed)
	}
	for _, d := range detected {
		if d.Fatal {
			t.Errorf("non-fatal event reported fatal: %+v", d)
		}
	}
}
