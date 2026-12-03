//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFixtureReportDescriptorIsPrivateToSupervisor(t *testing.T) {
	const childRole = "authfixture-report-test-child"
	const supervisorRole = "authfixture-report-test-supervisor"
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestFixtureReportDescriptorIsPrivateToSupervisor$"}
	switch os.Args[0] {
	case childRole:
		var original, inherited unix.Stat_t
		if err := unix.Stat("report", &original); err != nil {
			t.Fatal(err)
		}
		// Inspect the descriptor without taking ownership. The coverage
		// runtime may already have reused this number for an unrelated file.
		if err := unix.Fstat(3, &inherited); err == nil && original.Dev == inherited.Dev && original.Ino == inherited.Ino {
			t.Fatal("supervised child inherited the failure descriptor")
		}
	case supervisorRole:
		report, err := openFixtureFailureReport()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = report.Close() }()
		child := exec.CommandContext(t.Context(), binary, args...)
		child.Args[0] = childRole
		if output, err := child.CombinedOutput(); err != nil {
			t.Fatalf("child descriptor check: %v: %s", err, output)
		}
		writeFixtureFailure(report, os.ErrInvalid)
	default:
		path := filepath.Join(t.TempDir(), "report")
		report, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = report.Close() }()
		supervisor := exec.CommandContext(t.Context(), binary, args...)
		supervisor.ExtraFiles = []*os.File{report}
		supervisor.Args[0] = supervisorRole
		supervisor.Dir = filepath.Dir(path)
		if output, err := supervisor.CombinedOutput(); err != nil {
			t.Fatalf("supervisor descriptor check: %v: %s", err, output)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "authfixture_failure:configuration\n" {
			t.Fatalf("report after child join: %v: %q", err, raw)
		}
	}
}
