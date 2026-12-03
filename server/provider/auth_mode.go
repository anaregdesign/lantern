package provider

import (
	"errors"
	"strings"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

// readAuthMode rejects ignored trust settings before configuration is
// published. Rejection depends on presence, including empty values and case
// variants; retired settings are never parsed or registered as live defaults.
// OIDC activation additionally requires certified Server composition.
func readAuthMode(reader *envconfig.Reader) (string, error) {
	mode := envconfig.AuthMode.Read(reader)
	if mode != "off" && mode != "oidc" {
		return "", errors.New("LANTERN_AUTH_MODE must be off or oidc; an explicitly empty value is invalid")
	}
	for name := range reader.Names() {
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "LANTERN_AUTH_") && name != envconfig.AuthMode.Key() {
			return "", errors.New("unknown or retired authentication setting; remove it and configure LANTERN_AUTH_MODE=off or oidc")
		}
		if mode == "off" && (strings.HasPrefix(upper, "LANTERN_OIDC_") || strings.HasPrefix(upper, "LANTERN_SECURITY_")) {
			return "", errors.New("OIDC/security configuration requires explicit LANTERN_AUTH_MODE=oidc")
		}
	}
	return mode, nil
}
