package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestDataAuthorInstallSuccessorRequiresWholePriorInput(t *testing.T) {
	var output bytes.Buffer
	if err := installDataAuthorSuccessor(t.Context(), []string{"--help"}, &output, nil); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"-plan", "-prior-certificate", "-prior-roster"} {
		if !strings.Contains(output.String(), flag) {
			t.Fatalf("install-successor help omitted %s", flag)
		}
	}
	args := []string{"--target", "/graph", "--certificate", "/new", "--roster", "/new-roster", "--artifact", "/snapshot",
		"--prior-certificate", "/prior", "--plan", "/plan"}
	if err := installDataAuthorSuccessor(t.Context(), args, &output, nil); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("partial prior inputs were not rejected before opening storage: %v", err)
	}
	args = []string{"--target", "/graph", "--certificate", "/new", "--roster", "/new-roster", "--artifact", "/snapshot", "--plan", "/plan"}
	if err := installDataAuthorSuccessor(t.Context(), args, &output, nil); err == nil || strings.Contains(err.Error(), "together") {
		t.Fatalf("a rotation plan without predecessor artifacts did not reach configuration and storage validation: %v", err)
	}
}

func TestDataAuthorInstallSuccessorRequiresOneArtifactSource(t *testing.T) {
	var output bytes.Buffer
	base := []string{"--target", "/graph", "--certificate", "/certificate", "--roster", "/roster"}
	for _, source := range [][]string{nil, {"--from-peer", "--artifact", "/snapshot"}} {
		args := append(append([]string(nil), base...), source...)
		if err := installDataAuthorSuccessor(t.Context(), args, &output, nil); err == nil || !strings.Contains(err.Error(), "exactly one") {
			t.Fatalf("invalid artifact sources %v were not rejected before opening storage: %v", source, err)
		}
	}
}
