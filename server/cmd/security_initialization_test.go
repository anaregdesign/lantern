package main

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestInitializeSecurityRefusesAnonymousMode(t *testing.T) {
	t.Setenv("LANTERN_AUTH_MODE", "off")
	for _, flags := range [][]string{nil, {"--data-author"}} {
		if err := initializeSecurity(context.Background(), flags); err == nil {
			t.Fatalf("OFF mode initialized protected state with %v", flags)
		}
	}
}

func TestInitializeSecurityRejectsExtraArguments(t *testing.T) {
	original := os.Args
	t.Cleanup(func() { os.Args = original })
	os.Args = []string{"lantern", "init-security", "--typo"}
	if err := runMain(); err == nil || !strings.Contains(err.Error(), "accepts only the optional --data-author flag") {
		t.Fatal("initialization accepted extra arguments", err)
	}
}
