package callback

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/polish/polish/internal/runner"
	"github.com/polish/polish/internal/store"
)

// MaxBody is the largest accepted callback body (after decompression).
const MaxBody = 20 << 20

type Handler struct {
	Store    *store.Store
	Registry *runner.Registry
	Log      *slog.Logger
}

func (h *Handler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func cors(w http.ResponseWriter) {
	hd := w.Header()
	hd.Set("Access-Control-Allow-Origin", "*")
	hd.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	hd.Set("Access-Control-Allow-Headers", "Content-Type, Content-Encoding")
	hd.Set("Access-Control-Max-Age", "86400")
	// Chrome's Private Network Access preflight for a public page calling
	// localhost.
	hd.Set("Access-Control-Allow-Private-Network", "true")
}

// ServeHTTP handles /cb/{runID}.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	runID, err := strconv.ParseInt(r.PathValue("runID"), 10, 64)
	if err != nil {
		http.Error(w, "bad run id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	run, err := h.Store.GetRun(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "unknown run", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var body io.Reader = http.MaxBytesReader(w, r.Body, MaxBody)
	if r.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(body)
		if err != nil {
			http.Error(w, "bad gzip body", http.StatusBadRequest)
			return
		}
		defer gz.Close()
		body = io.LimitReader(gz, MaxBody)
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusRequestEntityTooLarge)
		return
	}

	msg, perr := Parse(raw)
	if perr != nil {
		h.Store.InsertEvent(ctx, store.Event{RunID: runID, Type: "invalid", Payload: string(raw)})
		h.Store.TouchRun(ctx, runID)
		h.Registry.Notify(runID, runner.Notice{})
		http.Error(w, "invalid JSON: "+perr.Error(), http.StatusBadRequest)
		return
	}
	if err := h.handle(r, run, msg, raw); err != nil {
		h.log().Error("callback", "run", runID, "type", msg.Type, "err", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handle(r *http.Request, run store.Run, m *Message, raw []byte) error {
	ctx := r.Context()
	id := run.ID
	if err := h.Store.InsertEvent(ctx, store.Event{RunID: id, Seq: m.Seq, Type: m.Type, Payload: string(raw)}); err != nil {
		return err
	}
	if err := h.Store.TouchRun(ctx, id); err != nil {
		return err
	}

	// Environment and Chromium version: from start (or any message that
	// carries env), falling back to the request's User-Agent header.
	var env *Env
	if len(m.Env) > 0 && string(m.Env) != "null" {
		var e Env
		if json.Unmarshal(m.Env, &e) == nil {
			env = &e
		}
	}
	if env != nil || run.ChromeVersion == "" {
		chrome, source := ChromeVersion(env, m.UserAgent, r.Header.Get("User-Agent"))
		ua := m.UserAgent
		if env != nil && env.UserAgent != "" {
			ua = env.UserAgent
		}
		if ua == "" && run.UserAgent == "" {
			ua = r.Header.Get("User-Agent")
		}
		envJSON := ""
		if env != nil {
			envJSON = string(m.Env)
		}
		// Don't let a weaker source overwrite a better one already stored.
		if run.ChromeVersion != "" && source != "userAgentData" {
			chrome = ""
		}
		if err := h.Store.SetRunEnv(ctx, id, ua, chrome, envJSON); err != nil {
			return err
		}
		if chrome != "" {
			if err := h.Store.UpsertChromeMap(ctx, store.ChromeMapping{
				Package: run.Package, VersionName: run.VersionName, VersionCode: run.VersionCode,
				ChromeVersion: chrome, Source: source,
			}); err != nil {
				return err
			}
		}
	}

	switch m.Type {
	case "test":
		// A single test ({suite,name,status,...}) and/or a batch (tests: [...]).
		tests := parseTests(id, m.Tests)
		if m.Name != "" {
			tests = append(tests, testFromMessage(id, m))
		}
		if err := h.Store.InsertTestResults(ctx, tests); err != nil {
			return err
		}
		if err := h.Store.RefreshRunCounts(ctx, id); err != nil {
			return err
		}
	case "log":
		if err := h.saveLogs(r, id, m); err != nil {
			return err
		}
	case "result":
		if err := h.Store.InsertTestResults(ctx, parseTests(id, m.Tests)); err != nil {
			return err
		}
		if err := h.saveLogs(r, id, m); err != nil {
			return err
		}
		var total, passed, failed, skipped int
		if m.Summary != nil {
			total, passed, failed, skipped = m.Summary.Total, m.Summary.Passed, m.Summary.Failed, m.Summary.Skipped
		}
		if err := h.Store.SetRunSummary(ctx, id, total, passed, failed, skipped, string(raw)); err != nil {
			return err
		}
		status := "fail"
		if ResultPassed(m) {
			status = "pass"
		}
		h.Registry.Notify(id, runner.Notice{Final: true, Status: status})
		return nil
	}
	h.Registry.Notify(id, runner.Notice{})
	return nil
}

func (h *Handler) saveLogs(r *http.Request, runID int64, m *Message) error {
	logs := parseLogs(runID, m.Entries, "log")
	logs = append(logs, parseLogs(runID, rawArray(m.Logs), "log")...)
	logs = append(logs, parseLogs(runID, m.Errors, "error")...)
	return h.Store.InsertLogs(r.Context(), logs)
}
