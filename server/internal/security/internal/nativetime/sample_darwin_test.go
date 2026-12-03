package nativetime

import (
	"testing"
)

func TestAuthorityTimeDarwinNativeSampler(t *testing.T) {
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
	if a.Boot == [32]byte{} || a.Process == [16]byte{} || a.Boot != b.Boot || a.Process != b.Process || a.Nanos == 0 || b.Nanos < a.Nanos {
		t.Fatalf("native stamps: %+v %+v", a, b)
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
		t.Fatal("new owner did not bind fresh process epoch")
	}
}
