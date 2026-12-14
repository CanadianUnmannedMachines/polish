// Package config loads the polish YAML configuration.
package config

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a time.Duration that unmarshals from strings such as "10s".
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration %q: %w", n.Line, n.Value, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

const (
	KindBrowser         = "browser"
	KindWebViewProvider = "webview_provider"
)

// Browser describes how to launch a package that the watcher may see.
type Browser struct {
	Name string `yaml:"name"`
	// Kind is "browser" (launched directly) or "webview_provider" (the
	// WebView host app is launched instead).
	Kind string `yaml:"kind"`
	// Activity is an optional explicit activity, e.g.
	// "com.google.android.apps.chrome.Main". When empty the VIEW intent is
	// restricted to the package with -p.
	Activity string `yaml:"activity"`
	// Repetitions overrides the global repetitions for this browser.
	Repetitions int `yaml:"repetitions"`
	// FirstRun set to false disables first-run screen skipping for this
	// browser (it is on whenever first_run.enabled is).
	FirstRun *bool `yaml:"first_run"`
}

// App identifies an app to launch.
type App struct {
	Package  string `yaml:"package"`
	Activity string `yaml:"activity"`
}

// FirstRunFor reports whether first-run screens are skipped for pkg.
func (c *Config) FirstRunFor(pkg string) bool {
	if !c.FirstRun.Enabled {
		return false
	}
	if b, ok := c.Browsers[pkg]; ok && b.FirstRun != nil {
		return *b.FirstRun
	}
	return true
}

type Config struct {
	AdbServerAddr    string             `yaml:"adb_server_addr"`
	WatchRoot        string             `yaml:"watch_root"`
	PollInterval     Duration           `yaml:"poll_interval"`
	StablePolls      int                `yaml:"stable_polls"`
	TestURL          string             `yaml:"test_url"`
	ListenAddr       string             `yaml:"listen_addr"`
	RunTimeout       Duration           `yaml:"run_timeout"`
	HeartbeatTimeout Duration           `yaml:"heartbeat_timeout"`
	CrashGrace       Duration           `yaml:"crash_grace"`
	DBPath           string             `yaml:"db_path"`
	Devices          map[string]string  `yaml:"devices"`
	Browsers         map[string]Browser `yaml:"browsers"`
	WebViewHost      App                `yaml:"webview_host"`
	// Repetitions is how many times each new build is tested on every
	// device (default 1). Use hundreds or more to measure flakiness.
	Repetitions int `yaml:"repetitions"`
	// KeepPassingEvents keeps raw callback payloads of passing repeat
	// iterations (2..N). Off by default to keep the database small; parsed
	// tests, logs and crashes are always kept.
	KeepPassingEvents bool `yaml:"keep_passing_events"`
	// FirstRun controls dismissing browsers' first-run screens.
	FirstRun FirstRun `yaml:"first_run"`
}

// FirstRun configures the first-run screen skipper: after launching the
// browser, polish dumps the screen with uiautomator and taps through known
// setup screens until the test page reports in.
type FirstRun struct {
	// Enabled turns the feature on for every browser (default true). A
	// browser can opt out with first_run: false.
	Enabled bool `yaml:"enabled"`
	// MaxDuration bounds how long polish keeps looking for screens per run
	// (default 90s). It stops earlier as soon as the page sends anything.
	MaxDuration Duration `yaml:"max_duration"`
	// RulesFile is an optional YAML file of extra rules, applied before the
	// built-in ones (a rule with the same name replaces the built-in rule).
	RulesFile string `yaml:"rules_file"`
}

// Default returns a configuration with every default filled in.
func Default() *Config {
	return &Config{
		AdbServerAddr:    "localhost:5037",
		PollInterval:     Duration(10 * time.Second),
		StablePolls:      3,
		ListenAddr:       ":8090",
		RunTimeout:       Duration(10 * time.Minute),
		HeartbeatTimeout: Duration(2 * time.Minute),
		CrashGrace:       Duration(5 * time.Second),
		DBPath:           "polish.db",
		Repetitions:      1,
		FirstRun:         FirstRun{Enabled: true, MaxDuration: Duration(90 * time.Second)},
	}
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := Default()
	if err := yaml.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return c, c.Validate()
}

func (c *Config) Validate() error {
	if c.WatchRoot == "" {
		return fmt.Errorf("watch_root is required")
	}
	if c.TestURL == "" {
		return fmt.Errorf("test_url is required")
	}
	if c.Repetitions < 1 {
		c.Repetitions = 1
	}
	if c.StablePolls < 1 {
		c.StablePolls = 1
	}
	if c.FirstRun.MaxDuration <= 0 {
		c.FirstRun.MaxDuration = Duration(90 * time.Second)
	}
	if _, err := c.CallbackPort(); err != nil {
		return err
	}
	for pkg, b := range c.Browsers {
		switch b.Kind {
		case "":
			b.Kind = KindBrowser
			c.Browsers[pkg] = b
		case KindBrowser:
		case KindWebViewProvider:
			if c.WebViewHost.Package == "" {
				return fmt.Errorf("browser %s is a webview_provider but webview_host.package is not set", pkg)
			}
		default:
			return fmt.Errorf("browser %s: unknown kind %q", pkg, b.Kind)
		}
	}
	return nil
}

// CallbackPort is the TCP port of ListenAddr, which is reverse-forwarded to
// every device so the page can reach the callback on 127.0.0.1.
func (c *Config) CallbackPort() (int, error) {
	_, p, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		return 0, fmt.Errorf("listen_addr %q: %w", c.ListenAddr, err)
	}
	n, err := strconv.Atoi(p)
	if err != nil || n <= 0 || n > 65535 {
		return 0, fmt.Errorf("listen_addr %q must have a fixed numeric port", c.ListenAddr)
	}
	return n, nil
}

// Browser returns the launch settings for pkg. Unknown packages are treated
// as plain browsers named after the package.
func (c *Config) Browser(pkg string) (Browser, bool) {
	b, ok := c.Browsers[pkg]
	if !ok {
		return Browser{Name: pkg, Kind: KindBrowser}, false
	}
	if b.Name == "" {
		b.Name = pkg
	}
	return b, true
}

// RepetitionsFor returns how many iterations a new build of pkg gets.
func (c *Config) RepetitionsFor(pkg string) int {
	if b, ok := c.Browsers[pkg]; ok && b.Repetitions > 0 {
		return b.Repetitions
	}
	if c.Repetitions < 1 {
		return 1
	}
	return c.Repetitions
}
