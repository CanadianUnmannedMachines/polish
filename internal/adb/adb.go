// Package adb talks to Android devices through a running adb server using
// github.com/pgaskin/go-adb. The Device interface exposes only primitives so
// tests can substitute a fake; higher-level operations (install, launch, …)
// are plain functions built on top of it in ops.go.
package adb

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pgaskin/go-adb/adb/adbhost"
	adbexec "github.com/pgaskin/go-adb/adblib/adbexec/v2"
	"github.com/pgaskin/go-adb/adblib/adbsync"
)

// Device is one phone.
type Device interface {
	Serial() string
	// Shell runs a command and returns stdout+stderr. A non-zero exit status
	// is returned as an error, together with the output.
	Shell(ctx context.Context, cmd string) (string, error)
	// StreamShell starts a long-running command and returns its stdout. The
	// command is stopped when ctx is cancelled or the reader is closed.
	StreamShell(ctx context.Context, cmd string) (io.ReadCloser, error)
	// Push copies a local file to the device.
	Push(ctx context.Context, local, remote string) error
	// Reverse makes device tcp:port connect to host tcp:port (adb reverse).
	Reverse(ctx context.Context, port int) error
}

// DeviceInfo is an entry from the adb server's device list.
type DeviceInfo struct {
	Serial string
	State  string // "device" when usable
	Model  string
}

// Host is the adb server.
type Host interface {
	Ping(ctx context.Context) error
	Devices(ctx context.Context) ([]DeviceInfo, error)
	Device(serial string) Device
}

// ServerHost implements Host with a real adb server.
type ServerHost struct {
	d *adbhost.Dialer

	mu   sync.Mutex
	devs map[string]*serverDevice
}

func NewServerHost(addr string) *ServerHost {
	return &ServerHost{d: &adbhost.Dialer{Addr: addr}, devs: map[string]*serverDevice{}}
}

// Ping checks the adb server is reachable and loads its feature list.
func (h *ServerHost) Ping(ctx context.Context) error {
	if err := h.d.LoadFeatures(ctx); err != nil {
		return fmt.Errorf("adb server at %s is not reachable (start it with `adb start-server` or run it as a service): %w", addrOr(h.d.Addr), err)
	}
	return nil
}

func addrOr(a string) string {
	if a == "" {
		return adbhost.DefaultAddr
	}
	return a
}

func (h *ServerHost) Devices(ctx context.Context) ([]DeviceInfo, error) {
	infos, err := adbhost.Devices(ctx, h.d, true)
	if err != nil {
		return nil, err
	}
	out := make([]DeviceInfo, 0, len(infos))
	for _, i := range infos {
		out = append(out, DeviceInfo{Serial: i.Serial, State: string(i.State), Model: i.Model})
	}
	return out, nil
}

func (h *ServerHost) Device(serial string) Device {
	h.mu.Lock()
	defer h.mu.Unlock()
	if d, ok := h.devs[serial]; ok {
		return d
	}
	d := &serverDevice{serial: serial, host: h.d, td: adbhost.Server(h.d, adbhost.Serial(serial))}
	d.sync = &adbsync.Client{Server: d.td, ConnectTimeout: 30 * time.Second, MaxIdleConns: 2}
	h.devs[serial] = d
	return d
}

type serverDevice struct {
	serial string
	host   *adbhost.Dialer
	td     *adbhost.TransportDialer
	sync   *adbsync.Client

	featMu     sync.Mutex
	featLoaded bool
}

func (d *serverDevice) Serial() string { return d.serial }

// features loads the feature lists that shell v2 support detection relies
// on. Retried until it succeeds once.
func (d *serverDevice) features(ctx context.Context) error {
	d.featMu.Lock()
	defer d.featMu.Unlock()
	if d.featLoaded {
		return nil
	}
	if err := d.host.LoadFeatures(ctx); err != nil {
		return fmt.Errorf("load adb server features: %w", err)
	}
	if err := d.td.LoadFeatures(ctx); err != nil {
		return fmt.Errorf("load device features for %s: %w", d.serial, err)
	}
	d.featLoaded = true
	return nil
}

func (d *serverDevice) Shell(ctx context.Context, cmd string) (string, error) {
	if err := d.features(ctx); err != nil {
		return "", err
	}
	var out bytes.Buffer
	c := adbexec.ShellContext(ctx, d.td, cmd)
	c.Stdout = &out
	c.Stderr = &out
	err := c.Run()
	if err != nil {
		var ee *adbexec.ExitError
		if errors.As(err, &ee) {
			return out.String(), fmt.Errorf("%s: %w: %s", firstWord(cmd), err, strings.TrimSpace(out.String()))
		}
		return out.String(), fmt.Errorf("%s: %w", firstWord(cmd), err)
	}
	return out.String(), nil
}

func firstWord(s string) string {
	if i := strings.IndexAny(s, " \t"); i > 0 {
		return s[:i]
	}
	return s
}

func (d *serverDevice) StreamShell(ctx context.Context, cmd string) (io.ReadCloser, error) {
	if err := d.features(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	c := adbexec.ShellContext(ctx, d.td, cmd)
	pr, pw := io.Pipe()
	c.Stdout = pw
	c.Stderr = io.Discard
	if err := c.Start(); err != nil {
		cancel()
		return nil, err
	}
	go func() {
		err := c.Wait()
		if err == nil {
			err = io.EOF
		}
		pw.CloseWithError(err)
	}()
	return &streamReader{PipeReader: pr, cancel: cancel}, nil
}

type streamReader struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (s *streamReader) Close() error {
	s.cancel()
	return s.PipeReader.Close()
}

func (d *serverDevice) Push(ctx context.Context, local, remote string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	w, err := d.sync.Create(ctx, remote, 0o644, st.ModTime())
	if err != nil {
		return fmt.Errorf("push %s: %w", remote, err)
	}
	// The context does not apply after Create returns; close on cancel.
	stop := context.AfterFunc(ctx, func() { w.Close() })
	defer stop()
	if _, err := io.Copy(w, f); err != nil {
		w.Close()
		return fmt.Errorf("push %s: %w", remote, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("push %s: %w", remote, err)
	}
	return ctx.Err()
}

// Reverse opens the device-side "reverse:forward" service, which is what
// `adb reverse tcp:P tcp:P` does. The adb server records the rule when the
// service passes through it.
func (d *serverDevice) Reverse(ctx context.Context, port int) error {
	svc := "reverse:forward:tcp:" + strconv.Itoa(port) + ";tcp:" + strconv.Itoa(port)
	conn, err := d.td.DialADB(ctx, svc)
	if err != nil {
		return fmt.Errorf("adb reverse: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	} else {
		conn.SetDeadline(time.Now().Add(15 * time.Second))
	}
	return readReverseStatus(conn)
}

// readReverseStatus reads the device's reply: "OKAY" (optionally followed by
// a length-prefixed message) or "FAIL" + length-prefixed reason.
func readReverseStatus(r io.Reader) error {
	status := make([]byte, 4)
	if _, err := io.ReadFull(r, status); err != nil {
		return fmt.Errorf("adb reverse: read status: %w", err)
	}
	switch string(status) {
	case "OKAY":
		return nil
	case "FAIL":
		msg, err := readHexString(r)
		if err != nil {
			return fmt.Errorf("adb reverse failed (no reason: %v)", err)
		}
		return fmt.Errorf("adb reverse failed: %s", msg)
	default:
		return fmt.Errorf("adb reverse: unexpected reply %q", status)
	}
}

func readHexString(r io.Reader) (string, error) {
	lb := make([]byte, 4)
	if _, err := io.ReadFull(r, lb); err != nil {
		return "", err
	}
	nb, err := hex.DecodeString(string(lb))
	if err != nil || len(nb) != 2 {
		return "", fmt.Errorf("bad length %q", lb)
	}
	n := int(nb[0])<<8 | int(nb[1])
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}
