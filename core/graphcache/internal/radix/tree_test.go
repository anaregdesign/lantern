package radix

import (
	"slices"
	"testing"
)

// collectAll returns every key stored in r, in the lexicographic order
// WalkPrefix yields. Used as the equality oracle for the property tests.
func collectAll(r *Tree) []string {
	var out []string
	r.WalkPrefix("", func(k string) bool {
		out = append(out, k)
		return true
	})
	return out
}

func TestRadix_InsertAndContains(t *testing.T) {
	r := New()
	keys := []string{"a", "ab", "abc", "abd", "b", "bar", "baz", ""}
	for _, k := range keys {
		if !r.Insert(k) {
			t.Fatalf("Insert(%q): expected new=true on first Insert", k)
		}
	}
	for _, k := range keys {
		if r.Insert(k) {
			t.Fatalf("Insert(%q): expected new=false on second Insert", k)
		}
	}
	if got, want := r.len(), len(keys); got != want {
		t.Fatalf("len: got %d want %d", got, want)
	}
}

func TestRadix_CountPrefix(t *testing.T) {
	r := New()
	for _, k := range []string{"foo", "foobar", "foobaz", "fool", "bar", ""} {
		r.Insert(k)
	}
	cases := map[string]int{
		"":        6,
		"f":       4,
		"foo":     4,
		"foob":    2,
		"foobar":  1,
		"foobazz": 0,
		"x":       0,
	}
	for prefix, want := range cases {
		if got := r.countPrefix(prefix); got != want {
			t.Errorf("countPrefix(%q): got %d want %d", prefix, got, want)
		}
	}
}

func TestRadix_DeleteAndCompaction(t *testing.T) {
	r := New()
	keys := []string{"alpha", "alphabet", "alpine", "alps", "beta"}
	for _, k := range keys {
		r.Insert(k)
	}
	// Deleting an interior key should not affect the surviving paths.
	if !r.Delete("alpha") {
		t.Fatal("Delete(alpha) returned false on a present key")
	}
	if r.Delete("alpha") {
		t.Fatal("Delete(alpha) returned true on an absent key (second call)")
	}
	want := []string{"alphabet", "alpine", "alps", "beta"}
	if got := collectAll(r); !slices.Equal(got, want) {
		t.Fatalf("after Delete:\n  got  %v\n  want %v", got, want)
	}
	if got := r.len(); got != 4 {
		t.Fatalf("len after Delete: got %d want 4", got)
	}

	// Repeated Insert/Delete cycles should leave the tree shaped the
	// same as a fresh build (lex order preserved, no orphaned nodes).
	for _, k := range []string{"alphabet", "alpine"} {
		r.Delete(k)
	}
	for _, k := range []string{"alphabet", "alpine"} {
		r.Insert(k)
	}
	if got := collectAll(r); !slices.Equal(got, want) {
		t.Fatalf("after churn:\n  got  %v\n  want %v", got, want)
	}
}

// TestRadix_DeleteMany verifies the batch Delete removes every present key,
// skips absent keys, decrements size only for keys actually removed, returns
// that count, and is a no-op for an empty input (#738).
func TestRadix_DeleteMany(t *testing.T) {
	r := New()
	keys := []string{"alpha", "alphabet", "alpine", "alps", "beta"}
	for _, k := range keys {
		r.Insert(k)
	}

	if got := r.DeleteMany(nil); got != 0 {
		t.Fatalf("DeleteMany(nil) = %d, want 0", got)
	}

	// "ghost" is absent and must not be counted; "alpha" appears twice and
	// must be counted once (the second pass is an absent-key no-op).
	n := r.DeleteMany([]string{"alpha", "alpine", "ghost", "alpha"})
	if n != 2 {
		t.Fatalf("DeleteMany removed = %d, want 2", n)
	}
	want := []string{"alphabet", "alps", "beta"}
	if got := collectAll(r); !slices.Equal(got, want) {
		t.Fatalf("after DeleteMany:\n  got  %v\n  want %v", got, want)
	}
	if got := r.len(); got != 3 {
		t.Fatalf("len after DeleteMany: got %d want 3", got)
	}
}

func TestRadix_EmptyKey(t *testing.T) {
	r := New()
	if !r.Insert("") {
		t.Fatal("Insert(\"\") returned false on first call")
	}
	if r.countPrefix("") != 1 {
		t.Fatal("countPrefix(\"\") expected 1")
	}
	got := collectAll(r)
	if !slices.Equal(got, []string{""}) {
		t.Fatalf("collectAll: got %v", got)
	}
	if !r.Delete("") {
		t.Fatal("Delete(\"\") returned false")
	}
	if r.len() != 0 {
		t.Fatalf("len after Delete(\"\"): got %d want 0", r.len())
	}
}

func TestRadix_SplitCorrectness(t *testing.T) {
	// Triggers the edge-split branch: Insert "abcdef", then "abcXYZ"
	// which forces splitting the existing edge at "abc".
	r := New()
	r.Insert("abcdef")
	r.Insert("abcXYZ")
	r.Insert("abc")
	got := collectAll(r)
	want := []string{"abc", "abcXYZ", "abcdef"}
	if !slices.Equal(got, want) {
		t.Fatalf("after split:\n  got  %v\n  want %v", got, want)
	}
}
