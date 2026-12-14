package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func seed(t *testing.T, s *Store) (AppVersion, Device) {
	t.Helper()
	ctx := context.Background()
	d := Device{Serial: "S1", Model: "Pixel", AndroidRelease: "14", SDKInt: 34, Online: true, LastSeen: time.Now()}
	if err := s.UpsertDevice(ctx, d); err != nil {
		t.Fatal(err)
	}
	av, created, err := s.InsertAppVersion(ctx, AppVersion{Package: "com.opera.browser", BrowserName: "Opera", VersionName: "100.0.0.1", VersionCode: 1000001, MinSDK: 28, Path: "/x"})
	if err != nil || !created {
		t.Fatalf("insert av: %v created=%v", err, created)
	}
	return av, d
}

func TestInsertAppVersionIdempotent(t *testing.T) {
	s := testStore(t)
	av, _ := seed(t, s)
	again, created, err := s.InsertAppVersion(context.Background(), AppVersion{Package: av.Package, VersionCode: av.VersionCode, BrowserName: "x", VersionName: "y", Path: "z"})
	if err != nil || created || again.ID != av.ID {
		t.Fatalf("duplicate insert: created=%v id=%d err=%v", created, again.ID, err)
	}
}

func TestCreateRunsAndActiveConflict(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	av, d := seed(t, s)
	ids, err := s.CreateRuns(ctx, Run{BatchID: "b1", AppVersionID: av.ID, DeviceSerial: d.Serial, Trigger: TriggerNewVersion, Iterations: 5})
	if err != nil || len(ids) != 5 {
		t.Fatalf("ids=%v err=%v", ids, err)
	}
	r, _ := s.GetRun(ctx, ids[4])
	if r.Iteration != 5 || r.Iterations != 5 || r.Status != StatusQueued {
		t.Errorf("run = iter %d/%d %s", r.Iteration, r.Iterations, r.Status)
	}
	if _, err := s.CreateRuns(ctx, Run{BatchID: "b2", AppVersionID: av.ID, DeviceSerial: d.Serial, Trigger: TriggerRetest}); !errors.Is(err, ErrActiveRun) {
		t.Errorf("second batch while active: err = %v", err)
	}
	n, err := s.CancelBatch(ctx, "b1", "", "")
	if err != nil || n != 5 {
		t.Fatalf("cancel: n=%d err=%v", n, err)
	}
	if _, err := s.CreateRuns(ctx, Run{BatchID: "b2", AppVersionID: av.ID, DeviceSerial: d.Serial, Trigger: TriggerRetest}); err != nil {
		t.Errorf("after cancel: %v", err)
	}
}

func TestSetRunStatusOnlyWhileActive(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	av, d := seed(t, s)
	id, _ := s.CreateRun(ctx, Run{BatchID: "b", AppVersionID: av.ID, DeviceSerial: d.Serial, Trigger: TriggerNewVersion})
	if ok, _ := s.SetRunStatus(ctx, id, StatusPassed, ""); !ok {
		t.Fatal("first final status not applied")
	}
	if ok, _ := s.SetRunStatus(ctx, id, StatusTimeout, "late"); ok {
		t.Error("finished run was overwritten")
	}
	r, _ := s.GetRun(ctx, id)
	if r.Status != StatusPassed || r.FinishedAt.IsZero() {
		t.Errorf("run = %s finished=%v", r.Status, r.FinishedAt)
	}
}

func TestBatchStatsAndFlakiness(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	av, d := seed(t, s)
	ids, _ := s.CreateRuns(ctx, Run{BatchID: "b1", AppVersionID: av.ID, DeviceSerial: d.Serial, Trigger: TriggerNewVersion, Iterations: 10})
	for i, id := range ids {
		st := StatusPassed
		switch {
		case i < 2:
			st = StatusFailed
		case i == 2:
			st = StatusCrashed
		}
		s.SetRunStatus(ctx, id, StatusInstalling, "")
		s.SetRunStatus(ctx, id, st, "")
		status := "pass"
		if i < 2 {
			status = "fail"
		}
		s.InsertTestResults(ctx, []TestResult{
			{RunID: id, Suite: "s", Name: "flaky", Status: status, ErrorMessage: map[bool]string{true: "boom"}[status == "fail"]},
			{RunID: id, Suite: "s", Name: "solid", Status: "pass"},
		})
	}
	rows, err := s.BatchStats(ctx, "b1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	o := rows[0].Outcomes
	if o.Runs != 10 || o.Passed != 7 || o.Failed != 2 || o.Crashed != 1 || o.Completed() != 10 || o.Active != 0 {
		t.Errorf("outcomes = %+v", o)
	}
	flaky, err := s.TestFlakiness(ctx, "b1", "", 10)
	if err != nil || len(flaky) != 1 || flaky[0].Name != "flaky" || flaky[0].Fail != 2 || flaky[0].Runs != 10 || flaky[0].Message != "boom" {
		t.Fatalf("flaky = %+v err=%v", flaky, err)
	}
	cells, err := s.LatestBatchStats(ctx, []int64{av.ID})
	if err != nil || len(cells) != 1 || cells[0].Iterations != 10 || cells[0].Passed != 7 {
		t.Fatalf("cells = %+v err=%v", cells, err)
	}
	// A newer single-run batch becomes the cell.
	id, _ := s.CreateRun(ctx, Run{BatchID: "b2", AppVersionID: av.ID, DeviceSerial: d.Serial, Trigger: TriggerRetest})
	cells, _ = s.LatestBatchStats(ctx, []int64{av.ID})
	if len(cells) != 1 || cells[0].BatchID != "b2" || cells[0].LatestRunID != id || cells[0].Active != 1 {
		t.Errorf("latest cell = %+v", cells)
	}
	vo, _ := s.VersionOutcomes(ctx, av.Package)
	if vo[av.ID].Completed() != 10 || vo[av.ID].Active != 1 {
		t.Errorf("version outcomes = %+v", vo[av.ID])
	}
}

func TestChromeMapPrefersClientHints(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	av, _ := seed(t, s)
	m := ChromeMapping{Package: av.Package, VersionName: av.VersionName, VersionCode: av.VersionCode}
	m.ChromeVersion, m.Source = "150.0.0.0", "userAgent"
	s.UpsertChromeMap(ctx, m)
	m.ChromeVersion, m.Source = "150.0.7100.12", "userAgentData"
	s.UpsertChromeMap(ctx, m)
	m.ChromeVersion, m.Source = "150.0.0.0", "header"
	s.UpsertChromeMap(ctx, m)
	got, _ := s.ListChromeMap(ctx)
	if len(got) != 1 || got[0].ChromeVersion != "150.0.7100.12" || got[0].Browser != "Opera" {
		t.Fatalf("chrome map = %+v", got)
	}
}
