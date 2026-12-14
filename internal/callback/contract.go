// Package callback receives results posted by the test page.
//
// Contract v1 (see README): every POST is a JSON object
//
//	{"v":1, "type":"start|heartbeat|test|log|result", "seq":N, "ts":unixMillis, ...}
//
// The server is lenient: unknown fields are kept in the raw event, a message
// without "type" but with "status" is treated as a final result, and log
// entries may be plain strings.
package callback

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/polish/polish/internal/store"
)

type Message struct {
	V    int    `json:"v"`
	Type string `json:"type"`
	Seq  int64  `json:"seq"`
	TS   int64  `json:"ts"`

	// start (also accepted on result)
	Env       json.RawMessage `json:"env"`
	UserAgent string          `json:"userAgent"`

	// heartbeat
	Progress json.RawMessage `json:"progress"`
	Memory   json.RawMessage `json:"memory"`

	// test
	Suite      string          `json:"suite"`
	Name       string          `json:"name"`
	Status     string          `json:"status"`
	DurationMS float64         `json:"durationMs"`
	Error      json.RawMessage `json:"error"`
	Logs       json.RawMessage `json:"logs"`

	// log
	Entries []json.RawMessage `json:"entries"`

	// result
	Summary     *Summary          `json:"summary"`
	Tests       []json.RawMessage `json:"tests"`
	Errors      []json.RawMessage `json:"errors"`
	Performance json.RawMessage   `json:"performance"`
}

type Summary struct {
	Total      int     `json:"total"`
	Passed     int     `json:"passed"`
	Failed     int     `json:"failed"`
	Skipped    int     `json:"skipped"`
	DurationMS float64 `json:"durationMs"`
}

type Env struct {
	UserAgent     string         `json:"userAgent"`
	UserAgentData *UserAgentData `json:"userAgentData"`
}

type UserAgentData struct {
	Brands          []Brand `json:"brands"`
	FullVersionList []Brand `json:"fullVersionList"`
	PlatformVersion string  `json:"platformVersion"`
	Model           string  `json:"model"`
	Mobile          bool    `json:"mobile"`
}

type Brand struct {
	Brand   string `json:"brand"`
	Version string `json:"version"`
}

type logMsg struct {
	Level   string `json:"level"`
	TS      int64  `json:"ts"`
	Message string `json:"message"`
	Source  string `json:"source"`
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	Stack   string `json:"stack"`
}

// Parse decodes a message and normalises its type.
func Parse(body []byte) (*Message, error) {
	var m Message
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	m.Type = strings.ToLower(strings.TrimSpace(m.Type))
	if m.Type == "" {
		switch {
		case m.Status != "" && m.Suite == "" && m.Name == "":
			m.Type = "result"
		case m.Name != "":
			m.Type = "test"
		case len(m.Env) > 0:
			m.Type = "start"
		default:
			m.Type = "log"
		}
	}
	return &m, nil
}

// NormalizeStatus maps the many spellings test frameworks use to
// pass|fail|skip|error.
func NormalizeStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pass", "passed", "ok", "success", "succeeded", "true":
		return "pass"
	case "fail", "failed", "failure", "false":
		return "fail"
	case "skip", "skipped", "pending", "todo", "disabled", "ignored":
		return "skip"
	case "error", "errored", "broken", "timeout", "timedout":
		return "error"
	}
	return "error"
}

// ResultPassed is true when a final result reports success.
func ResultPassed(m *Message) bool {
	if NormalizeStatus(m.Status) == "pass" {
		return m.Summary == nil || m.Summary.Failed == 0
	}
	return false
}

func errorText(raw json.RawMessage) (msg, stack, detail string) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", "", ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, "", ""
	}
	var e struct {
		Message  string          `json:"message"`
		Stack    string          `json:"stack"`
		Expected json.RawMessage `json:"expected"`
		Actual   json.RawMessage `json:"actual"`
	}
	if json.Unmarshal(raw, &e) == nil {
		if len(e.Expected) > 0 || len(e.Actual) > 0 {
			detail = fmt.Sprintf("expected: %s\nactual:   %s", e.Expected, e.Actual)
		}
		if e.Message == "" {
			e.Message = string(raw)
		}
		return e.Message, e.Stack, detail
	}
	return string(raw), "", ""
}

func testFromMessage(runID int64, m *Message) store.TestResult {
	msg, stack, detail := errorText(m.Error)
	if len(m.Logs) > 0 && string(m.Logs) != "null" && string(m.Logs) != "[]" {
		if detail != "" {
			detail += "\n"
		}
		detail += "logs: " + string(m.Logs)
	}
	suite := m.Suite
	return store.TestResult{
		RunID: runID, Suite: suite, Name: m.Name, Status: NormalizeStatus(m.Status),
		DurationMS: m.DurationMS, ErrorMessage: msg, ErrorStack: stack, Detail: detail,
	}
}

func parseTests(runID int64, raws []json.RawMessage) []store.TestResult {
	var out []store.TestResult
	for _, raw := range raws {
		var t Message
		if json.Unmarshal(raw, &t) == nil && t.Name != "" {
			out = append(out, testFromMessage(runID, &t))
		}
	}
	return out
}

func parseLogs(runID int64, raws []json.RawMessage, defaultLevel string) []store.LogEntry {
	var out []store.LogEntry
	for _, raw := range raws {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			out = append(out, store.LogEntry{RunID: runID, Level: defaultLevel, Message: s})
			continue
		}
		var l logMsg
		if json.Unmarshal(raw, &l) != nil {
			out = append(out, store.LogEntry{RunID: runID, Level: defaultLevel, Message: string(raw)})
			continue
		}
		if l.Level == "" {
			l.Level = defaultLevel
		}
		if l.Message == "" {
			l.Message = string(raw)
		}
		out = append(out, store.LogEntry{RunID: runID, TS: l.TS, Level: l.Level, Message: l.Message,
			Source: l.Source, Line: l.Line, Col: l.Col, Stack: l.Stack})
	}
	return out
}

func rawArray(raw json.RawMessage) []json.RawMessage {
	var a []json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &a) == nil {
		return a
	}
	return nil
}

var chromeUA = regexp.MustCompile(`(?:Chrome|CriOS|HeadlessChrome)/(\d+\.\d+\.\d+\.\d+)`)

// ChromeVersion picks the Chromium version from the best available source.
// The full version list (UA client hints) is preferred because reduced
// User-Agent strings report minor versions as zeros.
func ChromeVersion(env *Env, bodyUA, headerUA string) (version, source string) {
	if env != nil && env.UserAgentData != nil {
		for _, want := range []string{"Chromium", "Google Chrome"} {
			for _, b := range env.UserAgentData.FullVersionList {
				if b.Brand == want && b.Version != "" {
					return b.Version, "userAgentData"
				}
			}
		}
	}
	for _, c := range []struct{ ua, src string }{
		{func() string {
			if env != nil {
				return env.UserAgent
			}
			return ""
		}(), "userAgent"},
		{bodyUA, "userAgent"},
		{headerUA, "header"},
	} {
		if m := chromeUA.FindStringSubmatch(c.ua); m != nil {
			return m[1], c.src
		}
	}
	return "", ""
}
