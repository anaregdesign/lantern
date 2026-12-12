package security

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const machineSocketLifetime = 20 * time.Second

var errMachineSocket = errors.New("machine operator socket is unavailable or unsafe")

type machineSocket struct {
	path     string
	listener *net.UnixListener
	info     os.FileInfo
	cancel   context.CancelFunc
	done     chan struct{}
}

type machineSocketRequest struct {
	Method  string
	Witness *machineCredentialWitness
}

type machineSocketResponse struct {
	Status string
	Review *MachineCredentialReview `json:",omitempty"`
	Slot   uint64                   `json:",omitempty"`
}

// WithMachineOperatorSocket selects a local transport for a node whose signed
// provisioning already pins an independent operator. Configuration cannot
// change the key or grant any machine, bearer or human management permission.
func (p *CurrentProvisioning) WithMachineOperatorSocket(path string) (*CurrentProvisioning, error) {
	if p == nil || p.config.Participant.Trust == nil || p.config.Participant.OwnedOrigin == 0 ||
		!s2cValidPublicKey(p.config.Participant.Trust.machineOperator) || !validMachineSocketPath(path) {
		return nil, errMachineSocket
	}
	copy := *p
	copy.machineSocket = path
	return &copy, nil
}

func validMachineSocketPath(path string) bool {
	// sockaddr_un on Darwin holds 104 bytes including the terminating NUL.
	return filepath.IsAbs(path) && filepath.Clean(path) == path && len(path) <= 103 && filepath.Base(path) != "." && !strings.ContainsRune(path, 0)
}

func validateMachineSocketParent(path string) bool {
	if !validMachineSocketPath(path) {
		return false
	}
	return validateMachinePrivateDirectory(filepath.Dir(path))
}

func validateMachinePrivateDirectory(parent string) bool {
	for dir := parent; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
		owner, valid := machineSocketOwner(info)
		if !valid {
			return false
		}
		if dir == parent {
			if owner != os.Geteuid() || info.Mode().Perm() != 0700 {
				return false
			}
		} else if (owner != 0 && owner != os.Geteuid()) || info.Mode().Perm()&022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return false
		}
		if filepath.Dir(dir) == dir {
			return true
		}
	}
}

func machineSocketInfo(path string) (os.FileInfo, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false
	}
	owner, valid := machineSocketOwner(info)
	return info, valid && owner == os.Geteuid() && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == 0600
}

func bindMachineSocket(path string) (*machineSocket, error) {
	if !validateMachineSocketParent(path) {
		return nil, errMachineSocket
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, errMachineSocket
	}
	listener.SetUnlinkOnClose(false)
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 || !validateMachineSocketParent(path) {
		_ = listener.Close()
		return nil, errMachineSocket
	}
	s := &machineSocket{path: path, listener: listener, info: info}
	if err = os.Chmod(path, 0600); err != nil {
		_ = s.closeListener()
		return nil, errMachineSocket
	}
	actual, valid := machineSocketInfo(path)
	if !valid || !os.SameFile(info, actual) {
		_ = s.closeListener()
		return nil, errMachineSocket
	}
	return s, nil
}

func (s *machineSocket) start(parent context.Context, origin *authorityOriginOwner) {
	ctx, cancel := context.WithCancel(parent)
	s.cancel, s.done = cancel, make(chan struct{})
	go s.serve(ctx, origin)
}

func (s *machineSocket) serve(ctx context.Context, o *authorityOriginOwner) {
	defer close(s.done)
	stop := context.AfterFunc(ctx, func() { _ = s.listener.Close() })
	defer stop()
	for ctx.Err() == nil {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			return
		}
		// Serialize the private operator work. A slow client has one bounded
		// connection and cannot cause unbounded accepted work or allocations.
		s.handle(ctx, conn, o)
	}
}

func machineSocketSameUser(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var same bool
	err = raw.Control(func(fd uintptr) {
		uid, ok := machineSocketPeerUID(int(fd))
		same = ok && uid == os.Geteuid()
	})
	return err == nil && same
}

func (s *machineSocket) handle(ctx context.Context, conn *net.UnixConn, o *authorityOriginOwner) {
	defer conn.Close()
	if !machineSocketSameUser(conn) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, machineSocketLifetime)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return
	}
	var req machineSocketRequest
	if readMachineSocketFrame(conn, &req) != nil {
		return
	}
	resp := machineSocketResponse{Status: "refused"}
	switch {
	case req.Method == "review" && req.Witness == nil:
		review, err := o.machineReview(ctx)
		if err == nil {
			resp = machineSocketResponse{Status: "reviewed", Review: &review}
		}
	case (req.Method == "apply" || req.Method == "status") && req.Witness != nil:
		result, err := o.machineChange(ctx, *req.Witness, req.Method == "apply")
		switch {
		case err == nil && result.Applied:
			resp = machineSocketResponse{Status: "applied", Slot: result.Slot}
		case errors.Is(err, ErrRevisionConflict):
			resp.Status = "conflict"
		case err == nil || errors.Is(err, errS2CUnknown):
			resp.Status = "unresolved"
		}
	}
	_ = writeMachineSocketFrame(conn, resp)
}

func (s *machineSocket) closeListener() error {
	if s.cancel != nil {
		s.cancel()
	}
	_ = s.listener.Close()
	info, err := os.Lstat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !os.SameFile(info, s.info) {
		return errMachineSocket
	}
	return os.Remove(s.path)
}

func (s *machineSocket) close() error {
	if s == nil {
		return nil
	}
	err := s.closeListener()
	if s.done != nil {
		<-s.done
	}
	return err
}

func readMachineSocketFrame(r io.Reader, value any) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return errMachineSocket
	}
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > MachineCredentialRequestLimit {
		return errMachineSocket
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil || s2StrictJSON(buf, value, DefaultPolicyLimits()) != nil {
		return errMachineSocket
	}
	return nil
}

func writeMachineSocketFrame(w io.Writer, value any) error {
	body, err := json.Marshal(value)
	if err != nil || len(body) == 0 || len(body) > MachineCredentialRequestLimit {
		return errMachineSocket
	}
	wire := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(body)), uint32(len(body)))
	wire = append(wire, body...)
	_, err = io.Copy(w, bytes.NewReader(wire))
	return err
}
