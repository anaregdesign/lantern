//go:build lantern_test_time && (linux || darwin)

package main

// Cross-cutting test-only owner-window composition; no ordinary serving path.
import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/security"
	"github.com/anaregdesign/lantern/server/provider"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// This public projection is evidence of the separately owned, already-opened
// publisher's finite certificate budget. It is NOT native authority: serving
// still admits only the genuine signed manifests below, with unchanged ten
// minute leases, profile bindings and durable production floors.
type controlledNativeRenewalCapacity struct {
	Schema                int                          `json:"schema"`
	Kind                  string                       `json:"kind"`
	Revision              string                       `json:"revision"`
	Nonce                 string                       `json:"nonce"`
	PlannedStop           time.Time                    `json:"planned_stop_at"`
	CleanupBy             time.Time                    `json:"cleanup_by"`
	PublisherEnd          time.Time                    `json:"publisher_end"`
	PublisherCleanupBy    time.Time                    `json:"publisher_cleanup_by"`
	TLSCapacityEnd        time.Time                    `json:"tls_capacity_end"`
	LeaseSeconds          int                          `json:"lease_seconds"`
	RefreshSeconds        int                          `json:"refresh_seconds"`
	TargetCount           int                          `json:"target_count"`
	ControlProfileSHA256  string                       `json:"control_profile_sha256"`
	DataDomainSHA256      string                       `json:"data_domain_sha256"`
	ControlOperatorSHA256 string                       `json:"control_operator_sha256"`
	DataOperatorSHA256    string                       `json:"data_operator_sha256"`
	OwnerWindow           *controlledNativeOwnerWindow `json:"owner_window,omitempty"`
	LifetimeSeconds       int                          `json:"lifetime_seconds,omitempty"`
}

func controlledNativeWholeCertificates(config provider.SecurityConfig, now, cleanup time.Time) error {
	var authority struct {
		Identity struct {
			Roots       string `json:"roots_pem"`
			Certificate string `json:"certificate_pem"`
		} `json:"identity"`
	}
	if config.ProvisionedPeer == nil || json.Unmarshal(config.AuthorityJSON, &authority) != nil {
		return errors.New("owner certificate authority unavailable")
	}
	certificates := []string{authority.Identity.Roots, authority.Identity.Certificate, config.TLS.CertPEM}
	for _, path := range []string{config.ProvisionedPeer.Identity.CAFile, config.ProvisionedPeer.Identity.CertFile} {
		raw, err := controlledNativeOwnerRead(path, 1<<20)
		if err != nil {
			return err
		}
		certificates = append(certificates, string(raw))
	}
	for _, raw := range certificates {
		count := 0
		for rest := []byte(raw); len(bytes.TrimSpace(rest)) != 0; {
			block, remaining := pem.Decode(rest)
			if block == nil || block.Type != "CERTIFICATE" {
				return errors.New("owner certificate encoding refused")
			}
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil || now.Add(-peerauth.ClockMargin).Before(cert.NotBefore) || !cleanup.Add(peerauth.ClockMargin).Before(cert.NotAfter) {
				return errors.New("owner whole certificate window insufficient")
			}
			count++
			rest = remaining
		}
		if count == 0 {
			return errors.New("owner complete certificate chain unavailable")
		}
	}
	return nil
}

func controlledNativeCertifiedBounds(config provider.SecurityConfig, observe func() (time.Time, time.Time, error)) (time.Time, time.Time, error) {
	low, high, err := observe()
	if err == nil {
		err = controlledNativeWholeCertificates(config, low, high)
	}
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return low, high, nil
}

func controlledNativeRenewalAdmission(input controlledNativeProviderInput, config provider.SecurityConfig, now time.Time) (controlledNativeLeaseAuthority, controlledNativeLeaseCut, error) {
	var cut controlledNativeLeaseCut
	authority, err := controlledNativeLeaseInputs(config)
	if err != nil {
		return authority, cut, err
	}
	if !controlledNativeProviderWindowShape(input) || input.OwnerWindow == nil || input.PlannedStop.Sub(now) < 15*time.Second || input.PlannedStop.Sub(now) > time.Duration(input.LifetimeSeconds)*time.Second {
		return authority, cut, errors.New("owner finite window unavailable")
	}
	raw, err := controlledNativeOwnerRead(input.OwnerCapacity.Path, 16<<10)
	var capacity controlledNativeRenewalCapacity
	if err != nil || controlledGoogleDigest(raw) != input.OwnerCapacity.SHA256 || controlledNativeOwnerDecode(raw, &capacity) != nil {
		return authority, cut, errors.New("owner public renewal capacity unavailable")
	}
	if err := controlledNativeCapacityBinding(input, capacity, authority); err != nil {
		return authority, cut, err
	}
	if err := controlledNativeWholeCertificates(config, now, input.CleanupBy); err != nil {
		return authority, cut, err
	}
	cut, err = controlledNativeLeaseCurrent(authority, now)
	return authority, cut, err
}

func controlledNativeCapacityBinding(input controlledNativeProviderInput, capacity controlledNativeRenewalCapacity, authority controlledNativeLeaseAuthority) error {
	maintenance := input.OwnerWindow != nil && input.OwnerWindow.Mode == "unattended-maintenance-renewal"
	if maintenance && (capacity.OwnerWindow == nil || *capacity.OwnerWindow != *input.OwnerWindow || capacity.LifetimeSeconds != input.LifetimeSeconds) || !maintenance && (capacity.OwnerWindow != nil || capacity.LifetimeSeconds != 0) {
		return errors.New("owner renewal mode capacity refused")
	}
	controlProfile, domain := authority.Profile.Digest(), authority.Domain.Digest()
	controlKey, dataKey := sha256.Sum256(authority.ControlKey), sha256.Sum256(authority.DataKey)
	if capacity.Schema != 1 || capacity.Kind != "controlled-native-provider-renewal-capacity" || capacity.Revision != input.Revision || capacity.Nonce != input.Nonce ||
		!capacity.PlannedStop.Equal(input.PlannedStop) || !capacity.CleanupBy.Equal(input.CleanupBy) || capacity.LeaseSeconds != 600 || capacity.RefreshSeconds != 60 || capacity.TargetCount != 3 ||
		!capacity.PublisherEnd.Equal(input.CleanupBy.Add(5*time.Second)) || !capacity.PublisherCleanupBy.Equal(input.CleanupBy.Add(10*time.Second)) ||
		!capacity.TLSCapacityEnd.After(capacity.PublisherCleanupBy.Add(peerauth.ClockMargin)) ||
		capacity.ControlProfileSHA256 != hex.EncodeToString(controlProfile[:]) || capacity.DataDomainSHA256 != hex.EncodeToString(domain[:]) ||
		capacity.ControlOperatorSHA256 != hex.EncodeToString(controlKey[:]) || capacity.DataOperatorSHA256 != hex.EncodeToString(dataKey[:]) {
		return errors.New("owner exact renewal capacity binding refused")
	}
	return nil
}

type controlledNativeLeaseFailureStage uint32

const (
	controlledNativeLeaseFailureNone controlledNativeLeaseFailureStage = iota
	controlledNativeLeaseFailureNativeBounds
	controlledNativeLeaseFailureRead
	controlledNativeLeaseFailureVerify
	controlledNativeLeaseFailureAdvance
	controlledNativeLeaseFailureTranscript
	controlledNativeLeaseFailureFinalStop
	controlledNativeLeaseFailureRedacted
)

func (stage controlledNativeLeaseFailureStage) String() string {
	switch stage {
	case controlledNativeLeaseFailureNone:
		return "none"
	case controlledNativeLeaseFailureNativeBounds:
		return "native_bounds"
	case controlledNativeLeaseFailureRead:
		return "lease_read"
	case controlledNativeLeaseFailureVerify:
		return "lease_verify"
	case controlledNativeLeaseFailureAdvance:
		return "lease_advance"
	case controlledNativeLeaseFailureTranscript:
		return "transcript"
	case controlledNativeLeaseFailureFinalStop:
		return "final_stop"
	default:
		return "redacted"
	}
}

// Diagnostics never retain error text. The original error still controls failure.
func (m *controlledNativeLeaseMonitor) failure(stage controlledNativeLeaseFailureStage, err error) error {
	if err != nil {
		if stage < controlledNativeLeaseFailureNativeBounds || stage > controlledNativeLeaseFailureFinalStop {
			stage = controlledNativeLeaseFailureRedacted
		}
		m.failureStage.CompareAndSwap(0, uint32(stage))
	}
	return err
}

type controlledNativeLeaseMonitor struct {
	failureStage            atomic.Uint32
	stop                    context.CancelFunc
	done                    chan struct{}
	file                    *os.File
	path                    string
	last                    controlledNativeLeaseCut
	seen                    controlledNativeLeaseCut
	observations            int
	limits                  controlledNativeTranscriptLimits
	bytesWritten            int64
	err                     error
	closed                  bool
	first                   time.Time
	closedAt                time.Time
	clock                   func() time.Time
	authority               controlledNativeLeaseAuthority
	nativeEnd               chan chan error
	nativeOnce              sync.Once
	nativeErr               error
	nativeFrom, nativeUntil time.Time
	ownerStopSHA256         string
}

// The controlled fixture observes one initial UTC point plus monotonic elapsed
// time. These auxiliary stamps are independent of the owned native UTC bounds.
func controlledNativeFixtureClock() func() time.Time {
	anchor := time.Now()
	return controlledNativeAnchoredUTC(anchor, func() time.Duration { return time.Since(anchor) })
}

func controlledNativeAnchoredUTC(anchor time.Time, elapsed func() time.Duration) func() time.Time {
	utc := anchor.UTC()
	return func() time.Time { return utc.Add(elapsed()) }
}

func controlledNativeLeaseReadDiagnostic(output io.Writer, stream string, err error) {
	if stream != "control" && stream != "data" {
		return
	}
	stage, reason := "unknown", "unknown"
	var errno syscall.Errno
	var readErr *controlledNativeLeaseReadError
	if errors.As(err, &readErr) && readErr != nil {
		switch readErr.Stage {
		case "open", "stat", "read", "close":
			stage = readErr.Stage
		}
		switch readErr.Reason {
		case "io", "type", "mode", "size", "identity", "size-changed":
			reason = readErr.Reason
		}
		errno = readErr.Errno
	}
	// Diagnostics never determine admission and never format the original error.
	fmt.Fprintf(output, "controlled_native_lease_read_failure stream=%s stage=%s reason=%s errno=%d\n", stream, stage, reason, errno)
}

func controlledNativeMonitorLeases(ctx context.Context, cancelApp context.CancelFunc, input controlledNativeProviderInput, authority controlledNativeLeaseAuthority, first controlledNativeLeaseCut, native func() (time.Time, time.Time, error), clock func() time.Time) (*controlledNativeLeaseMonitor, error) {
	if native != nil {
		if err := controlledNativeOwnerControlDirectory(controlledNativeOwnerControl, false); err != nil {
			return nil, err
		}
	}
	path := "/state/controlled-native-provider-owner-leases-" + input.Mode + ".jsonl"
	limits, err := controlledNativeTranscriptLimitsFor(input)
	if err != nil {
		return nil, err
	}
	return controlledNativeMonitorLeaseFileWithLimits(ctx, cancelApp, path, authority, first, native, limits, clock)
}

func controlledNativeMonitorLeaseFile(ctx context.Context, cancelApp context.CancelFunc, path string, authority controlledNativeLeaseAuthority, first controlledNativeLeaseCut, native func() (time.Time, time.Time, error)) (*controlledNativeLeaseMonitor, error) {
	return controlledNativeMonitorLeaseFileWithLimits(ctx, cancelApp, path, authority, first, native, controlledNativeStaticTranscriptLimits(), controlledNativeFixtureClock())
}

func controlledNativeMonitorLeaseFileWithLimits(ctx context.Context, cancelApp context.CancelFunc, path string, authority controlledNativeLeaseAuthority, first controlledNativeLeaseCut, native func() (time.Time, time.Time, error), limits controlledNativeTranscriptLimits, clock func() time.Time) (*controlledNativeLeaseMonitor, error) {
	if !limits.valid() || clock == nil {
		return nil, errors.New("owner transcript limits unavailable")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, errors.New("owner create-only lease transcript unavailable")
	}
	// Continue checking leases through App teardown after its serving context is
	// canceled. The caller always stops and joins this monitor after workers join.
	monitorCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	m := &controlledNativeLeaseMonitor{stop: stop, done: make(chan struct{}), file: file, path: path, last: first, seen: first,
		first: first.ObservedAt, authority: authority, nativeEnd: make(chan chan error), limits: limits, clock: clock}
	appendCut := func(cut controlledNativeLeaseCut) error {
		raw, encodeErr := json.Marshal(cut)
		raw = append(raw, '\n')
		if encodeErr != nil || m.observations >= limits.Records || len(raw) > limits.RowBytes || m.bytesWritten+int64(len(raw)) > limits.Bytes {
			return m.failure(controlledNativeLeaseFailureTranscript, errors.New("owner bounded lease transcript failed"))
		}
		if count, err := file.Write(raw); err != nil || count != len(raw) || file.Sync() != nil {
			return m.failure(controlledNativeLeaseFailureTranscript, errors.New("owner bounded lease transcript failed"))
		}
		m.observations++
		m.bytesWritten += int64(len(raw))
		return nil
	}
	if err := appendCut(first); err != nil {
		stop()
		file.Close()
		return nil, err
	}
	// Authenticate every captured candidate before considering its native time.
	// The auxiliary observation stamp never substitutes for those bounds.
	readCurrent := func(at time.Time) (controlledNativeLeaseCut, error) {
		control, err := controlledNativeLeaseRead(authority.ControlPath, peerauth.MaxManifestBytes)
		if err != nil {
			controlledNativeLeaseReadDiagnostic(os.Stderr, "control", err)
			return controlledNativeLeaseCut{}, m.failure(controlledNativeLeaseFailureRead, err)
		}
		data, err := controlledNativeLeaseRead(authority.DataPath, peerauth.MaxManifestBytes)
		if err != nil {
			controlledNativeLeaseReadDiagnostic(os.Stderr, "data", err)
			return controlledNativeLeaseCut{}, m.failure(controlledNativeLeaseFailureRead, err)
		}
		cut, err := controlledNativeLeaseAuthenticate(authority, at, control, data)
		return cut, m.failure(controlledNativeLeaseFailureVerify, err)
	}
	observe := func(final bool) error {
		now := m.clock().UTC()
		var next controlledNativeLeaseCut
		var err error
		if native != nil {
			// Wall time is only the auxiliary event stamp during native serving.
			// Authenticate first; only the later selection uses native validity.
			next, err = readCurrent(now)
			if err != nil {
				return err
			}
			// Seen is independent from selected: even a future candidate fixes
			// its per-stream anti-rollback/equivocation/continuity floor.
			if err := controlledNativeLeaseAdvance(m.seen, next); err != nil {
				return m.failure(controlledNativeLeaseFailureAdvance, err)
			}
			if err := controlledNativeLeaseAdvance(m.last, next); err != nil {
				return m.failure(controlledNativeLeaseFailureAdvance, err)
			}
			m.seen = next
			// Capture and authenticate the exact candidate before sampling native
			// time, so bounded input acquisition cannot extend its validity.
			low, high, err := native()
			if err != nil {
				return m.failure(controlledNativeLeaseFailureNativeBounds, err)
			}
			next, err = controlledNativeLeaseSelectBounds(authority, now, low, high, m.last, next)
			if err != nil {
				return m.failure(controlledNativeLeaseFailureVerify, err)
			}
		} else {
			next, err = readCurrent(now)
			if err != nil {
				return err
			}
			if err := controlledNativeLeaseAdvance(m.seen, next); err != nil {
				return m.failure(controlledNativeLeaseFailureAdvance, err)
			}
			m.seen = next
			next, err = controlledNativeLeaseVerify(authority, now, next.ControlManifest, next.DataManifest)
			if err != nil {
				return m.failure(controlledNativeLeaseFailureVerify, err)
			}
		}
		if err := controlledNativeLeaseAdvance(m.last, next); err != nil {
			return m.failure(controlledNativeLeaseFailureAdvance, err)
		}
		if final || next.ControlSHA256 != m.last.ControlSHA256 || next.DataSHA256 != m.last.DataSHA256 {
			if err := appendCut(next); err != nil {
				return err
			}
		}
		m.last = next
		return nil
	}
	if native != nil {
		if err := observe(true); err != nil {
			stop()
			file.Close()
			return nil, err
		}
		m.nativeFrom = m.last.ObservedAt
	}
	go func() {
		defer close(m.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case response := <-m.nativeEnd:
				m.err = observe(true)
				if m.err == nil {
					m.nativeUntil = m.last.ObservedAt
					native = nil
				}
				response <- m.err
				if m.err != nil {
					cancelApp()
					return
				}
			case <-monitorCtx.Done():
				m.err = observe(true)
				return
			case <-ticker.C:
				if m.err = observe(false); m.err != nil {
					cancelApp()
					return
				}
			}
		}
	}()
	return m, nil
}

func (m *controlledNativeLeaseMonitor) finishNative() error {
	m.nativeOnce.Do(func() {
		response := make(chan error, 1)
		select {
		case m.nativeEnd <- response:
			m.nativeErr = <-response
		case <-m.done:
			m.nativeErr = m.err
		}
	})
	return m.nativeErr
}

// App still owns every worker and the original security owner. This test-only
// wrapper observes the last live native bounds before ALWAYS delegating the
// original lifecycle; its monitor then continues only auxiliary cleanup cuts.
type controlledNativeObservedLifecycle struct {
	securityLifecycle
	monitor *controlledNativeLeaseMonitor
	stop    func() (string, error)
}

func (o controlledNativeObservedLifecycle) finalWitness() error {
	var sha string
	var err error
	if o.stop == nil {
		err = errors.New("owner causal stop reader unavailable")
	} else {
		sha, err = o.stop()
	}
	if err == nil {
		o.monitor.ownerStopSHA256 = sha
	}
	// Even a missing/wrong record cannot skip monitor or original owner close.
	return errors.Join(o.monitor.failure(controlledNativeLeaseFailureFinalStop, err), o.monitor.finishNative())
}
func (o controlledNativeObservedLifecycle) Shutdown() error {
	return errors.Join(o.finalWitness(), o.securityLifecycle.Shutdown())
}
func (o controlledNativeObservedLifecycle) Close() error {
	return errors.Join(o.finalWitness(), o.securityLifecycle.Close())
}

func (m *controlledNativeLeaseMonitor) close() error {
	if m.closed {
		return m.err
	}
	m.closedAt = m.clock().UTC()
	m.stop()
	<-m.done
	m.err = errors.Join(m.err, m.failure(controlledNativeLeaseFailureTranscript, errors.Join(m.file.Sync(), m.file.Close())))
	m.closed = true
	return m.err
}

func (m *controlledNativeLeaseMonitor) replay(input controlledNativeProviderInput) (digest string, observations, nativeCount int, err error) {
	limits, err := controlledNativeTranscriptLimitsFor(input)
	if err != nil {
		return "", 0, 0, err
	}
	if input.OwnerWindow == nil || input.OwnerWindow.Mode != "unattended-maintenance-renewal" {
		raw, err := controlledNativeOwnerRead(m.path, limits.Bytes)
		if err != nil {
			return "", 0, 0, err
		}
		count, err := controlledNativeLeaseTranscript(raw, m.authority, m.first, m.closedAt)
		if err != nil {
			return "", 0, 0, err
		}
		if input.Mode == "resume" {
			nativeCount, err = controlledNativeNativeInterval(raw, m.nativeFrom, m.nativeUntil)
		}
		return controlledGoogleDigest(raw), count, nativeCount, err
	}
	// A maintenance transcript can exceed App memory. Verify and hash its closed,
	// strict-owned captured FD with bounded scanners; never load the whole file.
	file, err := os.OpenFile(m.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", 0, 0, errors.New("owner transcript unavailable")
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := controlledNativeOwnerFileInfo(file, limits.Bytes)
	if err != nil {
		return "", 0, 0, err
	}
	hash := sha256.New()
	count, err := controlledNativeLeaseTranscriptReader(io.TeeReader(file, hash), m.authority, m.first, m.closedAt, limits)
	if err != nil {
		return "", 0, 0, err
	}
	position, err := file.Seek(0, io.SeekCurrent)
	if err != nil || position != info.Size() {
		return "", 0, 0, errors.New("owner transcript changed")
	}
	if input.Mode == "resume" {
		if _, err = file.Seek(0, io.SeekStart); err != nil {
			return "", 0, 0, err
		}
		nativeHash := sha256.New()
		nativeCount, err = controlledNativeNativeIntervalReader(io.TeeReader(file, nativeHash), m.nativeFrom, m.nativeUntil, limits)
		nativePosition, positionErr := file.Seek(0, io.SeekCurrent)
		if err != nil || positionErr != nil || nativePosition != info.Size() || !bytes.Equal(hash.Sum(nil), nativeHash.Sum(nil)) {
			return "", 0, 0, errors.New("owner transcript changed between bounded passes")
		}
	}
	after, err := controlledNativeOwnerFileInfo(file, limits.Bytes)
	pathInfo, pathErr := os.Lstat(m.path)
	if err != nil || pathErr != nil || !pathInfo.Mode().IsRegular() || !os.SameFile(info, pathInfo) || !os.SameFile(info, after) || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return "", 0, 0, errors.New("owner transcript changed")
	}
	return hex.EncodeToString(hash.Sum(nil)), count, nativeCount, nil
}

func (m *controlledNativeLeaseMonitor) fields(input controlledNativeProviderInput) (map[string]any, error) {
	if err := m.close(); err != nil {
		return nil, err
	}
	digest, count, nativeCount, err := m.replay(input)
	if err != nil || count != m.observations {
		return nil, m.failure(controlledNativeLeaseFailureVerify, errors.New("owner final signed interval transcript refused"))
	}
	through := m.last.ControlExpires
	if m.last.DataExpires.Before(through) {
		through = m.last.DataExpires
	}
	through = through.Add(-peerauth.ClockMargin)
	if !m.clock().Before(through) {
		return nil, m.failure(controlledNativeLeaseFailureVerify, errors.New("owner terminal lease coverage expired"))
	}
	fields := map[string]any{"owner_window": input.OwnerWindow, "owner_capacity_sha256": input.OwnerCapacity.SHA256,
		"owner_lease_transcript_sha256": digest, "owner_lease_observations": m.observations,
		"owner_lease_through": through, "owner_lease_time_scope": "host-auxiliary", "owner_native_lease_observations": 0}
	if input.Mode == "resume" {
		if !controlledGoogleHex(m.ownerStopSHA256, 32) {
			return nil, m.failure(controlledNativeLeaseFailureFinalStop, errors.New("owner causal stop acknowledgement absent"))
		}
		fields["owner_lease_time_scope"] = "native-serving-with-host-cleanup"
		fields["owner_native_lease_from"], fields["owner_native_lease_until"], fields["owner_native_lease_observations"] = m.nativeFrom, m.nativeUntil, nativeCount
		fields["owner_stop_sha256"] = m.ownerStopSHA256
	}
	return fields, nil
}

func TestControlledNativeProviderOwnerWindowContracts(t *testing.T) {
	input, _ := unitControlledNativeProvider()
	decode := func(value controlledNativeProviderInput) error {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		_, err = decodeControlledNativeProviderInput(raw)
		return err
	}
	for _, seconds := range []int{15, 540} {
		input.LifetimeSeconds = seconds
		if err := decode(input); err != nil {
			t.Fatal("static bound changed", err)
		}
	}
	input.LifetimeSeconds = 541
	if decode(input) == nil {
		t.Fatal("implicit extended window accepted")
	}
	input.LifetimeSeconds = controlledNativeOwnerSeconds
	input.OwnerWindow = &controlledNativeOwnerWindow{Mode: "membership-renewal", LeaseSeconds: 600, RefreshSeconds: 60}
	input.OwnerCapacity = &controlledNativeOwnerCapacityRef{Path: "/owner-capacity.json", SHA256: strings.Repeat("d", 64)}
	if err := decode(input); err != nil {
		t.Fatal("explicit fixed owner window refused", err)
	}
	for name, mutate := range map[string]func(*controlledNativeProviderInput){
		"intermediate lifetime": func(v *controlledNativeProviderInput) { v.LifetimeSeconds-- },
		"larger lease":          func(v *controlledNativeProviderInput) { v.OwnerWindow.LeaseSeconds++ },
		"different refresh":     func(v *controlledNativeProviderInput) { v.OwnerWindow.RefreshSeconds++ },
		"unknown mode":          func(v *controlledNativeProviderInput) { v.OwnerWindow.Mode = "fallback" },
		"missing capacity":      func(v *controlledNativeProviderInput) { v.OwnerCapacity = nil },
		"foreign capacity path": func(v *controlledNativeProviderInput) { v.OwnerCapacity.Path = "/operator/capacity.json" },
		"static with capacity":  func(v *controlledNativeProviderInput) { v.OwnerWindow = nil; v.LifetimeSeconds = 540 },
		"extended cleanup":      func(v *controlledNativeProviderInput) { v.CleanupBy = v.CleanupBy.Add(time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			copy := input
			window, capacity := *input.OwnerWindow, *input.OwnerCapacity
			copy.OwnerWindow, copy.OwnerCapacity = &window, &capacity
			mutate(&copy)
			if decode(copy) == nil {
				t.Fatal("invalid owner authority shape accepted")
			}
		})
	}
	t.Run("explicit unattended maintenance", func(t *testing.T) {
		maintenance := input
		window := controlledNativeOwnerWindow{Mode: "unattended-maintenance-renewal", LeaseSeconds: 600, RefreshSeconds: 60}
		maintenance.OwnerWindow = &window
		maintenance.CleanupBy = maintenance.PlannedStop.Add(120 * time.Second)
		for _, seconds := range []int{3600, 604800} {
			maintenance.LifetimeSeconds = seconds
			if err := decode(maintenance); err != nil {
				t.Fatal("finite maintenance bound refused", seconds, err)
			}
			limits, err := controlledNativeTranscriptLimitsFor(maintenance)
			want := 2*((seconds+120+59)/60) + 16
			if err != nil || limits.Records != want || limits.RowBytes != 32<<10 || limits.Bytes != int64(want)*(32<<10) {
				t.Fatal("finite maintenance evidence bound", limits, err)
			}
		}
		for _, seconds := range []int{1800, 3599, 604801, int(^uint(0) >> 1)} {
			maintenance.LifetimeSeconds = seconds
			if decode(maintenance) == nil {
				t.Fatal("unadmitted maintenance horizon", seconds)
			}
		}
		maintenance.LifetimeSeconds = 3600
		for _, cleanup := range []int{20, 119, 121} {
			maintenance.CleanupBy = maintenance.PlannedStop.Add(time.Duration(cleanup) * time.Second)
			if decode(maintenance) == nil {
				t.Fatal("wrong maintenance cleanup admitted", cleanup)
			}
		}
		maintenance.CleanupBy = maintenance.PlannedStop.Add(120 * time.Second)
		legacyExtended := input
		legacyExtended.CleanupBy = legacyExtended.PlannedStop.Add(120 * time.Second)
		if decode(legacyExtended) == nil {
			t.Fatal("legacy owner cleanup widened")
		}
		window.LeaseSeconds++
		if decode(maintenance) == nil {
			t.Fatal("longer membership admitted")
		}
		window.LeaseSeconds--
		window.RefreshSeconds++
		if decode(maintenance) == nil {
			t.Fatal("weaker maintenance cadence admitted")
		}
		legacy, err := controlledNativeTranscriptLimitsFor(input)
		if err != nil || legacy.Records != 128 || legacy.Bytes != 4<<20 || legacy.RowBytes != 64<<10 {
			t.Fatal("legacy evidence limits changed")
		}
		for _, flags := range [][2]bool{{false, false}, {true, false}, {false, true}} {
			description := map[string]any{}
			if err := controlledNativeDescribeWindows(description, flags[0], flags[1]); err != nil {
				t.Fatal(err)
			}
			if flags[1] {
				if len(description) != 3 || description["maintenance_window"] != (controlledNativeOwnerWindow{Mode: "unattended-maintenance-renewal", LeaseSeconds: 600, RefreshSeconds: 60}) || description["maintenance_window_min_lifetime_seconds"] != 3600 || description["maintenance_window_max_lifetime_seconds"] != 604800 {
					t.Fatal("maintenance capability description", description)
				}
			} else if flags[0] && len(description) != 2 || !flags[0] && len(description) != 0 {
				t.Fatal("old descriptor shape changed")
			}
		}
		if controlledNativeDescribeWindows(map[string]any{}, true, true) == nil {
			t.Fatal("mixed capability projection accepted")
		}
	})

}

func TestControlledNativeProviderWholeOwnerCapacity(t *testing.T) {
	authority, _ := unitControlledNativeLeases(t)
	input, _ := unitControlledNativeProvider()
	profile, domain := authority.Profile.Digest(), authority.Domain.Digest()
	controlKey, dataKey := sha256.Sum256(authority.ControlKey), sha256.Sum256(authority.DataKey)
	capacity := controlledNativeRenewalCapacity{Schema: 1, Kind: "controlled-native-provider-renewal-capacity", Revision: input.Revision, Nonce: input.Nonce,
		PlannedStop: input.PlannedStop, CleanupBy: input.CleanupBy, PublisherEnd: input.CleanupBy.Add(5 * time.Second), PublisherCleanupBy: input.CleanupBy.Add(10 * time.Second),
		TLSCapacityEnd: input.CleanupBy.Add(time.Hour), LeaseSeconds: 600, RefreshSeconds: 60, TargetCount: 3,
		ControlProfileSHA256: hex.EncodeToString(profile[:]), DataDomainSHA256: hex.EncodeToString(domain[:]),
		ControlOperatorSHA256: hex.EncodeToString(controlKey[:]), DataOperatorSHA256: hex.EncodeToString(dataKey[:])}
	if err := controlledNativeCapacityBinding(input, capacity, authority); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*controlledNativeRenewalCapacity){
		"short operator horizon": func(v *controlledNativeRenewalCapacity) { v.PublisherEnd = input.PlannedStop },
		"short certificate horizon": func(v *controlledNativeRenewalCapacity) {
			v.TLSCapacityEnd = v.PublisherCleanupBy.Add(peerauth.ClockMargin)
		},
		"foreign profile":  func(v *controlledNativeRenewalCapacity) { v.ControlProfileSHA256 = strings.Repeat("0", 64) },
		"foreign operator": func(v *controlledNativeRenewalCapacity) { v.DataOperatorSHA256 = strings.Repeat("0", 64) },
		"foreign cohort":   func(v *controlledNativeRenewalCapacity) { v.Nonce = strings.Repeat("0", 64) },
		"extended lease":   func(v *controlledNativeRenewalCapacity) { v.LeaseSeconds++ },
	} {
		t.Run(name, func(t *testing.T) {
			bad := capacity
			mutate(&bad)
			if controlledNativeCapacityBinding(input, bad, authority) == nil {
				t.Fatal("invalid capacity binding accepted")
			}
		})
	}
	now := input.PlannedStop.Add(-30 * time.Minute)
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{73}, ed25519.SeedSize))
	certificate := func(end time.Time) string {
		t.Helper()
		template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: end, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	long := certificate(input.CleanupBy.Add(time.Hour))
	dir := t.TempDir()
	rootPath, leafPath := filepath.Join(dir, "root.pem"), filepath.Join(dir, "leaf.pem")
	for _, path := range []string{rootPath, leafPath} {
		if err := os.WriteFile(path, []byte(long), 0600); err != nil {
			t.Fatal(err)
		}
	}
	config := provider.SecurityConfig{TLS: provider.SecurityTLSConfig{CertPEM: long}, ProvisionedPeer: &provider.PeerPlaneConfig{}}
	config.ProvisionedPeer.Identity.CAFile, config.ProvisionedPeer.Identity.CertFile = rootPath, leafPath
	config.AuthorityJSON, _ = json.Marshal(map[string]any{"identity": map[string]string{"roots_pem": long, "certificate_pem": long}})
	if err := controlledNativeWholeCertificates(config, now, input.CleanupBy); err != nil {
		t.Fatal("whole original certificate interval refused", err)
	}
	if low, high, err := controlledNativeCertifiedBounds(config, func() (time.Time, time.Time, error) { return now, now.Add(time.Millisecond), nil }); err != nil || !low.Equal(now) || !high.Equal(now.Add(time.Millisecond)) {
		t.Fatal("native callback certificate interval refused", low, high, err)
	}
	if _, _, err := controlledNativeCertifiedBounds(config, func() (time.Time, time.Time, error) { return now, input.CleanupBy.Add(time.Hour), nil }); err == nil {
		t.Fatal("native callback accepted endpoint outside immutable certificate coverage")
	}
	config.TLS.CertPEM = certificate(input.CleanupBy.Add(peerauth.ClockMargin))
	if controlledNativeWholeCertificates(config, now, input.CleanupBy) == nil {
		t.Fatal("short ordinary TLS certificate accepted for whole owner interval")
	}
	t.Run("maintenance exact capacity mode", func(t *testing.T) {
		maintenance := input
		window := controlledNativeOwnerWindow{Mode: "unattended-maintenance-renewal", LeaseSeconds: 600, RefreshSeconds: 60}
		maintenance.OwnerWindow, maintenance.LifetimeSeconds = &window, 604800
		if controlledNativeCapacityBinding(maintenance, capacity, authority) == nil {
			t.Fatal("old capacity widened to maintenance")
		}
		bound := capacity
		bound.OwnerWindow, bound.LifetimeSeconds = &window, 604800
		if err := controlledNativeCapacityBinding(maintenance, bound, authority); err != nil {
			t.Fatal("explicit maintenance capacity refused", err)
		}
		bound.LifetimeSeconds--
		if controlledNativeCapacityBinding(maintenance, bound, authority) == nil {
			t.Fatal("different maintenance horizon accepted")
		}
		bound.LifetimeSeconds++
		if controlledNativeCapacityBinding(input, bound, authority) == nil {
			t.Fatal("maintenance capacity borrowed by old mode")
		}
	})

}

type controlledNativeUnitLifecycle struct {
	calls int
	close func()
}

func (o *controlledNativeUnitLifecycle) Close() error    { o.calls++; o.close(); return nil }
func (o *controlledNativeUnitLifecycle) Shutdown() error { return o.Close() }

func TestControlledNativeProviderNativeLeaseMonitor(t *testing.T) {
	t.Run("read-failure-diagnostic", func(t *testing.T) {
		private := errors.New("UNIT_PRIVATE_PATH_PAYLOAD")
		var output bytes.Buffer
		controlledNativeLeaseReadDiagnostic(&output, "control", errors.Join(private, &controlledNativeLeaseReadError{Stage: "open", Reason: "io", Errno: syscall.ENOENT}))
		if got, want := output.String(), fmt.Sprintf("controlled_native_lease_read_failure stream=control stage=open reason=io errno=%d\n", syscall.ENOENT); got != want {
			t.Fatal("typed read failure diagnostic lost bounded stage/errno")
		}
		output.Reset()
		controlledNativeLeaseReadDiagnostic(&output, "data", private)
		controlledNativeLeaseReadDiagnostic(&output, "data", &controlledNativeLeaseReadError{Stage: private.Error(), Reason: private.Error()})
		if got, want := output.String(), strings.Repeat("controlled_native_lease_read_failure stream=data stage=unknown reason=unknown errno=0\n", 2); got != want {
			t.Fatal("read failure diagnostic disclosed unclassified error content")
		}
		output.Reset()
		controlledNativeLeaseReadDiagnostic(&output, private.Error(), private)
		if output.Len() != 0 {
			t.Fatal("read failure diagnostic accepted an arbitrary stream label")
		}
	})
	t.Run("capture-before-native-sample", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			anchor := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
			authority, sign := unitControlledNativeLeases(t)
			control, data := sign(1, anchor.Add(-time.Minute), peerauth.MaxMembershipLifetime)
			dir := t.TempDir()
			authority.ControlPath, authority.DataPath = filepath.Join(dir, "control.json"), filepath.Join(dir, "data.json")
			for path, raw := range map[string][]byte{authority.ControlPath: control, authority.DataPath: data} {
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			first, err := controlledNativeLeaseCurrent(authority, anchor)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			monitor, err := controlledNativeMonitorLeaseFileWithLimits(ctx, cancel, filepath.Join(dir, "transcript.jsonl"), authority, first, func() (time.Time, time.Time, error) {
				calls++
				// A native sample can occur only after both exact signed inputs
				// have been captured. This mutation belongs to the NEXT capture.
				if err := os.WriteFile(authority.ControlPath, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
				return anchor, anchor.Add(time.Millisecond), nil
			}, controlledNativeStaticTranscriptLimits(), func() time.Time { return anchor })
			if err != nil {
				t.Fatal("native sampling preceded capture/authentication", err)
			}
			defer monitor.close()
			if calls != 1 || monitor.last.ControlSHA256 != controlledGoogleDigest(control) {
				t.Fatal("native observation did not retain the captured candidate")
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if calls != 1 || ctx.Err() == nil || monitor.err == nil || controlledNativeLeaseFailureStage(monitor.failureStage.Load()) != controlledNativeLeaseFailureVerify {
				t.Fatal("bad next candidate reached native sampling or failed open")
			}
		})
	})
	t.Run("anchored-observation-clock", func(t *testing.T) {
		for _, rollback := range []bool{false, true} {
			t.Run(fmt.Sprintf("elapsed-rollback-%t", rollback), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					wall := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
					anchor := wall
					var elapsed atomic.Int64
					clock := controlledNativeAnchoredUTC(wall, func() time.Duration { return time.Duration(elapsed.Load()) })
					authority, sign := unitControlledNativeLeases(t)
					control, data := sign(1, anchor.Add(-time.Minute), peerauth.MaxMembershipLifetime)
					dir := t.TempDir()
					authority.ControlPath, authority.DataPath = filepath.Join(dir, "control.json"), filepath.Join(dir, "data.json")
					for path, raw := range map[string][]byte{authority.ControlPath: control, authority.DataPath: data} {
						if err := os.WriteFile(path, raw, 0600); err != nil {
							t.Fatal(err)
						}
					}
					first, err := controlledNativeLeaseCurrent(authority, clock())
					if err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					monitor, err := controlledNativeMonitorLeaseFileWithLimits(ctx, cancel, filepath.Join(dir, "transcript.jsonl"), authority, first, func() (time.Time, time.Time, error) {
						return anchor, anchor.Add(time.Millisecond), nil
					}, controlledNativeStaticTranscriptLimits(), clock)
					if err != nil {
						t.Fatal(err)
					}
					defer monitor.close()
					wall = wall.Add(-24 * time.Hour)
					elapsed.Store(int64(2 * time.Second))
					if rollback {
						elapsed.Store(-int64(time.Second))
					}
					time.Sleep(time.Second)
					synctest.Wait()
					if rollback {
						if ctx.Err() == nil || monitor.err == nil || controlledNativeLeaseFailureStage(monitor.failureStage.Load()) != controlledNativeLeaseFailureAdvance {
							t.Fatal("fixture clock seam bypassed observation rollback refusal")
						}
						return
					}
					if ctx.Err() != nil || !monitor.last.ObservedAt.Equal(anchor.Add(2*time.Second)) || !monitor.first.Equal(anchor) || !wall.Before(anchor) {
						t.Fatal("host wall step changed anchored fixture observations", ctx.Err())
					}
					elapsed.Store(int64(3 * time.Second))
					if err := monitor.close(); err != nil || !monitor.closedAt.Equal(anchor.Add(3*time.Second)) {
						t.Fatal("fixture closing stamp sampled another clock", err)
					}
					raw, err := os.ReadFile(monitor.path)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := controlledNativeLeaseTranscript(raw, authority, monitor.first, monitor.closedAt); err != nil {
						t.Fatal("anchored fixture transcript did not cover actual close", err)
					}
				})
			})
		}
	})
	t.Run("pending-native-renewal", func(t *testing.T) {
		for _, scenario := range []string{"adopt", "independent streams", "rollback", "equivocation", "bad signature", "foreign profile", "foreign members", "gap", "gap from selected", "invalid bounds"} {
			t.Run(scenario, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					time.Sleep(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Sub(time.Now().UTC()))
					authority, sign := unitControlledNativeLeases(t)
					dir := t.TempDir()
					authority.ControlPath, authority.DataPath = filepath.Join(dir, "control.json"), filepath.Join(dir, "data.json")
					write := func(path string, raw []byte) {
						t.Helper()
						if err := os.WriteFile(path+".next", raw, 0600); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(path+".next", path); err != nil {
							t.Fatal(err)
						}
					}
					oldControl, oldData := sign(1, time.Now().UTC().Add(-time.Minute), peerauth.MaxMembershipLifetime)
					write(authority.ControlPath, oldControl)
					write(authority.DataPath, oldData)
					first, err := controlledNativeLeaseCurrent(authority, time.Now().UTC())
					if err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					calls := 0
					observationReady := make(chan struct{})
					nextObservation := make(chan struct{})
					releaseObservation := sync.OnceFunc(func() { close(nextObservation) })
					var published time.Time
					var newControl, newData []byte
					monitor, err := controlledNativeMonitorLeaseFile(ctx, cancel, filepath.Join(dir, "transcript.jsonl"), authority, first, func() (time.Time, time.Time, error) {
						calls++
						now := time.Now().UTC()
						if calls == 3 {
							// Capture and seen-floor updates precede native sampling.
							// Publish that boundary, then park all monitor writes while
							// the test inspects the previous selected pending cut.
							close(observationReady)
							<-nextObservation
							// Keep this captured observation pending under the prior
							// borrowed interval. The next capture must still validate
							// both the selected old floor and the newer seen floor.
							now = now.Add(-time.Second)
						}
						if calls > 2 && scenario == "invalid bounds" {
							return now, now.Add(-time.Nanosecond), nil
						}
						return now.Add(-3 * time.Second), now.Add(3 * time.Second), nil
					})
					if err != nil {
						t.Fatal(err)
					}
					defer monitor.close()
					defer releaseObservation() // Release a blocked sample before close, including t.Fatal.
					// Publish before the next capture. Its native lower endpoint
					// legitimately lags the next observation stamp by three seconds.
					published = time.Now().UTC().Add(time.Second)
					newControl, newData = sign(2, published, peerauth.MaxMembershipLifetime)
					if scenario == "independent streams" {
						_, newData = sign(2, published.Add(-time.Second), peerauth.MaxMembershipLifetime)
					}
					write(authority.ControlPath, newControl)
					write(authority.DataPath, newData)
					<-observationReady
					wantData := uint64(1)
					if scenario == "independent streams" {
						wantData = 2
					}
					if ctx.Err() != nil || monitor.last.ControlVersion != 1 || monitor.last.DataVersion != wantData ||
						monitor.seen.ControlVersion != 2 || monitor.seen.DataVersion != 2 {
						t.Fatal("future candidate became selected, lost its seen floor, or canceled App", ctx.Err())
					}
					switch scenario {
					case "rollback":
						write(authority.ControlPath, oldControl)
					case "equivocation":
						changed, _ := sign(2, published.Add(time.Millisecond), peerauth.MaxMembershipLifetime)
						write(authority.ControlPath, changed)
					case "bad signature":
						var envelope struct {
							Payload   json.RawMessage `json:"payload"`
							Signature []byte          `json:"signature"`
						}
						if err := json.Unmarshal(newControl, &envelope); err != nil {
							t.Fatal(err)
						}
						envelope.Signature[0] ^= 1
						raw, _ := json.Marshal(envelope)
						write(authority.ControlPath, raw)
					case "foreign profile":
						profile := authority.Profile
						profile.ProtocolScope[0]++
						raw, err := peerauth.SignControlManifest(peerauth.ControlManifest{Version: 3, Profile: profile, IssuedAt: published, ExpiresAt: published.Add(peerauth.MaxMembershipLifetime)}, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{71}, ed25519.SeedSize)))
						if err != nil {
							t.Fatal(err)
						}
						write(authority.ControlPath, raw)
					case "foreign members":
						members := slices.Clone(authority.Members)
						members[0].SPKI[0]++
						raw, err := peerauth.SignManifest(peerauth.Manifest{Version: 3, CohortRevision: 2, Domain: authority.Domain, IssuedAt: published, ExpiresAt: published.Add(peerauth.MaxMembershipLifetime), Members: members}, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{72}, ed25519.SeedSize)))
						if err != nil {
							t.Fatal(err)
						}
						write(authority.DataPath, raw)
					case "gap":
						gap, _ := sign(3, published.Add(peerauth.MaxMembershipLifetime), peerauth.MaxMembershipLifetime)
						write(authority.ControlPath, gap)
					case "gap from selected":
						gap, _ := sign(3, first.ControlExpires, peerauth.MaxMembershipLifetime)
						write(authority.ControlPath, gap)
					}
					releaseObservation()
					if scenario == "adopt" || scenario == "independent streams" {
						if err := monitor.finishNative(); err != nil {
							t.Fatal(err)
						}
						if err := monitor.close(); err != nil {
							t.Fatal(err)
						}
						if ctx.Err() != nil || monitor.last.ControlVersion != 2 || monitor.last.DataVersion != 2 {
							t.Fatal("eligible candidate not selected", ctx.Err())
						}
						raw, err := os.ReadFile(monitor.path)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := controlledNativeLeaseTranscript(raw, authority, monitor.first, monitor.closedAt); err != nil {
							t.Fatal("selected genuine bytes did not replay under unchanged predicates", err)
						}
						return
					}
					<-monitor.done
					if ctx.Err() == nil || monitor.err == nil {
						t.Fatal("invalid pending candidate did not immediately cancel App")
					}
				})
			})
		}
	})
	t.Run("closed-first-failure-diagnostic", func(t *testing.T) {
		var monitor controlledNativeLeaseMonitor
		private := errors.New("UNIT_PRIVATE_PATH_UID_CREDENTIAL")
		if monitor.failure(controlledNativeLeaseFailureNativeBounds, private) != private ||
			monitor.failure(controlledNativeLeaseFailureFinalStop, private) != private ||
			controlledNativeLeaseFailureStage(monitor.failureStage.Load()).String() != "native_bounds" {
			t.Fatal("first closed monitor stage or original error changed")
		}
		var unknown controlledNativeLeaseMonitor
		unknown.failure(controlledNativeLeaseFailureStage(999), private)
		raw, err := json.Marshal(controlledNativeLeaseFailureStage(unknown.failureStage.Load()).String())
		if err != nil || string(raw) != "\"redacted\"" || bytes.Contains(raw, []byte(private.Error())) {
			t.Fatal("unknown monitor stage exposed private error text")
		}
	})
	for _, scenario := range []string{"normal", "native-failure", "missing-control", "malformed-control", "missing-stop", "wrong-stop"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Sub(time.Now().UTC()))
				authority, sign := unitControlledNativeLeases(t)
				dir := t.TempDir()
				controlDir := filepath.Join(dir, "owner-control")
				if err := os.Mkdir(controlDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := controlledNativeOwnerControlDirectory(controlDir, false); err != nil {
					t.Fatal(err)
				}
				input, _ := unitControlledNativeProvider()
				input.PlannedStop = time.Now().UTC().Add(30 * time.Minute)
				input.CleanupBy = input.PlannedStop.Add(20 * time.Second)
				input.OwnerWindow = &controlledNativeOwnerWindow{Mode: "membership-renewal", LeaseSeconds: 600, RefreshSeconds: 60}
				input.OwnerCapacity = &controlledNativeOwnerCapacityRef{SHA256: strings.Repeat("a", 64)}
				request := controlledNativeOwnerStop{Schema: 1, Kind: "controlled-native-provider-owner-stop", Revision: input.Revision, Nonce: input.Nonce, PlannedStop: input.PlannedStop, CleanupBy: input.CleanupBy}
				writeStop := func(value controlledNativeOwnerStop) {
					t.Helper()
					raw, _ := json.Marshal(value)
					if err := os.WriteFile(filepath.Join(controlDir, "stop.json"), raw, 0600); err != nil {
						t.Fatal(err)
					}
				}
				authority.ControlPath = filepath.Join(dir, "control.json")
				authority.DataPath = filepath.Join(dir, "data.json")
				publish := func(version uint64) {
					t.Helper()
					control, data := sign(version, time.Now().UTC(), peerauth.MaxMembershipLifetime)
					for path, raw := range map[string][]byte{authority.ControlPath: control, authority.DataPath: data} {
						if err := os.WriteFile(path+".next", raw, 0600); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(path+".next", path); err != nil {
							t.Fatal(err)
						}
					}
				}
				publish(1)
				first, err := controlledNativeLeaseCurrent(authority, time.Now().UTC())
				if err != nil {
					t.Fatal(err)
				}
				var closed, unavailable atomic.Bool
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				monitor, err := controlledNativeMonitorLeaseFile(ctx, cancel, filepath.Join(dir, "transcript.jsonl"), authority, first, func() (time.Time, time.Time, error) {
					if closed.Load() {
						t.Error("native clock sampled after original owner closed")
						return time.Time{}, time.Time{}, security.ErrAuthorityUnavailable
					}
					if unavailable.Load() {
						return time.Time{}, time.Time{}, security.ErrAuthorityUnavailable
					}
					now := time.Now().UTC()
					return now, now.Add(time.Millisecond), nil
				})
				if err != nil {
					t.Fatal(err)
				}
				defer monitor.close()
				original := &controlledNativeUnitLifecycle{close: func() { closed.Store(true) }}
				wrapped := controlledNativeObservedLifecycle{securityLifecycle: original, monitor: monitor, stop: func() (string, error) {
					return controlledNativeOwnerStopAcknowledgement(controlDir, input.Revision, input.Nonce, input.PlannedStop, input.CleanupBy)
				}}
				if scenario != "normal" {
					if scenario == "native-failure" {
						writeStop(request)
						unavailable.Store(true)
						time.Sleep(2 * time.Second)
						if ctx.Err() == nil {
							t.Fatal("native witness failure did not cancel App")
						}
					} else if scenario == "missing-control" || scenario == "malformed-control" {
						writeStop(request)
						var mutationErr error
						if scenario == "missing-control" {
							mutationErr = os.Remove(authority.ControlPath)
						} else {
							mutationErr = os.WriteFile(authority.ControlPath, []byte("{}"), 0600)
						}
						if mutationErr != nil {
							t.Fatal("UNIT control input mutation failed")
						}
						time.Sleep(2 * time.Second)
						if ctx.Err() == nil {
							t.Fatal("failed signed input did not cancel App")
						}
					} else if scenario == "wrong-stop" {
						bad := request
						bad.Nonce = strings.Repeat("0", 64)
						writeStop(bad)
					}
					shutdownErr := wrapped.Shutdown()
					if shutdownErr == nil || original.calls != 1 || monitor.err != nil && !errors.Is(shutdownErr, monitor.err) {
						t.Fatal("failed native witness/causal stop skipped original shutdown or lost original error", original.calls)
					}
					if scenario == "missing-control" {
						var readErr *controlledNativeLeaseReadError
						if !errors.As(monitor.err, &readErr) || readErr.Stage != "open" || readErr.Reason != "io" || readErr.Errno != syscall.ENOENT {
							t.Fatal("missing signed input original read failure lost")
						}
					}
					want := controlledNativeLeaseFailureFinalStop
					switch scenario {
					case "native-failure":
						want = controlledNativeLeaseFailureNativeBounds
					case "missing-control":
						want = controlledNativeLeaseFailureRead
					case "malformed-control":
						want = controlledNativeLeaseFailureVerify
					}
					if controlledNativeLeaseFailureStage(monitor.failureStage.Load()) != want {
						t.Fatal("closed monitor failure stage lost")
					}
					return
				}
				for minute := 1; minute <= 30; minute++ {
					time.Sleep(time.Minute)
					publish(uint64(minute + 1))
				}
				writeStop(request)
				if err := wrapped.Shutdown(); err != nil || original.calls != 1 {
					t.Fatal("original owned shutdown", original.calls, err)
				}
				// Cleanup continues without sampling a closed native owner.
				time.Sleep(2 * time.Second)
				fields, err := monitor.fields(input)
				stopRaw, _ := os.ReadFile(filepath.Join(controlDir, "stop.json"))
				if err != nil || fields["owner_stop_sha256"] != controlledGoogleDigest(stopRaw) || fields["owner_lease_time_scope"] != "native-serving-with-host-cleanup" || fields["owner_native_lease_observations"].(int) < 2 {
					t.Fatal("native serving/auxiliary cleanup proof", fields, err)
				}
			})
		})
	}
}

func TestControlledNativeProviderMonitorUsesOwnedNativeBounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Sub(time.Now().UTC()))
		hostStart := time.Now()
		nativeStart := hostStart.UTC().Add(-time.Hour)
		authority, sign := unitControlledNativeLeases(t)
		control, data := sign(1, nativeStart, peerauth.MaxMembershipLifetime)
		dir := t.TempDir()
		authority.ControlPath = filepath.Join(dir, "control.json")
		authority.DataPath = filepath.Join(dir, "data.json")
		for path, raw := range map[string][]byte{authority.ControlPath: control, authority.DataPath: data} {
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		first, err := controlledNativeLeaseVerify(authority, nativeStart, control, data)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := controlledNativeLeaseCurrent(authority, hostStart.UTC()); err == nil {
			t.Fatal("fixture wall point unexpectedly inside native lease")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls atomic.Int64
		monitor, err := controlledNativeMonitorLeaseFile(ctx, cancel, filepath.Join(dir, "transcript.jsonl"), authority, first, func() (time.Time, time.Time, error) {
			calls.Add(1)
			low := nativeStart.Add(time.Since(hostStart))
			return low, low.Add(time.Millisecond), nil
		})
		if err != nil {
			t.Fatal("native-valid monitor rejected auxiliary wall point", err)
		}
		defer monitor.close()
		time.Sleep(2 * time.Second)
		if err := monitor.close(); err != nil || ctx.Err() != nil || calls.Load() < 2 || monitor.last.NativeLow == nil {
			t.Fatal("monitor used auxiliary wall time for native admission", calls.Load(), err, ctx.Err())
		}
	})
}
