package firstrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// Shell is the part of adb.Device the skipper needs.
type Shell interface {
	Shell(ctx context.Context, cmd string) (string, error)
}

// Action is one thing the skipper did.
type Action struct {
	Rule string
	Node string // matched node, as Node.Describe
	Do   string // "tap x,y", "back", "key KEYCODE_..."
	At   time.Time
}

func (a Action) String() string { return a.Rule + ": " + a.Do + " on " + a.Node }

// ErrStuck means the same rule kept matching: its action has no effect.
var ErrStuck = errors.New("first-run screen did not go away")

// Skipper repeatedly dumps the screen and applies the first matching rule.
type Skipper struct {
	Rules []Rule
	// MaxDuration bounds the whole run (default 90s).
	MaxDuration time.Duration
	// Poll is the pause between dumps when nothing matched (default 1s).
	Poll time.Duration
	// Settle is the pause after an action before dumping again (default 1s).
	Settle time.Duration
	// IdleDumps: once at least one action was taken, stop after this many
	// consecutive dumps with nothing to do (default 3).
	IdleDumps int
	// MaxRepeats: give up when one rule fires this many times in a row
	// (default 3).
	MaxRepeats int
	OnAction   func(Action)
	Log        *slog.Logger

	fileFallback bool // /dev/stdout dumps are unsupported on this device
}

func (s *Skipper) defaults() {
	if s.MaxDuration <= 0 {
		s.MaxDuration = 90 * time.Second
	}
	if s.Poll <= 0 {
		s.Poll = time.Second
	}
	if s.Settle <= 0 {
		s.Settle = time.Second
	}
	if s.IdleDumps <= 0 {
		s.IdleDumps = 3
	}
	if s.MaxRepeats <= 0 {
		s.MaxRepeats = 3
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
}

// Run taps through first-run screens until ctx is cancelled (the runner
// cancels it once the page reports in), MaxDuration passes, or the screens
// are done. It returns the actions taken.
func (s *Skipper) Run(ctx context.Context, d Shell) ([]Action, error) {
	s.defaults()
	if len(s.Rules) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.MaxDuration)
	defer cancel()

	var actions []Action
	idle, repeats, last := 0, 0, ""
	for {
		nodes, err := s.Dump(ctx, d)
		if ctx.Err() != nil {
			return actions, nil
		}
		var rule *Rule
		var node Node
		if err != nil {
			// Commonly "could not get idle state" while something animates.
			s.Log.Debug("uiautomator dump failed", "err", err)
		} else {
			rule, node = Find(s.Rules, nodes)
		}
		if rule == nil {
			if len(actions) > 0 {
				if idle++; idle >= s.IdleDumps {
					return actions, nil
				}
			}
			if !sleep(ctx, s.Poll) {
				return actions, nil
			}
			continue
		}
		idle = 0
		if rule.Name == last {
			repeats++
		} else {
			last, repeats = rule.Name, 1
		}
		if repeats > s.MaxRepeats {
			return actions, fmt.Errorf("%w: rule %s matched %d times in a row (%s)", ErrStuck, rule.Name, repeats, node.Describe())
		}
		a, err := s.apply(ctx, d, rule, node)
		if err != nil {
			if ctx.Err() != nil {
				return actions, nil
			}
			return actions, fmt.Errorf("rule %s: %w", rule.Name, err)
		}
		actions = append(actions, a)
		s.Log.Info("first-run screen skipped", "rule", a.Rule, "action", a.Do, "node", a.Node)
		if s.OnAction != nil {
			s.OnAction(a)
		}
		if !sleep(ctx, s.Settle) {
			return actions, nil
		}
	}
}

// Find returns the first rule (in order) with a matching node.
func Find(rules []Rule, nodes []Node) (*Rule, Node) {
	for i := range rules {
		for _, n := range nodes {
			if rules[i].Match.Matches(n) {
				return &rules[i], n
			}
		}
	}
	return nil, Node{}
}

func (s *Skipper) apply(ctx context.Context, d Shell, r *Rule, n Node) (Action, error) {
	a := Action{Rule: r.Name, Node: n.Describe(), At: time.Now()}
	var cmd string
	switch {
	case r.Action == "back":
		a.Do, cmd = "back", "input keyevent KEYCODE_BACK"
	case strings.HasPrefix(r.Action, "key "):
		k := strings.TrimSpace(strings.TrimPrefix(r.Action, "key "))
		a.Do, cmd = "key "+k, "input keyevent "+k
	default:
		x, y := n.Bounds.Center()
		a.Do = "tap " + strconv.Itoa(x) + "," + strconv.Itoa(y)
		cmd = "input tap " + strconv.Itoa(x) + " " + strconv.Itoa(y)
	}
	_, err := d.Shell(ctx, cmd)
	return a, err
}

const (
	stdoutDump = "uiautomator dump /dev/stdout | cat"
	// tmpDump is used only where stdoutDump doesn't work.
	tmpDump = "/data/local/tmp/polish-ui.xml"
)

// Dump returns the current screen's nodes. The XML is streamed through
// stdout so nothing is written to the device's storage; devices where that
// fails fall back to a temporary file that is removed straight away.
func (s *Skipper) Dump(ctx context.Context, d Shell) ([]Node, error) {
	if !s.fileFallback {
		// Under adb's shell protocol stdout is a socket, which uiautomator
		// can't reopen by path; piping through cat gives it a real pipe.
		out, err := d.Shell(ctx, stdoutDump)
		if strings.Contains(out, "<hierarchy") {
			return ParseDump(out)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isIdleError(out, err) {
			return nil, fmt.Errorf("uiautomator: %s", strings.TrimSpace(out))
		}
		s.Log.Info("uiautomator cannot dump to stdout here; using a temporary file", "out", strings.TrimSpace(out), "err", err)
		s.fileFallback = true
	}
	out, err := d.Shell(ctx, "uiautomator dump "+tmpDump+" >/dev/null && cat "+tmpDump+"; rm -f "+tmpDump)
	if !strings.Contains(out, "<hierarchy") {
		if err == nil {
			err = errors.New(strings.TrimSpace(out))
		}
		return nil, fmt.Errorf("uiautomator: %w", err)
	}
	return ParseDump(out)
}

func isIdleError(out string, err error) bool {
	s := strings.ToLower(out)
	if err != nil {
		s += " " + strings.ToLower(err.Error())
	}
	return strings.Contains(s, "idle state") || strings.Contains(s, "null root node")
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
