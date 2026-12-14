package firstrun

import (
	_ "embed"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// AnyPackage is the rules-file key for rules that apply to every run, such
// as Android's own permission dialogs.
const AnyPackage = "*"

//go:embed rules.yaml
var builtinYAML []byte

// Selector matches one node of a dump. Every set field must match.
type Selector struct {
	ID        string `yaml:"id"`         // resource-id, exact
	Text      string `yaml:"text"`       // exact
	TextRegex string `yaml:"text_regex"` // Go regexp
	Desc      string `yaml:"desc"`       // content-desc, exact
	DescRegex string `yaml:"desc_regex"`
	Class     string `yaml:"class"` // exact, e.g. android.widget.Button
	// Package is the node's package. It defaults to the package the rule is
	// listed under; use "*" to match nodes of any package.
	Package string `yaml:"package"`
	Checked *bool  `yaml:"checked"`

	textRe, descRe *regexp.Regexp
}

// Rule is one known screen and what to do about it.
type Rule struct {
	Name string `yaml:"name"`
	// Note says what the screen is, for people reading the rules.
	Note  string   `yaml:"note"`
	Match Selector `yaml:"match"`
	// Action is "tap" (default: tap the matched node's centre), "back", or
	// "key KEYCODE_..." .
	Action string `yaml:"action"`
}

func (r *Rule) compile(pkg string) error {
	if r.Name == "" {
		return fmt.Errorf("%s: rule without a name", pkg)
	}
	m := &r.Match
	if m.ID == "" && m.Text == "" && m.TextRegex == "" && m.Desc == "" && m.DescRegex == "" && m.Class == "" {
		return fmt.Errorf("rule %s: match needs at least one of id, text, text_regex, desc, desc_regex, class", r.Name)
	}
	if m.Package == "" && pkg != AnyPackage {
		m.Package = pkg
	}
	var err error
	if m.TextRegex != "" {
		if m.textRe, err = regexp.Compile(m.TextRegex); err != nil {
			return fmt.Errorf("rule %s: text_regex: %w", r.Name, err)
		}
	}
	if m.DescRegex != "" {
		if m.descRe, err = regexp.Compile(m.DescRegex); err != nil {
			return fmt.Errorf("rule %s: desc_regex: %w", r.Name, err)
		}
	}
	switch a := strings.TrimSpace(r.Action); {
	case a == "":
		r.Action = "tap"
	case a == "tap", a == "back":
	case strings.HasPrefix(a, "key ") && regexp.MustCompile(`^key [A-Z0-9_]+$`).MatchString(a):
	default:
		return fmt.Errorf("rule %s: unknown action %q (tap, back, key KEYCODE_...)", r.Name, r.Action)
	}
	return nil
}

// Matches reports whether n satisfies s.
func (s *Selector) Matches(n Node) bool {
	if n.Bounds.Empty() {
		return false
	}
	if s.Package != "" && s.Package != AnyPackage && n.Package != s.Package {
		return false
	}
	if s.ID != "" && n.ID != s.ID {
		return false
	}
	if s.Text != "" && n.Text != s.Text {
		return false
	}
	if s.textRe != nil && !s.textRe.MatchString(n.Text) {
		return false
	}
	if s.Desc != "" && n.Desc != s.Desc {
		return false
	}
	if s.descRe != nil && !s.descRe.MatchString(n.Desc) {
		return false
	}
	if s.Class != "" && n.Class != s.Class {
		return false
	}
	if s.Checked != nil && n.Checked != *s.Checked {
		return false
	}
	return true
}

// Rules holds rule lists by package.
type Rules struct {
	byPkg map[string][]Rule
}

// ParseRules reads a rules file: a map from package name (or "*") to an
// ordered list of rules.
func ParseRules(data []byte) (*Rules, error) {
	var raw map[string][]Rule
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	rs := &Rules{byPkg: map[string][]Rule{}}
	for pkg, list := range raw {
		seen := map[string]bool{}
		for i := range list {
			if err := list[i].compile(pkg); err != nil {
				return nil, err
			}
			if seen[list[i].Name] {
				return nil, fmt.Errorf("%s: duplicate rule name %q", pkg, list[i].Name)
			}
			seen[list[i].Name] = true
		}
		rs.byPkg[pkg] = list
	}
	return rs, nil
}

// Builtin returns the rules shipped with polish (rules.yaml).
func Builtin() *Rules {
	rs, err := ParseRules(builtinYAML)
	if err != nil {
		panic("firstrun: built-in rules.yaml: " + err.Error())
	}
	return rs
}

// Load returns the built-in rules, with the rules in path (if not empty)
// merged in front of them.
func Load(path string) (*Rules, error) {
	rs := Builtin()
	if path == "" {
		return rs, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("first_run.rules_file: %w", err)
	}
	extra, err := ParseRules(b)
	if err != nil {
		return nil, fmt.Errorf("first_run.rules_file %s: %w", path, err)
	}
	return Merge(extra, rs), nil
}

// Merge returns a's rules followed by b's for each package. A rule in b
// with the same name as one in a is dropped (a overrides it).
func Merge(a, b *Rules) *Rules {
	out := &Rules{byPkg: map[string][]Rule{}}
	for pkg, list := range a.byPkg {
		out.byPkg[pkg] = append([]Rule(nil), list...)
	}
	for pkg, list := range b.byPkg {
		names := map[string]bool{}
		for _, r := range out.byPkg[pkg] {
			names[r.Name] = true
		}
		for _, r := range list {
			if !names[r.Name] {
				out.byPkg[pkg] = append(out.byPkg[pkg], r)
			}
		}
	}
	return out
}

// For returns the rules that apply when pkgs are under test: each
// package's own rules in order, then the "*" rules.
func (rs *Rules) For(pkgs ...string) []Rule {
	var out []Rule
	for _, p := range pkgs {
		out = append(out, rs.byPkg[p]...)
	}
	return append(out, rs.byPkg[AnyPackage]...)
}

// Packages lists the packages that have rules, for docs and logs.
func (rs *Rules) Packages() []string {
	var out []string
	for p := range rs.byPkg {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
