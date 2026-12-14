// Package devices tracks connected phones, keeps one job queue per phone and
// schedules runs onto them.
package devices

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/polish/polish/internal/adb"
	"github.com/polish/polish/internal/config"
	"github.com/polish/polish/internal/store"
)

// Executor runs one job on one device. *runner.Runner implements it.
type Executor interface {
	Execute(ctx context.Context, runID int64, dev adb.Device, di store.Device)
}

type Manager struct {
	Host     adb.Host
	Store    *store.Store
	Cfg      *config.Config
	Exec     Executor
	Log      *slog.Logger
	Interval time.Duration // device refresh interval (default 15s)
	// RecentWindow: devices seen within this window get runs for new
	// versions even if briefly offline (default 24h).
	RecentWindow time.Duration

	mu      sync.Mutex
	workers map[string]*worker
	ctx     context.Context
}

type worker struct {
	serial string
	mu     sync.Mutex
	// Jobs are kept per batch and served round-robin, so a long repeated
	// batch doesn't starve a new build or a retest.
	order  []string
	queues map[string][]int64
	next   int
	wake   chan struct{}
	online chan struct{} // closed while online; replaced when offline
	isOn   bool
}

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

// Run refreshes the device list until ctx is cancelled. Workers are started
// as devices appear.
func (m *Manager) Run(ctx context.Context) error {
	m.mu.Lock()
	m.ctx = ctx
	if m.workers == nil {
		m.workers = map[string]*worker{}
	}
	// Start workers created (e.g. by Resume) before Run.
	for _, w := range m.workers {
		go m.loop(ctx, w)
	}
	m.mu.Unlock()
	interval := m.Interval
	if interval == 0 {
		interval = 15 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := m.Refresh(ctx); err != nil {
			m.log().Error("refresh devices", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Refresh polls the adb server once.
func (m *Manager) Refresh(ctx context.Context) error {
	infos, err := m.Host.Devices(ctx)
	if err != nil {
		m.setAllOffline(ctx)
		return err
	}
	seen := map[string]bool{}
	for _, info := range infos {
		if info.State != "device" {
			continue
		}
		label, allowed := m.Cfg.Devices[info.Serial]
		if len(m.Cfg.Devices) > 0 && !allowed {
			continue
		}
		seen[info.Serial] = true
		w := m.worker(info.Serial)
		if w.isOnline() {
			m.Store.SetDeviceOnline(ctx, info.Serial, true)
			continue
		}
		dev := m.Host.Device(info.Serial)
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		props, err := adb.GetProps(pctx, dev)
		cancel()
		if err != nil {
			m.log().Warn("read device properties", "serial", info.Serial, "err", err)
			continue
		}
		if props.Model == "" {
			props.Model = info.Model
		}
		if err := m.Store.UpsertDevice(ctx, store.Device{
			Serial: info.Serial, Label: label, Model: props.Model, AndroidRelease: props.AndroidRelease,
			SDKInt: props.SDKInt, Online: true, LastSeen: time.Now(),
		}); err != nil {
			return err
		}
		m.log().Info("device online", "serial", info.Serial, "model", props.Model, "android", props.AndroidRelease, "sdk", props.SDKInt)
		w.setOnline(true)
	}
	m.mu.Lock()
	var gone []*worker
	for serial, w := range m.workers {
		if !seen[serial] && w.isOnline() {
			gone = append(gone, w)
		}
	}
	m.mu.Unlock()
	for _, w := range gone {
		m.log().Warn("device offline", "serial", w.serial)
		w.setOnline(false)
		m.Store.SetDeviceOnline(ctx, w.serial, false)
	}
	return nil
}

func (m *Manager) setAllOffline(ctx context.Context) {
	m.mu.Lock()
	ws := make([]*worker, 0, len(m.workers))
	for _, w := range m.workers {
		ws = append(ws, w)
	}
	m.mu.Unlock()
	for _, w := range ws {
		if w.isOnline() {
			w.setOnline(false)
			m.Store.SetDeviceOnline(ctx, w.serial, false)
		}
	}
}

// worker returns (starting if needed) the worker for serial.
func (m *Manager) worker(serial string) *worker {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.workers == nil {
		m.workers = map[string]*worker{}
	}
	if w, ok := m.workers[serial]; ok {
		return w
	}
	w := &worker{serial: serial, wake: make(chan struct{}, 1), online: make(chan struct{}), queues: map[string][]int64{}}
	m.workers[serial] = w
	if m.ctx != nil {
		go m.loop(m.ctx, w)
	}
	return w
}

func (w *worker) isOnline() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.isOn
}

func (w *worker) setOnline(on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if on == w.isOn {
		return
	}
	w.isOn = on
	if on {
		close(w.online)
	} else {
		w.online = make(chan struct{})
	}
}

func (w *worker) onlineCh() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.online
}

func (w *worker) push(batchID string, runID int64) {
	w.mu.Lock()
	if _, ok := w.queues[batchID]; !ok {
		w.order = append(w.order, batchID)
	}
	w.queues[batchID] = append(w.queues[batchID], runID)
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *worker) pop() (int64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.order) == 0 {
		return 0, false
	}
	if w.next >= len(w.order) {
		w.next = 0
	}
	b := w.order[w.next]
	q := w.queues[b]
	id := q[0]
	if len(q) == 1 {
		delete(w.queues, b)
		w.order = append(w.order[:w.next], w.order[w.next+1:]...)
	} else {
		w.queues[b] = q[1:]
		w.next++
	}
	return id, true
}

// QueueLen returns the number of jobs waiting for serial.
func (m *Manager) QueueLen(serial string) int {
	m.mu.Lock()
	w, ok := m.workers[serial]
	m.mu.Unlock()
	if !ok {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, q := range w.queues {
		n += len(q)
	}
	return n
}

func (m *Manager) loop(ctx context.Context, w *worker) {
	for {
		id, ok := w.pop()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-w.wake:
			}
			continue
		}
		// Wait for the device to be online.
		select {
		case <-ctx.Done():
			return
		case <-w.onlineCh():
		}
		di, err := m.Store.GetDevice(ctx, w.serial)
		if err != nil {
			m.log().Error("load device", "serial", w.serial, "err", err)
			m.Store.SetRunStatus(ctx, id, store.StatusError, "load device: "+err.Error())
			continue
		}
		m.Exec.Execute(ctx, id, m.Host.Device(w.serial), di)
	}
}

// Enqueue adds an existing run to its device queue.
func (m *Manager) Enqueue(serial, batchID string, runID int64) {
	m.worker(serial).push(batchID, runID)
}

// EligibleDevices returns devices online now or seen within RecentWindow.
func (m *Manager) EligibleDevices(ctx context.Context) ([]store.Device, error) {
	devs, err := m.Store.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	window := m.RecentWindow
	if window == 0 {
		window = 24 * time.Hour
	}
	var out []store.Device
	for _, d := range devs {
		if len(m.Cfg.Devices) > 0 {
			if _, ok := m.Cfg.Devices[d.Serial]; !ok {
				continue
			}
		}
		if d.Online || time.Since(d.LastSeen) < window {
			out = append(out, d)
		}
	}
	return out, nil
}

// ScheduleResult describes the runs created by Schedule.
type ScheduleResult struct {
	BatchID string            `json:"batch_id"`
	RunIDs  []int64           `json:"run_ids"`
	Skipped map[string]string `json:"skipped,omitempty"` // serial -> reason
}

// ErrNothingScheduled is returned when every requested device already had
// an active run for the version.
var ErrNothingScheduled = errors.New("nothing scheduled: every requested device already has this version queued or running")

// Schedule creates repetitions runs per device for av and queues them. If
// serials is empty, all eligible devices are used.
func (m *Manager) Schedule(ctx context.Context, av store.AppVersion, trigger, reason string, serials []string, reinstall bool, repetitions int) (ScheduleResult, error) {
	if repetitions < 1 {
		repetitions = 1
	}
	res := ScheduleResult{BatchID: newBatchID(), Skipped: map[string]string{}}
	if len(serials) == 0 {
		devs, err := m.EligibleDevices(ctx)
		if err != nil {
			return res, err
		}
		for _, d := range devs {
			serials = append(serials, d.Serial)
		}
	}
	if len(serials) == 0 {
		return res, fmt.Errorf("no devices available")
	}
	activeSkips := 0
	for _, serial := range serials {
		if _, err := m.Store.GetDevice(ctx, serial); err != nil {
			res.Skipped[serial] = "unknown device"
			continue
		}
		ids, err := m.Store.CreateRuns(ctx, store.Run{
			BatchID: res.BatchID, AppVersionID: av.ID, DeviceSerial: serial,
			Trigger: trigger, Reason: reason, Reinstall: reinstall, Iterations: repetitions,
		})
		if errors.Is(err, store.ErrActiveRun) {
			res.Skipped[serial] = err.Error()
			activeSkips++
			continue
		}
		if err != nil {
			return res, err
		}
		res.RunIDs = append(res.RunIDs, ids...)
		for _, id := range ids {
			m.Enqueue(serial, res.BatchID, id)
		}
	}
	m.log().Info("scheduled runs", "package", av.Package, "version", av.VersionName, "trigger", trigger, "batch", res.BatchID, "runs", len(res.RunIDs), "repetitions", repetitions, "skipped", len(res.Skipped))
	if len(res.RunIDs) == 0 && activeSkips > 0 {
		return res, ErrNothingScheduled
	}
	return res, nil
}

// Resume re-queues runs that were queued when polish last stopped and fails
// runs that were mid-flight.
func (m *Manager) Resume(ctx context.Context) error {
	queued, err := m.Store.ListRuns(ctx, store.RunFilter{Status: store.StatusQueued, Limit: 1000000})
	if err != nil {
		return err
	}
	// Mark in-progress runs as interrupted, but keep queued ones.
	for _, s := range []string{store.StatusInstalling, store.StatusLaunched, store.StatusRunning} {
		runs, err := m.Store.ListRuns(ctx, store.RunFilter{Status: s, Limit: 10000})
		if err != nil {
			return err
		}
		for _, r := range runs {
			m.Store.SetRunStatus(ctx, r.ID, store.StatusError, "interrupted: polish restarted")
		}
	}
	for i := len(queued) - 1; i >= 0; i-- { // oldest first
		m.Enqueue(queued[i].DeviceSerial, queued[i].BatchID, queued[i].ID)
	}
	if len(queued) > 0 {
		m.log().Info("resumed queued runs", "count", len(queued))
	}
	return nil
}

func newBatchID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}
