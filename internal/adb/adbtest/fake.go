// Package adbtest provides a scriptable fake adb.Device and adb.Host.
package adbtest

import (
	"context"
	"io"
	"strings"
	"sync"

	"github.com/polish/polish/internal/adb"
)

// Device records every call and answers shell commands from Responses.
type Device struct {
	SerialNo string

	mu    sync.Mutex
	Calls []string
	// Responses maps a command prefix to its output (first match wins in
	// insertion order of Prefixes).
	Prefixes  []string
	Responses map[string]Response
	// Logcat lines are fed to StreamShell("logcat ...") readers.
	Logcat chan string
}

type Response struct {
	Out string
	Err error
}

var _ adb.Device = (*Device)(nil)

func NewDevice(serial string) *Device {
	d := &Device{SerialNo: serial, Responses: map[string]Response{}, Logcat: make(chan string, 1000)}
	d.On("getprop", "[ro.product.model]: [Pixel Test]\n[ro.build.version.release]: [14]\n[ro.build.version.sdk]: [34]\n", nil)
	d.On("date +%s", "1765400000\n", nil)
	d.On("pm install-create", "Success: created install session [4242]\n", nil)
	d.On("pm install-write", "Success: streamed 1234 bytes\n", nil)
	d.On("pm install-commit", "Success\n", nil)
	d.On("am start", "Starting: Intent { act=android.intent.action.VIEW }\n", nil)
	d.On("dumpsys package", "", nil)
	d.On("settings get", "3\n30000\n", nil)
	d.On("dumpsys power", "  mWakefulness=Awake\n", nil)
	return d
}

// On sets the response for commands starting with prefix (replacing an
// earlier one).
func (d *Device) On(prefix, out string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.Responses[prefix]; !ok {
		d.Prefixes = append(d.Prefixes, prefix)
	}
	d.Responses[prefix] = Response{out, err}
}

func (d *Device) record(s string) {
	d.mu.Lock()
	d.Calls = append(d.Calls, s)
	d.mu.Unlock()
}

// CallLog returns a copy of the calls so far.
func (d *Device) CallLog() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.Calls...)
}

// Called reports whether any call starts with prefix.
func (d *Device) Called(prefix string) bool {
	for _, c := range d.CallLog() {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func (d *Device) Serial() string { return d.SerialNo }

func (d *Device) Shell(ctx context.Context, cmd string) (string, error) {
	d.record("shell " + cmd)
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, p := range d.Prefixes {
		if strings.HasPrefix(cmd, p) || strings.HasPrefix(cmd, "'"+p) {
			r := d.Responses[p]
			return r.Out, r.Err
		}
	}
	return "", nil
}

func (d *Device) StreamShell(ctx context.Context, cmd string) (io.ReadCloser, error) {
	d.record("stream " + cmd)
	pr, pw := io.Pipe()
	go func() {
		for {
			select {
			case <-ctx.Done():
				pw.CloseWithError(ctx.Err())
				return
			case l := <-d.Logcat:
				if _, err := io.WriteString(pw, l+"\n"); err != nil {
					return
				}
			}
		}
	}()
	return pr, nil
}

func (d *Device) Push(ctx context.Context, local, remote string) error {
	d.record("push " + remote)
	return nil
}

func (d *Device) Reverse(ctx context.Context, port int) error {
	d.record("reverse")
	return nil
}

// Host is a fake adb server with a fixed set of devices.
type Host struct {
	Devs map[string]*Device
}

func (h *Host) Ping(ctx context.Context) error { return nil }

func (h *Host) Devices(ctx context.Context) ([]adb.DeviceInfo, error) {
	var out []adb.DeviceInfo
	for s := range h.Devs {
		out = append(out, adb.DeviceInfo{Serial: s, State: "device"})
	}
	return out, nil
}

func (h *Host) Device(serial string) adb.Device { return h.Devs[serial] }
