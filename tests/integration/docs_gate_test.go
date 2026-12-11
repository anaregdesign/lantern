package integration_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/cli/parser"
	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gopkg.in/yaml.v3"
)

// TestTraversalDocumentationGate keeps the maintained consumer examples and
// UI copy aligned with the family-verb grammar. The wire RPC and SDK method
// intentionally remain named Illuminate; this gate only rejects retired CLI
// grammar and routes, then parses every documented family command through the
// production parser.
func TestTraversalDocumentationGate(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	files := map[string]struct {
		required []string
		retired  []string
	}{
		"README.md": {
			required: []string{"bfs: {", "ppr: {", "community: {"},
		},
		"sdks/node/example/main.ts": {
			required: []string{"bfs: {", "ppr: {", "community: {"},
			retired:  []string{"Algorithm", "algorithm:"},
		},
		"sdks/go/example/main.go": {
			required: []string{"client.WithBFS", "client.WithPPR", "client.WithLocalCommunity"},
		},
		"sdks/go/README.md": {
			required: []string{"type Reduction = pb.Reduction"},
			retired:  []string{"type Algorithm = pb.Algorithm"},
		},
		"admin/app/components/cli/CliPage/CliPage.tsx": {
			required: []string{"bfs alice 2 5 reduction=spt"},
			retired:  []string{"illuminate alice 2 5"},
		},
		"admin/README.md": {
			required: []string{"`cli.tsx`", "CLI workspace"},
			retired:  []string{"`illuminate.tsx`"},
		},
		"admin/Caddyfile": {
			required: []string{"/cli, /ops"},
			retired:  []string{"/illuminate"},
		},
		"mcp/examples/README.md": {
			required: []string{"**CLI** (`/cli`)"},
			retired:  []string{"/illuminate"},
		},
		".github/agents/User.agent.md": {
			required: []string{
				"lantern-cli bfs user:alice 1 5",
				"lantern-cli bfs user:alice 2 10 reduction=mst objective=min",
			},
			retired: []string{"lantern-cli illuminate"},
		},
	}

	for path, checks := range files {
		t.Run(path, func(t *testing.T) {
			contents, readErr := os.ReadFile(filepath.Join(repoRoot, path))
			if readErr != nil {
				t.Fatalf("read %s: %v", path, readErr)
			}
			text := string(contents)
			for _, want := range checks.required {
				if !strings.Contains(text, want) {
					t.Errorf("%s is missing maintained example/copy %q", path, want)
				}
			}
			for _, retired := range checks.retired {
				if strings.Contains(text, retired) {
					t.Errorf("%s still contains retired traversal grammar/copy %q", path, retired)
				}
			}
		})
	}

	for _, example := range []string{
		"bfs user:42 3 8 reduction=spt objective=max",
		"pagerank user:42 10 restart_prob=0.15 epsilon=0.0001",
		"community user:42 30 reduction=mst objective=min",
		"bfs alice 2 5 reduction=spt",
		"lantern-cli bfs user:alice 1 5",
		"lantern-cli bfs user:alice 2 10 reduction=mst objective=min",
	} {
		t.Run(example, func(t *testing.T) {
			parseTraversalDocumentationCommand(t, example)
		})
	}
}

func TestPrivateAuthExampleEnvironmentGate(t *testing.T) {
	for _, mode := range []string{"off", "oidc"} {
		t.Run(mode, func(t *testing.T) {
			for _, setting := range os.Environ() {
				name, _, _ := strings.Cut(setting, "=")
				if strings.HasPrefix(name, "LANTERN_AUTH_") || strings.HasPrefix(name, "LANTERN_SECURITY_") || strings.HasPrefix(name, "LANTERN_OIDC_") || strings.HasPrefix(name, "LANTERN_TLS_") || strings.HasPrefix(name, "LANTERN_PEER_") || name == "LANTERN_PEERS" || strings.HasPrefix(name, "LANTERN_GRAPH_SNAPSHOT_SPOOL_") || strings.HasPrefix(name, "LANTERN_CDC_") {
					t.Setenv(name, "")
					if err := os.Unsetenv(name); err != nil {
						t.Fatal(err)
					}
				}
			}
			file := "server.env.example"
			if mode == "off" {
				file = "server-off.env.example"
			}
			raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "examples", "auth", file))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(raw), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				name, value, ok := strings.Cut(line, "=")
				if !ok {
					t.Fatal("expected a literal environment assignment")
				}
				t.Setenv(name, strings.Trim(value, "'"))
			}
			if mode == "off" {
				c, err := provider.LoadSecurityConfig(os.Environ())
				if err != nil || c.Mode != "off" || !reflect.DeepEqual(c, provider.SecurityConfig{Mode: "off"}) {
					t.Fatal("OFF example must need no authentication provisioning")
				}
				if err := os.Unsetenv("LANTERN_AUTH_MODE"); err != nil {
					t.Fatal(err)
				}
				if c, err := provider.LoadSecurityConfig(os.Environ()); err != nil || c.Mode != "off" {
					t.Fatal("omitted mode must preserve default OFF", err)
				}
				t.Setenv("LANTERN_SECURITY_CONFIG_JSON", "{}")
				if _, err := provider.LoadSecurityConfig(os.Environ()); err == nil {
					t.Fatal("OFF silently ignored supplied OIDC configuration")
				}
				if err := os.Unsetenv("LANTERN_SECURITY_CONFIG_JSON"); err != nil {
					t.Fatal(err)
				}
			} else {
				var input map[string]any
				if err := json.Unmarshal([]byte(os.Getenv("LANTERN_SECURITY_CONFIG_JSON")), &input); err != nil {
					t.Fatal("OIDC example must supply one complete JSON document", err)
				}
				issuers, ok := input["issuers"].([]any)
				if !ok || len(issuers) != 1 {
					t.Fatal("OIDC example must declare its current Google browser issuer")
				}
				issuer, ok := issuers[0].(map[string]any)
				tls, tlsOK := input["tls"].(map[string]any)
				if !ok || issuer["issuer"] != "google" || issuer["client_secret"] != "FAKE_CLIENT_SECRET_DO_NOT_USE" || !tlsOK || tls["certificate_pem"] != "FAKE_PUBLIC_TLS_CERTIFICATE_PEM" || tls["private_key_pem"] != "FAKE_PUBLIC_TLS_PRIVATE_KEY_PEM" || input["tls_termination"] != "server" {
					t.Fatal("OIDC example must identify disposable Google and public TLS placeholders")
				}
				root, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				state := filepath.Join(root, "state")
				if err := os.Mkdir(state, 0700); err != nil {
					t.Fatal(err)
				}
				input["material_root"], input["persistence_root"] = filepath.Join(root, "material"), state
				public, private, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				origin, err := url.Parse(input["public_origin"].(string))
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC()
				certificate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "disposable documentation example"}, DNSNames: []string{origin.Hostname()}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
				der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, public, private)
				if err != nil {
					t.Fatal(err)
				}
				key, err := x509.MarshalPKCS8PrivateKey(private)
				if err != nil {
					t.Fatal(err)
				}
				tls["certificate_pem"], tls["private_key_pem"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
				issuer["client_secret"] = "disposable-documentation-client-secret"
				configured, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("LANTERN_SECURITY_CONFIG_JSON", string(configured))
				if _, err := provider.LoadSecurityConfig(os.Environ()); err == nil {
					t.Fatal("ordinary OIDC loading initialized absent identity material")
				}
				if err := provider.ProvisionSecurity(t.Context(), provider.SecurityProvisionOptions{OperatorDirectory: filepath.Join(root, "operator"), ValidFor: time.Hour}, os.Environ()); err != nil {
					t.Fatal("documented JSON could not provision disposable private material", err)
				}
				c, err := provider.LoadSecurityConfig(os.Environ())
				if err != nil || c.Mode != "oidc" || c.MaterialRoot != input["material_root"] || c.PersistenceRoot != state || len(c.AuthorityJSON) == 0 || c.HistoricalImage == nil || len(c.Issuers) != 1 || c.Issuers[0].URL != "https://accounts.google.com" || c.TLS.CertPEM == "" || len(c.SecretBindings) != 1 {
					t.Fatal("same current JSON did not load its separately provisioned identity", err)
				}
				if _, err := os.Stat(c.StateDirectory); !os.IsNotExist(err) {
					t.Fatal("documentation provisioning opened native serving state", err)
				}
				for _, binding := range c.SecretBindings {
					if binding.Path != "" || binding.Value != issuer["client_secret"] || binding.TokenOrigin != "https://oauth2.googleapis.com" {
						t.Fatal("documented inline secret lost its exact provider binding")
					}
				}
				if err := os.Unsetenv("LANTERN_SECURITY_CONFIG_JSON"); err != nil {
					t.Fatal(err)
				}
				if _, err := provider.LoadSecurityConfig(os.Environ()); err == nil {
					t.Fatal("OIDC used persisted material as a missing-config fallback")
				}
				t.Setenv("LANTERN_SECURITY_CONFIG_JSON", string(configured))
			}
			t.Setenv("LANTERN_SECURITY_PROFILE", "")
			if _, err := provider.LoadSecurityConfig(os.Environ()); err == nil {
				t.Fatal("retired profile must be rejected even when empty")
			}
		})
	}
}

func TestPrivateAuthIssuerExamplesGate(t *testing.T) {
	for name, kinds := range map[string][]pb.NativeClientKind{
		"google-issuer.change.json.example": {pb.NativeClientKind_NATIVE_CLIENT_KIND_GOOGLE_ID_TOKEN},
		"apple-issuer.change.json.example": {
			pb.NativeClientKind_NATIVE_CLIENT_KIND_APPLE_ANDROID_WEB,
			pb.NativeClientKind_NATIVE_CLIENT_KIND_APPLE_NATIVE,
		},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "examples", "auth", name))
			if err != nil {
				t.Fatal(err)
			}
			var wire pb.SecurityChange
			if err := protojson.Unmarshal(raw, &wire); err != nil {
				t.Fatal("example is not SecurityChange ProtoJSON", err)
			}
			issuer := wire.GetPutIssuer()
			if issuer == nil {
				t.Fatal("example must not install Roles or enable registration")
			}
			if issuer.Enabled || issuer.HumanSubjectNamespaceQualified || issuer.EnvOwned || issuer.Deleted || issuer.HasSecretBinding || issuer.ConfigRevision != 0 {
				t.Fatal("example enabled trust or supplied read-only Issuer metadata")
			}
			if len(issuer.NativeClients) != len(kinds) {
				t.Fatal("example lost a required native provider/platform")
			}
			for i, client := range issuer.NativeClients {
				if client == nil || client.Kind != kinds[i] || client.HasSecretBinding {
					t.Fatal("example has an invalid native profile or read-only metadata")
				}
				if i > 0 && issuer.NativeClients[i-1].Id >= client.Id {
					t.Fatal("native profiles must be ordered by ID")
				}
			}
		})
	}
}

// TestAdminOperationsDocumentationGate binds current Ops/release guidance to
// the existing private peer plane and optional fixed Caddy routes. It does not
// qualify future S5 topology or a real provider/deployment.
func TestAdminOperationsDocumentationGate(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	read := func(path string) string {
		t.Helper()
		contents, err := os.ReadFile(filepath.Join(repoRoot, path))
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return strings.Join(strings.Fields(string(contents)), " ")
	}
	files := map[string]struct {
		required []string
		retired  []string
	}{
		"admin/app/components/ops/OpsPage/OpsPage.tsx": {
			required: []string{"dedicated private workload listener and signed membership", "including in OFF mode", "docs/ha-runbook.md"},
			retired:  []string{"LANTERN_PEERS"},
		},
		"CONTRIBUTING.md": {
			required: []string{
				"`sdks/node/v*` release", "optionally proxies", "/auth/*", "/browser/*", "/graph.v1.*/*",
				"OFF direct-Server example", "LANTERN_CORS_ALLOWED_ORIGINS=http://localhost:8080",
				"OIDC same-origin example", "`public_origin`", "human `LANTERN_SECURITY_CONFIG_JSON`",
				"same configuration to `provision-security`, `init-security` and every normal start",
				"retained identity material is not a runtime-config source", "configured browser Issuer's derived redirect URI", "/auth/callback/<SHA-256>",
				"LANTERN_ADMIN_SERVER_UPSTREAM=https://server.internal.example:6380",
				"gateway picker never selects that upstream", "certificate against that upstream hostname",
				"LANTERN_ADMIN_SERVER_CA_FILE", "`trusted_proxy_ips` in that same JSON", "public Host/scheme",
				"explicitly trusted exact gateway IP", "configured eligible authority origin", "#1608/#1609 S5 work",
				"Missing upstream routes fail closed", "/auth/operations", "read Allow on the Operations resource", "Only GET diagnostics",
				"Prometheus never receives cookies or Authorization", "browser local storage and Vite env",
				"docs/oidc-operations.md#browser-and-diagnostics-boundary", "docs/ha-runbook.md",
			},
			retired: []string{"does not reverse-proxy the Lantern listener", "LANTERN_OIDC_REDIRECT_URI", "current fixed-writer baseline"},
		},
		"admin/README.md": {
			required: []string{
				"OFF mode", "LANTERN_CORS_ALLOWED_ORIGINS=http://localhost:8080", "For **OIDC**",
				"select that exact public origin", "public_origin", "LANTERN_AUTH_MODE=oidc",
				"LANTERN_SECURITY_CONFIG_JSON", "provision-security --operator-directory", "one-time `init-security`",
				"every normal start/restart", "`material_root` contains fixed identity keys/trust, not a saved runtime config",
				"Missing configuration never falls back", "derived callback", "intact CLEAN restart custody", "signed membership renewal",
				"adding one grants no users, Roles or assignments", "different desired Issuer intent stay unavailable",
				"/auth/*", "/browser/*", "/graph.v1.*/*", "LANTERN_ADMIN_SERVER_UPSTREAM",
				"gateway picker never selects that upstream", "verified HTTPS upstream", "configuration's exact `trusted_proxy_ips`",
				"public Host/scheme", "configured eligible authority origin", "#1608/#1609 S5 work",
				"/auth/operations", "each GET", "Prometheus never receives cookies or Authorization",
				"#fixed-server-and-diagnostics-proxy", "docs/oidc-operations.md#browser-and-diagnostics-boundary",
				"current explicit authority", "by a qualified human allows missing or older signed `auth_time`",
				"credential/session expiry and current policy admission", "purpose-bound per-operation reauthentication",
				"Machine management mutations are prohibited", "original change ID for status-only recovery",
			},
			retired: []string{"does **not** reverse-proxy the Lantern gateway", "require a reviewed revision and recent authentication", "current fixed-writer baseline",
				"LANTERN_OIDC_REDIRECT_URI", "LANTERN_OIDC_BROWSER_ORIGIN", "LANTERN_OIDC_TRUSTED_PROXY_IPS"},
		},
		"docs/oidc-operations.md": {
			required: []string{"OFF can serve the static Admin separately", "same configured HTTPS public origin",
				"LANTERN_ADMIN_SERVER_UPSTREAM", "LANTERN_ADMIN_SERVER_CA_FILE", "supplied JSON `trusted_proxy_ips`",
				"Issuer-specific callback", "pinned eligible authority origin", "#1609 S5 remains incomplete", "read Allow on the Operations resource",
				"Subsequent bounded normal-TLS acceptance completed", "passed 4/4", "reached 8/8 at their recorded source revisions",
				"Temporary trust, keys and owned fixture processes were cleaned up", "These historical results do not qualify a later final source",
				"Historical, unexecuted DNS-01 proposal", "no DNS changes, ACME issuance or production setup were performed for it",
				"https://replace-admin-host.invalid", "https://replace-idp-host.invalid"},
		},
		"docs/decisions/0012-oidc-prefix-rbac.md": {
			required: []string{"source and response/SDK implementation were merged in", "pull/1661", "issues/1626",
				"Final exact-source, provider, device and HA qualification remain separate",
				"HA Edge Create stays disabled pending distributed absence/arbitration and endpoint/tombstone proof"},
			retired: []string{"The Head transition is in progress"},
		},
		"docs/ha-runbook.md": {
			required: []string{"Single-instance mode (no HA)", "independent signed private peer plane",
				"OFF configures", "OIDC supplies the same human JSON on provision/init/start", "fixed original voter set has 1–31 members", "#1609 S5"},
			retired: []string{"one fixed security writer", "separately configured replica release"},
		},
		"admin/docker-entrypoint.sh": {
			required: []string{"LANTERN_ADMIN_SERVER_UPSTREAM", "LANTERN_ADMIN_SERVER_CA_FILE", "validate_origin",
				"handle /auth/*", "handle /browser/*", "handle /graph.v1.*/*", "header_up Host {hostport}",
				"tls_trust_pool file", "Server upstream unavailable", "forward_auth", "/auth/operations?",
				"not method GET", "header_up -Cookie", "header_up -Authorization"},
			retired: []string{"tls_insecure_skip_verify"},
		},
		"docs/env.md": {
			required: []string{"LANTERN_PEER_LISTEN_ADDR", "LANTERN_PEER_MEMBERSHIP_FILE",
				"LANTERN_PEER_TRUST_CA_FILE", "LANTERN_PEER_OPERATOR_PUBLIC_KEY_FILE", "LANTERN_SECURITY_CONFIG_JSON",
				"material_root", "persistence root", "initial administrator", "every start/restart", "never falls back to a saved configuration"},
			retired: []string{"single provisioned_file reference", "Initialization and normal startup instead require"},
		},
	}
	for path, checks := range files {
		t.Run(path, func(t *testing.T) {
			text := read(path)
			for _, want := range checks.required {
				if !strings.Contains(text, want) {
					t.Errorf("missing current operator contract %q", want)
				}
			}
			for _, retired := range checks.retired {
				if strings.Contains(text, retired) {
					t.Errorf("retired or unsafe operator contract %q", retired)
				}
			}
		})
	}
}

// TestPythonArchiveHTTPJSONFixture runs the archived README's standalone
// example against the real Connect handler. The former gRPC Python SDK stays
// unmaintained; this protects only the documented interim HTTP+JSON path.
func TestPythonArchiveHTTPJSONFixture(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 is required for the archived HTTP+JSON documentation fixture: %v", err)
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	readme, err := os.ReadFile(filepath.Join(repoRoot, "sdks", "python.archived", "README.md"))
	if err != nil {
		t.Fatalf("read archived Python README: %v", err)
	}
	jsonExamples := regexp.MustCompile("(?s)```json\\n(.*?)\\n```").FindAllSubmatch(readme, -1)
	expected := []proto.Message{&pb.PutVertexRequest{}, &pb.IlluminateRequest{}}
	if len(jsonExamples) != len(expected) {
		t.Fatalf("archived Python README has %d JSON examples, want %d", len(jsonExamples), len(expected))
	}
	for i, message := range expected {
		if err := protojson.Unmarshal(jsonExamples[i][1], message); err != nil {
			t.Fatalf("archived Python JSON example %d disagrees with the proto schema: %v", i+1, err)
		}
	}
	if request := expected[1].(*pb.IlluminateRequest); request.GetBfs() == nil || request.GetBfs().GetStep() == 0 || request.GetBfs().GetFanOut() == 0 {
		t.Fatal("archived Python Illuminate example must select a valid typed BFS family")
	}
	fixture := filepath.Join(repoRoot, "sdks", "python.archived", "examples", "connect_json_smoke.py")
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	srv := newConnectTestServer(t, service.NewLanternService(cache), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, fixture, "--endpoint", srv.url)
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("archived Python HTTP+JSON fixture: %v\n%s", err, output)
	}
	if got := strings.TrimSpace(string(output)); got != "CONNECT_JSON_SMOKE_PASS" {
		t.Fatalf("archived Python HTTP+JSON fixture output = %q", got)
	}
}

// TestDartPublishingContractGate keeps the tag-driven pub.dev OIDC release
// path aligned with the documented publishing contract after the one-time
// manual first release.
func TestDartPublishingContractGate(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	workflowPath := filepath.Join(repoRoot, ".github", "workflows", "dart-sdk.yml")
	workflow, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatalf("read Dart SDK workflow: %v", err)
	}
	var definition struct {
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Needs           []string          `yaml:"needs"`
			If              string            `yaml:"if"`
			Permissions     map[string]string `yaml:"permissions"`
			ContinueOnError bool              `yaml:"continue-on-error"`
			Outputs         map[string]string `yaml:"outputs"`
			Steps           []struct {
				ID              string            `yaml:"id"`
				Uses            string            `yaml:"uses"`
				Run             string            `yaml:"run"`
				ContinueOnError bool              `yaml:"continue-on-error"`
				With            map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	// Other jobs use scalar `needs`; decode only the release chain below.
	var document yaml.Node
	if err := yaml.Unmarshal(workflow, &document); err != nil {
		t.Fatalf("parse Dart SDK workflow: %v", err)
	}
	root := document.Content[0]
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value != "jobs" {
			continue
		}
		jobs := root.Content[i+1]
		for j := 1; j < len(jobs.Content); j += 2 {
			job := jobs.Content[j]
			for k := 0; k < len(job.Content); k += 2 {
				if job.Content[k].Value == "needs" && job.Content[k+1].Kind == yaml.ScalarNode {
					value := job.Content[k+1]
					job.Content[k+1] = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{value}}
				}
			}
		}
	}
	if err := document.Decode(&definition); err != nil {
		t.Fatalf("decode Dart SDK workflow: %v", err)
	}
	if !reflect.DeepEqual(definition.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("workflow default permissions must be contents-read only: %v", definition.Permissions)
	}

	expected := map[string]struct {
		needs       []string
		permissions map[string]string
		condition   string
		contracts   []string
	}{
		"release-preflight": {
			needs:       []string{"gate", "configured-source-integration"},
			permissions: map[string]string{"contents": "read"},
			condition:   "${{ !cancelled() && needs.gate.result == 'success' && needs.configured-source-integration.result == 'success' && github.event_name == 'push' && startsWith(github.ref, 'refs/tags/sdks/dart/v') }}",
			contracts: []string{
				`[[ "$TAG" =~ ^sdks/dart/v[0-9]+\.[0-9]+\.[0-9]+$ ]]`,
				`test "$(git rev-parse HEAD)" = "$GITHUB_SHA"`,
				`test "$(git rev-parse "refs/tags/$TAG^{commit}")" = "$GITHUB_SHA"`,
				`test "$(awk '$1 == "version:" { print $2; exit }' sdks/dart/pubspec.yaml)" = "$version"`,
				`grep -Fx "## $version" sdks/dart/CHANGELOG.md`,
				`git archive "$GITHUB_SHA:sdks/dart"`,
				"dart pub get --enforce-lockfile --no-example",
				`dart pub publish -C "$source_dir" --to-archive="$archive"`,
				`tar -xzf "$archive" -C "$package_dir"`,
				`test ! -e "$package_dir/offline"`,
				`test ! -e "$package_dir/example/pubspec.yaml"`,
				`PUB_CACHE="$isolated_pub_cache" dart pub get --no-example`,
				`PUB_CACHE="$isolated_pub_cache" dart analyze`,
				`PUB_CACHE="$isolated_pub_cache" dart test`,
				"python3 sdks/dart/scripts/release.py preflight",
			},
		},
		"publish": {
			needs:       []string{"release-preflight"},
			permissions: map[string]string{"contents": "read", "id-token": "write"},
			condition:   "${{ !cancelled() && needs['release-preflight'].result == 'success' && needs['release-preflight'].outputs.publish_required == 'true' }}",
			contracts: []string{
				`echo "$ARCHIVE_SHA256  $archive" | sha256sum --check --strict`,
				`dart pub publish --force --from-archive="$archive"`,
			},
		},
		"verify-published": {
			needs:       []string{"release-preflight", "publish"},
			permissions: map[string]string{"contents": "read"},
			condition:   "${{ !cancelled() && needs.release-preflight.result == 'success' && (needs.publish.result == 'success' || (needs.publish.result == 'skipped' && needs.release-preflight.outputs.publish_required == 'false')) }}",
			contracts:   []string{"python3 sdks/dart/scripts/release.py verify", `--sha256 "$ARCHIVE_SHA256"`},
		},
		"release": {
			needs:       []string{"release-preflight", "verify-published"},
			permissions: map[string]string{"contents": "write"},
			condition:   "${{ !cancelled() && needs.release-preflight.result == 'success' && needs.verify-published.result == 'success' }}",
			contracts: []string{
				`test "$TAG" = "sdks/dart/v$VERSION"`,
				`gh release create "$TAG" --title "$TAG"`,
				`gh release edit "$TAG" --title "$TAG"`,
			},
		},
		"offline-hosted": {
			needs:       []string{"changes", "gate", "verify-published"},
			permissions: map[string]string{"contents": "read"},
			condition:   "${{ !cancelled() && needs.gate.result == 'success' && needs.changes.outputs.full == 'true' && needs.changes.outputs.offline == 'true' && (needs.verify-published.result == 'success' || (needs.verify-published.result == 'skipped' && (github.event_name != 'push' || !startsWith(github.ref, 'refs/tags/sdks/dart/v')))) }}",
			contracts: []string{
				"python3 sdks/dart/offline/tool/release_contract.py --check-parent",
				`--parent-candidate "$archive"`,
				`--parent-sha256 "$(sha256sum "$archive" | cut -d ' ' -f 1)"`,
				"--require-hosted",
				`git archive "$GITHUB_SHA:sdks/dart/offline"`,
				`PUB_CACHE="$isolated_pub_cache" dart pub get --enforce-lockfile`,
				"dart pub publish --dry-run",
				`cp "$source_dir/pubspec.lock" "$package_dir/pubspec.lock"`,
				`PUB_CACHE="$isolated_pub_cache" dart pub get --enforce-lockfile --no-example`,
				`PUB_CACHE="$isolated_pub_cache" dart analyze lib`,
				`echo 'qualified=true' >> "$GITHUB_OUTPUT"`,
			},
		},
		"offline-release-preflight": {
			needs:       []string{"gate", "offline-hosted", "configured-source-integration"},
			permissions: map[string]string{"contents": "read"},
			condition:   "${{ !cancelled() && needs.gate.result == 'success' && needs.offline-hosted.result == 'success' && needs.configured-source-integration.result == 'success' && needs.offline-hosted.outputs.qualified == 'true' && github.event_name == 'push' && startsWith(github.ref, 'refs/tags/sdks/dart/offline/v') }}",
			contracts: []string{
				`[[ "$TAG" =~ ^sdks/dart/offline/v[0-9]+\.[0-9]+\.[0-9]+$ ]]`,
				`test "$(git rev-parse "refs/tags/$TAG^{commit}")" = "$GITHUB_SHA"`,
				`grep -Fx "## $version" sdks/dart/offline/CHANGELOG.md`,
				"python3 sdks/dart/offline/tool/physical_release_gate.py",
				`--tag-sha "$GITHUB_SHA"`,
				`--run-attempt "$GITHUB_RUN_ATTEMPT"`,
				`git archive "$GITHUB_SHA:sdks/dart/offline"`,
				"dart pub get --enforce-lockfile",
				`dart pub publish -C "$source_dir" --to-archive="$archive"`,
				"python3 sdks/dart/offline/tool/release_contract.py",
				`PUB_CACHE="$isolated_pub_cache" dart pub get --enforce-lockfile --no-example`,
				`cp "$source_dir/pubspec.lock" "$package_dir/pubspec.lock"`,
				"python3 sdks/dart/scripts/release.py preflight",
				"--package lantern_client_offline",
			},
		},
		"publish-offline": {
			needs:       []string{"offline-release-preflight"},
			permissions: map[string]string{"contents": "read", "id-token": "write"},
			condition:   "${{ !cancelled() && needs['offline-release-preflight'].result == 'success' && needs['offline-release-preflight'].outputs.publish_required == 'true' }}",
			contracts: []string{
				`echo "$ARCHIVE_SHA256  $archive" | sha256sum --check --strict`,
				`dart pub publish --force --from-archive="$archive"`,
			},
		},
		"verify-offline-published": {
			needs:       []string{"offline-release-preflight", "publish-offline"},
			permissions: map[string]string{"contents": "read"},
			condition:   "${{ !cancelled() && needs.offline-release-preflight.result == 'success' && (needs.publish-offline.result == 'success' || (needs.publish-offline.result == 'skipped' && needs.offline-release-preflight.outputs.publish_required == 'false')) }}",
			contracts: []string{
				"python3 sdks/dart/scripts/release.py verify",
				"--package lantern_client_offline",
				`--sha256 "$ARCHIVE_SHA256"`,
			},
		},
		"release-offline": {
			needs:       []string{"offline-release-preflight", "verify-offline-published"},
			permissions: map[string]string{"contents": "write"},
			condition:   "${{ !cancelled() && needs.offline-release-preflight.result == 'success' && needs.verify-offline-published.result == 'success' }}",
			contracts: []string{
				`test "$TAG" = "sdks/dart/offline/v$VERSION"`,
				`gh release create "$TAG" --title "$TAG"`,
				`gh release edit "$TAG" --title "$TAG"`,
			},
		},
	}
	for name, want := range expected {
		t.Run(name, func(t *testing.T) {
			job, ok := definition.Jobs[name]
			if !ok {
				t.Fatalf("missing release-chain job %s", name)
			}
			if !reflect.DeepEqual(job.Needs, want.needs) {
				t.Errorf("needs = %v; want %v", job.Needs, want.needs)
			}
			if !reflect.DeepEqual(job.Permissions, want.permissions) {
				t.Errorf("permissions = %v; want %v", job.Permissions, want.permissions)
			}
			if got := strings.Join(strings.Fields(job.If), " "); got != want.condition {
				t.Errorf("release gating condition = %q; want %q", got, want.condition)
			}
			if job.ContinueOnError {
				t.Error("release-chain job may not continue on error")
			}
			var commands strings.Builder
			for _, step := range job.Steps {
				commands.WriteString(step.Run)
				if step.ContinueOnError {
					t.Error("release-chain step may not continue on error")
				}
				if strings.HasPrefix(step.Uses, "actions/checkout@") {
					if name == "publish" || name == "release" || name == "publish-offline" || name == "release-offline" {
						t.Error("privileged jobs may not check out repository code")
					}
					if step.With["ref"] != "${{ github.sha }}" || step.With["persist-credentials"] != "false" {
						t.Error("release checks must use the exact workflow SHA without persisted credentials")
					}
				}
				if strings.HasPrefix(step.Uses, "actions/download-artifact@") && step.With["artifact-ids"] != "" {
					wantArtifact := "${{ needs.release-preflight.outputs.archive_artifact_id }}"
					if strings.Contains(name, "offline") {
						wantArtifact = "${{ needs.offline-release-preflight.outputs.archive_artifact_id }}"
					}
					if step.With["artifact-ids"] != wantArtifact {
						t.Error("release-chain jobs must consume the immutable matching preflight artifact ID")
					}
				}
				if (name == "release" || name == "release-offline") && strings.Contains(step.Uses, "setup-dart") {
					t.Error("Release writer may not set up pub.dev credentials")
				}
			}
			for _, contract := range want.contracts {
				if !strings.Contains(commands.String(), contract) {
					t.Errorf("missing release contract %q", contract)
				}
			}
		})
	}
	if definition.Jobs["offline-hosted"].Outputs["qualified"] != "${{ steps.archive.outputs.qualified }}" {
		t.Error("hosted readiness must not be substituted for completed offline archive qualification")
	}
	for _, need := range definition.Jobs["gate"].Needs {
		if need == "offline-hosted" || need == "verify-published" {
			t.Error("source Gate must precede hosted publication prerequisites")
		}
	}
	for _, step := range definition.Jobs["offline-test"].Steps {
		if strings.Contains(step.Run, "--parent-candidate") || strings.Contains(step.Run, "git archive") {
			t.Error("paired-source offline job must not resolve the hosted offline archive before parent publication")
		}
	}

	for name, job := range definition.Jobs {
		if job.Permissions["id-token"] == "write" && name != "publish" && name != "publish-offline" {
			t.Errorf("unexpected OIDC authority in job %s", name)
		}
		if job.Permissions["contents"] == "write" && name != "release" && name != "release-offline" {
			t.Errorf("unexpected Release authority in job %s", name)
		}
		for _, step := range job.Steps {
			if strings.Contains(step.Run, "gh release ") && name != "release" && name != "release-offline" {
				t.Errorf("job %s mutates/releases outside the verified Release writer", name)
			}
		}
	}
	for key, value := range map[string]string{
		"version":             "${{ steps.candidate.outputs.version }}",
		"archive_sha256":      "${{ steps.candidate.outputs.archive_sha256 }}",
		"archive_artifact_id": "${{ steps.archive.outputs.artifact-id }}",
		"publish_required":    "${{ steps.state.outputs.publish_required }}",
	} {
		if definition.Jobs["release-preflight"].Outputs[key] != value {
			t.Errorf("preflight output %s no longer carries verified candidate/state", key)
		}
		if definition.Jobs["offline-release-preflight"].Outputs[key] != value {
			t.Errorf("offline preflight output %s no longer carries verified candidate/state", key)
		}
	}
	if !strings.Contains(string(workflow), `"sdks/dart/offline/v*.*.*"`) {
		t.Error("offline tags no longer trigger the exact-tag Dart Gate")
	}
	if !strings.Contains(string(workflow), "python3 -B -m unittest discover -s scripts -p release_test.py") {
		t.Error("Dart CI must run the pub.dev failure-path and archive regression tests")
	}
	for _, retired := range []string{
		"Enforce first-release epic blockers",
		"First Dart release is blocked by open Issue",
	} {
		if strings.Contains(string(workflow), retired) {
			t.Errorf("Dart SDK workflow still contains retired first-release contract %q", retired)
		}
	}

	contributing, err := os.ReadFile(filepath.Join(repoRoot, "CONTRIBUTING.md"))
	if err != nil {
		t.Fatalf("read CONTRIBUTING.md: %v", err)
	}
	for _, contract := range []string{
		"The one-time manual first publish completed with `0.1.0`",
		"Later releases are tag-driven only",
		"manual `dart pub publish`",
	} {
		if !strings.Contains(string(contributing), contract) {
			t.Errorf("CONTRIBUTING.md is missing Dart release contract %q", contract)
		}
	}
	if strings.Contains(string(contributing), "git switch --detach sdks/dart/v0.1.0") {
		t.Error("CONTRIBUTING.md still contains the retired manual first-publish procedure")
	}
}

func TestSDKManualDispatchGate(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	for _, test := range []struct {
		file          string
		tags          []string
		releaseGuards map[string]string
	}{
		{
			file: ".github/workflows/dart-sdk.yml",
			tags: []string{"sdks/dart/v*.*.*", "sdks/dart/offline/v*.*.*"},
			releaseGuards: map[string]string{
				"release-preflight":         "${{ !cancelled() && needs.gate.result == 'success' && needs.configured-source-integration.result == 'success' && github.event_name == 'push' && startsWith(github.ref, 'refs/tags/sdks/dart/v') }}",
				"offline-release-preflight": "${{ !cancelled() && needs.gate.result == 'success' && needs.offline-hosted.result == 'success' && needs.configured-source-integration.result == 'success' && needs.offline-hosted.outputs.qualified == 'true' && github.event_name == 'push' && startsWith(github.ref, 'refs/tags/sdks/dart/offline/v') }}",
			},
		},
		{
			file: ".github/workflows/node-sdk.yml",
			tags: []string{"sdks/node/v*"},
			releaseGuards: map[string]string{
				"publish": "github.event_name == 'push' && startsWith(github.ref, 'refs/tags/sdks/node/v')",
			},
		},
	} {
		t.Run(test.file, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join(repoRoot, test.file))
			if err != nil {
				t.Fatalf("read SDK workflow: %v", err)
			}
			var workflow struct {
				On map[string]*struct {
					Branches     []string `yaml:"branches"`
					Paths        []string `yaml:"paths"`
					IgnoredPaths []string `yaml:"paths-ignore"`
					Tags         []string `yaml:"tags"`
				} `yaml:"on"`
				Jobs map[string]struct {
					If    string    `yaml:"if"`
					Needs yaml.Node `yaml:"needs"`
				} `yaml:"jobs"`
			}
			if err := yaml.Unmarshal(content, &workflow); err != nil {
				t.Fatalf("parse SDK workflow: %v", err)
			}
			if _, ok := workflow.On["workflow_dispatch"]; !ok {
				t.Error("SDK workflow cannot be dispatched on the final main SHA")
			}
			push, ok := workflow.On["push"]
			if !ok || push == nil || !reflect.DeepEqual(push.Branches, []string{"main"}) || !reflect.DeepEqual(push.Tags, test.tags) {
				t.Errorf("push ref filters = %+v; want main and %v", push, test.tags)
			}
			pr, ok := workflow.On["pull_request"]
			if !ok || push == nil || len(push.Paths)+len(push.IgnoredPaths) != 0 ||
				pr != nil && len(pr.Paths)+len(pr.IgnoredPaths) != 0 {
				t.Error("every PR and main diff must reach the SDK job selector")
			}
			for name, guard := range test.releaseGuards {
				job, ok := workflow.Jobs[name]
				if !ok || strings.Join(strings.Fields(job.If), " ") != guard {
					t.Errorf("%s release entry guard = %q; want %q", name, job.If, guard)
				}
			}
			if test.file == ".github/workflows/node-sdk.yml" {
				var needs []string
				node := workflow.Jobs["publish"].Needs
				if err := node.Decode(&needs); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(needs, []string{"test", "configured-source-integration"}) || !strings.Contains(string(content), "bun run verify:package") {
					t.Error("npm publish must depend on tested package contents and configured-source-integration")
				}
			}
		})
	}
}

// TestDartWorkflowGate keeps the change-scoped fast path from weakening the
// release and SDK-surface matrix. Package quality and native mobile work are
// independently classified, and the stable aggregate gate enforces both.
func TestDartWorkflowGate(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	workflow, err := os.ReadFile(filepath.Join(repoRoot, ".github", "workflows", "dart-sdk.yml"))
	if err != nil {
		t.Fatalf("read Dart SDK workflow: %v", err)
	}
	text := string(workflow)
	for _, contract := range []string{
		"name: Classify changes",
		"android: ${{ steps.scope.outputs.android }}",
		"ios: ${{ steps.scope.outputs.ios }}",
		"docs_only: ${{ steps.scope.outputs.docs_only }}",
		"name: Test gate scope classifier",
		"python3 -B -m unittest discover -s sdks/dart/scripts -p ci_scope_test.py",
		"run: python3 -B sdks/dart/scripts/ci_scope.py",
		"name: Generate, analyze, and test",
		"dart pub get --enforce-lockfile --no-example",
		"dart analyze lib test",
		"if: needs.changes.outputs.full == 'true'",
		"bufbuild/buf-setup-action@a47c93e0b1648d5651a065437926377d060baa99",
		"version: 1.71.0",
		"name: Minimum Dart 3.11",
		"name: Build API documentation",
		"name: Build and verify isolated parent publish archive",
		`dart pub publish -C "$source_dir" --to-archive="$archive"`,
		`tar -xzf "$archive" -C "$package_dir"`,
		`mapfile -d '' pubspecs`,
		`PUB_CACHE="$isolated_pub_cache" dart pub get --no-example`,
		`PUB_CACHE="$isolated_pub_cache" dart analyze`,
		"dart pub global run pana --json",
		"name: Check Flutter example",
		"flutter test --no-pub integration_test/mobile_smoke_test.dart -d emulator-5554",
		"name: Select unbooted iOS simulator",
		"name: Build production iOS example for release",
		"flutter build ios --debug --no-codesign --no-pub",
		"name: Run attached iOS native smoke",
		`bash tool/ios_smoke_ci.sh run-attached-attempt "$DEVICE_ID" initial`,
		"name: Create independently clean retry simulator",
		"name: Retry attached iOS native smoke on fresh simulator",
		`bash tool/ios_smoke_ci.sh run-attached-attempt "$RETRY_DEVICE_ID" retry`,
		"name: Finalize bounded iOS launch diagnostics",
		"name: Upload bounded iOS launch diagnostics",
		"name: Require classified iOS smoke success",
		"name: Record exact Android revision evidence",
		"name: Record exact iOS revision evidence",
		`--arg commit "$GITHUB_SHA"`,
		`.recordedAt | fromdateiso8601`,
		`.contentFree == true`,
		`.physicalDevice == false`,
		"lantern-android-revision-${{ github.sha }}-${{ github.run_attempt }}",
		"lantern-ios-revision-${{ github.sha }}-${{ github.run_attempt }}",
		"name: Gate",
		"needs: [changes, documentation, evidence-only, test, minimum-dart, offline-test, offline-minimum-dart, offline-sqlite, android, ios]",
		"name: Validate documentation contracts",
		"require_result documentation \"$DOCS_RESULT\" success",
		"require_result documentation \"$DOCS_RESULT\" skipped",
		"name: Validate physical evidence PR",
		"require_result evidence-only \"$EVIDENCE_RESULT\" success",
		"require_result evidence-only \"$EVIDENCE_RESULT\" skipped",
		"require_selected offline-test \"$OFFLINE_TEST_RESULT\" \"$OFFLINE\"",
		"require_selected offline-minimum-dart \"$OFFLINE_MINIMUM_DART_RESULT\" \"$OFFLINE\"",
		"require_selected offline-sqlite \"$OFFLINE_SQLITE_RESULT\" \"$SQLITE\"",
		"require_selected minimum-dart \"$MINIMUM_DART_RESULT\" \"$PARENT\"",
		"require_selected android \"$ANDROID_RESULT\" \"$ANDROID\"",
		"require_selected ios \"$IOS_RESULT\" \"$IOS\"",
		"ANDROID: ${{ needs.changes.outputs.android }}",
		"IOS: ${{ needs.changes.outputs.ios }}",
		"needs: [gate, configured-source-integration]",
	} {
		if !strings.Contains(text, contract) {
			t.Errorf("Dart SDK workflow is missing scoped-gate contract %q", contract)
		}
	}

	pubignore, err := os.ReadFile(filepath.Join(repoRoot, "sdks", "dart", ".pubignore"))
	if err != nil {
		t.Fatalf("read parent Dart .pubignore: %v", err)
	}
	pubignoreText := "\n" + string(pubignore) + "\n"
	for _, excluded := range []string{"example/*", "offline/", "offline_sqlite/", "scripts/ci_scope*.py"} {
		if !strings.Contains(pubignoreText, "\n"+excluded+"\n") {
			t.Errorf("parent Dart publish archive no longer excludes %q", excluded)
		}
	}
	if !strings.Contains(pubignoreText, "\n!example/lantern_client_example.dart\n") {
		t.Error("parent Dart publish archive no longer retains its standalone online example")
	}

	contributing, err := os.ReadFile(filepath.Join(repoRoot, "CONTRIBUTING.md"))
	if err != nil {
		t.Fatalf("read CONTRIBUTING.md: %v", err)
	}
	if !strings.Contains(string(contributing), "lib test tool && python3 tool/paired_source_gate.py") {
		t.Error("documented offline format gate does not include tool sources")
	}
	if strings.Contains(text, "flutter build apk --debug") {
		t.Error("Dart SDK workflow duplicates the APK build already performed by the Android native smoke")
	}
	for _, jobName := range []string{"android", "ios"} {
		start := strings.Index(text, "\n  "+jobName+":\n")
		if start < 0 {
			t.Fatalf("Dart SDK workflow is missing %s job", jobName)
		}
		jobHeader := text[start:]
		if steps := strings.Index(jobHeader, "\n    steps:"); steps >= 0 {
			jobHeader = jobHeader[:steps]
		}
		if !strings.Contains(jobHeader, "if: needs.changes.outputs."+jobName+" == 'true'") {
			t.Errorf("%s job is missing its platform scope", jobName)
		}
	}
	gateStart := strings.Index(text, "\n  gate:\n")
	releaseStart := strings.Index(text, "\n  release-preflight:\n")
	if gateStart < 0 || releaseStart < gateStart {
		t.Fatal("Dart SDK workflow is missing the aggregate gate before release preflight")
	}
	gate := text[gateStart:releaseStart]
	fullBranch := strings.Index(gate, `if [[ "$FULL" == true ]]; then`)
	minimumResult := strings.Index(gate, `require_selected minimum-dart "$MINIMUM_DART_RESULT" "$PARENT"`)
	androidResult := strings.Index(gate, `require_selected android "$ANDROID_RESULT" "$ANDROID"`)
	iosResult := strings.Index(gate, `require_selected ios "$IOS_RESULT" "$IOS"`)
	endFullBranch := strings.Index(gate[max(0, minimumResult):], "\n          fi")
	if fullBranch < 0 || minimumResult <= fullBranch || endFullBranch < 0 ||
		androidResult <= minimumResult+endFullBranch || iosResult <= minimumResult+endFullBranch {
		t.Error("aggregate gate does not enforce package and native-mobile results independently")
	}

	iosStart := strings.Index(text, "\n  ios:\n")
	if iosStart < 0 {
		t.Fatal("Dart SDK workflow is missing the iOS job")
	}
	gateOffset := strings.Index(text[iosStart:], "\n  gate:\n")
	if gateOffset < 0 {
		t.Fatal("Dart SDK workflow is missing the aggregate gate after the iOS job")
	}
	ios := text[iosStart : iosStart+gateOffset]
	last := -1
	for _, step := range []string{
		"name: Select unbooted iOS simulator",
		"name: Set up Go",
		"name: Set up Flutter",
		"name: Prepare iOS simulator data",
		"name: Start Lantern",
		"name: Resolve frozen iOS example dependencies",
		"name: Check iOS-only example changes",
		"name: Build production iOS example for release",
		"name: Run attached iOS native smoke",
		"name: Create independently clean retry simulator",
		"name: Retry attached iOS native smoke on fresh simulator",
		"name: Finalize bounded iOS launch diagnostics",
		"name: Upload bounded iOS launch diagnostics",
		"name: Require classified iOS smoke success",
	} {
		index := strings.Index(ios, step)
		if index < 0 {
			t.Fatalf("iOS job is missing %q", step)
		}
		if index <= last {
			t.Fatalf("iOS step %q is out of order", step)
		}
		last = index
	}
	for _, contract := range []string{
		"timeout-minutes: 60",
		"- name: Select unbooted iOS simulator\n        timeout-minutes: 5",
		"- name: Prepare iOS simulator data\n        timeout-minutes: 10",
		"- name: Check iOS-only example changes\n        if: needs.changes.outputs.android == 'false'",
		"flutter test --no-pub test/ios_smoke_ci_test.dart",
		"- name: Build production iOS example for release\n        if: startsWith(github.ref, 'refs/tags/sdks/dart/v')",
		"flutter build ios --debug --no-codesign --no-pub",
		"IOS_SMOKE_BUILD_TIMEOUT_SECONDS: 540",
		"IOS_SMOKE_LAUNCH_TIMEOUT_SECONDS: 180",
		"IOS_SMOKE_TOTAL_TIMEOUT_SECONDS: 720",
		`contains(fromJSON('["launch_stall","attach_stall"]'),`,
		`test "$retry_device" != "$DEVICE_ID"`,
		"if: always()",
		"lantern-ios-smoke-diagnostics-${{ github.sha }}-${{ github.run_attempt }}",
		"if: always() && steps.ios_diagnostics_finalize.outcome == 'success'",
		`echo "SMOKE_DEVICE_ID=$RETRY_DEVICE_ID"`,
		`--arg id "$SMOKE_DEVICE_ID"`,
		`xcrun simctl delete "$retry_device"`,
		"- name: Record exact iOS revision evidence\n        if: success()",
		"- name: Upload sanitized iOS revision evidence\n        if: success()",
	} {
		if !strings.Contains(ios, contract) {
			t.Errorf("iOS job is missing classified launch contract %q", contract)
		}
	}
	if strings.Contains(ios, `simctl erase "$DEVICE_ID"`) {
		t.Error("iOS launch retry still erases and reuses the wedged simulator")
	}
	for _, contract := range []string{
		"IOS_SMOKE_BUILD_TIMEOUT_SECONDS: 540",
		"IOS_SMOKE_BOOT_TIMEOUT_SECONDS: 180",
		"IOS_SMOKE_LAUNCH_TIMEOUT_SECONDS: 180",
		"IOS_SMOKE_TOTAL_TIMEOUT_SECONDS: 720",
		"timeout-minutes: 14",
	} {
		if got := strings.Count(ios, contract); got != 2 {
			t.Errorf("both iOS attempts must retain %q; got %d occurrences", contract, got)
		}
	}

	helper, err := os.ReadFile(filepath.Join(repoRoot, "sdks", "dart", "example", "tool", "ios_smoke_ci.sh"))
	if err != nil {
		t.Fatalf("read iOS smoke helper: %v", err)
	}
	helperText := string(helper)
	logHelper, err := os.ReadFile(filepath.Join(repoRoot, "sdks", "dart", "example", "tool", "ios_smoke_log.py"))
	if err != nil {
		t.Fatalf("read iOS smoke log helper: %v", err)
	}
	logHelperText := string(logHelper)
	for _, contract := range []string{
		"IOS_SMOKE_LAUNCH_TIMEOUT_SECONDS:-180",
		"IOS_SMOKE_TOTAL_TIMEOUT_SECONDS:-480",
		"record_classification launch_stall",
		"classification=test_failure",
		"capture_diagnostics",
		"finalize_diagnostics",
		"simctl listapps",
		"simctl get_app_container",
		"log show --last 5m",
		`python3 "$log_helper" stream "$log" "$phases"`,
		`[[ -f "$phases/body_started" ]]`,
		`[[ -f "$phases/build_done" ]]`,
		"simctl create",
		`[[ "$retry_device" != "$source_device" ]]`,
	} {
		if !strings.Contains(helperText, contract) {
			t.Errorf("iOS smoke helper is missing contract %q", contract)
		}
	}
	for _, contract := range []string{
		"MOBILE_SMOKE_BODY_STARTED",
		"Xcode build done.",
		"MAX_FILE_BYTES = 262144",
		"MAX_ARTIFACT_BYTES = 2097152",
		"MAX_FILES = 32",
		"<redacted-url>",
	} {
		if !strings.Contains(logHelperText, contract) {
			t.Errorf("iOS smoke log helper is missing contract %q", contract)
		}
	}
	if strings.Contains(helperText, `tee -a "$log"`) {
		t.Error("iOS smoke helper still writes an unbounded live log")
	}
	if got := strings.Count(helperText, `if ! kill -0 "$runner_pid" 2>/dev/null; then`); got != 2 {
		t.Errorf("iOS smoke helper must recheck runner liveness before both timeout kills; got %d checks", got)
	}

	for _, contract := range []string{
		"routes backend/search-only changes through the current-Dart unit and real-wire gates",
		"A CLI-only Go dependency update skips Dart",
		"`Gate` checks each selected job's outcome",
		"production/device iOS build remains mandatory on SDK release tags",
		"Only `launch_stall` or `attach_stall` may retry",
		"full attempt 720 seconds",
		"cold test-app build 540 seconds",
		"native launch 180 seconds",
		"flutter drive --use-existing-app",
		"outer step remains 14 minutes",
		"newly\ncreated simulator",
		"diagnostics are always uploaded",
	} {
		if !strings.Contains(string(contributing), contract) {
			t.Errorf("CONTRIBUTING.md is missing Dart workflow contract %q", contract)
		}
	}
}

// TestSearchDocumentationGate keeps the canonical search guide synchronized
// with the wire schema and every maintained user-facing surface. Tables remain
// readable hand-written prose, while descriptor reflection makes a new option,
// response field, capability, or typed reason fail the ordinary root suite
// until its contract is documented (#1069).
func TestSearchDocumentationGate(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	read := func(path string) string {
		t.Helper()
		contents, readErr := os.ReadFile(filepath.Join(repoRoot, path))
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}
		return string(contents)
	}

	guide := read("docs/search.md")
	file := pb.File_graph_v1_graph_proto
	for _, name := range []string{
		"SearchOptions",
		"SearchVerticesRequest",
		"SearchVerticesResponse",
		"SearchCapabilities",
	} {
		message := file.Messages().ByName(protoreflect.Name(name))
		if message == nil {
			t.Fatalf("proto descriptor is missing %s", name)
		}
		for i := 0; i < message.Fields().Len(); i++ {
			field := message.Fields().Get(i)
			want := "`" + string(field.Name()) + "`"
			if !strings.Contains(guide, want) {
				t.Errorf("docs/search.md is missing %s.%s as %s", name, field.Name(), want)
			}
		}
	}
	for _, name := range []string{
		"MatchMode",
		"SearchProjection",
		"SearchHitProjectionStatus",
		"SearchErrorReason",
		"SearchIndexHealth",
	} {
		enum := file.Enums().ByName(protoreflect.Name(name))
		if enum == nil {
			t.Fatalf("proto descriptor is missing %s", name)
		}
		for i := 0; i < enum.Values().Len(); i++ {
			value := enum.Values().Get(i)
			want := "`" + string(value.Name()) + "`"
			if !strings.Contains(guide, want) {
				t.Errorf("docs/search.md is missing %s.%s as %s", name, value.Name(), want)
			}
		}
	}

	linkChecks := map[string]string{
		"README.md":                         "docs/search.md",
		"server/README.md":                  "docs/search.md",
		"docs/env.md":                       "SearchVertices contract](search.md)",
		"docs/replication.md":               "SearchVertices contract](search.md",
		"docs/ha-runbook.md":                "SearchVertices contract](search.md)",
		"sdks/go/README.md":                 "docs/search.md",
		"sdks/go/doc.go":                    "docs/search.md",
		"sdks/node/README.md":               "docs/search.md",
		"sdks/node/src/index.ts":            "docs/search.md",
		"sdks/dart/README.md":               "docs/search.md",
		"sdks/dart/lib/lantern_client.dart": "docs/search.md",
		"cli/cmd/search.go":                 "docs/search.md",
		"cli/parser/help.go":                "docs/search.md",
		"admin/app/lib/cli/verbs.ts":        "docs/search.md",
		"admin/app/components/browse-vertices/BrowseVerticesPage/BrowseVerticesPage.tsx": "docs/search.md",
		"admin/app/components/ops/SearchStatusCard/SearchStatusCard.tsx":                 "docs/search.md",
	}
	for path, want := range linkChecks {
		if !strings.Contains(read(path), want) {
			t.Errorf("%s is missing canonical search contract link %q", path, want)
		}
	}

	examples := map[string][]string{
		"sdks/go/example/search.go":            {"SearchVertices(", "NewIncrementalSearch("},
		"sdks/node/example/search.ts":          {"searchVertices(", "incrementalSearch("},
		"sdks/dart/example/lib/main.dart":      {"DataDemoPanel(", "incrementalSearch("},
		"sdks/dart/example/lib/data_demo.dart": {"searchVertices(", "searchVerticesStream("},
	}
	for path, required := range examples {
		contents := read(path)
		for _, want := range required {
			if !strings.Contains(contents, want) {
				t.Errorf("%s is missing compiling search example %q", path, want)
			}
		}
	}

	const start = "<!-- search-cli-grammar:start -->"
	const end = "<!-- search-cli-grammar:end -->"
	startAt := strings.Index(guide, start)
	endAt := strings.Index(guide, end)
	if startAt < 0 || endAt < 0 || endAt <= startAt {
		t.Fatal("docs/search.md is missing ordered search CLI grammar markers")
	}
	for _, line := range strings.Split(guide[startAt+len(start):endAt], "\n") {
		command := strings.TrimSpace(line)
		if command == "" || strings.HasPrefix(command, "```") {
			continue
		}
		t.Run(command, func(t *testing.T) {
			parseSearchDocumentationCommand(t, command)
		})
	}
}

// TestReleaseDoesNotDeployGKE keeps artifact publication independent of the
// retired project-managed GKE deployment target.
func TestReleaseDoesNotDeployGKE(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	releaseWorkflow, err := os.ReadFile(filepath.Join(repoRoot, ".github", "workflows", "docker-publish.yml"))
	if err != nil {
		t.Fatalf("read release workflow: %v", err)
	}
	for _, retired := range []string{
		"deploy-gke",
		"GKE_CLUSTER",
		"GCP_DEPLOY_SA",
		"google-github-actions/get-gke-credentials",
	} {
		if strings.Contains(string(releaseWorkflow), retired) {
			t.Errorf("release workflow retains retired GKE deployment reference %q", retired)
		}
	}
	if _, err := os.Stat(filepath.Join(repoRoot, ".github", "workflows", "_deploy-gke.yml")); !os.IsNotExist(err) {
		t.Errorf("retired GKE workflow must be absent; stat error: %v", err)
	}
}

// TestHelmDeploymentDefaults preserves the chart's startup, discovery, and
// optional monitoring contracts independently of any deployment provider.
func TestHelmDeploymentDefaults(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	chartDir := filepath.Join(repoRoot, "deploy", "helm", "lantern")
	values, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	if err != nil {
		t.Fatalf("read Helm values: %v", err)
	}
	if !regexp.MustCompile(`(?m)^enableServiceLinks:\s+false$`).Match(values) {
		t.Error("Helm defaults must disable Kubernetes ServiceLinks")
	}
	metricKeep := regexp.MustCompile(`(?m)^\s*regex:\s*(.+)$`).FindSubmatch(values)
	if len(metricKeep) != 2 {
		t.Fatal("Helm defaults must define one GMP metric allowlist")
	}
	keep, err := regexp.Compile("^(?:" + strings.TrimSpace(string(metricKeep[1])) + ")$")
	if err != nil {
		t.Fatalf("compile GMP metric allowlist: %v", err)
	}
	for _, metric := range []string{
		"grpc_server_handling_seconds_bucket",
		"lantern_anti_entropy_cycles_total",
		"lantern_anti_entropy_gaps_found_total",
		"lantern_replication_lag_seq",
		"lantern_replication_dropped_total",
		"lantern_search_config_match",
		"lantern_search_index_healthy",
		"lantern_snapshot_replayed_total",
		"lantern_backup_failures_total",
		"lantern_vertices",
		"process_resident_memory_bytes",
	} {
		if !keep.MatchString(metric) {
			t.Errorf("GMP metric allowlist drops required signal %q", metric)
		}
	}
	for _, metric := range []string{
		"lantern_illuminate_calls_total",
		"lantern_illuminate_duration_seconds_bucket",
		"lantern_search_duration_seconds_bucket",
		"lantern_scan_duration_seconds_bucket",
		"lantern_batch_size_bucket",
		"go_memstats_mallocs_total",
	} {
		if keep.MatchString(metric) {
			t.Errorf("GMP metric allowlist retains high-volume signal %q", metric)
		}
	}
	headlessService, err := os.ReadFile(filepath.Join(chartDir, "templates", "service.yaml"))
	if err != nil {
		t.Fatalf("read Helm headless Service template: %v", err)
	}
	if !regexp.MustCompile(`(?m)^\s*publishNotReadyAddresses:\s+true$`).Match(headlessService) {
		t.Error("Helm peer-discovery Service must publish bootstrapping pods")
	}
	statefulSet, err := os.ReadFile(filepath.Join(chartDir, "templates", "statefulset.yaml"))
	if err != nil {
		t.Fatalf("read Helm StatefulSet template: %v", err)
	}
	for _, contract := range []string{
		"{{- with .Values.runtime.goMemoryLimit }}",
		"- name: GOMEMLIMIT",
		"value: {{ . | quote }}",
		"startupProbe:",
		"initialDelaySeconds: {{ .Values.probes.startup.initialDelaySeconds }}",
		"periodSeconds: {{ .Values.probes.startup.periodSeconds }}",
		"timeoutSeconds: {{ .Values.probes.startup.timeoutSeconds }}",
		"failureThreshold: {{ .Values.probes.startup.failureThreshold }}",
	} {
		if !strings.Contains(string(statefulSet), contract) {
			t.Errorf("Helm StatefulSet is missing startup guard %q", contract)
		}
	}
	for _, contract := range []string{
		"runtime:",
		"  goMemoryLimit: 384MiB",
		"  startup:",
		"    initialDelaySeconds: 60",
		"    periodSeconds: 5",
		"    failureThreshold: 36",
	} {
		if !strings.Contains(string(values), contract) {
			t.Errorf("Helm defaults are missing startup budget %q", contract)
		}
	}
	for _, name := range []string{"statefulset.yaml", "admin-deployment.yaml", "mcp-deployment.yaml"} {
		template, err := os.ReadFile(filepath.Join(chartDir, "templates", name))
		if err != nil {
			t.Fatalf("read Helm template %s: %v", name, err)
		}
		if !strings.Contains(string(template), "enableServiceLinks: {{ .Values.enableServiceLinks }}") {
			t.Errorf("Helm template %s does not apply the ServiceLink policy", name)
		}
	}
}

func parseTraversalDocumentationCommand(t *testing.T, command string) {
	t.Helper()
	command = strings.TrimPrefix(command, "lantern-cli ")
	source, err := parser.NewSource(command)
	if err != nil {
		t.Fatalf("tokenise %q: %v", command, err)
	}
	verb, err := parser.Verb(source)
	if err != nil {
		t.Fatalf("parse verb in %q: %v", command, err)
	}
	switch verb {
	case "bfs":
		_, err = parser.BfsParam(source)
	case "pagerank":
		_, err = parser.PagerankParam(source)
	case "community":
		_, err = parser.CommunityParam(source)
	default:
		t.Fatalf("unexpected traversal verb %q", verb)
	}
	if err != nil {
		t.Fatalf("parse %q: %v", command, err)
	}
	if err := parser.EOF(source); err != nil {
		t.Fatalf("trailing token in %q: %v", command, err)
	}
}

func parseSearchDocumentationCommand(t *testing.T, command string) {
	t.Helper()
	source, err := parser.NewSource(command)
	if err != nil {
		t.Fatalf("tokenise %q: %v", command, err)
	}
	verb, err := parser.Verb(source)
	if err != nil {
		t.Fatalf("parse verb in %q: %v", command, err)
	}
	if verb != "search" {
		t.Fatalf("unexpected search documentation verb %q", verb)
	}
	if _, err := parser.SearchParam(source); err != nil {
		t.Fatalf("parse %q: %v", command, err)
	}
	if err := parser.EOF(source); err != nil {
		t.Fatalf("trailing token in %q: %v", command, err)
	}
}

func TestHelmNativeSecurityModeMatrix(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("Helm is required for the deployment render gate")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	peer := []string{"nativeTime.configMap=workload-time", "peerPlane.enabled=true", "peerPlane.deployment=01000000000000000000000000000000", "peerPlane.workloadIDPrefix=spiffe://lantern.test/nodes", "peerPlane.membershipConfigMap=membership", "peerPlane.operatorKeySecret=operator-public", "peerPlane.identitySecret=workload-identities", "authorCustody.persistence.storageClass=author-durable"}
	oidc := helmOIDCValues()
	combine := func(groups ...[]string) []string {
		var result []string
		for _, group := range groups {
			result = append(result, group...)
		}
		return result
	}
	tests := []struct {
		name         string
		values       []string
		valid        bool
		want, reject []string
	}{
		{"OFF default", nil, true, []string{"replicas: 1", "127.0.0.1:9090", "exec:"}, []string{"name: LANTERN_AUTH_MODE", "name: LANTERN_PEER_LISTEN_ADDR", "name: metrics", "/etc/ntp.conf"}},
		{"OFF HA", combine(peer, []string{"replicaCount=3"}), true, []string{"replicas: 3", "name: LANTERN_PEER_LISTEN_ADDR", "membership.state", "/run/lantern-peers/$(POD_NAME).crt", "/etc/ntp.conf", "name: workload-time"}, []string{"name: LANTERN_AUTH_MODE", "name: LANTERN_PEERS"}},
		{"OIDC supplied configuration", oidc, true, []string{"name: LANTERN_AUTH_MODE", "value: oidc", "LANTERN_SECURITY_CONFIG_JSON", "/run/lantern-input/config.json", "exec /app/lantern", "name: runtime-state"}, []string{"LANTERN_AUTH_TOKENS", "LANTERN_SECURITY_CONFIG_FILE", "LANTERN_SECURITY_NODE_ROLE", "LANTERN_SECURITY_STORE_PATH", "init-security"}},
		{"OIDC data replicas", combine(oidc, []string{"replicaCount=3"}), true, []string{"replicas: 3", "name: control", "port: 16380", "name: peer", "port: 6381"}, []string{"name: LANTERN_PEER_KEY_FILE", "LANTERN_PEER_CA_FILE", "LANTERN_SECURITY_NODE_ROLE"}},
		{"OFF single private peer", peer, true, []string{"replicas: 1", "name: LANTERN_PEER_LISTEN_ADDR"}, nil},
		{"separate claims under the same StorageClass", combine(peer, []string{"runtimeState.persistence.storageClass=author-durable"}), true, nil, nil},
		{"OFF private peer missing custody", combine(peer, []string{"authorCustody.persistence.storageClass="}), false, []string{"native data peers require authorCustody.persistence.storageClass"}, nil},
		{"single OIDC member missing custody", combine(oidc, []string{"authorCustody.persistence.storageClass="}), false, []string{"native data peers require authorCustody.persistence.storageClass"}, nil},
		{"runtime mount overlaps custody", combine(peer, []string{"runtimeState.dir=/var/lib"}), false, []string{"author custody mount must be separate"}, nil},
		{"Backup mount overlaps custody", combine(peer, []string{"backup.dir=/var/lib/lantern-author/backups"}), false, []string{"author custody mount must be separate"}, nil},
		{"Backup volume aliases custody claim", combine(peer, []string{"backup.persistence.existingClaim=author-custody-matrix-lantern-0"}), false, []string{"cannot reuse an author custody claim"}, nil},
		{"custom shared custody claim", combine(peer, []string{"authorCustody.persistence.existingClaim=shared"}), false, []string{"authorCustody accepts only persistence.storageClass and persistence.size"}, nil},
		{"unsafe custody permission reset", combine(peer, []string{"podSecurityContext.fsGroupChangePolicy=Always"}), false, []string{"require fsGroupChangePolicy=OnRootMismatch"}, nil},
		{"explicit custody environment override", combine(peer, []string{"extraEnv[0].name=LANTERN_DATA_AUTHOR_CUSTODY_FILE", "extraEnv[0].value=/wrong"}), false, []string{"chart owns LANTERN_DATA_AUTHOR_CUSTODY_FILE"}, nil},
		{"Graph environment aliases custody storage", combine(peer, []string{"extraEnv[0].name=LANTERN_DATA_DIR", "extraEnv[0].value=/var/lib/lantern-author/graph"}), false, []string{"chart owns Graph and Backup paths"}, nil},
		{"Backup environment aliases custody storage", combine(oidc, []string{"extraEnv[0].name=LANTERN_BACKUP_DIR", "extraEnv[0].value=/var/lib/lantern-author/backup"}), false, []string{"chart owns Graph and Backup paths"}, nil},
		{"ignored standalone custody storage", []string{"authorCustody.persistence.storageClass=author-durable"}, false, []string{"standalone OFF must not ignore author custody storage"}, nil},
		{"OFF Admin", []string{"admin.enabled=true"}, true, []string{"name: LANTERN_ADMIN_SERVER_UPSTREAM", "h2c://matrix-lantern:6380", "name: caddy-conf-d"}, nil},
		{"OIDC Admin", combine(oidc, []string{"admin.enabled=true", "admin.server.upstream=https://writer.example:6380", "admin.server.caSecret=writer-ca", "admin.prometheus.upstream=http://prometheus:9090"}), true, []string{"/run/lantern-admin-trust/ca.pem", "name: LANTERN_ADMIN_PROMETHEUS_UPSTREAM"}, nil},
		{"unsafe workload UID", combine(oidc, []string{"securityContext.runAsUser=0"}), false, nil, nil},
		{"unsafe auth basename", combine(oidc, []string{"auth.files[0]=../writer.key"}), false, nil, nil},
		{"writer key in common files", combine(oidc, []string{"auth.files[0]=writer.key"}), false, nil, nil},
		{"duplicate identity file", combine(oidc, []string{"auth.files[7]=identity.json"}), false, nil, nil},
		{"extra identity file", combine(oidc, []string{"auth.files[8]=origin.key"}), false, nil, nil},
		{"OIDC external TLS override", combine(oidc, []string{"publicTLS.existingSecret=public-certificates"}), false, nil, nil},
		{"OIDC generic peer override", combine(oidc, peer), false, nil, nil},
		{"OIDC missing supplied config", combine(oidc, []string{"auth.configSecret="}), false, nil, nil},
		{"OIDC missing identity secret", combine(oidc, []string{"auth.existingSecret="}), false, nil, nil},
		{"OIDC missing native time source", combine(oidc, []string{"nativeTime.configMap="}), false, nil, nil},
		{"OIDC zero fixed replicas", combine(oidc, []string{"replicaCount=0"}), false, nil, nil},
		{"OIDC excessive fixed replicas", combine(oidc, []string{"replicaCount=32"}), false, nil, nil},
		{"OIDC public control collision", combine(oidc, []string{"auth.controlPort=6380"}), false, nil, nil},
		{"OIDC data control collision", combine(oidc, []string{"auth.controlPort=6381"}), false, nil, nil},
		{"operator key in Pod", combine(oidc, []string{"auth.writerFiles[0]=operator.key"}), false, nil, nil},
		{"unsigned replicas", []string{"replicaCount=2"}, false, nil, nil},
		{"ignored standalone time source", []string{"nativeTime.configMap=unexpected"}, false, nil, nil},
		{"partial peer material", []string{"peerPlane.enabled=true"}, false, nil, nil},
		{"ignored peer material", []string{"peerPlane.identitySecret=unexpected"}, false, nil, nil},
		{"ignored OIDC material", []string{"auth.configSecret=unexpected"}, false, nil, nil},
		{"partial OIDC", []string{"auth.mode=oidc"}, false, nil, nil},
		{"retired writer selector", combine(oidc, []string{"auth.nodeRole=writer"}), false, nil, nil},
		{"retired empty role selector", combine(oidc, []string{"auth.nodeRole="}), false, nil, nil},
		{"retired profile selector", combine(oidc, []string{"auth.profile=current-v2"}), false, nil, nil},
		{"retired restart mode", combine(oidc, []string{"auth.storeMode=restart"}), false, nil, nil},
		{"legacy discovery", []string{"replication.discovery.mode=dns"}, false, nil, nil},
		{"public protected diagnostics", combine(oidc, []string{"metrics.expose=true"}), false, nil, nil},
		{"unsafe protected Admin", combine(oidc, []string{"admin.enabled=true", "admin.server.upstream=http://writer:6380"}), false, nil, nil},
	}
	for index, file := range helmOIDCMaterialFiles() {
		tests = append(tests, struct {
			name         string
			values       []string
			valid        bool
			want, reject []string
		}{"missing identity file " + file, combine(oidc, []string{fmt.Sprintf("auth.files[%d]=", index)}), false, nil, nil})
	}
	for _, retired := range []string{"nodeRole", "writerFiles", "profile", "storeMode", "nodeFile", "configMap"} {
		tests = append(tests, struct {
			name         string
			values       []string
			valid        bool
			want, reject []string
		}{"retired empty auth." + retired, combine(oidc, []string{"auth." + retired + "="}), false, nil, nil})
	}
	for _, name := range []string{"LANTERN_SECURITY_CONFIG_JSON", "LANTERN_OIDC_BROWSER_ORIGIN", "LANTERN_PEER_LISTEN_ADDR", "LANTERN_CDC_ENABLED", "LANTERN_GRAPH_SNAPSHOT_SPOOL_DIR", "LANTERN_TLS_CERT_FILE"} {
		tests = append(tests, struct {
			name         string
			values       []string
			valid        bool
			want, reject []string
		}{"forbidden OIDC environment " + name, combine(oidc, []string{"extraEnv[0].name=" + name, "extraEnv[0].value=untrusted"}), false, nil, nil})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			args := []string{"template", "matrix", filepath.Join(root, "deploy/helm/lantern")}
			for _, value := range test.values {
				args = append(args, "--set-string", value)
			}
			// Helm --set-string keeps enum words (notably off) as strings;
			// boolean/int fields still use their native chart value types.
			for i, value := range args {
				if value == "--set-string" && i+1 < len(args) && (strings.HasSuffix(args[i+1], "=true") || strings.HasPrefix(args[i+1], "replicaCount=")) {
					args[i] = "--set"
				}
			}
			cmd := exec.CommandContext(t.Context(), helm, args...)
			output, err := cmd.CombinedOutput()
			if (err == nil) != test.valid {
				t.Fatalf("valid=%v: %v\n%s", test.valid, err, output)
			}
			for _, want := range test.want {
				if !strings.Contains(string(output), want) {
					t.Errorf("render missing %q", want)
				}
			}
			if !test.valid {
				return
			}
			for _, reject := range test.reject {
				if strings.Contains(string(output), reject) {
					t.Errorf("render contains retired/exposed setting %q", reject)
				}
			}
			nativePeers := false
			for _, value := range test.values {
				nativePeers = nativePeers || value == "peerPlane.enabled=true" || value == "auth.mode=oidc"
			}
			if strings.Contains(string(output), "value: oidc") {
				assertHelmOIDCWorkloadBoundary(t, output)
			}
			assertHelmAuthorCustodyBoundary(t, output, nativePeers)
		})
	}
}

func helmOIDCMaterialFiles() []string {
	return []string{"identity.json", "COMPLETE", "workload.pem", "workload-key.pem", "roots.pem", "data-operator.pem", "membership/control.json", "membership/data.json"}
}

func helmOIDCValues() []string {
	values := []string{"nativeTime.configMap=workload-time", "auth.mode=oidc", "auth.configSecret=oidc-config", "auth.existingSecret=security-files", "authorCustody.persistence.storageClass=author-durable"}
	for index, file := range helmOIDCMaterialFiles() {
		values = append(values, fmt.Sprintf("auth.files[%d]=%s", index, file))
	}
	return values
}

type helmSecurityMount struct {
	Name      string `yaml:"name"`
	MountPath string `yaml:"mountPath"`
	SubPath   string `yaml:"subPath"`
	ReadOnly  bool   `yaml:"readOnly"`
}

type helmSecurityContainer struct {
	Name         string              `yaml:"name"`
	Command      []string            `yaml:"command"`
	Args         []string            `yaml:"args"`
	VolumeMounts []helmSecurityMount `yaml:"volumeMounts"`
	Env          []struct {
		Name  string `yaml:"name"`
		Value string `yaml:"value"`
	} `yaml:"env"`
}

func assertHelmAuthorCustodyBoundary(t *testing.T, raw []byte, required bool) {
	t.Helper()
	const volume = "author-custody"
	const directory = "/var/lib/lantern-author"
	const variable = "LANTERN_DATA_AUTHOR_CUSTODY_FILE"
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var resource struct {
			Kind string `yaml:"kind"`
			Spec struct {
				VolumeClaimTemplates []struct {
					Metadata struct {
						Name string `yaml:"name"`
					} `yaml:"metadata"`
					Spec struct {
						AccessModes  []string `yaml:"accessModes"`
						StorageClass string   `yaml:"storageClassName"`
						Resources    struct {
							Requests map[string]string `yaml:"requests"`
						} `yaml:"resources"`
					} `yaml:"spec"`
				} `yaml:"volumeClaimTemplates"`
				Template struct {
					Spec struct {
						SecurityContext map[string]any          `yaml:"securityContext"`
						InitContainers  []helmSecurityContainer `yaml:"initContainers"`
						Containers      []helmSecurityContainer `yaml:"containers"`
						Volumes         []struct {
							Name string `yaml:"name"`
						} `yaml:"volumes"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := decoder.Decode(&resource); err != nil {
			t.Fatalf("missing StatefulSet for custody boundary: %v", err)
		}
		if resource.Kind != "StatefulSet" {
			continue
		}
		pod := resource.Spec.Template.Spec
		mounts, envs, claims := 0, 0, 0
		for _, container := range append(pod.InitContainers, pod.Containers...) {
			for _, mount := range container.VolumeMounts {
				if mount.Name != volume && mount.MountPath != directory {
					continue
				}
				mounts++
				if container.Name != "lantern" || mount.Name != volume || mount.MountPath != directory || mount.SubPath != "" || mount.ReadOnly {
					t.Fatalf("custody mount must be an isolated writable directory on the Server: %+v", mount)
				}
			}
			for _, env := range container.Env {
				if env.Name == variable {
					envs++
					if container.Name != "lantern" || env.Value != directory+"/custody.json" {
						t.Fatalf("custody environment reached an unexpected process or path: %+v", env)
					}
				}
			}
			for _, arg := range append(container.Command, container.Args...) {
				if strings.Contains(arg, "data-author") {
					t.Fatal("serving StatefulSet must not initialize author custody")
				}
			}
		}
		for _, podVolume := range pod.Volumes {
			if podVolume.Name == volume {
				t.Fatal("custody must use its own per-ordinal claim")
			}
		}
		for _, claim := range resource.Spec.VolumeClaimTemplates {
			if claim.Metadata.Name != volume {
				continue
			}
			claims++
			if !reflect.DeepEqual(claim.Spec.AccessModes, []string{"ReadWriteOncePod"}) || claim.Spec.StorageClass != "author-durable" ||
				claim.Spec.Resources.Requests["storage"] != "1Gi" {
				t.Fatalf("wrong custody claim contract: %+v", claim.Spec)
			}
		}
		want := 0
		if required {
			want = 1
			if pod.SecurityContext["fsGroupChangePolicy"] != "OnRootMismatch" {
				t.Fatal("pod must preserve prepared custody file permissions on a matching volume root")
			}
		}
		if mounts != want || envs != want || claims != want {
			t.Fatalf("custody mounts/env/claim templates = %d/%d/%d, want %d each", mounts, envs, claims, want)
		}
		return
	}
}

func assertHelmOIDCWorkloadBoundary(t *testing.T, raw []byte) helmSecurityContainer {
	t.Helper()
	var init helmSecurityContainer
	foundSet, foundPublic, foundPrivate := false, false, false
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var resource struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				ClusterIP string `yaml:"clusterIP"`
				Ports     []struct {
					Name string `yaml:"name"`
					Port int    `yaml:"port"`
				} `yaml:"ports"`
				Template struct {
					Spec struct {
						InitContainers []helmSecurityContainer `yaml:"initContainers"`
						Containers     []helmSecurityContainer `yaml:"containers"`
						Volumes        []struct {
							Name   string `yaml:"name"`
							Secret struct {
								SecretName string `yaml:"secretName"`
							} `yaml:"secret"`
						} `yaml:"volumes"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := decoder.Decode(&resource); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatal(err)
		}
		if resource.Kind == "Service" {
			if resource.Spec.ClusterIP == "None" {
				ports := map[string]int{}
				for _, port := range resource.Spec.Ports {
					ports[port.Name] = port.Port
				}
				if !reflect.DeepEqual(ports, map[string]int{"peer": 6381, "control": 16380}) {
					t.Fatal("headless discovery lost distinct private control/data ports")
				}
				foundPrivate = true
			} else if resource.Metadata.Name == "matrix-lantern" {
				if len(resource.Spec.Ports) != 1 || resource.Spec.Ports[0].Name != "grpc" || resource.Spec.Ports[0].Port != 6380 {
					t.Fatal("client Service exposed private or protected ports")
				}
				foundPublic = true
			}
		}
		if resource.Kind != "StatefulSet" {
			continue
		}
		foundSet = true
		if len(resource.Spec.Template.Spec.InitContainers) != 1 || len(resource.Spec.Template.Spec.InitContainers[0].Args) != 1 {
			t.Fatal("missing sole owned workload material copy")
		}
		init = resource.Spec.Template.Spec.InitContainers[0]
		secretInputs := map[string]string{}
		for _, volume := range resource.Spec.Template.Spec.Volumes {
			if volume.Secret.SecretName != "" {
				secretInputs[volume.Name] = volume.Secret.SecretName
			}
		}
		if secretInputs["security-input"] != "oidc-config" || secretInputs["security-files"] != "security-files" {
			t.Fatal("current configuration and original identity are not separate Secret inputs")
		}
		inputSource, securitySource, writableDestination := false, false, false
		for _, mount := range init.VolumeMounts {
			inputSource = inputSource || mount.Name == "security-input" && mount.MountPath == "/run/lantern-source/input" && mount.ReadOnly
			securitySource = securitySource || mount.Name == "security-files" && mount.MountPath == "/run/lantern-source/security" && mount.ReadOnly
			writableDestination = writableDestination || mount.Name == "workload-files" && mount.MountPath == "/run/lantern-private" && !mount.ReadOnly
		}
		if !inputSource || !securitySource || !writableDestination {
			t.Fatal("trusted copy cannot read separate immutable inputs into its own private destination")
		}
		for _, file := range helmOIDCMaterialFiles() {
			if !strings.Contains(init.Args[0], `copy_file "/run/lantern-source/security/$POD_NAME.`+strings.ReplaceAll(file, "/", ".")+`" "/run/lantern-private/security/nodes/$POD_NAME/`+file+`"`) {
				t.Fatal("copy omitted exact per-Pod identity path", file)
			}
		}
		if !strings.Contains(init.Args[0], `copy_file "/run/lantern-source/input/$POD_NAME.json" /run/lantern-private/input/config.json 122880`) {
			t.Fatal("required bounded per-Pod JSON was not copied")
		}
		foundServer := false
		for _, container := range resource.Spec.Template.Spec.Containers {
			if container.Name != "lantern" {
				continue
			}
			foundServer = true
			if !reflect.DeepEqual(container.Command, []string{"/bin/sh", "-ec"}) || len(container.Args) != 1 || !strings.Contains(container.Args[0], `LANTERN_SECURITY_CONFIG_JSON="$(cat "$input")"`) || !strings.Contains(container.Args[0], "exec /app/lantern") || strings.Contains(container.Args[0], "init-security") {
				t.Fatal("ordinary process start did not require and consume supplied JSON")
			}
			for _, required := range []string{"set -eu", "input=/run/lantern-input/config.json", `[ -f "$input" ] && [ -s "$input" ] && [ ! -L "$input" ]`, `[ "$(wc -c < "$input")" -le 122880 ]`, "export LANTERN_SECURITY_CONFIG_JSON"} {
				if !strings.Contains(container.Args[0], required) {
					t.Fatal("ordinary restart lost mandatory bounded regular input validation", required)
				}
			}
			security, input, timeSource := false, false, false
			for _, mount := range container.VolumeMounts {
				if strings.HasPrefix(mount.MountPath, "/run/lantern-source") || mount.MountPath == "/run/lantern-private" || mount.Name == "security-files" || mount.Name == "security-input" || mount.Name == "peer-identity" || mount.Name == "peer-operator" || mount.Name == "public-tls" {
					t.Fatal("raw Secret material reached the Server", mount.Name)
				}
				if mount.Name == "workload-files" && !mount.ReadOnly {
					t.Fatal("Server can rewrite supplied input or identity material")
				}
				security = security || mount.Name == "workload-files" && mount.MountPath == "/run/lantern-security" && mount.SubPath == "security" && mount.ReadOnly
				input = input || mount.Name == "workload-files" && mount.MountPath == "/run/lantern-input" && mount.SubPath == "input" && mount.ReadOnly
				timeSource = timeSource || mount.Name == "workload-time" && mount.MountPath == "/etc/ntp.conf" && mount.ReadOnly
			}
			if !security || !input || !timeSource {
				t.Fatal("Server lost read-only identity, current input or declared native time")
			}
		}
		if !foundServer {
			t.Fatal("StatefulSet omitted the Server process")
		}
	}
	if !foundSet || !foundPublic || !foundPrivate {
		t.Fatal("render omitted workload or public/private Services")
	}
	return init
}

// Render real Compose input with fresh native material. This checks the
// operator-facing merge semantics, not merely YAML strings or defaults.
func TestComposeNativeSecurityModeMatrix(t *testing.T) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("Docker Compose is required for the deployment config gate")
	}
	if exec.CommandContext(t.Context(), docker, "compose", "version", "--short").Run() != nil {
		t.Skip("Docker Compose unavailable")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "oidc"} {
		t.Run(mode, func(t *testing.T) {
			graphDirectory := filepath.Join(t.TempDir(), "native")
			generated := exec.CommandContext(t.Context(), "go", "-C", filepath.Join(root, "server"), "run", "./cmd/authfixture", "-compose", "-directory", graphDirectory, "-public-ports", "6380,6381,6382", "-mode", mode)
			if output, err := generated.CombinedOutput(); err != nil {
				t.Fatalf("native config generation: %v: %s", err, output)
			}
			type composeProfile struct {
				name           string
				bench, receipt bool
			}
			profiles := []composeProfile{{name: "native benchmark graph", bench: true}}
			if mode == "oidc" {
				profiles = append(profiles, composeProfile{name: "native benchmark receipt", bench: true, receipt: true})
			}
			for _, profile := range profiles {
				t.Run(profile.name, func(t *testing.T) {
					dir := graphDirectory
					if profile.receipt {
						dir = filepath.Join(t.TempDir(), "protected")
						generated := exec.CommandContext(t.Context(), "go", "-C", filepath.Join(root, "server"), "run", "./cmd/authfixture", "-compose", "-directory", dir, "-public-ports", "6380,6381,6382", "-mode", mode, "-receipt")
						if output, err := generated.CombinedOutput(); err != nil {
							t.Fatalf("protected fixture generation: %v %s", err, output)
						}
					}
					args := []string{"compose"}
					if profile.bench {
						args = append(args, "-f", filepath.Join(root, "testbed/bench/compose.native.yml"))
						// Profiling is an OFF-only overlay. Protected receipt
						// composition retains its existing explicit override.
						if mode == "off" || profile.receipt {
							args = append(args, "-f", filepath.Join(root, "testbed/bench/compose.override.yml"))
						}
						if profile.receipt {
							args = append(args, "-f", filepath.Join(root, "testbed/bench/compose.receipt-tls.yml"))
						} else if mode == "off" {
							args = append(args, "-f", filepath.Join(root, "testbed/bench/compose.graph-snapshot.yml"))
						}
					} else {
						args = append(args, "-f", filepath.Join(root, "deploy/compose/docker-compose.yml"))
					}
					args = append(args, "config", "--format", "json")
					command := exec.CommandContext(t.Context(), docker, args...)
					for _, entry := range os.Environ() {
						if !strings.HasPrefix(entry, "LANTERN_") && !strings.HasPrefix(entry, "COMPOSE_") {
							command.Env = append(command.Env, entry)
						}
					}
					command.Env = append(command.Env, "LANTERN_HA_CONFIG_DIR="+dir, "LANTERN_COMPOSE_SOURCE="+strings.Repeat("a", 40), "LANTERN_IMAGE=lantern:render-only", "LANTERN_ADMIN_IMAGE=lantern-admin:render-only", "LANTERN_MCP_IMAGE=lantern-mcp:render-only", "LANTERN_METRICS_RELAY_IMAGE=relay:render-only", "LANTERN_PUBLISHER_IMAGE=publisher:render-only", "LANTERN_EDGE_IMAGE=edge:render-only", "LANTERN_BENCH_PEER_TLS_DIR="+dir, "LANTERN_HA_ADMIN_UPSTREAM=https://lantern-0:6380", "LANTERN_BENCH_RECEIPT_MAX_BYTES=4194304", "LANTERN_BENCH_RECEIPT_MAX_ENTRIES=512", "LANTERN_BENCH_RECEIPT_RETENTION=1h")
					if profile.bench {
						// This gate renders config only; use a fixed non-root
						// publisher identity without depending on the CI host UID.
						command.Env = append(command.Env, "LANTERN_BENCH_RUNTIME_UID=1001", "LANTERN_BENCH_RUNTIME_GID=1001")
					}
					output, err := command.CombinedOutput()
					if err != nil {
						t.Fatalf("Compose native config: %v: %s", err, output)
					}
					var rendered struct {
						Services map[string]struct {
							User        string            `json:"user"`
							Environment map[string]string `json:"environment"`
							Ports       []struct {
								Target int    `json:"target"`
								HostIP string `json:"host_ip"`
							} `json:"ports"`
							Volumes []struct {
								Type, Source, Target string
								ReadOnly             bool `json:"read_only"`
								Volume               struct {
									NoCopy bool `json:"nocopy"`
								}
							} `json:"volumes"`
						} `json:"services"`
						Volumes map[string]struct {
							Name       string
							External   bool
							DriverOpts map[string]string `json:"driver_opts"`
						} `json:"volumes"`
					}
					if err := json.Unmarshal(output, &rendered); err != nil {
						t.Fatal(err)
					}
					storageOwners := map[string]string{}
					storageTargets := map[string]string{}
					for index, name := range []string{"lantern-0", "lantern-1", "lantern-2"} {
						node, ok := rendered.Services[name]
						if !ok {
							t.Fatal("missing fixed workload", name)
						}
						spoolTarget := "/var/lib/lantern-snapshot-spool"
						if mode == "off" && (node.Environment["LANTERN_PEER_LISTEN_ADDR"] != ":6381" || node.Environment["LANTERN_PEER_MEMBERSHIP_FILE"] != "/run/lantern-config/membership.json") {
							t.Fatal("missing native private plane", name)
						}
						if mode == "oidc" {
							var current struct {
								PublicOrigin    string `json:"public_origin"`
								MaterialRoot    string `json:"material_root"`
								PersistenceRoot string `json:"persistence_root"`
								Node            string `json:"node"`
								Nodes           []struct {
									Name          string `json:"name"`
									ControlOrigin string `json:"control_origin"`
									DataOrigin    string `json:"data_origin"`
									ControlListen string `json:"control_listen"`
									DataListen    string `json:"data_listen"`
								} `json:"nodes"`
								Issuers []json.RawMessage          `json:"issuers"`
								TLS     provider.SecurityTLSConfig `json:"tls"`
							}
							if json.Unmarshal([]byte(node.Environment["LANTERN_SECURITY_CONFIG_JSON"]), &current) != nil || current.MaterialRoot != "/run/lantern-config/identity" || current.PersistenceRoot != "/state" || current.Node != fmt.Sprintf("node-%d", index+1) || len(current.Nodes) != 3 || len(current.Issuers) == 0 || !strings.HasPrefix(current.PublicOrigin, "https://") {
								t.Fatal("OIDC workload lost complete supplied current configuration", name)
							}
							for i, fixed := range current.Nodes {
								if fixed.Name != fmt.Sprintf("node-%d", i+1) || fixed.ControlOrigin != fmt.Sprintf("https://lantern-%d:16380", i) || fixed.DataOrigin != fmt.Sprintf("https://lantern-%d:6381", i) || fixed.ControlListen != "0.0.0.0:16380" || fixed.DataListen != "0.0.0.0:6381" {
									t.Fatal("OIDC supplied topology drifted from the original private plane", name)
								}
							}
							public, err := tls.X509KeyPair([]byte(current.TLS.CertPEM), []byte(current.TLS.KeyPEM))
							if err != nil || public.Leaf.VerifyHostname(name) != nil {
								t.Fatal("OIDC supplied TLS no longer binds the workload", name, err)
							}
							for key := range node.Environment {
								if strings.HasPrefix(key, "LANTERN_PEER_") || strings.HasPrefix(key, "LANTERN_OIDC_") || strings.HasPrefix(key, "LANTERN_TLS_") || strings.HasPrefix(key, "LANTERN_CDC_") || strings.HasPrefix(key, "LANTERN_GRAPH_SNAPSHOT_SPOOL_") || strings.HasPrefix(key, "LANTERN_SECURITY_") && key != "LANTERN_SECURITY_CONFIG_JSON" {
									t.Fatal("OIDC combined current JSON with retired separate configuration", name, key)
								}
							}
							materialPath := filepath.Join(dir, name, "identity", "nodes", current.Node, "identity.json")
							materialRaw, err := os.ReadFile(materialPath)
							var material provider.SecurityMaterial
							if err != nil || json.Unmarshal(materialRaw, &material) != nil || material.Node != current.Node || material.Peer.Manifest != current.MaterialRoot+"/nodes/"+current.Node+"/membership/data.json" || material.SnapshotSpool.MaxDiskBytes != 134217728 || material.SnapshotSpool.MaxFrameBytes != 33554432 {
								t.Fatal("OIDC original material lost peer or Snapshot storage bindings", name, err)
							}
							spoolTarget = material.SnapshotSpool.Directory
							if material.StatePaths.Directory != filepath.Join(current.PersistenceRoot, current.Node) || spoolTarget != filepath.Join(material.StatePaths.Directory, "snapshot-spool") || !strings.HasPrefix(spoolTarget, "/state/") {
								t.Fatal("OIDC finite Snapshot storage escaped the supplied per-node state directory", name)
							}
						}
						storageTargets[name] = spoolTarget
						if mode == "oidc" {
							storageTargets[name] = "/state"
						}
						if profile.bench && node.User != "1001:1001" {
							t.Fatal("benchmark publisher/runtime identity changed", name, node.User)
						}
						if (node.Environment["LANTERN_AUTH_MODE"] == "oidc") != (mode == "oidc") {
							t.Fatal("public mode changed", name)
						}
						for _, key := range []string{"LANTERN_AUTH_TOKENS", "LANTERN_PEERS", "LANTERN_PEER_DISCOVERY", "LANTERN_PEER_CA_FILE"} {
							if _, ok := node.Environment[key]; ok {
								t.Fatal("retired admission setting", key)
							}
						}
						spoolEnvironment := map[string]string{
							"LANTERN_GRAPH_SNAPSHOT_SPOOL_DIR":             "/var/lib/lantern-snapshot-spool",
							"LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_DISK_BYTES":  "134217728",
							"LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_FRAME_BYTES": "33554432",
						}
						spoolSettings := 0
						for key, value := range node.Environment {
							if !strings.HasPrefix(key, "LANTERN_GRAPH_SNAPSHOT_SPOOL_") {
								continue
							}
							spoolSettings++
							if profile.receipt || spoolEnvironment[key] != value || value == "" {
								t.Fatal("unexpected graph Snapshot spool setting", name, key, value)
							}
						}
						if mode == "off" && !profile.receipt && spoolSettings != len(spoolEnvironment) {
							t.Fatal("graph Snapshot spool settings missing", name)
						}
						ownMount := false
						spoolMounts := 0
						stateMounts := 0
						for _, mount := range node.Volumes {
							if mount.Target == "/run/lantern-config" {
								ownMount = mount.ReadOnly && mount.Source == filepath.Join(dir, name)
							}
							if strings.Contains(mount.Source, "operator.key") || mount.Source == dir {
								t.Fatal("operator key/root directory mounted")
							}
							if mode == "oidc" {
								if mount.Target == "/var/lib/lantern-snapshot-spool" || mount.Target == spoolTarget {
									t.Fatal("OIDC layered unused or parallel graph Snapshot storage over its material-bound state", name)
								}
								if mount.Target == "/state" {
									stateMounts++
									volume, declared := rendered.Volumes[mount.Source]
									// The receipt benchmark preserves its explicit initializer's owner;
									// graph profiles retain image-owned copy-up for their private /state.
									if mount.Type != "volume" || mount.ReadOnly || mount.Volume.NoCopy != profile.receipt || !declared || volume.External || volume.Name == "" || len(volume.DriverOpts) != 0 {
										t.Fatal("OIDC state/Snapshot backing is not private writable project storage with its profile's copy-up policy", name)
									}
									if previous, shared := storageOwners[volume.Name]; shared {
										t.Fatal("OIDC state and derived Snapshot spool shared across workloads", previous, name)
									}
									storageOwners[volume.Name] = name
								}
							} else if mount.Target == spoolTarget {
								spoolMounts++
								volume, declared := rendered.Volumes[mount.Source]
								if profile.receipt || mount.Type != "volume" || mount.ReadOnly || !declared || volume.External || volume.Name == "" || len(volume.DriverOpts) != 0 || mount.Volume.NoCopy != profile.bench {
									t.Fatal("graph Snapshot spool is not dedicated writable project storage", name, mount.Source)
								}
								if previous, shared := storageOwners[volume.Name]; shared {
									t.Fatal("graph Snapshot spool shared across workloads", previous, name)
								}
								storageOwners[volume.Name] = name
							}
						}
						if mode == "off" && !profile.receipt && spoolMounts != 1 {
							t.Fatal("graph Snapshot spool mount missing or repeated", name)
						}
						if mode == "oidc" && (stateMounts != 1 || spoolMounts != 0 || spoolSettings != 0) {
							t.Fatal("OIDC must use one isolated state backing and zero separate graph spool inputs/mounts", name)
						}
						if !ownMount {
							t.Fatal("workload material not isolated", name)
						}
						if mode == "oidc" && (node.Environment["LANTERN_METRICS_ADDR"] != "127.0.0.1:9090" || node.Environment["LANTERN_PPROF_ENABLED"] == "true") {
							t.Fatal("protected diagnostics exposed", name)
						}
						for _, port := range node.Ports {
							if port.Target == 6381 || port.Target == 16380 || port.HostIP != "127.0.0.1" || mode == "oidc" && port.Target == 9090 {
								t.Fatal("private/non-loopback port published", name)
							}
						}
					}
					// A second target or service must not expose OFF's dedicated
					// spool or OIDC's state volume containing its derived spool.
					for name, node := range rendered.Services {
						for _, mount := range node.Volumes {
							if mount.Type == "volume" {
								if owner, shared := storageOwners[rendered.Volumes[mount.Source].Name]; shared && (owner != name || mount.Target != storageTargets[owner]) {
									t.Fatal("graph Snapshot spool reused for another role", owner, name, mount.Target)
								}
							}
						}
					}
					if mode == "oidc" && !profile.bench && len(rendered.Services["admin"].Ports) != 0 {
						t.Fatal("protected Admin HTTP unexpectedly exposed")
					}
				})
			}
		})
	}
}

func TestComposeCanonicalOFFStack(t *testing.T) {
	docker, err := exec.LookPath("docker")
	if err != nil || exec.CommandContext(t.Context(), docker, "compose", "version", "--short").Run() != nil {
		t.Skip("Docker Compose is required for the deployment render gate")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	authorRoot := t.TempDir()
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(directory, fmt.Sprintf("lantern-%d.env", i)), []byte("LANTERN_NODE_ID=render-only\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.CommandContext(t.Context(), docker, "compose", "-f", filepath.Join(root, "deploy/compose/docker-compose.yml"), "config", "--format", "json")
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "LANTERN_") && !strings.HasPrefix(entry, "COMPOSE_") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "LANTERN_HA_CONFIG_DIR="+directory, "LANTERN_RUN_UID=1001", "LANTERN_RUN_GID=1001", "LANTERN_COMPOSE_SOURCE="+strings.Repeat("a", 40), "LANTERN_IMAGE=lantern:render-only", "LANTERN_ADMIN_IMAGE=lantern-admin:render-only", "LANTERN_MCP_IMAGE=lantern-mcp:render-only", "LANTERN_METRICS_RELAY_IMAGE=relay:render-only", "LANTERN_PUBLISHER_IMAGE=publisher:render-only", "LANTERN_EDGE_IMAGE=edge:render-only")
	withoutAuthor := exec.CommandContext(t.Context(), docker, command.Args[1:]...)
	withoutAuthor.Env = command.Env
	if output, err := withoutAuthor.CombinedOutput(); err == nil || !strings.Contains(string(output), "LANTERN_AUTHOR_CUSTODY_ROOT") {
		t.Fatal("canonical OFF accepts unspecified author custody storage")
	}
	command.Env = append(command.Env, "LANTERN_AUTHOR_CUSTODY_ROOT="+authorRoot)
	raw, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("render canonical OFF: %v: %s", err, raw)
	}
	var rendered struct {
		Services map[string]struct {
			Image, User string
			NetworkMode string `json:"network_mode"`
			Profiles    []string
			Environment map[string]string
			Volumes     []struct {
				Type, Source, Target string
				ReadOnly             bool `json:"read_only"`
				Bind                 struct {
					CreateHostPath bool `json:"create_host_path"`
				}
			}
			Ports []struct {
				HostIP string `json:"host_ip"`
				Target int
			}
		}
	}
	if err := json.Unmarshal(raw, &rendered); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lantern-0", "lantern-1", "lantern-2", "admin", "lantern-mcp", "prometheus", "metrics-0", "metrics-1", "metrics-2"} {
		service, ok := rendered.Services[name]
		if !ok || len(service.Profiles) != 0 {
			t.Fatal("canonical default is missing a runtime service", name)
		}
		for _, port := range service.Ports {
			if port.HostIP != "127.0.0.1" {
				t.Fatal("non-loopback publication", name)
			}
		}
	}
	owners := map[string]string{}
	for i := range 3 {
		name := fmt.Sprintf("lantern-%d", i)
		node := rendered.Services[name]
		if node.User != "1001:1001" || node.Environment["LANTERN_AUTH_MODE"] != "off" || node.Environment["LANTERN_PEER_LISTEN_ADDR"] != ":6381" || node.Environment["LANTERN_PEER_MEMBERSHIP_MODE"] != "resume" || node.Environment["LANTERN_METRICS_ADDR"] != "127.0.0.1:9090" {
			t.Fatal("OFF lost native resume/private metrics", name)
		}
		const authorTarget = "/var/lib/lantern-author"
		if node.Environment["LANTERN_DATA_AUTHOR_CUSTODY_FILE"] != authorTarget+"/custody.json" {
			t.Fatal("OFF lost required D4 author custody", name)
		}
		for _, target := range []string{"/state", "/data", "/var/lib/lantern-snapshot-spool", authorTarget} {
			found := false
			for _, mount := range node.Volumes {
				if mount.Target == target {
					if mount.Type != "bind" || mount.ReadOnly || mount.Bind.CreateHostPath || owners[mount.Source] != "" {
						t.Fatal("OFF storage is missing, auto-created or shared", name, target)
					}
					if target == authorTarget && mount.Source != filepath.Join(authorRoot, name) {
						t.Fatal("OFF data author custody is not independently mounted", name)
					}
					owners[mount.Source], found = name, true
				}
			}
			if !found {
				t.Fatal("OFF storage prerequisite omitted", name, target)
			}
		}
		if rendered.Services[fmt.Sprintf("metrics-%d", i)].NetworkMode != "service:"+name {
			t.Fatal("relay escaped its node's loopback namespace", name)
		}
	}
	admin := rendered.Services["admin"]
	if admin.Environment["LANTERN_ADMIN_PROMETHEUS_UPSTREAM"] != "http://prometheus:9090" || admin.Environment["LANTERN_ADMIN_SERVER_UPSTREAM"] != "h2c://lantern-0:6380" {
		t.Fatal("Ops fixed upstreams missing")
	}
}

// The standalone OIDC HA example uses per-node receipt storage and supplies
// current JSON through the same read-only input adapter for init and start.
// Rendering it opens no listener, trusted time source or container.
func TestComposeDeclarativeOIDCHAExample(t *testing.T) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("Docker Compose is required for the deployment render gate")
	}
	if exec.CommandContext(t.Context(), docker, "compose", "version", "--short").Run() != nil {
		t.Skip("Docker Compose unavailable")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	authorRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for index := range 3 {
		dir := filepath.Join(directory, "config", fmt.Sprintf("lantern-%d", index))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		environment := fmt.Sprintf("LANTERN_RECEIPT_EPOCH=%032x\n", 1)
		if err := os.WriteFile(filepath.Join(dir, "receipt.env"), []byte(environment), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "mcp.env"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), docker, "compose", "-f", filepath.Join(root, "deploy/compose/docker-compose.oidc.yml"), "--profile", "init", "--profile", "provision", "--profile", "prepare", "config", "--format", "json")
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "LANTERN_") && !strings.HasPrefix(entry, "COMPOSE_") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "LANTERN_HA_PRIVATE_DIRECTORY="+directory, "LANTERN_AUTHOR_CUSTODY_ROOT="+authorRoot, "LANTERN_COMPOSE_SOURCE="+strings.Repeat("a", 40), "LANTERN_IMAGE=lantern:render-only", "LANTERN_ADMIN_IMAGE=lantern-admin:render-only", "LANTERN_MCP_IMAGE=lantern-mcp:render-only", "LANTERN_METRICS_RELAY_IMAGE=relay:render-only", "LANTERN_PUBLISHER_IMAGE=publisher:render-only", "LANTERN_EDGE_IMAGE=edge:render-only")
	raw, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("render standalone OIDC HA: %v: %s", err, raw)
	}
	type mount struct {
		Type, Source, Target string
		ReadOnly             bool `json:"read_only"`
		Bind                 struct {
			CreateHostPath bool `json:"create_host_path"`
		}
		Volume struct {
			NoCopy bool `json:"nocopy"`
		}
	}
	type service struct {
		Image               string
		Profiles            []string
		Build               struct{ Context, Dockerfile string }
		Healthcheck         struct{ Test []string }
		User                string
		Entrypoint, Command []string
		Environment         map[string]string
		ReadOnly            bool `json:"read_only"`
		Volumes             []mount
		Ports               []struct {
			Target int
			HostIP string `json:"host_ip"`
		}
		Configs []struct {
			Source, Target string
			Mode           string
		}
	}
	var rendered struct {
		Services map[string]service
		Configs  map[string]struct{ File, Content string }
	}
	if json.Unmarshal(raw, &rendered) != nil {
		t.Fatal("invalid rendered Compose JSON")
	}
	for _, name := range []string{"lantern-0", "lantern-1", "lantern-2", "admin", "lantern-mcp", "prometheus", "metrics-0", "metrics-1", "metrics-2", "edge", "membershippublisher"} {
		service, ok := rendered.Services[name]
		if !ok || len(service.Profiles) != 0 {
			t.Fatal("canonical OIDC default is missing a runtime service", name)
		}
	}
	if rendered.Services["admin"].Environment["LANTERN_ADMIN_PROMETHEUS_UPSTREAM"] != "http://prometheus:9090" {
		t.Fatal("OIDC Ops fixed Prometheus upstream missing")
	}
	// Compose cannot inject inline config content into a read-only service.
	// Require the actual nonsecret file, preserving the read-only root/mount.
	timeFile := filepath.Join(root, "deploy/compose/oidc-ha/ntp.conf")
	timeConfig, found := rendered.Configs["native-time-source"]
	timeBytes, readErr := os.ReadFile(timeFile)
	if !found || timeConfig.File != timeFile || timeConfig.Content != "" || readErr != nil || string(timeBytes) != "server time.asia.apple.com\n" {
		t.Fatal("read-only HA services require the exact file-backed native time source")
	}
	stateOwners := map[string]string{}
	for index := range 3 {
		name := fmt.Sprintf("lantern-%d", index)
		node, found := rendered.Services[name]
		if !found || node.User != "65532:65532" || !node.ReadOnly || !reflect.DeepEqual(node.Entrypoint, []string{"/bin/sh", "/example/read-config.sh"}) || len(node.Command) != 0 || node.Environment["LANTERN_AUTH_MODE"] != "oidc" || node.Environment["LANTERN_RECEIPT_MODE"] != "restart" || node.Environment["LANTERN_DATA_DIR"] != "/state/graph" || node.Environment["LANTERN_METRICS_ADDR"] != "127.0.0.1:9090" || len(node.Ports) != 0 {
			t.Fatal("OIDC HA ordinary process lost its input/receipt/private diagnostic boundary", name)
		}
		const authorTarget = "/var/lib/lantern-author"
		if _, pinned := node.Environment["LANTERN_NODE_ID"]; pinned || node.Environment["LANTERN_DATA_AUTHOR_CUSTODY_FILE"] != authorTarget+"/custody.json" {
			t.Fatal("OIDC HA lost the independently bound D4 author identity", name)
		}
		for key := range node.Environment {
			if strings.HasPrefix(key, "LANTERN_SECURITY_") || strings.HasPrefix(key, "LANTERN_OIDC_") || strings.HasPrefix(key, "LANTERN_PEER_") || strings.HasPrefix(key, "LANTERN_TLS_") || strings.HasPrefix(key, "LANTERN_CDC_") || strings.HasPrefix(key, "LANTERN_GRAPH_SNAPSHOT_SPOOL_") {
				t.Fatal("OIDC HA bypassed required supplied JSON with separate environment", name, key)
			}
		}
		input, material, state, author, timeSource := false, false, false, false, false
		for _, config := range node.Configs {
			timeSource = timeSource || config.Source == "native-time-source" && config.Target == "/etc/ntp.conf" && config.Mode == "0444"
		}
		for _, volume := range node.Volumes {
			if volume.Target == "/input" {
				input = volume.Type == "bind" && volume.ReadOnly && !volume.Bind.CreateHostPath && volume.Source == filepath.Join(directory, "config", name)
			}
			ownMaterial := fmt.Sprintf("/material/identity/nodes/node-%d", index+1)
			if volume.Target == ownMaterial {
				material = volume.Type == "bind" && volume.ReadOnly && !volume.Bind.CreateHostPath && volume.Source == filepath.Join(directory, "material", "identity", "nodes", fmt.Sprintf("node-%d", index+1))
			}
			if volume.Target == "/state" {
				state = volume.Type == "volume" && !volume.ReadOnly && volume.Volume.NoCopy
				if prior := stateOwners[volume.Source]; prior != "" {
					t.Fatal("OIDC HA nodes share durable state", prior, name)
				}
				stateOwners[volume.Source] = name
			}
			if volume.Target == authorTarget {
				author = volume.Type == "bind" && !volume.ReadOnly && !volume.Bind.CreateHostPath && volume.Source == filepath.Join(authorRoot, name)
			}
			if volume.Source == directory || strings.HasPrefix(volume.Source, filepath.Join(directory, "operator")) || strings.Contains(volume.Target, "snapshot-spool") || strings.HasPrefix(volume.Target, "/material") && volume.Target != ownMaterial {
				t.Fatal("OIDC HA node mounted another trust role or unused graph staging", name)
			}
		}
		if !input || !material || !state || !author || !timeSource {
			t.Fatal("OIDC HA node lacks required isolated input/material/state/author/native source", name)
		}
		initial := rendered.Services[fmt.Sprintf("init-node-%d", index)]
		if !initial.ReadOnly || !reflect.DeepEqual(initial.Entrypoint, node.Entrypoint) || !reflect.DeepEqual(initial.Command, []string{"init-security"}) || !reflect.DeepEqual(initial.Volumes, node.Volumes) || !reflect.DeepEqual(initial.Configs, node.Configs) {
			t.Fatal("init and normal start no longer receive the same supplied input and original material", name)
		}
	}
	edge := rendered.Services["edge"]
	if edge.Image != "edge:render-only" || edge.Build.Context != "" || edge.Build.Dockerfile != "" || !edge.ReadOnly ||
		!reflect.DeepEqual(edge.Healthcheck.Test, []string{"CMD", "/usr/local/bin/lantern-edge-health"}) {
		t.Fatal("edge readiness must use its source-built verified-TLS probe")
	}
	health, healthErr := os.ReadFile(filepath.Join(root, "deploy/compose/oidc-ha/edge-health.sh"))
	if healthErr != nil {
		t.Fatal(healthErr)
	}
	for _, required := range []string{"/usr/bin/curl --disable", "--proto '=https'", "--noproxy '*'", "--cacert /edge-tls/ca.pem", "--max-time 2", "--connect-timeout 2", "--max-redirs 0", "--output /dev/null --write-out '%{http_code}'", "https://localhost:8443/healthz", `[ "$status" = 200 ]`} {
		if !strings.Contains(string(health), required) {
			t.Fatal("edge probe lost bounded exact HTTPS readiness", required)
		}
	}
	for _, forbidden := range []string{"--insecure", "--location", "http://", " -k "} {
		if strings.Contains(string(health), forbidden) {
			t.Fatal("edge readiness permits TLS or redirect bypass")
		}
	}
	publisher := rendered.Services["membershippublisher"]
	for _, volume := range publisher.Volumes {
		if strings.HasPrefix(volume.Source, authorRoot+string(filepath.Separator)) ||
			strings.HasPrefix(volume.Target, "/material/") && !strings.HasSuffix(volume.Target, "/membership") {
			t.Fatal("publisher received serving workload keys instead of renewable membership only")
		}
	}
	adapter, err := os.ReadFile(filepath.Join(root, "deploy/compose/oidc-ha/read-config.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"input=/input/startup.json", `[ -f "$input" ] && [ -s "$input" ] && [ ! -L "$input" ]`, `[ "$(wc -c < "$input")" -le 122880 ]`, `LANTERN_SECURITY_CONFIG_JSON="$(cat "$input")"`, "export LANTERN_SECURITY_CONFIG_JSON", `exec /app/lantern "$@"`} {
		if !strings.Contains(string(adapter), required) {
			t.Fatal("input adapter lost required per-invocation validation", required)
		}
	}
	for _, path := range []string{"material", "operator"} {
		if _, err := os.Stat(filepath.Join(directory, path)); !os.IsNotExist(err) {
			t.Fatal("Compose render created runtime or signing state", path, err)
		}
	}
}

// Exercise the actual rendered init command with projected Secret symlinks and
// an unprivileged production-image process. No Kubernetes deployment is made.
func TestHelmWorkloadSecretProjectionCopy(t *testing.T) {
	image := os.Getenv("LANTERN_HELM_TEST_IMAGE")
	if image == "" {
		t.Skip("set LANTERN_HELM_TEST_IMAGE to one immutable native image ID")
	}
	if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(image) {
		t.Fatal("an immutable image ID is required")
	}
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "oidc"} {
		t.Run(mode, func(t *testing.T) {
			values := helmOIDCValues()
			if mode == "off" {
				values = []string{"nativeTime.configMap=workload-time", "peerPlane.enabled=true", "peerPlane.deployment=01000000000000000000000000000000", "peerPlane.workloadIDPrefix=spiffe://lantern.test/nodes", "peerPlane.membershipConfigMap=membership", "peerPlane.operatorKeySecret=operator-public", "peerPlane.identitySecret=identities", "publicTLS.existingSecret=public", "authorCustody.persistence.storageClass=author-durable"}
			}
			args := []string{"template", "matrix", filepath.Join(root, "deploy/helm/lantern")}
			for _, value := range values {
				flag := "--set-string"
				if strings.HasSuffix(value, "=true") {
					flag = "--set"
				}
				args = append(args, flag, value)
			}
			raw, err := exec.CommandContext(t.Context(), helm, args...).CombinedOutput()
			if err != nil {
				t.Fatalf("render: %v: %s", err, raw)
			}
			var init helmSecurityContainer
			if mode == "oidc" {
				init = assertHelmOIDCWorkloadBoundary(t, raw)
			} else {
				decoder := yaml.NewDecoder(bytes.NewReader(raw))
				for {
					var set struct {
						Kind string `yaml:"kind"`
						Spec struct {
							Template struct {
								Spec struct {
									InitContainers []helmSecurityContainer `yaml:"initContainers"`
									Containers     []helmSecurityContainer `yaml:"containers"`
								} `yaml:"spec"`
							} `yaml:"template"`
						} `yaml:"spec"`
					}
					if err := decoder.Decode(&set); err != nil {
						t.Fatal("missing OFF StatefulSet", err)
					}
					if set.Kind != "StatefulSet" {
						continue
					}
					if len(set.Spec.Template.Spec.InitContainers) != 1 || len(set.Spec.Template.Spec.InitContainers[0].Args) != 1 {
						t.Fatal("missing owned OFF init copy")
					}
					init = set.Spec.Template.Spec.InitContainers[0]
					for _, container := range set.Spec.Template.Spec.Containers {
						timeSource := false
						for _, mount := range container.VolumeMounts {
							if strings.HasPrefix(mount.MountPath, "/run/lantern-source") || mount.Name == "public-tls" || mount.Name == "peer-identity" || mount.Name == "peer-operator" {
								t.Fatal("raw OFF Secret reached Server", mount.Name)
							}
							if mount.Name == "workload-files" && !mount.ReadOnly {
								t.Fatal("Server can change copied OFF workload keys")
							}
							timeSource = timeSource || mount.Name == "workload-time" && mount.MountPath == "/etc/ntp.conf" && mount.ReadOnly
						}
						if container.Name == "lantern" && !timeSource {
							t.Fatal("OFF private peers lost declared read-only time source")
						}
					}
					break
				}
			}
			dir := t.TempDir()
			projected := func(name string, files []string) string {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Join(path, "..version"), 0755); err != nil {
					t.Fatal(err)
				}
				for _, file := range files {
					if err := os.WriteFile(filepath.Join(path, "..version", file), []byte("fixture-"+file), 0644); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(filepath.Join("..version", file), filepath.Join(path, file)); err != nil {
						t.Fatal(err)
					}
				}
				return path
			}
			check := `test "$(id -u)" = 65532
find /run/lantern-private -type l | test "$(cat | wc -l)" = 0
for f in $(find /run/lantern-private -type f); do test "$(stat -c '%a:%u' "$f")" = 600:65532; done
for d in $(find /run/lantern-private -mindepth 1 -type d); do test "$(stat -c '%a:%u' "$d")" = 700:65532; done
`
			sources := map[string]string{}
			type required struct{ source, file string }
			var requiredFiles []required
			if mode == "oidc" {
				securityFiles := []string{"operator.key", "writer.key", "matrix-lantern-0.origin.key", "matrix-lantern-1.identity.json"}
				for _, file := range helmOIDCMaterialFiles() {
					securityFiles = append(securityFiles, "matrix-lantern-0."+strings.ReplaceAll(file, "/", "."))
				}
				sources["security"] = projected("security", securityFiles)
				sources["input"] = projected("input", []string{"matrix-lantern-0.json", "matrix-lantern-1.json"})
				for _, file := range helmOIDCMaterialFiles() {
					key := "matrix-lantern-0." + strings.ReplaceAll(file, "/", ".")
					requiredFiles = append(requiredFiles, required{"security", key})
					check += "cmp /run/lantern-private/security/nodes/matrix-lantern-0/" + file + " /run/lantern-source/security/" + key + "\n"
				}
				requiredFiles = append(requiredFiles, required{"input", "matrix-lantern-0.json"})
				check += `cmp /run/lantern-private/input/config.json /run/lantern-source/input/matrix-lantern-0.json
test "$(find /run/lantern-private -type f | wc -l)" -eq 9
test ! -e /run/lantern-private/security/operator.key
test ! -e /run/lantern-private/security/writer.key
test ! -e /run/lantern-private/security/nodes/matrix-lantern-0/origin.key
test ! -e /run/lantern-private/security/nodes/matrix-lantern-1
test ! -e /run/lantern-private/input/matrix-lantern-1.json
`
			} else {
				sources["public"] = projected("public", []string{"matrix-lantern-0.crt", "matrix-lantern-0.key", "other-pod.key"})
				sources["peers"] = projected("peers", []string{"matrix-lantern-0.crt", "matrix-lantern-0.key", "other-pod.key", "ca.pem"})
				sources["operator"] = projected("operator", []string{"operator.pub", "operator.key"})
				requiredFiles = []required{{"public", "matrix-lantern-0.crt"}, {"public", "matrix-lantern-0.key"}, {"peers", "matrix-lantern-0.crt"}, {"peers", "matrix-lantern-0.key"}, {"peers", "ca.pem"}, {"operator", "operator.pub"}}
				check += `test "$(find /run/lantern-private -type f | wc -l)" -eq 6
test -f /run/lantern-private/public/matrix-lantern-0.crt
test -f /run/lantern-private/public/matrix-lantern-0.key
test -f /run/lantern-private/peers/matrix-lantern-0.key
test -f /run/lantern-private/peers/ca.pem
test -f /run/lantern-private/operator/operator.pub
test ! -e /run/lantern-private/public/other-pod.key
test ! -e /run/lantern-private/peers/other-pod.key
test ! -e /run/lantern-private/operator/operator.key
`
			}
			run := func(expectSuccess bool) {
				t.Helper()
				cmdArgs := []string{"run", "--rm", "--network=none", "--user", "65532:65532", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--tmpfs", "/run/lantern-private:rw,uid=65532,gid=65532,mode=0770,size=16m", "--env", "POD_NAME=matrix-lantern-0", "--env", "EXPECTED_UID=65532", "--entrypoint", "/bin/sh"}
				for name, path := range sources {
					cmdArgs = append(cmdArgs, "--mount", fmt.Sprintf("type=bind,source=%s,target=/run/lantern-source/%s,readonly", path, name))
				}
				cmdArgs = append(cmdArgs, image, "-ec", init.Args[0]+"\n"+check)
				output, err := exec.CommandContext(t.Context(), "docker", cmdArgs...).CombinedOutput()
				if (err == nil) != expectSuccess {
					t.Fatalf("copy success=%v: %v: %s", expectSuccess, err, output)
				}
			}
			run(true)
			for _, required := range requiredFiles {
				t.Run("missing "+required.source+" "+required.file, func(t *testing.T) {
					path := filepath.Join(sources[required.source], "..version", required.file)
					raw, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					run(false)
					if err := os.WriteFile(path, raw, 0644); err != nil {
						t.Fatal(err)
					}
				})
			}
			if mode == "oidc" {
				path := filepath.Join(sources["input"], "..version", "matrix-lantern-0.json")
				for _, invalid := range [][]byte{{}, bytes.Repeat([]byte{'x'}, 122881)} {
					if err := os.WriteFile(path, invalid, 0644); err != nil {
						t.Fatal(err)
					}
					run(false)
				}
			}
		})
	}
}
