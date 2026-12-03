//go:build linux && (amd64 || arm64)

package nativetime

import (
	"errors"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAuthorityTimeLinuxIdentity(t *testing.T) {
	boot := []byte("79a4d6d3-f6a7-4815-906e-8cecf4d96c24\n")
	namespace := "time:[4026531834]"
	offsets := []byte("monotonic           0         0\nboottime            0         0\n")
	for _, name := range []string{"valid", "short UUID", "zero UUID", "bad UUID", "extra dash", "uppercase UUID", "wrong namespace", "zero namespace", "bad inode", "oversize namespace", "negative offset", "nonzero offset", "duplicate clock", "extra clock", "missing offsets"} {
		t.Run(name, func(t *testing.T) {
			b, n, o := append([]byte(nil), boot...), namespace, append([]byte(nil), offsets...)
			switch name {
			case "short UUID":
				b = b[:36]
			case "zero UUID":
				b = []byte("00000000-0000-0000-0000-000000000000\n")
			case "bad UUID":
				b[0] = 'z'
			case "extra dash":
				b[0] = '-'
			case "uppercase UUID":
				b[2] = 'A'
			case "wrong namespace":
				n = "pid:[123]"
			case "zero namespace":
				n = "time:[0]"
			case "bad inode":
				n = "time:[-1]"
			case "oversize namespace":
				n = "time:[" + strings.Repeat("1", 65) + "]"
			case "negative offset":
				o = []byte("monotonic -1 0\nboottime 0 0\n")
			case "nonzero offset":
				o = []byte("monotonic 0 0\nboottime 0 1\n")
			case "duplicate clock":
				o = []byte("monotonic 0 0\nmonotonic 0 0\n")
			case "extra clock":
				o = append(o, []byte("realtime 0 0\n")...)
			case "missing offsets":
				o = nil
			}
			identity, err := parseLinuxAuthorityTimeIdentity(b, n, o)
			if name == "valid" {
				if err != nil || identity.boot == [32]byte{} || identity.namespace != namespace {
					t.Fatal(identity, err)
				}
			} else if err == nil {
				t.Fatal("invalid native identity accepted")
			}
		})
	}
}

func TestAuthorityTimeLinuxObservationsFailStop(t *testing.T) {
	identity := linuxAuthorityTimeIdentity{boot: [32]byte{1}, namespace: "time:[2]"}
	for _, name := range []string{"new boot", "new namespace", "read failure", "regression", "negative seconds", "negative nanos", "oversized nanos", "overflow", "zero process"} {
		t.Run(name, func(t *testing.T) {
			state := linuxAuthorityTimeState{identity: identity, process: [16]byte{3}}
			if _, err := state.observe(identity, unix.Timespec{Sec: 1}, nil); err != nil {
				t.Fatal(err)
			}
			next, stamp := identity, unix.Timespec{Sec: 2}
			var readErr error
			switch name {
			case "new boot":
				next.boot[0]++
			case "new namespace":
				next.namespace = "time:[4]"
			case "read failure":
				readErr = errors.New("native read failed")
			case "regression":
				stamp.Sec = 0
			case "negative seconds":
				stamp.Sec = -1
			case "negative nanos":
				stamp.Nsec = -1
			case "oversized nanos":
				stamp.Nsec = 1_000_000_000
			case "overflow":
				stamp.Sec = 1 << 62
			case "zero process":
				state.process = [16]byte{}
			}
			if _, err := state.observe(next, stamp, readErr); err == nil || !state.failed {
				t.Fatal("invalid observation admitted")
			}
			if _, err := state.observe(identity, unix.Timespec{Sec: 3}, nil); err == nil {
				t.Fatal("failed native sampler resurrected")
			}
		})
	}
}

func TestAuthorityTimeLinuxNativeSampler(t *testing.T) {
	sample, err := NewSampler()
	if err != nil {
		t.Fatal(err)
	}
	a, err := sample()
	if err != nil {
		t.Fatal(err)
	}
	b, err := sample()
	if err != nil {
		t.Fatal(err)
	}
	if a.Boot == [32]byte{} || a.Process == [16]byte{} || a.Boot != b.Boot || a.Process != b.Process || b.Nanos < a.Nanos {
		t.Fatal("invalid actual kernel samples")
	}
	another, err := NewSampler()
	if err != nil {
		t.Fatal(err)
	}
	c, err := another()
	if err != nil {
		t.Fatal(err)
	}
	if c.Boot != a.Boot || c.Process == a.Process {
		t.Fatal("process epoch was reused")
	}
	t.Logf("Linux native uid=%d boot=%x process=%x new_process=%x counter=%d; no host suspend/reboot claim", os.Getuid(), a.Boot, a.Process, c.Process, c.Nanos)
}
