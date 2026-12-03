package commandenv

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestForChildReplacesInheritedLanternSettings(t *testing.T) {
	t.Setenv("LANTERN_COMMANDENV_STALE", "inherited")
	t.Setenv("commandenv_non_lantern", "retained")
	got := ForChild(map[string]string{
		"LANTERN_COMMANDENV_B": "2",
		"LANTERN_COMMANDENV_A": "1=x",
	})
	want := []string{"LANTERN_COMMANDENV_A=1=x", "LANTERN_COMMANDENV_B=2"}
	if !slices.Equal(got[len(got)-len(want):], want) ||
		slices.Contains(got, "LANTERN_COMMANDENV_STALE=inherited") ||
		!slices.Contains(got, "commandenv_non_lantern=retained") {
		t.Fatal("unexpected child settings")
	}
	if os.Getenv("LANTERN_COMMANDENV_STALE") != "inherited" {
		t.Fatal("child environment altered the parent")
	}
}

func TestReplaceLanternReplacesInheritedSettings(t *testing.T) {
	for _, entry := range Capture() {
		key, value, _ := strings.Cut(entry, "=")
		if isLanternSetting(key) {
			t.Setenv(key, value)
		}
	}
	t.Setenv("LANTERN_COMMANDENV_STALE", "inherited")
	t.Setenv("LANTERN_COMMANDENV_FRESH", "old")
	t.Setenv("commandenv_non_lantern", "retained")
	if err := ReplaceLantern([]string{"LANTERN_COMMANDENV_FRESH=1=x"}); err != nil {
		t.Fatal(err)
	}
	if _, found := os.LookupEnv("LANTERN_COMMANDENV_STALE"); found ||
		os.Getenv("LANTERN_COMMANDENV_FRESH") != "1=x" ||
		os.Getenv("commandenv_non_lantern") != "retained" {
		t.Fatal("unexpected adopted settings")
	}
}
