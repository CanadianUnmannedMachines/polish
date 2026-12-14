// Package crash detects browser and renderer crashes (including
// out-of-memory) in a streamed logcat.
//
// The stream should come from
//
//	logcat -b crash,events,main -v threadtime -v epoch -T <deviceEpoch>
//
// Processes are matched by name: a watched package matches the package's
// main process and every child process named "<pkg>:…", which covers
// Chromium renderers (<pkg>:sandboxed_process0:…), privileged and GPU
// processes. Names are used instead of PIDs because renderer PIDs change.
package crash

import (
	"bufio"
	"context"
	"io"
	"regexp"
	"strings"
	"time"
)

type Kind string

const (
	NativeCrash Kind = "native_crash" // tombstone (SIGSEGV, SIGABRT, SIGTRAP, …)
	JavaCrash   Kind = "java_crash"   // FATAL EXCEPTION
	RendererOOM Kind = "renderer_oom" // child process aborted with an OOM marker
	BrowserOOM  Kind = "browser_oom"  // main process aborted with an OOM marker
	LMKKill     Kind = "lmk_kill"     // killed by the low memory killer
	ProcessDied Kind = "process_died" // informational: a watched process exited
)

func priority(k Kind) int {
	switch k {
	case RendererOOM, BrowserOOM:
		return 5
	case NativeCrash, JavaCrash:
		return 4
	case LMKKill:
		return 3
	case ProcessDied:
		return 1
	}
	return 0
}

// Match is one log line attributed to a watched process.
type Match struct {
	Kind    Kind
	Process string
	Signal  string
	Fatal   bool
}

var (
	reTombstone = regexp.MustCompile(`>>> (\S+) <<<`)
	reJava      = regexp.MustCompile(`AndroidRuntime.*Process: ([^,\s]+)`)
	reAmKill    = regexp.MustCompile(`\bam_kill\s*:\s*\[(.*)\]`)
	reProcDied  = regexp.MustCompile(`\bam_proc_died\s*:\s*\[(.*)\]`)
	reLMK       = regexp.MustCompile(`(?i)(?:lowmemorykiller|lmkd).*\bKill(?:ing)? '([^']+)'`)
	reAMDied    = regexp.MustCompile(`ActivityManager.*Process (\S+) \(pid \d+\) has died`)
	reSignal    = regexp.MustCompile(`(?i)\bsignal \d+ \((SIG[A-Z0-9]+)\)`)
	reMemReason = regexp.MustCompile(`(?i)lmk|low ?mem|oom|memory`)
	reOOM       = regexp.MustCompile(`(?i)out of memory|\boom\b|FatalProcessOutOfMemory|OnNoMemory|TerminateBecauseOutOfMemory|ran out of memory|allocation failed.*process out of memory`)
)

// Watching reports whether process name proc belongs to one of pkgs.
func Watching(proc string, pkgs []string) bool {
	for _, p := range pkgs {
		if p == "" {
			continue
		}
		if proc == p || strings.HasPrefix(proc, p+":") {
			return true
		}
	}
	return false
}

func bracketFields(s string) []string {
	f := strings.Split(s, ",")
	for i := range f {
		f[i] = strings.TrimSpace(f[i])
	}
	return f
}

// Classify attributes a single logcat line to a watched process.
func Classify(line string, watch []string) (Match, bool) {
	if m := reTombstone.FindStringSubmatch(line); m != nil {
		if Watching(m[1], watch) {
			return Match{Kind: NativeCrash, Process: m[1], Signal: Signal(line), Fatal: true}, true
		}
		return Match{}, false
	}
	if m := reJava.FindStringSubmatch(line); m != nil {
		if Watching(m[1], watch) {
			return Match{Kind: JavaCrash, Process: m[1], Fatal: true}, true
		}
		return Match{}, false
	}
	if m := reLMK.FindStringSubmatch(line); m != nil {
		if Watching(m[1], watch) {
			return Match{Kind: LMKKill, Process: m[1], Fatal: true}, true
		}
		return Match{}, false
	}
	if m := reAmKill.FindStringSubmatch(line); m != nil {
		// [User, PID, Process Name, OomAdj, Reason]
		f := bracketFields(m[1])
		if len(f) >= 5 && Watching(f[2], watch) && reMemReason.MatchString(strings.Join(f[4:], ",")) {
			return Match{Kind: LMKKill, Process: f[2], Fatal: true}, true
		}
		return Match{}, false
	}
	if m := reProcDied.FindStringSubmatch(line); m != nil {
		f := bracketFields(m[1])
		if len(f) >= 3 && Watching(f[2], watch) {
			return Match{Kind: ProcessDied, Process: f[2]}, true
		}
		return Match{}, false
	}
	if m := reAMDied.FindStringSubmatch(line); m != nil {
		if Watching(m[1], watch) {
			return Match{Kind: ProcessDied, Process: m[1]}, true
		}
	}
	return Match{}, false
}

// Signal extracts "SIGxxx" from a "signal N (SIGxxx)" fragment.
func Signal(line string) string {
	if m := reSignal.FindStringSubmatch(line); m != nil {
		return strings.ToUpper(m[1])
	}
	return ""
}

// IsOOM reports whether a line carries an out-of-memory marker.
func IsOOM(line string) bool { return reOOM.MatchString(line) }

// Crash is a detected event with its surrounding log lines.
type Crash struct {
	Kind     Kind
	Process  string
	Signal   string
	Fatal    bool
	Detected time.Time
	Lines    []string
}

func (c *Crash) Excerpt() string { return strings.Join(c.Lines, "\n") }

func (c *Crash) absorb(m Match) {
	if priority(m.Kind) > priority(c.Kind) {
		c.Kind = m.Kind
	}
	if c.Signal == "" {
		c.Signal = m.Signal
	}
	c.Fatal = c.Fatal || m.Fatal
}

func (c *Crash) markOOM() {
	if strings.Contains(c.Process, ":") {
		c.Kind = RendererOOM
	} else {
		c.Kind = BrowserOOM
	}
	c.Fatal = true
}

// Monitor turns a logcat stream into crashes.
type Monitor struct {
	Watch []string
	// OnDetect is called as soon as a watched process is seen crashing, with
	// the crash as known so far. It may be called again for the same crash
	// if it becomes fatal later (e.g. process_died upgraded to lmk_kill).
	OnDetect func(Crash)
	// OnComplete is called once per crash when its excerpt is complete.
	OnComplete func(Crash)

	Before      int           // lines kept before the first match (default 30)
	After       int           // lines collected after it (default 200)
	MergeWindow time.Duration // matches for the same process within this window are one crash (default 10s)

	now func() time.Time
}

// Run consumes r until EOF or ctx is done. Any crash still collecting lines
// is completed before returning.
func (m *Monitor) Run(ctx context.Context, r io.Reader) error {
	before, after, window := m.Before, m.After, m.MergeWindow
	if before <= 0 {
		before = 30
	}
	if after <= 0 {
		after = 200
	}
	if window <= 0 {
		window = 10 * time.Second
	}
	now := m.now
	if now == nil {
		now = time.Now
	}

	ring := make([]string, 0, before)
	var cur *Crash
	remaining := 0
	lastFatal := false

	complete := func() {
		if cur != nil && m.OnComplete != nil {
			m.OnComplete(*cur)
		}
		cur = nil
	}
	detect := func() {
		if m.OnDetect != nil {
			m.OnDetect(*cur)
		}
		lastFatal = cur.Fatal
	}

	lines := make(chan string)
	errc := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				errc <- ctx.Err()
				return
			}
		}
		errc <- sc.Err()
		close(lines)
	}()

	var runErr error
loop:
	for {
		var line string
		var ok bool
		select {
		case <-ctx.Done():
			runErr = ctx.Err()
			break loop
		case line, ok = <-lines:
			if !ok {
				runErr = <-errc
				break loop
			}
		}

		match, matched := Classify(line, m.Watch)
		switch {
		case matched && cur != nil && (cur.Process == match.Process || now().Sub(cur.Detected) < window && sameApp(cur.Process, match.Process)):
			cur.absorb(match)
			cur.Lines = append(cur.Lines, line)
			if cur.Fatal && !lastFatal {
				detect()
			}
		case matched:
			complete()
			cur = &Crash{Kind: match.Kind, Process: match.Process, Signal: match.Signal, Fatal: match.Fatal, Detected: now()}
			cur.Lines = append(append(cur.Lines, ring...), line)
			// The libc "Fatal signal" line precedes the tombstone header.
			if cur.Signal == "" {
				for i := len(ring) - 1; i >= 0 && i >= len(ring)-15; i-- {
					if s := Signal(ring[i]); s != "" {
						cur.Signal = s
						break
					}
				}
			}
			for _, l := range ring {
				if IsOOM(l) && cur.Kind == NativeCrash {
					cur.markOOM()
				}
			}
			remaining = after
			detect()
		case cur != nil:
			cur.Lines = append(cur.Lines, line)
			if cur.Signal == "" {
				cur.Signal = Signal(line)
			}
			if (cur.Kind == NativeCrash || cur.Kind == JavaCrash) && IsOOM(line) {
				cur.markOOM()
				detect()
			}
			remaining--
			if remaining <= 0 {
				complete()
			}
		}

		if len(ring) == before {
			copy(ring, ring[1:])
			ring = ring[:before-1]
		}
		ring = append(ring, line)
	}
	complete()
	if runErr == io.EOF {
		runErr = nil
	}
	return runErr
}

// sameApp reports whether two process names belong to the same package.
func sameApp(a, b string) bool {
	pa, _, _ := strings.Cut(a, ":")
	pb, _, _ := strings.Cut(b, ":")
	return pa == pb
}
