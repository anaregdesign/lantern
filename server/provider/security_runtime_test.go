package provider

import (
	"sync"
	"testing"
)

func TestSecurityRuntimeOffHasNoOIDCPrerequisites(t *testing.T) {
	runtime, cleanup, err := NewSecurityRuntime(t.Context(), SecurityConfig{Mode: "off"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if runtime.mode != "off" || runtime.current != nil || runtime.verifier != nil || runtime.workflow != nil {
		t.Fatal("OFF constructed protected runtime")
	}
}

func TestPreparedSecurityRuntimeBindsDataOnce(t *testing.T) {
	r, cleanup, err := PrepareSecurityRuntime(t.Context(), SecurityConfig{Mode: "off"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if r.ControlHandler() != nil || r.current != nil {
		t.Fatal("preparation opened a control handler or its authority")
	}
	if err := BindSecurityData(t.Context(), r, nil); err != nil || r.ControlHandler() == nil {
		t.Fatal("binding did not construct the OFF control handler", err)
	}
	if err := BindSecurityData(t.Context(), r, nil); err == nil {
		t.Fatal("binding accepted an already bound security runtime")
	}
	aborted, closeAborted, err := PrepareSecurityRuntime(t.Context(), SecurityConfig{Mode: "off"})
	if err != nil {
		t.Fatal(err)
	}
	closeAborted()
	if err := BindSecurityData(t.Context(), aborted, nil); err == nil {
		t.Fatal("binding accepted an aborted preparation")
	}
}

func TestSecurityRuntimeOrderlyAndAbortAreTerminal(t *testing.T) {
	r, cleanup, err := NewSecurityRuntime(t.Context(), SecurityConfig{Mode: "off"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var joined sync.WaitGroup
	for range 4 {
		joined.Go(func() {
			if err := r.Shutdown(); err != nil {
				t.Error(err)
			}
		})
	}
	joined.Wait()
	if err := r.Close(); err != nil {
		t.Fatal("Wire cleanup changed completed result", err)
	}
	r = &SecurityRuntime{}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if r.Shutdown() == nil {
		t.Fatal("abort upgraded to orderly success")
	}
}
