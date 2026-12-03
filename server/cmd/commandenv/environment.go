// Package commandenv handles the process environment at Server command entry points.
package commandenv

import (
	"maps"
	"os"
	"slices"
	"strings"
)

// Capture returns a snapshot of the environment for one command invocation.
func Capture() []string { return os.Environ() }

// ReplaceLantern replaces inherited Lantern configuration with the settings
// accepted by the native listener adoption protocol.
func ReplaceLantern(settings []string) error {
	for _, entry := range Capture() {
		key, _, _ := strings.Cut(entry, "=")
		if isLanternSetting(key) {
			_ = os.Unsetenv(key)
		}
	}
	for _, entry := range settings {
		key, value, _ := strings.Cut(entry, "=")
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}

// ForChild combines the inherited environment with explicitly supplied
// Lantern settings in a deterministic order.
func ForChild(settings map[string]string) []string {
	inherited := Capture()
	environment := make([]string, 0, len(inherited)+len(settings))
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		if !isLanternSetting(key) {
			environment = append(environment, entry)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(settings)) {
		environment = append(environment, key+"="+settings[key])
	}
	return environment
}

func isLanternSetting(key string) bool {
	return strings.HasPrefix(strings.ToUpper(key), "LANTERN_")
}
