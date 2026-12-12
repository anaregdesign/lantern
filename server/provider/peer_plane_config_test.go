package provider

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

func TestPeerPlaneCannotFallbackToPublicOrIgnoreTrust(t *testing.T) {
	off := SecurityConfig{Mode: "off"}
	if cfg, err := loadPeerPlaneConfig(envconfig.NewReader(nil), off); err != nil || cfg.ListenAddress != "" {
		t.Fatal(err)
	}
	for _, setting := range []string{
		"LANTERN_PEERS",
		"LANTERN_PEER_CA_FILE",
		"LANTERN_PEER_CLIENT_CERT_FILE",
		"LANTERN_PEER_CLIENT_KEY_FILE",
		"LANTERN_PEER_DEFAULT_PORT",
		"LANTERN_PEER_DISCOVERY",
		"LANTERN_PEER_DNS_NAME",
		"lantern_peer_discovery",
	} {
		t.Run(setting, func(t *testing.T) {
			for _, value := range []string{"", "static"} {
				for _, strict := range []string{"false", "true"} {
					_, err := NewConfig([]string{setting + "=" + value, "LANTERN_STRICT_CONFIG=" + strict})
					if err == nil || !strings.Contains(err.Error(), setting) || !strings.Contains(err.Error(), "retired peer setting") {
						t.Fatalf("setting %s=%q with strict=%s returned %v", setting, value, strict, err)
					}
				}
			}
		})
	}
	if _, err := loadPeerPlaneConfig(envconfig.NewReader([]string{"LANTERN_PEER_LISTEN_ADDR="}), off); err == nil {
		t.Fatal("explicit incomplete private plane ignored")
	}
	if _, _, err := NewConfiguredPeerIdentity(PeerPlaneConfig{Identity: PeerIdentityConfig{CAFile: "/tmp/ignored"}}); err == nil {
		t.Fatal("direct disabled plane ignored trust")
	}
}

func TestPeerPlaneKeepsDiscoveryPollingInterval(t *testing.T) {
	config, err := NewConfig([]string{"LANTERN_PEER_DISCOVERY_INTERVAL_MS=500", "LANTERN_STRICT_CONFIG=true"})
	if err != nil {
		t.Fatal(err)
	}
	if got := NewPeerConfig(config).DiscoveryInterval; got != 500*time.Millisecond {
		t.Fatalf("peer discovery interval = %s, want 500ms", got)
	}
}

func TestProvisionedPeerRejectsCompetingInputs(t *testing.T) {
	for _, setting := range os.Environ() {
		name, _, _ := strings.Cut(setting, "=")
		if strings.HasPrefix(strings.ToUpper(name), "LANTERN_PEER_") || strings.ToUpper(name) == "LANTERN_PEERS" {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	config := SecurityConfig{Mode: "oidc", ProvisionedPeer: &PeerPlaneConfig{ListenAddress: "127.0.0.1:17380"}}
	for _, name := range []string{"LANTERN_PEER_LISTEN_ADDR", "LANTERN_PEER_MEMBERSHIP_MODE", "LANTERN_PEER_CERT_FILE", "LANTERN_PEER_DISCOVERY", "LANTERN_PEERS", "lantern_peer_key_file"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "")
			if _, err := loadPeerPlaneConfig(testEnvironmentReader(), config); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
				t.Fatal("provisioned trust ignored an explicitly present peer setting", err)
			}
		})
	}
}

func TestProvisionedPeerRequiresOwnedAuthorityAndUninjectedTime(t *testing.T) {
	for _, config := range []SecurityConfig{
		{Mode: "off", ProvisionedPeer: &PeerPlaneConfig{ListenAddress: "127.0.0.1:17380"}},
		{Mode: "oidc", ProvisionedPeer: &PeerPlaneConfig{}},
		{Mode: "oidc", ProvisionedPeer: &PeerPlaneConfig{ListenAddress: "127.0.0.1:17380", Identity: PeerIdentityConfig{Now: time.Now}}},
		{Mode: "oidc", AuthorityJSON: []byte(`{}`), ProvisionedPeer: &PeerPlaneConfig{ListenAddress: "127.0.0.1:17380"}},
	} {
		if _, err := loadPeerPlaneConfig(testEnvironmentReader(), config); err == nil {
			t.Fatal("incomplete or clock-injected provisioned peer accepted")
		}
	}
}

func TestProvisionedPeerBindsJSONAuthorityAndAlwaysResumes(t *testing.T) {
	options := provisioningTestOptions(t)
	var input securityConfigJSON
	if err := json.Unmarshal([]byte(os.Getenv("LANTERN_SECURITY_CONFIG_JSON")), &input); err != nil {
		t.Fatal(err)
	}
	input.TargetPlatform = runtime.GOOS
	raw, _ := json.Marshal(input)
	t.Setenv("LANTERN_SECURITY_CONFIG_JSON", string(raw))
	if err := ProvisionSecurity(t.Context(), options, os.Environ()); err != nil {
		t.Fatal(err)
	}
	config, err := loadSecurityConfigJSON(testEnvironmentReader(), string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(config.StateDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	peer := config.ProvisionedPeer
	original := peer.Identity
	cfg, err := loadPeerPlaneConfig(testEnvironmentReader(), config)
	if err != nil {
		t.Fatal("load JSON-backed peer authority", err)
	}
	if cfg.Identity.StateMode != "resume" || cfg.Identity.AuthMode != "oidc" || cfg.Identity.CurrentProfile != original.CurrentProfile || cfg.Identity.SecurityGeneration != original.SecurityGeneration {
		t.Fatal("generated peer did not select exact authority or attempted fresh state")
	}
	if peer.Identity.StateMode != original.StateMode || peer.Identity.CurrentProfile != original.CurrentProfile || peer.Identity.SecurityGeneration != original.SecurityGeneration {
		t.Fatal("load changed immutable provisioning input")
	}
	for _, mutate := range []func(*PeerIdentityConfig){
		func(i *PeerIdentityConfig) { i.CurrentProfile = "foreign" },
		func(i *PeerIdentityConfig) { i.SecurityGeneration = [16]byte{1} },
		func(i *PeerIdentityConfig) { i.WriterPublicKey = [32]byte{1} },
	} {
		copy := *peer
		mutate(&copy.Identity)
		config.ProvisionedPeer = &copy
		if _, err := loadPeerPlaneConfig(testEnvironmentReader(), config); err == nil || !strings.Contains(err.Error(), "different current cohort") {
			t.Fatal("mismatched generated data cohort accepted", err)
		}
	}
}
