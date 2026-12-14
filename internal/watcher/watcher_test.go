package watcher

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeAPK(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("AndroidManifest.xml")
	w.Write([]byte("binary manifest placeholder"))
	zw.Close()
	f.Close()
}

func newDrop(t *testing.T, root string) string {
	dir := filepath.Join(root, "com.opera.browser", "100.0.0.1", "1000001")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReadyOnlyAfterStablePolls(t *testing.T) {
	root := t.TempDir()
	dir := newDrop(t, root)
	writeAPK(t, filepath.Join(dir, "base.apk"))
	w := &Watcher{Root: root, StablePolls: 3}
	ctx := context.Background()
	for i := 1; i <= 2; i++ {
		if got := w.Scan(ctx); len(got) != 0 {
			t.Fatalf("scan %d: ready too early: %v", i, got)
		}
	}
	got := w.Scan(ctx)
	if len(got) != 1 {
		t.Fatalf("scan 3: want 1 ready drop, got %v", got)
	}
	d := got[0]
	if d.Package != "com.opera.browser" || d.VersionName != "100.0.0.1" || d.VersionCode != 1000001 {
		t.Errorf("parsed drop = %+v", d)
	}
	if got := w.Scan(ctx); len(got) != 0 {
		t.Errorf("drop reported twice: %v", got)
	}
}

func TestGrowingFileResetsStability(t *testing.T) {
	root := t.TempDir()
	dir := newDrop(t, root)
	writeAPK(t, filepath.Join(dir, "base.apk"))
	w := &Watcher{Root: root, StablePolls: 2}
	ctx := context.Background()
	w.Scan(ctx) // stable = 1

	// A second split arrives: the signature changes.
	writeAPK(t, filepath.Join(dir, "split_config.arm64_v8a.apk"))
	if got := w.Scan(ctx); len(got) != 0 {
		t.Fatalf("ready right after a change: %v", got)
	}
	if got := w.Scan(ctx); len(got) != 1 {
		t.Fatalf("want ready after two identical scans, got %v", got)
	}
}

func TestPartialFileBlocks(t *testing.T) {
	root := t.TempDir()
	dir := newDrop(t, root)
	writeAPK(t, filepath.Join(dir, "base.apk"))
	os.WriteFile(filepath.Join(dir, "split.apk.part"), []byte("x"), 0o644)
	w := &Watcher{Root: root, StablePolls: 1}
	for i := 0; i < 3; i++ {
		if got := w.Scan(context.Background()); len(got) != 0 {
			t.Fatalf("ready with a .part file present: %v", got)
		}
	}
	os.Remove(filepath.Join(dir, "split.apk.part"))
	if got := w.Scan(context.Background()); len(got) != 1 {
		t.Fatalf("want ready once .part is gone, got %v", got)
	}
}

func TestTruncatedZipBlocks(t *testing.T) {
	root := t.TempDir()
	dir := newDrop(t, root)
	p := filepath.Join(dir, "base.apk")
	writeAPK(t, p)
	b, _ := os.ReadFile(p)
	os.WriteFile(p, b[:len(b)/2], 0o644) // central directory cut off
	w := &Watcher{Root: root, StablePolls: 1}
	for i := 0; i < 3; i++ {
		if got := w.Scan(context.Background()); len(got) != 0 {
			t.Fatalf("truncated APK reported ready: %v", got)
		}
	}
	writeAPK(t, p)
	if got := w.Scan(context.Background()); len(got) != 1 {
		t.Fatalf("want ready once complete, got %v", got)
	}
}

func TestDoneMarkerSkipsWait(t *testing.T) {
	root := t.TempDir()
	dir := newDrop(t, root)
	writeAPK(t, filepath.Join(dir, "base.apk"))
	os.WriteFile(filepath.Join(dir, DoneMarker), nil, 0o644)
	w := &Watcher{Root: root, StablePolls: 10}
	if got := w.Scan(context.Background()); len(got) != 1 {
		t.Fatalf("want immediate ready with %s, got %v", DoneMarker, got)
	}
}

func TestKnownDropsSkipped(t *testing.T) {
	root := t.TempDir()
	dir := newDrop(t, root)
	writeAPK(t, filepath.Join(dir, "base.apk"))
	w := &Watcher{Root: root, StablePolls: 1, Known: func(ctx context.Context, d Drop) (bool, error) { return true, nil }}
	if got := w.Scan(context.Background()); len(got) != 0 {
		t.Fatalf("known drop reported: %v", got)
	}
}

func TestExisting(t *testing.T) {
	root := t.TempDir()
	dir := newDrop(t, root) // empty folder still counts: it may be mid-copy
	os.MkdirAll(filepath.Join(root, "com.x", "1.0", "not-a-number"), 0o755)
	got, err := Existing(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[dir] {
		t.Fatalf("Existing = %v, want only %s", got, dir)
	}
	// Scan reports the same Dir string, so callers can look it up.
	writeAPK(t, filepath.Join(dir, "base.apk"))
	w := &Watcher{Root: root, StablePolls: 1}
	if d := w.Scan(context.Background()); len(d) != 1 || !got[d[0].Dir] {
		t.Fatalf("scan dir %v not in snapshot %v", d, got)
	}
}

func TestIgnoresBadLayout(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "com.x", "1.0", "not-a-number")
	os.MkdirAll(dir, 0o755)
	writeAPK(t, filepath.Join(dir, "base.apk"))
	w := &Watcher{Root: root, StablePolls: 1, Interval: time.Millisecond}
	if got := w.Scan(context.Background()); len(got) != 0 {
		t.Fatalf("non-numeric version code accepted: %v", got)
	}
}
