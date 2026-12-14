// Package watcher polls the drop folder for new, fully transferred builds.
//
// Layout: <root>/<package>/<version_name>/<version_code>/*.apk
package watcher

import (
	"archive/zip"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Drop is a version folder that is ready to install.
type Drop struct {
	Package     string
	VersionName string
	VersionCode int64
	Dir         string
}

func (d Drop) Key() string { return d.Package + "@" + strconv.FormatInt(d.VersionCode, 10) }

// DoneMarker, if present in a version folder, means the producer has
// finished writing it. It is honoured but not required.
const DoneMarker = ".done"

// Known returns true if a drop has already been recorded and should be
// skipped.
type Known func(ctx context.Context, d Drop) (bool, error)

type Watcher struct {
	Root        string
	Interval    time.Duration
	StablePolls int
	Known       Known
	Log         *slog.Logger

	// state per folder
	seen map[string]*folderState
}

type folderState struct {
	sig     string
	stable  int
	handled bool
	lastErr string
}

// Run polls until ctx is cancelled, sending each ready drop once.
func (w *Watcher) Run(ctx context.Context, out chan<- Drop) error {
	t := time.NewTicker(w.Interval)
	defer t.Stop()
	for {
		for _, d := range w.Scan(ctx) {
			select {
			case out <- d:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (w *Watcher) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// Scan runs one poll and returns folders that became ready during it.
func (w *Watcher) Scan(ctx context.Context) []Drop {
	if w.seen == nil {
		w.seen = map[string]*folderState{}
	}
	stableNeeded := w.StablePolls
	if stableNeeded < 1 {
		stableNeeded = 1
	}
	dirs, err := filepath.Glob(filepath.Join(w.Root, "*", "*", "*"))
	if err != nil {
		w.log().Error("scan drop folder", "err", err)
		return nil
	}
	sort.Strings(dirs)
	present := map[string]bool{}
	var ready []Drop
	for _, dir := range dirs {
		st, err := os.Stat(dir)
		if err != nil || !st.IsDir() {
			continue
		}
		d, ok := parseDrop(w.Root, dir)
		if !ok {
			continue
		}
		present[dir] = true
		fsState := w.seen[dir]
		if fsState == nil {
			fsState = &folderState{}
			w.seen[dir] = fsState
		}
		if fsState.handled {
			continue
		}
		if w.Known != nil {
			known, err := w.Known(ctx, d)
			if err != nil {
				w.log().Error("check known drop", "dir", dir, "err", err)
				continue
			}
			if known {
				fsState.handled = true
				continue
			}
		}
		sig, hasMarker, err := signature(dir)
		if err != nil {
			fsState.sig, fsState.stable = "", 0
			if msg := err.Error(); msg != fsState.lastErr {
				w.log().Info("drop not ready", "dir", dir, "reason", msg)
				fsState.lastErr = msg
			}
			continue
		}
		if sig == fsState.sig {
			fsState.stable++
		} else {
			fsState.sig, fsState.stable = sig, 1
		}
		// The first observation counts as one; a done-marker skips waiting.
		if fsState.stable < stableNeeded && !hasMarker {
			continue
		}
		if err := validateAPKs(dir); err != nil {
			// Could still be mid-transfer with preallocated sizes.
			fsState.sig, fsState.stable = "", 0
			if msg := err.Error(); msg != fsState.lastErr {
				w.log().Info("drop not ready", "dir", dir, "reason", msg)
				fsState.lastErr = msg
			}
			continue
		}
		fsState.handled = true
		ready = append(ready, d)
	}
	for dir := range w.seen {
		if !present[dir] {
			delete(w.seen, dir)
		}
	}
	return ready
}

// Existing lists the version folders under root right now, ready or not.
// It is used to snapshot the drop folder at startup (serve -ignore-existing).
func Existing(root string) (map[string]bool, error) {
	dirs, err := filepath.Glob(filepath.Join(root, "*", "*", "*"))
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, dir := range dirs {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		if _, ok := parseDrop(root, dir); ok {
			out[dir] = true
		}
	}
	return out, nil
}

func parseDrop(root, dir string) (Drop, bool) {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return Drop{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 3 {
		return Drop{}, false
	}
	for _, p := range parts {
		if strings.HasPrefix(p, ".") {
			return Drop{}, false
		}
	}
	code, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return Drop{}, false
	}
	return Drop{Package: parts[0], VersionName: parts[1], VersionCode: code, Dir: dir}, true
}

// partialFile reports names that indicate a transfer in progress.
func partialFile(name string) bool {
	l := strings.ToLower(name)
	if strings.HasPrefix(l, "~") || (strings.HasPrefix(l, ".") && l != DoneMarker) {
		return true
	}
	for _, suf := range []string{".part", ".partial", ".tmp", ".temp", ".crdownload", ".download", ".filepart", ".!sync"} {
		if strings.HasSuffix(l, suf) {
			return true
		}
	}
	return false
}

// signature fingerprints the folder (names, sizes, mtimes). It returns an
// error if the folder is clearly not ready yet.
func signature(dir string) (sig string, hasMarker bool, err error) {
	var b strings.Builder
	apks := 0
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		name := e.Name()
		if e.IsDir() {
			return fmt.Errorf("unexpected subfolder %s", name)
		}
		if name == DoneMarker {
			hasMarker = true
			return nil
		}
		if partialFile(name) {
			return fmt.Errorf("partial file %s present", name)
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if strings.EqualFold(filepath.Ext(name), ".apk") {
			apks++
			if info.Size() == 0 {
				return fmt.Errorf("%s is empty", name)
			}
		}
		fmt.Fprintf(&b, "%s|%d|%d\n", name, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		return "", false, err
	}
	if apks == 0 {
		return "", false, fmt.Errorf("no .apk files yet")
	}
	return b.String(), hasMarker, nil
}

// validateAPKs opens each APK as a zip: a truncated file has no central
// directory and fails here.
func validateAPKs(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if !strings.EqualFold(filepath.Ext(e.Name()), ".apk") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		zr, err := zip.OpenReader(p)
		if err != nil {
			return fmt.Errorf("%s is not a complete zip: %w", e.Name(), err)
		}
		hasManifest := false
		for _, f := range zr.File {
			if f.Name == "AndroidManifest.xml" {
				hasManifest = true
				break
			}
		}
		zr.Close()
		if !hasManifest {
			return fmt.Errorf("%s has no AndroidManifest.xml", e.Name())
		}
	}
	return nil
}
