package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOIDCGraphOnlyPreparationRejectsForeignInputsBeforeStarting(t *testing.T) {
	for _, test := range []struct {
		name   string
		amend  func(*graphOnlyPreparationRequest)
		option string
	}{
		{name: "wrong authentication", amend: func(r *graphOnlyPreparationRequest) { r.mode = "off" }},
		{name: "too few members", amend: func(r *graphOnlyPreparationRequest) { r.publicPorts = "19001,19002" }},
		{name: "shared public and private port", amend: func(r *graphOnlyPreparationRequest) { r.peerPorts = "19001,19102,19103" }},
		{name: "missing authority exporter", amend: func(r *graphOnlyPreparationRequest) { r.exporter = "" }},
		{name: "normal serving child", option: "serve"},
		{name: "Receipt profile", option: "receipt"},
		{name: "node configuration overrides", option: "overrides-file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			request := graphOnlyPreparationRequest{
				directory: filepath.Join(base, "material"), binary: filepath.Join(base, "server"),
				exporter: filepath.Join(base, "exporter"), mode: "oidc", timeout: time.Minute,
				publicPorts: "19001,19002,19003", peerPorts: "19101,19102,19103",
			}
			flags := flag.NewFlagSet("fixture", flag.ContinueOnError)
			if test.amend != nil {
				test.amend(&request)
			}
			if test.option != "" {
				flags.Bool(test.option, false, "")
				if err := flags.Set(test.option, "true"); err != nil {
					t.Fatal(err)
				}
			}
			if err := runOIDCGraphOnlyPreparation(request, flags, io.Discard); err == nil {
				t.Fatal("invalid preparation accepted")
			}
			if _, err := os.Stat(request.directory); !os.IsNotExist(err) {
				t.Fatalf("invalid preparation created fixture state: %v", err)
			}
		})
	}
}
