package integration_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/benchheap"
	"github.com/anaregdesign/lantern/server/provider"
	"golang.org/x/net/http2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Exercise the shipping CLI and required current configuration without opening any
// configured time source or creating mutable native custody.
func TestSecurityProvisioningCLI(t *testing.T) {
	binary := securityProvisioningBinary(t, false)
	for _, voters := range []int{1, 3} {
		t.Run(fmt.Sprintf("fixed_%d", voters), func(t *testing.T) {
			root := securityProvisioningDirectory(t)
			input := securityProvisioningIntent(t, root, "https://idp.example", voters, true, true)
			input["target_platform"] = "linux" // Explicitly independent of the Mac provisioning host.
			const secret = "SYNTHETIC_PROVISIONING_SECRET_1876"
			issuers := input["issuers"].([]map[string]any)
			issuers[0]["client_secret"], issuers[0]["token_origin"] = secret, "https://idp.example"
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			env := securityProvisioningEnvironment(string(raw))
			output, err := securityProvisioningCommand(t, binary, env, "provision-security", "--operator-directory", filepath.Join(root, "operator"))
			if err != nil || bytes.Contains(output, []byte(secret)) {
				if err != nil {
					t.Log(securityProvisioningDiagnostic(input))
				}
				t.Fatal("production provisioning failed or disclosed setup credentials", err)
			}
			if _, err := os.Stat(filepath.Join(root, "state", "node-1")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("provisioning created mutable runtime state", err)
			}
			before := securityProvisioningSnapshot(t, root)
			output, err = securityProvisioningCommand(t, binary, env, "provision-security", "--operator-directory", filepath.Join(root, "operator"))
			if err == nil || bytes.Contains(output, []byte(secret)) || !reflect.DeepEqual(before, securityProvisioningSnapshot(t, root)) {
				t.Fatal("repeated provisioning changed retained trust or disclosed credentials")
			}
			for i := 1; i <= voters; i++ {
				file := filepath.Join(root, "trust", "nodes", fmt.Sprintf("node-%d", i), "identity.json")
				config := securityProvisioningLoad(t, input, fmt.Sprintf("node-%d", i))
				if config.TargetPlatform != "linux" || config.ProvisionedPeer == nil || len(config.Issuers) != 1 || config.Issuers[0].ClientID != "admin" || config.Issuers[0].APIAudience != "api" {
					t.Fatal("current invocation lost supplied configuration")
				}
				original, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				// Completion signs exact immutable bytes; the runtime must not
				// repair tampering or substitute regenerated identity material.
				corrupt := append(bytes.Clone(original), '\n')
				if err := os.WriteFile(file, corrupt, 0600); err != nil {
					t.Fatal(err)
				}
				selectedRaw, _ := json.Marshal(securityProvisioningNodeInput(input, fmt.Sprintf("node-%d", i)))
				if _, err := provider.LoadSecurityConfigJSON(string(selectedRaw), os.Environ()); err == nil {
					t.Fatal("tampered immutable material accepted")
				}
				unchanged, err := os.ReadFile(file)
				if err != nil || !bytes.Equal(unchanged, corrupt) {
					t.Fatal("tamper refusal silently rewrote original material", err)
				}
				if err := os.WriteFile(file, original, 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(filepath.Dir(file), "control-signing-key.pem")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("operator signing custody entered serving inputs", err)
				}
				if runtime.GOOS != "linux" {
					selected := securityProvisioningNodeInput(input, fmt.Sprintf("node-%d", i))
					reference, _ := json.Marshal(selected)
					if output, err := securityProvisioningCommand(t, binary, securityProvisioningEnvironment(string(reference)), "init-security"); err == nil || bytes.Contains(output, []byte(secret)) || !bytes.Contains(output, []byte("target does not match")) {
						t.Fatal("cross-target native initialization was accepted or failed without its target diagnostic", err)
					}
				}
			}
			for _, raw := range []string{`{"provisioned_file":"missing"}`, `{"provisioned_file":"missing","authority":{}}`, `{"authority":{},"issuers":[]}`} {
				t.Setenv("LANTERN_AUTH_MODE", "oidc")
				t.Setenv("LANTERN_SECURITY_CONFIG_JSON", raw)
				if _, err := provider.LoadSecurityConfig(os.Environ()); err == nil {
					t.Fatal("missing or retired runtime input accepted")
				}
			}
			if !reflect.DeepEqual(before, securityProvisioningSnapshot(t, root)) {
				t.Fatal("reference loading mutated provisioned trust")
			}
		})
	}
}

// The child is the actual App/CLI in an explicitly test-only executable. It
// uses bounded loopback UDP synthetic UTC and never probes a live NTP server.
// Normal-build configured-source qualification remains an independent gate.
func TestSecurityProvisioningFunctionalWire(t *testing.T) {
	supportedTarget := runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" || runtime.GOOS == "linux" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64")
	if !supportedTarget {
		t.Skip("native controlled runtime requires a qualified platform")
	}
	binary := securityProvisioningBinary(t, true)
	for _, browser := range []bool{true, false} {
		name := "api_only"
		if browser {
			name = "browser_only"
		}
		t.Run(name, func(t *testing.T) {
			issuer := newOIDCWireIssuer(t)
			var bootstrap *oidcControlWireFixture
			root := securityProvisioningDirectory(t)
			input := securityProvisioningIntent(t, root, issuer.provider.URL, 1, browser, !browser)
			input["root_ca_pem"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.provider.Certificate().Raw}))
			input["private_origins"] = map[string][]string{issuer.provider.URL: {"127.0.0.1/32"}}
			if !browser {
				// Initial administration retains a browser code profile for
				// purpose-bound reauthentication. The independent API issuer
				// is enrolled by that administrator over the real browser wire.
				bootstrap = newOIDCWireIssuer(t)
				input["initial_admin"] = map[string]string{"issuer": bootstrap.provider.URL, "subject": "admin"}
				input["issuers"] = append(input["issuers"].([]map[string]any), map[string]any{"issuer": bootstrap.provider.URL, "client_id": "admin", "algorithms": []string{"EdDSA"}})
				input["root_ca_pem"] = input["root_ca_pem"].(string) + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: bootstrap.provider.Certificate().Raw}))
				input["private_origins"].(map[string][]string)[bootstrap.provider.URL] = []string{"127.0.0.1/32"}
			}
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			env := securityProvisioningEnvironment(string(raw))
			if output, err := securityProvisioningCommand(t, binary, env, "provision-security", "--operator-directory", filepath.Join(root, "operator")); err != nil {
				t.Log(securityProvisioningDiagnostic(input))
				t.Fatalf("controlled CLI provisioning failed: %v\n%s", err, output)
			}
			ref, _ := json.Marshal(input)
			env = securityProvisioningEnvironment(string(ref))
			public := securityProvisioningAddress(t)
			_, port, _ := net.SplitHostPort(public)
			metrics := securityProvisioningAddress(t)
			graph := filepath.Join(t.TempDir(), "graph")
			env = append(env, "LANTERN_DATA_DIR="+graph, "LANTERN_PORT="+port, "LANTERN_METRICS_ADDR="+metrics, "LANTERN_BACKUP_ENABLED=false", "LANTERN_BACKUP_RESTORE_ON_START=false", "LANTERN_DRAIN_DELAY_SECONDS=0")
			before := securityProvisioningSnapshot(t, root)
			if _, err := securityProvisioningCommand(t, binary, env); err == nil {
				t.Fatal("ordinary startup initialized missing native state")
			}
			if !reflect.DeepEqual(before, securityProvisioningSnapshot(t, root)) {
				t.Fatal("missing-state startup changed trust or created custody")
			}
			if output, err := securityProvisioningCommand(t, binary, env, "init-security"); err != nil {
				t.Fatalf("explicit target initialization failed: %v\n%s", err, output)
			}
			initialized := securityProvisioningSnapshot(t, root)
			if _, err := securityProvisioningCommand(t, binary, env, "init-security"); err == nil || !reflect.DeepEqual(initialized, securityProvisioningSnapshot(t, root)) {
				t.Fatal("repeated initialization replaced retained native state")
			}
			env = append(env, securityProvisioningAuthorCustodyEnv(t))
			securityProvisioningGraphAuthors(t, binary, filepath.Join(root, "operator"), []string{graph}, [][]string{env})
			issuer.server = &httptest.Server{URL: "http://" + public}
			stop := securityProvisioningStart(t, binary, env, issuer.server.URL)
			assertReady := func() {
				t.Helper()
				client := &http.Client{Timeout: time.Second}
				// AuthCapabilities can become current before the readiness
				// worker publishes its next observation. Await the probe's own
				// condition within the same bounded startup allowance.
				deadline := time.Now().Add(20 * time.Second)
				for _, path := range []string{"/readyz", "/healthz/ready"} {
					status := 0
					for time.Now().Before(deadline) {
						response, err := client.Get("http://" + metrics + path)
						if err == nil {
							status = response.StatusCode
							_ = response.Body.Close()
							if status == http.StatusOK {
								break
							}
						}
						time.Sleep(20 * time.Millisecond)
					}
					if status != http.StatusOK {
						t.Fatalf("singleton %s = %d, want 200 before startup deadline", path, status)
					}
				}
			}
			assertReady()
			httpClient := &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}
			control := graphv1connect.NewLanternSecurityServiceClient(httpClient, issuer.server.URL)
			if bootstrap != nil {
				bootstrap.server = issuer.server
				issuer.client = securityProvisioningBrowserControl(t, bootstrap)
				identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: issuer.provider.URL, Subject: "admin"}
				role := &pb.SecurityRole{Id: "singleton_writer", Rules: []*pb.SecurityRule{
					{Id: "read", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "singleton:"}},
					{Id: "write", Permission: pb.SecurityPermission_SECURITY_PERMISSION_WRITE, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "singleton:"}},
				}}
				if _, err := issuer.applyChanges(t, t.Context(), "", []*pb.SecurityChange{
					{Operation: &pb.SecurityChange_PutRole{PutRole: role}},
					{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
					{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: role.Id}}},
				}); err != nil {
					t.Fatal("browser administrator failed to enroll the independent API principal", err)
				}
			}
			var browserControl graphv1connect.LanternSecurityServiceClient
			var browserPrincipal *pb.GetCurrentPrincipalResponse
			var sessionCookie string
			if browser {
				start := issuer.browserLoginStart(t, nil)
				response := wireBrowserDo(t, issuer.browserRequest(t, http.MethodGet, issuer.browserCallbackPath(t, start, "admin", false), start.Cookies(), ""))
				if response.StatusCode != http.StatusSeeOther {
					t.Fatal("browser-only login failed", response.StatusCode)
				}
				cookies := response.Cookies()
				sessionCookie = browserCookieValue(cookies, "__Host-lantern-session")
				csrf := browserCookieValue(cookies, "__Host-lantern-csrf")
				browserControl = graphv1connect.NewLanternSecurityServiceClient(&http.Client{Transport: authWireRoundTripper{next: http.DefaultTransport, cookies: cookies, csrf: csrf}}, issuer.server.URL+"/browser")
				principal, err := browserControl.GetCurrentPrincipal(t.Context(), connect.NewRequest(&pb.GetCurrentPrincipalRequest{}))
				if err != nil {
					t.Fatal("browser-only session failed real Connect authentication", err)
				}
				browserPrincipal = principal.Msg
				if sessionCookie == "" || csrf == "" || browserPrincipal.GetCsrfToken() != csrf ||
					browserPrincipal.GetIdentity().GetIssuer() != issuer.provider.URL || browserPrincipal.GetIdentity().GetSubject() != "admin" ||
					browserPrincipal.GetExpiresAt().CheckValid() != nil || browserPrincipal.GetVersion().GetCurrentProfile() == nil {
					t.Fatal("browser-only session is missing its cookie, identity, expiry, or authority profile")
				}
				roles, err := browserControl.ListRoles(t.Context(), connect.NewRequest(&pb.ListRolesRequest{}))
				if err != nil {
					t.Fatal("browser-only session failed real Connect read", err)
				}
				roleIDs := make([]string, len(roles.Msg.Roles))
				for i, role := range roles.Msg.Roles {
					roleIDs[i] = role.GetId()
				}
				slices.Sort(roleIDs)
				if !slices.Equal(roleIDs, []string{"data_admin", "personal_user", "security_admin"}) {
					t.Fatal("browser-only fresh seed Roles", roleIDs)
				}
				calls := issuer.fetches.Load()
				if _, err := control.GetCurrentPrincipal(t.Context(), securityWireRequest(issuer.token(t, "admin", nil), &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated || issuer.fetches.Load() != calls {
					t.Fatal("browser-only issuer accepted API JWT or fetched API trust", err)
				}
			} else {
				if _, err := control.GetCurrentPrincipal(t.Context(), securityWireRequest(issuer.token(t, "admin", nil), &pb.GetCurrentPrincipalRequest{})); err != nil {
					t.Fatal("API-only issuer failed real Connect authentication", err)
				}
				securityProvisioningSingletonCreate(t, graphv1connect.NewLanternServiceClient(httpClient, issuer.server.URL), issuer.token(t, "admin", nil))
				for _, mutate := range []func(map[string]any){func(c map[string]any) { c["aud"] = "admin" }, func(c map[string]any) { c["iss"] = "https://unregistered.example" }, func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }} {
					if _, err := control.GetCurrentPrincipal(t.Context(), securityWireRequest(issuer.token(t, "admin", mutate), &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
						t.Fatal("API-only issuer accepted invalid signed token", err)
					}
				}
				calls := issuer.fetches.Load()
				query := url.Values{"issuer": {issuer.provider.URL}, "return": {"/security/roles"}}
				response := wireBrowserDo(t, issuer.browserRequest(t, http.MethodGet, "/auth/login?"+query.Encode(), nil, ""))
				if response.StatusCode == http.StatusFound || issuer.fetches.Load() != calls {
					t.Fatal("API-only issuer started browser login or fetched login trust")
				}
			}
			stop()
			stop = securityProvisioningStart(t, binary, env, issuer.server.URL)
			assertReady()
			if browser {
				calls := issuer.fetches.Load()
				reopened, err := browserControl.GetCurrentPrincipal(t.Context(), connect.NewRequest(&pb.GetCurrentPrincipalRequest{}))
				if err != nil {
					t.Fatal("cold App rejected the original browser cookie", err)
				}
				principal := reopened.Msg
				if !proto.Equal(principal.GetIdentity(), browserPrincipal.GetIdentity()) ||
					!proto.Equal(principal.GetExpiresAt(), browserPrincipal.GetExpiresAt()) ||
					principal.GetCsrfToken() != browserPrincipal.GetCsrfToken() ||
					!proto.Equal(principal.GetVersion().GetCurrentProfile(), browserPrincipal.GetVersion().GetCurrentProfile()) ||
					!slices.EqualFunc(principal.GetRoles(), browserPrincipal.GetRoles(), func(a, b *pb.SecurityRole) bool { return proto.Equal(a, b) }) {
					t.Fatal("cold App changed the original browser session or its authority")
				}
				native := graphv1connect.NewLanternNativeAuthServiceClient(httpClient, issuer.server.URL)
				request := connect.NewRequest(&pb.GetNativeSessionRequest{})
				request.Header().Set("Cookie", (&http.Cookie{Name: "__Host-lantern-session", Value: sessionCookie}).String())
				if _, err := native.GetNativeSession(t.Context(), request); connect.CodeOf(err) != connect.CodeUnauthenticated {
					t.Fatal("public native route accepted the browser session cookie", err)
				}
				if _, err := control.GetCurrentPrincipal(t.Context(), securityWireRequest(sessionCookie, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
					t.Fatal("public bearer route accepted the browser session cookie", err)
				}
				if issuer.fetches.Load() != calls {
					t.Fatal("reusing the browser cookie fetched provider trust")
				}
			} else {
				if _, err := control.GetCurrentPrincipal(t.Context(), securityWireRequest(issuer.token(t, "admin", nil), &pb.GetCurrentPrincipalRequest{})); err != nil {
					t.Fatal("clean restart lost provisioned identity", err)
				}
				securityProvisioningSingletonCreateState(t, graphv1connect.NewLanternServiceClient(httpClient, issuer.server.URL), issuer.token(t, "admin", nil))
			}
			stop()
			config := securityProvisioningLoad(t, input, "node-1")
			var original struct {
				Participant struct{ PPath string } `json:"participant"`
				FloorsFile  string                 `json:"floors_file"`
			}
			if err := json.Unmarshal(config.AuthorityJSON, &original); err != nil || original.Participant.PPath == "" {
				t.Fatal("generated participant state binding missing", err)
			}
			if err := os.Remove(original.Participant.PPath); err != nil {
				t.Fatal("isolated partial-state fixture could not be prepared", err)
			}
			marker := original.FloorsFile + ".state"
			var clean struct {
				Version         uint32
				Phase           string
				Cycle           uint64
				Binding, Floors [32]byte
			}
			markerRaw, err := os.ReadFile(marker)
			if err != nil || json.Unmarshal(markerRaw, &clean) != nil || clean.Phase != "CLEAN" {
				t.Fatal("clean custody record missing before deliberate partial-state damage", err)
			}
			partial := securityProvisioningSnapshot(t, root)
			if _, err := securityProvisioningCommand(t, binary, env); err == nil {
				t.Fatal("partial-state startup accepted missing custody")
			}
			if after := securityProvisioningSnapshot(t, root); !reflect.DeepEqual(partial, after) {
				// A constructor records RUNNING before opening the original
				// families. Later rejection deliberately leaves that poisoned
				// cycle in place; it cannot publish a new CLEAN checkpoint.
				dirty := clean
				markerRaw, err = os.ReadFile(marker)
				if err != nil || json.Unmarshal(markerRaw, &dirty) != nil || dirty.Phase != "RUNNING" || dirty.Cycle != clean.Cycle+1 || dirty.Version != clean.Version || dirty.Binding != clean.Binding || dirty.Floors != [32]byte{} {
					t.Fatal("partial-state refusal did not retain its fail-closed lifecycle record", err)
				}
				relative, _ := filepath.Rel(root, marker)
				delete(partial, relative)
				delete(after, relative)
				if !reflect.DeepEqual(partial, after) {
					t.Fatal("partial-state refusal erased/replaced an original family or regenerated fresh state")
				}
			}
		})
	}
	t.Run("supplied_configuration_lifecycle", func(t *testing.T) { securityProvisioningSuppliedLifecycle(t, binary) })
	t.Run("fixed_three_renewal_restart", func(t *testing.T) {
		securityProvisioningFixedCohort(t, binary)
	})
	t.Run("fixed_three_data_lease_expiry_routing", func(t *testing.T) {
		securityProvisioningDataLeaseExpiryRouting(t, binary)
	})
}

// The configured trust is supplied afresh; native history keeps grants and
// principals, while a current issuer addition does not create either one.
func securityProvisioningSuppliedLifecycle(t *testing.T, binary string) {
	t.Helper()
	adminIssuer, addedIssuer := newOIDCWireIssuer(t), newOIDCWireIssuer(t)
	root := securityProvisioningDirectory(t)
	input := securityProvisioningIntent(t, root, adminIssuer.provider.URL, 1, true, true)
	input["root_ca_pem"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: adminIssuer.provider.Certificate().Raw}))
	input["private_origins"] = map[string][]string{adminIssuer.provider.URL: {"127.0.0.1/32"}}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	env := securityProvisioningEnvironment(string(raw))
	if output, err := securityProvisioningCommand(t, binary, env, "provision-security", "--operator-directory", filepath.Join(root, "operator")); err != nil {
		t.Log(securityProvisioningDiagnostic(input))
		t.Fatalf("required-config provisioning failed: %v\n%s", err, output)
	}
	beforeInit := securityProvisioningSnapshot(t, root)
	for _, kind := range []string{"missing", "empty", "malformed"} {
		bad := securityProvisioningInvalidEnvironment(env, kind)
		if _, err := securityProvisioningCommand(t, binary, bad, "init-security"); err == nil {
			t.Fatal("initialization accepted invalid current config", kind)
		}
		if !reflect.DeepEqual(beforeInit, securityProvisioningSnapshot(t, root)) {
			t.Fatal("invalid init changed original material", kind)
		}
	}
	if output, err := securityProvisioningCommand(t, binary, env, "init-security"); err != nil {
		t.Fatalf("same JSON explicit initialization failed: %v\n%s", err, output)
	}
	address := securityProvisioningAddress(t)
	_, port, _ := net.SplitHostPort(address)
	graph := filepath.Join(t.TempDir(), "graph")
	operational := []string{"LANTERN_DATA_DIR=" + graph, "LANTERN_PORT=" + port, "LANTERN_METRICS_ADDR=", "LANTERN_BACKUP_ENABLED=false", "LANTERN_BACKUP_RESTORE_ON_START=false", "LANTERN_DRAIN_DELAY_SECONDS=0", securityProvisioningAuthorCustodyEnv(t)}
	env = append(env, operational...)
	securityProvisioningGraphAuthors(t, binary, filepath.Join(root, "operator"), []string{graph}, [][]string{env})
	origin := "http://" + address
	adminIssuer.server = &httptest.Server{URL: origin}
	addedIssuer.server = adminIssuer.server
	client := graphv1connect.NewLanternSecurityServiceClient(&http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}, origin)
	data := graphv1connect.NewLanternServiceClient(&http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}, origin)
	stop := securityProvisioningStart(t, binary, env, origin)
	adminToken := adminIssuer.token(t, "admin", nil)
	roles, err := client.ListRoles(t.Context(), securityWireRequest(adminToken, &pb.ListRolesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	users, err := client.ListUsers(t.Context(), securityWireRequest(adminToken, &pb.ListUsersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(roles.Msg.Roles) != 3 || len(users.Msg.Users) != 1 {
		t.Fatal("unexpected fresh setup policy")
	}
	// The shipping fresh seed grants separate management and data Roles.
	seedRoles := map[string]*pb.SecurityRole{}
	for _, role := range roles.Msg.Roles {
		seedRoles[role.Id] = role
	}
	if seedRoles["security_admin"] == nil || len(seedRoles["security_admin"].Rules) != 4 || seedRoles["data_admin"] == nil || len(seedRoles["data_admin"].Rules) != 2 || seedRoles["personal_user"] == nil {
		t.Fatal("fresh seed Role contract")
	}
	seedPrincipal, err := client.GetCurrentPrincipal(t.Context(), securityWireRequest(adminToken, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	assignments := users.Msg.Users[0].Assignments
	lockedManagement, removableData := false, false
	for _, assignment := range assignments {
		if assignment.RoleId == "security_admin" {
			lockedManagement = assignment.EnvOwned
		}
		if assignment.RoleId == "data_admin" {
			removableData = !assignment.EnvOwned
		}
	}
	if !lockedManagement || !removableData {
		t.Fatal("fresh seed assignment ownership")
	}
	edgePolicy, err := client.GetEdgePolicy(t.Context(), securityWireRequest(adminToken, &pb.GetEdgePolicyRequest{}))
	if err != nil || edgePolicy.Msg.Policy.Mode != pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_READ_READ {
		t.Fatal("fresh Edge RR default", err)
	}
	registration, err := client.GetRegistrationPolicy(t.Context(), securityWireRequest(adminToken, &pb.GetRegistrationPolicyRequest{}))
	if err != nil || registration.Msg.Policy.Enabled || registration.Msg.Policy.RoleId != "personal_user" {
		t.Fatal("fresh registration default", err)
	}
	for _, expiration := range []*timestamppb.Timestamp{nil, timestamppb.New(time.Now().Add(time.Hour)), timestamppb.New(time.Now().Add(time.Minute))} {
		result, err := data.PutVertex(t.Context(), securityWireRequest(adminToken, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "seed:crud", Value: &pb.Vertex_String_{String_: "seed value"}, Expiration: expiration}}))
		if err != nil || result.Msg.Outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatal("fresh admin CRUD/TTL mutation", err)
		}
	}
	if value, err := data.GetVertex(t.Context(), securityWireRequest(adminToken, &pb.GetVertexRequest{Key: "seed:crud"})); err != nil || value.Msg.Vertex.GetString_() != "seed value" || value.Msg.Vertex.Expiration == nil {
		t.Fatal("fresh admin TTL read", err)
	}
	if deleted, err := data.DeleteVertex(t.Context(), securityWireRequest(adminToken, &pb.DeleteVertexRequest{Key: "seed:crud"})); err != nil || !deleted.Msg.Existed {
		t.Fatal("fresh admin Delete", err)
	}
	if _, err := data.GetVertex(t.Context(), securityWireRequest(adminToken, &pb.GetVertexRequest{Key: "seed:crud"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatal("fresh admin Delete did not apply", err)
	}
	if _, err := data.GetVertex(t.Context(), securityWireRequest(adminToken, &pb.GetVertexRequest{Key: "sys:security:revision"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatal("data admin exposed internal namespace", err)
	}
	if _, err := data.GetServerStatus(t.Context(), securityWireRequest(adminToken, &pb.GetServerStatusRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("fresh admin acquired Operations implicitly", err)
	}
	if names, err := currentReflectionServices(t.Context(), &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}, origin, "v1", adminToken); connect.CodeOf(err) != connect.CodePermissionDenied || len(names) != 0 {
		t.Fatal("fresh admin acquired Schema implicitly", err)
	}
	// Removing the removable data assignment leaves management available, and
	// exact supplied configuration on restart must not restore that grant.
	adminIssuer.client = securityProvisioningBrowserControl(t, adminIssuer)
	if _, err := adminIssuer.applyChanges(t, t.Context(), "", []*pb.SecurityChange{{Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: seedPrincipal.Msg.Identity, RoleId: "data_admin"}}}}); err != nil {
		t.Fatal("fresh data assignment could not be removed", err)
	}
	if _, err := data.GetVertex(t.Context(), securityWireRequest(adminToken, &pb.GetVertexRequest{Key: "seed:crud"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("removed seed data grant remained effective", err)
	}
	users, err = client.ListUsers(t.Context(), securityWireRequest(adminToken, &pb.ListUsersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	addedToken := addedIssuer.token(t, "reader", nil)
	if _, err := client.GetCurrentPrincipal(t.Context(), securityWireRequest(addedToken, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated || addedIssuer.fetches.Load() != 0 {
		t.Fatal("unconfigured issuer accepted or contacted", err)
	}
	stop()
	clean := securityProvisioningSnapshot(t, root)
	for _, kind := range []string{"missing", "empty", "malformed"} {
		bad := securityProvisioningInvalidEnvironment(env, kind)
		if _, err := securityProvisioningCommand(t, binary, bad); err == nil {
			t.Fatal("restart accepted invalid current config", kind)
		}
		if !reflect.DeepEqual(clean, securityProvisioningSnapshot(t, root)) {
			t.Fatal("invalid restart changed retained native state", kind)
		}
	}
	// Exact same JSON resumes the same historical state.
	stop = securityProvisioningStart(t, binary, env, origin)
	if _, err := client.GetCurrentPrincipal(t.Context(), securityWireRequest(adminToken, &pb.GetCurrentPrincipalRequest{})); err != nil {
		t.Fatal("same supplied JSON restart lost administrator", err)
	}
	if _, err := data.PutVertex(t.Context(), securityWireRequest(adminToken, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "seed:restart"}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("same configuration restart restored removed data grant", err)
	}
	stop()
	originalIssuers := input["issuers"].([]map[string]any)
	input["issuers"] = append(append([]map[string]any(nil), originalIssuers...), map[string]any{"issuer": addedIssuer.provider.URL, "api_audience": "api", "algorithms": []string{"EdDSA"}, "human_subject_namespace_qualified": true})
	input["root_ca_pem"] = input["root_ca_pem"].(string) + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: addedIssuer.provider.Certificate().Raw}))
	input["private_origins"].(map[string][]string)[addedIssuer.provider.URL] = []string{"127.0.0.1/32"}
	addedRaw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	stop = securityProvisioningStart(t, binary, append(securityProvisioningEnvironment(string(addedRaw)), operational...), origin)
	configured, err := client.ListIssuers(t.Context(), securityWireRequest(adminToken, &pb.ListIssuersRequest{Exact: addedIssuer.provider.URL}))
	if err != nil || len(configured.Msg.Issuers) != 1 || !configured.Msg.Issuers[0].Enabled || !configured.Msg.Issuers[0].EnvOwned {
		t.Fatal("supplied issuer addition did not reach native trust", err)
	}
	afterRoles, err := client.ListRoles(t.Context(), securityWireRequest(adminToken, &pb.ListRolesRequest{}))
	if err != nil || len(afterRoles.Msg.Roles) != len(roles.Msg.Roles) {
		t.Fatal("issuer configuration created or removed Roles", err)
	}
	for _, role := range afterRoles.Msg.Roles {
		if !proto.Equal(seedRoles[role.Id], role) {
			t.Fatal("issuer configuration replaced Role", role.Id)
		}
	}
	afterUsers, err := client.ListUsers(t.Context(), securityWireRequest(adminToken, &pb.ListUsersRequest{}))
	if err != nil || len(afterUsers.Msg.Users) != 1 || !proto.Equal(users.Msg.Users[0], afterUsers.Msg.Users[0]) {
		t.Fatal("issuer configuration created a Principal or grant", err)
	}
	if _, err := client.GetCurrentPrincipal(t.Context(), securityWireRequest(addedToken, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated || addedIssuer.fetches.Load() == 0 {
		t.Fatal("configured trust was ignored or automatically enrolled subject", err)
	}
	adminIssuer.client = securityProvisioningBrowserControl(t, adminIssuer)
	identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: addedIssuer.provider.URL, Subject: "reader"}
	role := &pb.SecurityRole{Id: "added_issuer_writer", Rules: []*pb.SecurityRule{
		{Id: "read", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "added:"}},
		{Id: "write", Permission: pb.SecurityPermission_SECURITY_PERMISSION_WRITE, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "added:"}},
	}}
	if _, err := adminIssuer.applyChanges(t, t.Context(), "", []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: role}},
		{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: role.Id}}},
	}); err != nil {
		t.Fatal("explicit administrator enrollment failed", err)
	}
	if _, err := data.PutVertex(t.Context(), securityWireRequest(addedToken, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "added:proof", Value: &pb.Vertex_String_{String_: "configured profile"}}})); err != nil {
		t.Fatal("new configured API issuer unusable after explicit grant", err)
	}
	retainedUser, err := client.GetUser(t.Context(), securityWireRequest(adminToken, &pb.GetUserRequest{Identity: identity}))
	if err != nil {
		t.Fatal(err)
	}
	stop()
	// Removing a supplied issuer revokes its trust while preserving its native
	// Principal and grants. The original setup JSON cannot reset runtime policy.
	stop = securityProvisioningStart(t, binary, env, origin)
	if _, err := client.GetCurrentPrincipal(t.Context(), securityWireRequest(addedToken, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("withdrawn issuer credential remained authenticated", err)
	}
	if _, err := data.GetVertex(t.Context(), securityWireRequest(addedToken, &pb.GetVertexRequest{Key: "added:proof"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("withdrawn issuer retained data access", err)
	}
	preserved, err := client.GetUser(t.Context(), securityWireRequest(adminToken, &pb.GetUserRequest{Identity: identity}))
	if err != nil || !proto.Equal(retainedUser.Msg.User, preserved.Msg.User) {
		t.Fatal("current issuer withdrawal reset native Principal/grants", err)
	}
	preservedRoles, err := client.ListRoles(t.Context(), securityWireRequest(adminToken, &pb.ListRolesRequest{}))
	if err != nil || len(preservedRoles.Msg.Roles) != 4 {
		t.Fatal("same supplied initial setup reset later runtime Roles", err)
	}
	stop()
}

func securityProvisioningInvalidEnvironment(env []string, kind string) []string {
	result := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, "LANTERN_SECURITY_CONFIG_JSON=") {
			result = append(result, entry)
		}
	}
	switch kind {
	case "missing":
	case "empty":
		result = append(result, "LANTERN_SECURITY_CONFIG_JSON=")
	case "malformed":
		result = append(result, `LANTERN_SECURITY_CONFIG_JSON={"issuers":`)
	default:
		panic("unknown invalid input case")
	}
	return result
}

func securityProvisioningSingletonCreate(t *testing.T, data graphv1connect.LanternServiceClient, token string) {
	t.Helper()
	if _, err := data.PutVertices(t.Context(), securityWireRequest(token, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "singleton:tail", Value: &pb.Vertex_String_{String_: "tail"}},
		{Key: "singleton:head", Value: &pb.Vertex_String_{String_: "head"}},
	}})); err != nil {
		t.Fatal("generated singleton failed endpoint setup", err)
	}
	result, err := data.CreateEdges(t.Context(), securityWireRequest(token, &pb.CreateEdgesRequest{Edges: []*pb.Edge{
		{Tail: "singleton:tail", Head: "singleton:head", Weight: 2},
		{Tail: "singleton:tail", Head: "singleton:head", Weight: 4},
		{Tail: "singleton:tail", Head: "singleton:missing", Weight: 1},
	}}))
	want := []pb.CreateEdgeOutcome{pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_CREATED_AND_LIVE, pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_EDGE_EXISTS, pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_ENDPOINT_NOT_LIVE}
	if err != nil || !reflect.DeepEqual(result.Msg.GetOutcomes(), want) {
		t.Fatal("generated singleton changed existing-endpoint Create outcomes", err)
	}
	securityProvisioningSingletonCreateState(t, data, token)
}

func securityProvisioningSingletonCreateState(t *testing.T, data graphv1connect.LanternServiceClient, token string) {
	t.Helper()
	edge, err := data.GetEdge(t.Context(), securityWireRequest(token, &pb.GetEdgeRequest{Tail: "singleton:tail", Head: "singleton:head"}))
	if err != nil || edge.Msg.GetEdge().GetWeight() != 2 {
		t.Fatal("generated singleton Create overwrote an existing edge", err)
	}
	if _, err := data.GetVertex(t.Context(), securityWireRequest(token, &pb.GetVertexRequest{Key: "singleton:missing"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatal("failed existing-endpoint Create materialized an endpoint", err)
	}
}

type securityProvisioningCohort struct {
	issuer                   *oidcControlWireFixture
	root, operator           string
	environments             [][]string
	origins, graphs, metrics []string
}

func prepareSecurityProvisioningCohort(t *testing.T, binary string, withMetrics bool) securityProvisioningCohort {
	t.Helper()
	issuer := newOIDCWireIssuer(t)
	root := securityProvisioningDirectory(t)
	input, releasePeers, err := securityProvisioningReserveIntent(root, issuer.provider.URL, 3, true, true, net.Listen)
	if err != nil {
		t.Fatal("reserve original control and data listeners", err)
	}
	defer func() {
		if err := releasePeers(); err != nil {
			t.Error("release original control and data listeners", err)
		}
	}()
	count := 3
	if withMetrics {
		count += 3
	}
	addresses, releasePublic, err := reserveSecurityWireOrigins(count, net.Listen)
	if err != nil {
		t.Fatal("reserve public and metrics listeners", err)
	}
	defer func() {
		if err := releasePublic(); err != nil {
			t.Error("release public and metrics listeners", err)
		}
	}()
	input["root_ca_pem"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.provider.Certificate().Raw}))
	input["private_origins"] = map[string][]string{issuer.provider.URL: {"127.0.0.1/32"}}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	operator := filepath.Join(root, "operator")
	if output, err := securityProvisioningCommand(t, binary, securityProvisioningEnvironment(string(raw)), "provision-security", "--operator-directory", operator); err != nil {
		t.Log(securityProvisioningDiagnostic(input))
		t.Fatalf("fixed cohort provisioning failed: %v\n%s", err, output)
	}
	cohort := securityProvisioningCohort{issuer: issuer, root: root, operator: operator}
	for i := 1; i <= 3; i++ {
		ref, _ := json.Marshal(securityProvisioningNodeInput(input, fmt.Sprintf("node-%d", i)))
		env := securityProvisioningEnvironment(string(ref))
		address := strings.TrimPrefix(addresses[i-1], "https://")
		_, port, _ := net.SplitHostPort(address)
		graphDir := filepath.Join(t.TempDir(), "graph")
		metricsAddr := ""
		if withMetrics {
			metricsAddr = strings.TrimPrefix(addresses[i+2], "https://")
			cohort.metrics = append(cohort.metrics, "http://"+metricsAddr)
		}
		env = append(env, "LANTERN_DATA_DIR="+graphDir, "LANTERN_PORT="+port, "LANTERN_METRICS_ADDR="+metricsAddr, "LANTERN_BACKUP_ENABLED=false", "LANTERN_BACKUP_RESTORE_ON_START=false", "LANTERN_DRAIN_DELAY_SECONDS=0", securityProvisioningAuthorCustodyEnv(t))
		cohort.environments = append(cohort.environments, env)
		cohort.origins = append(cohort.origins, "http://"+address)
		cohort.graphs = append(cohort.graphs, graphDir)
	}
	if err := errors.Join(releasePeers(), releasePublic()); err != nil {
		t.Fatal("release reserved fixture addresses before native startup", err)
	}
	return cohort
}

func (cohort securityProvisioningCohort) initializeGraphOnly(t *testing.T, binary string) securityProvisioningAuthorGenesis {
	t.Helper()
	for _, env := range cohort.environments {
		if output, err := securityProvisioningCommand(t, binary, env, "init-security"); err != nil {
			t.Fatalf("fixed cohort initialization failed: %v\n%s", err, output)
		}
	}
	return securityProvisioningDataAuthors(t, binary, cohort.operator, cohort.graphs, cohort.environments, "graph-only")
}

func (cohort securityProvisioningCohort) start(t *testing.T, binary string) func() {
	t.Helper()
	var waits, stops []func()
	for i, env := range cohort.environments {
		wait, stop := securityProvisioningLaunch(t, binary, env, cohort.origins[i])
		waits = append(waits, wait)
		stops = append(stops, stop)
	}
	for _, wait := range waits {
		wait()
	}
	return func() {
		for _, stop := range stops {
			stop()
		}
	}
}

func securityProvisioningFixedCohort(t *testing.T, binary string) {
	t.Helper()
	publisherBinary := filepath.Join(t.TempDir(), "membershippublisher")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", publisherBinary, "./server/cmd/membershippublisher")
	build.Dir = filepath.Join("..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("same-source publisher build failed: %v\n%s", err, output)
	}
	cohort := prepareSecurityProvisioningCohort(t, binary, false)
	root, operator := cohort.root, cohort.operator
	publisherConfig, publisherState := filepath.Join(operator, "publisher.json"), filepath.Join(operator, "state.json")
	checkPublisher, stopPublisher := securityProvisioningPublisher(t, binary, publisherConfig, publisherState, "init")
	cohort.initializeGraphOnly(t, binary)
	checkGroup := func() {
		for _, origin := range cohort.origins {
			client := graphv1connect.NewLanternSecurityServiceClient(&http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}, origin)
			if _, err := client.GetCurrentPrincipal(t.Context(), securityWireRequest(cohort.issuer.token(t, "admin", nil), &pb.GetCurrentPrincipalRequest{})); err != nil {
				t.Fatal("fixed cohort lost original administrator over Connect", err)
			}
		}
	}
	stopGroup := cohort.start(t, binary)
	checkGroup()
	// One bounded real operator interval proves that both signed streams renew
	// under a live generated quorum. Only test-local files and synthetic UTC
	// are observed; no external source probing or shortened security lifetime.
	var targets []string
	previous := map[string][]byte{}
	for i := 1; i <= 3; i++ {
		for _, kind := range []string{"control", "data"} {
			target := filepath.Join(root, "trust", "nodes", fmt.Sprintf("node-%d", i), "membership", kind+".json")
			value, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			targets = append(targets, target)
			previous[target] = value
		}
	}
	renewed := false
	for deadline := time.Now().Add(75 * time.Second); time.Now().Before(deadline); {
		checkPublisher()
		renewed = true
		for _, target := range targets {
			value, err := os.ReadFile(target)
			if err != nil || bytes.Equal(value, previous[target]) {
				renewed = false
				break
			}
		}
		if renewed {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !renewed {
		t.Fatal("generated publisher did not renew every fixed control/data target within its bounded interval")
	}
	// Workers independently admit successors; the publisher's successful write
	// itself is not evidence that the current authority accepted the renewal.
	time.Sleep(1200 * time.Millisecond)
	checkGroup()
	stopGroup()
	stopPublisher()
	before := securityProvisioningSnapshot(t, root)
	renewal := filepath.Join(root, "renewal")
	if output, err := securityProvisioningCommand(t, binary, securityProvisioningEnvironment(""), "renew-security", "--operator-directory", operator, "--output", renewal, "--valid-for", "744h"); err != nil {
		t.Fatalf("fixed cohort renewal preparation failed: %v\n%s", err, output)
	}
	afterPreparation := securityProvisioningSnapshot(t, root)
	for path, digest := range before {
		if after := afterPreparation[path]; after != digest {
			t.Fatal("renewal preparation changed existing serving/operator state")
		}
	}
	var publication struct {
		PreviousConfig, NextConfig, PublisherState string
		Files                                      []struct{ Source, Target, SHA256 string }
	}
	plan, err := os.ReadFile(filepath.Join(renewal, "publication.json"))
	if err != nil || json.Unmarshal(plan, &publication) != nil {
		t.Fatal("renewal publication plan missing", err)
	}
	complete, err := os.ReadFile(filepath.Join(renewal, "COMPLETE"))
	if err != nil || strings.TrimSpace(string(complete)) != fmt.Sprintf("%x", sha256.Sum256(plan)) || publication.PreviousConfig != publisherConfig || publication.PublisherState != publisherState {
		t.Fatal("renewal publication completion mismatch", err)
	}
	for _, file := range publication.Files {
		if !strings.HasPrefix(file.Source, renewal+string(filepath.Separator)) || !strings.HasPrefix(file.Target, root+string(filepath.Separator)) {
			t.Fatal("renewal installation escaped isolated test state")
		}
		value, err := os.ReadFile(file.Source)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(value)) != file.SHA256 {
			t.Fatal("renewal candidate digest mismatch", err)
		}
		candidate := file.Target + ".test-candidate"
		if err := os.WriteFile(candidate, value, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(candidate, file.Target); err != nil {
			t.Fatal(err)
		}
	}
	if output, err := securityProvisioningCommand(t, publisherBinary, securityProvisioningEnvironment(""), "--config", publisherConfig, "--state", publisherState, "--mode", "advance-window", "--next-config", publication.NextConfig); err != nil {
		t.Fatalf("retained publisher window did not advance: %v\n%s", err, output)
	}
	checkPublisher, stopPublisher = securityProvisioningPublisher(t, binary, publication.NextConfig, publisherState, "resume")
	stopGroup = cohort.start(t, binary)
	checkPublisher()
	checkGroup()
	stopGroup()
	stopPublisher()
}

func securityProvisioningDataLeaseExpiryRouting(t *testing.T, binary string) {
	t.Helper()
	// Leave the initial control, data and D4 intervals intact while provisioning.
	// Only node 3 receives a shorter signed data lease after all Apps are ready.
	cohort := prepareSecurityProvisioningCohort(t, binary, true)
	genesis := cohort.initializeGraphOnly(t, binary)
	stop := cohort.start(t, binary)
	defer stop()
	const target = 2
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	await := func(phase string, check func() error) {
		t.Helper()
		deadline := time.NewTimer(18 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			err := check()
			if err == nil {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%s: %v: %v", phase, ctx.Err(), err)
			case <-deadline.C:
				t.Fatalf("%s: %v", phase, err)
			case <-ticker.C:
			}
		}
	}
	h2 := h2cClient()
	dataTransport := &http.Client{Transport: authIngressRoundTripper{h2.Transport}, Timeout: time.Second}
	metricsTransport := &http.Client{Transport: new(http.Transport), Timeout: time.Second}
	defer h2.CloseIdleConnections()
	defer metricsTransport.CloseIdleConnections()
	var peers []provider.PeerIdentityConfig
	var data []graphv1connect.LanternServiceClient
	var health []*grpchealth.Client
	var control []graphv1connect.LanternSecurityServiceClient
	for i, env := range cohort.environments {
		cfg, err := provider.NewConfig(env)
		if err != nil {
			t.Fatal("read original provisioned data identity", err)
		}
		peers = append(peers, provider.NewPeerPlaneConfig(cfg).Identity)
		data = append(data, graphv1connect.NewLanternServiceClient(dataTransport, cohort.origins[i]))
		health = append(health, grpchealth.NewClient(dataTransport, cohort.origins[i]))
		control = append(control, graphv1connect.NewLanternSecurityServiceClient(dataTransport, cohort.origins[i]))
	}
	leasePath, checkpointPath := peers[target].ManifestFile, peers[target].StateFile
	for _, peer := range peers[:target] {
		if peer.ManifestFile == leasePath || peer.StateFile == checkpointPath {
			t.Fatal("target does not have independent data membership delivery and custody")
		}
	}
	initial, err := os.ReadFile(leasePath)
	if err != nil {
		t.Fatal("read original signed data lease", err)
	}
	var signed struct {
		Payload peerOperatorManifest `json:"payload"`
	}
	if err := json.Unmarshal(initial, &signed); err != nil || signed.Payload.Version == 0 || len(signed.Payload.Members) != 3 ||
		!signed.Payload.ExpiresAt.After(time.Now().Add(time.Minute)) {
		t.Fatal("expected three original data identities with lease capacity for the expiry test", err)
	}
	key := securityProvisioningDataLeaseSigner(t, cohort.operator, peers[target].ExpectedOperatorKey)
	defer clear(key)
	checkpoint := func(expected []byte) error {
		raw, err := os.ReadFile(checkpointPath)
		payload, currentFormat := bytes.CutPrefix(raw, []byte("LNPMS001"))
		if err != nil || !currentFormat || !bytes.Equal(payload, expected) {
			return fmt.Errorf("signed data lease not durably selected: %v", err)
		}
		return nil
	}
	publish := func(lease peerOperatorManifest) []byte {
		t.Helper()
		raw := peerSecuritySign(t, lease, key)
		candidate := leasePath + ".test-signed-lease"
		if err := createPrivateTestFile(candidate, raw); err != nil {
			t.Fatal("stage signed data lease", err)
		}
		if err := os.Rename(candidate, leasePath); err != nil {
			t.Fatal("publish signed data lease", err)
		}
		return raw
	}
	if err := checkpoint(initial); err != nil {
		t.Fatal("original data lease missing", err)
	}

	token := cohort.issuer.token(t, "admin", nil)
	vertex := &pb.Vertex{Key: "lease:routing", Value: &pb.Vertex_String_{String_: "retained across lease expiry"},
		Expiration: timestamppb.New(time.Now().Add(time.Hour).Truncate(time.Millisecond))}
	await("original writer is ready", func() error {
		status, err := health[0].Check(ctx, &grpchealth.CheckRequest{})
		if err != nil || status.Status != grpchealth.StatusServing {
			return fmt.Errorf("original writer Health = %v, %v", status, err)
		}
		return nil
	})
	put, err := data[0].PutVertex(ctx, securityWireRequest(token, &pb.PutVertexRequest{Vertex: vertex}))
	if err != nil || put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatal("seed original data through the live App", err)
	}
	checkApp := func(i int, ready bool) error {
		// AuthCapabilities reports the independent control authority. It stays
		// ready here while the target withdraws data admission and routing.
		caps, err := control[i].GetAuthCapabilities(ctx, connect.NewRequest(&pb.GetAuthCapabilitiesRequest{}))
		if err != nil || caps.Msg.GetMode() != pb.AuthMode_AUTH_MODE_OIDC || !caps.Msg.GetReady() || caps.Msg.GetCurrentMember() != uint32(i+1) {
			return fmt.Errorf("node %d lost its independent control authority: %v", i+1, err)
		}
		healthStatus, readinessStatus := grpchealth.StatusServing, http.StatusOK
		if !ready {
			healthStatus, readinessStatus = grpchealth.StatusNotServing, http.StatusServiceUnavailable
		}
		state, err := health[i].Check(ctx, &grpchealth.CheckRequest{})
		if err != nil || state.Status != healthStatus {
			return fmt.Errorf("node %d Health = %v, %v; want %v", i+1, state, err, healthStatus)
		}
		for _, path := range []string{"/readyz", "/healthz/ready"} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, cohort.metrics[i]+path, nil)
			if err != nil {
				return err
			}
			response, err := metricsTransport.Do(req)
			if err != nil {
				return err
			}
			_ = response.Body.Close()
			if response.StatusCode != readinessStatus {
				return fmt.Errorf("node %d %s returned %d; want %d", i+1, path, response.StatusCode, readinessStatus)
			}
		}
		get, err := data[i].GetVertex(ctx, securityWireRequest(token, &pb.GetVertexRequest{Key: vertex.Key}))
		if !ready {
			if connect.CodeOf(err) != connect.CodeUnavailable {
				return fmt.Errorf("node %d admitted direct data after lease expiry: %v", i+1, err)
			}
		} else if err != nil || !proto.Equal(get.Msg.GetVertex(), vertex) {
			return fmt.Errorf("node %d did not serve the retained data value: %v", i+1, err)
		}
		return nil
	}
	checkGroup := func(targetReady bool) error {
		for i := range cohort.origins {
			if err := checkApp(i, i != target || targetReady); err != nil {
				return err
			}
		}
		return nil
	}
	privateTarget := securityProvisioningLeasePeerProbe(t, peers[0], peers[target], signed.Payload, genesis.origins[target])
	privateHealthy := securityProvisioningLeasePeerProbe(t, peers[0], peers[1], signed.Payload, genesis.origins[1])
	await("all Apps serving before the lease fault", func() error {
		return errors.Join(checkGroup(true), privateTarget(ctx), privateHealthy(ctx))
	})
	short := signed.Payload
	short.Version++
	now := time.Now().UTC().Truncate(time.Second)
	short.IssuedAt, short.ExpiresAt = now.Add(-3*time.Second), now.Add(14*time.Second)
	shortSigned := publish(short)
	await("target selected the shorter same-cohort lease before expiry", func() error {
		if !time.Now().Before(short.ExpiresAt.Add(-3 * time.Second)) {
			t.Fatal("short data lease was not observed live before its expiry margin")
		}
		return errors.Join(checkpoint(shortSigned), checkApp(target, true), privateTarget(ctx))
	})
	await("target stopped routing, public data, and private mTLS while the other Apps kept serving", func() error {
		if !time.Now().After(short.ExpiresAt) {
			return errors.New("waiting for the explicit short lease deadline")
		}
		if err := privateTarget(ctx); connect.CodeOf(err) != connect.CodeUnavailable {
			return fmt.Errorf("expired workload still admitted a new mTLS RPC: %v", err)
		}
		return errors.Join(checkpoint(shortSigned), checkGroup(false), privateHealthy(ctx))
	})
	restored := signed.Payload
	restored.Version = short.Version + 1
	restored.IssuedAt = time.Now().UTC().Truncate(time.Second).Add(-3 * time.Second)
	restoredSigned := publish(restored)
	await("new signed lease recovered the same App and retained Graph", func() error {
		return errors.Join(checkpoint(restoredSigned), checkGroup(true), privateTarget(ctx), privateHealthy(ctx))
	})
	resumed := proto.CloneOf(vertex)
	resumed.Key = "lease:resumed-author"
	put, err = data[target].PutVertex(ctx, securityWireRequest(token, &pb.PutVertexRequest{Vertex: resumed}))
	if err != nil || put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatal("restored App did not resume its existing D4 author", err)
	}
	await("healthy peer received the restored author's new write", func() error {
		get, err := data[0].GetVertex(ctx, securityWireRequest(token, &pb.GetVertexRequest{Key: resumed.Key}))
		if err != nil || !proto.Equal(get.Msg.GetVertex(), resumed) {
			return fmt.Errorf("restored author's exact value did not replicate: %v", err)
		}
		return nil
	})
}

func securityProvisioningDataLeaseSigner(t *testing.T, operator string, expected [32]byte) ed25519.PrivateKey {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(operator, "data-signing-key.pem"))
	if err != nil {
		t.Fatal("read offline fixture data operator", err)
	}
	defer clear(raw)
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) != 0 {
		t.Fatal("invalid original data operator PEM")
	}
	defer clear(block.Bytes)
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(ed25519.PrivateKey)
	if err != nil || !ok || !bytes.Equal(key.Public().(ed25519.PublicKey), expected[:]) {
		t.Fatal("operator key differs from the original public data trust", err)
	}
	return key
}

func securityProvisioningLeasePeerProbe(t *testing.T, caller, responder provider.PeerIdentityConfig, roster peerOperatorManifest, origin string) func(context.Context) error {
	t.Helper()
	member := slices.IndexFunc(roster.Members, func(m peerOperatorMember) bool { return m.Identity == responder.SelfIdentity })
	if member < 0 {
		t.Fatal("private responder is outside the signed data roster")
	}
	peer := roster.Members[member]
	cert, err := tls.LoadX509KeyPair(caller.CertFile, caller.KeyFile)
	if err != nil {
		t.Fatal("load test caller workload identity", err)
	}
	ca, err := os.ReadFile(caller.CAFile)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("load original private data trust root", err)
	}
	transport := &http.Transport{ForceAttemptHTTP2: true, DisableKeepAlives: true, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, RootCAs: roots,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) > 0 {
				leaf := state.PeerCertificates[0]
				if len(leaf.URIs) == 1 && leaf.URIs[0].String() == peer.Identity && sha256.Sum256(leaf.RawSubjectPublicKeyInfo) == peer.SPKI {
					return nil
				}
			}
			return errors.New("private TLS responder differs from the signed data roster")
		},
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := graphv1connect.NewLanternReplicationServiceClient(&http.Client{Transport: transport, Timeout: time.Second}, peer.Origin)
	domain := caller.ExpectedDomain.Digest()
	return func(ctx context.Context) error {
		request := connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: roster.Domain.NamespaceFormat,
			OriginScope: &pb.PeerStatusRequest_ResponderOriginOnly{ResponderOriginOnly: true}})
		request.Header().Set("Lantern-Peer-Domain", hex.EncodeToString(domain[:]))
		response, err := client.PeerStatus(ctx, request)
		if err == nil && (hex.EncodeToString(response.Msg.GetSelfOrigin()) != origin || response.Msg.GetRequiredSnapshotFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1) {
			return errors.New("authenticated private responder did not return its original GraphOnly identity")
		}
		return err
	}
}

func securityProvisioningAuthorCustodyEnv(t *testing.T) string {
	t.Helper()
	return "LANTERN_DATA_AUTHOR_CUSTODY_FILE=" + filepath.Join(securityProvisioningDirectory(t), "author.json")
}

// Use the operator workflow with the existing provisioned OIDC roster. These
// fixtures use the compile-time UTC source for explicit stopped activation.
func securityProvisioningGraphAuthors(t *testing.T, binary, operator string, graphs []string, environments [][]string) {
	t.Helper()
	securityProvisioningDataAuthors(t, binary, operator, graphs, environments, "graph-only")
}

type securityProvisioningAuthorGenesis struct {
	certificate, roster string
	origins             []string
}

type securityProvisioningAuthorStatus struct {
	provider.DataAuthorEnrollment
	Origin        string `json:"origin"`
	Phase         string `json:"phase"`
	Epoch         uint64 `json:"epoch"`
	Pending       bool   `json:"pending_publication"`
	Format        string `json:"format"`
	ReceiptPolicy string `json:"receipt_policy_sha256"`
	ReceiptEpoch  string `json:"receipt_epoch"`
}

func securityProvisioningAuthorCommand(t *testing.T, binary string, env []string, operation string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, append([]string{"data-author", operation}, args...)...)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) {
			t.Fatalf("data-author %s: %v\n%s", operation, err, exited.Stderr)
		}
		t.Fatalf("data-author %s: %v", operation, err)
	}
	return out
}

func securityProvisioningDataAuthors(t *testing.T, binary, operator string, graphs []string, environments [][]string, format string) securityProvisioningAuthorGenesis {
	t.Helper()
	type author struct {
		Member string `json:"member_id"`
		Origin string `json:"origin"`
		Key    string `json:"public_key"`
	}
	var plan struct {
		Domain  string                          `json:"domain_sha256"`
		Donor   string                          `json:"donor_member_id"`
		Format  string                          `json:"format"`
		Receipt *provider.DataAuthorReceiptPlan `json:"receipt,omitempty"`
		Starts  time.Time                       `json:"starts"`
		Ends    time.Time                       `json:"ends"`
		Authors []author                        `json:"authors"`
	}
	var genesis securityProvisioningAuthorGenesis
	var roster []byte
	for i, env := range environments {
		cfg, err := provider.NewConfig(env)
		if err != nil {
			t.Fatal(err)
		}
		peer := provider.NewPeerPlaneConfig(cfg)
		enrollment, err := provider.ReadDataAuthorEnrollment(peer)
		if err != nil {
			t.Fatal(err)
		}
		material, err := os.ReadFile(peer.Identity.ManifestFile)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(material)) != enrollment.RosterSHA256 {
			t.Fatal("the signed data roster changed during enrollment", err)
		}
		if i == 0 {
			roster = material
			var signed struct {
				Payload struct {
					IssuedAt  time.Time `json:"issued_at"`
					ExpiresAt time.Time `json:"expires_at"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(roster, &signed); err != nil {
				t.Fatal(err)
			}
			plan.Domain, plan.Donor, plan.Format = enrollment.DomainSHA256, enrollment.MemberID, format
			plan.Starts, plan.Ends = signed.Payload.IssuedAt, signed.Payload.ExpiresAt
		} else if !bytes.Equal(material, roster) || enrollment.DomainSHA256 != plan.Domain {
			t.Fatal("fixed cohort members disagree on the initial signed data roster")
		}
		var origin string
		if format == "receipt" {
			status := securityProvisioningAuthorCommand(t, binary, env, "status", "--target", graphs[i], "--json")
			var stopped securityProvisioningAuthorStatus
			if err := json.Unmarshal(status, &stopped); err != nil || stopped.Phase != "unenrolled" ||
				stopped.Epoch != 0 || stopped.Pending || stopped.Format != format || stopped.DomainSHA256 != enrollment.DomainSHA256 ||
				stopped.MemberID != enrollment.MemberID || stopped.PublicKey != enrollment.PublicKey {
				t.Fatal("stopped Receipt author does not match its provisioned enrollment", err)
			}
			receipt := provider.NewReceiptConfig(cfg)
			policy, err := mutationreceipt.New(mutationreceipt.Config{
				Epoch: receipt.Epoch, Retention: receipt.Retention, MaxEntries: receipt.MaxEntries, MaxBytes: uint64(receipt.MaxBytes),
			})
			if err != nil || stopped.ReceiptPolicy != fmt.Sprintf("%x", policy.PolicyFingerprint()) || stopped.ReceiptEpoch != fmt.Sprintf("%x", receipt.Epoch) {
				t.Fatal("stopped Receipt policy and epoch differ from the provisioned workload", err)
			}
			receiptPlan := provider.DataAuthorReceiptPlan{
				Epoch: stopped.ReceiptEpoch, Retention: receipt.Retention.String(),
				MaxEntries: receipt.MaxEntries, MaxBytes: receipt.MaxBytes,
			}
			if i == 0 {
				plan.Receipt = &receiptPlan
			} else if receiptPlan != *plan.Receipt {
				t.Fatal("stopped authors have different Receipt policies")
			}
			origin = stopped.Origin
		} else {
			var initialized struct {
				Origin string `json:"origin"`
			}
			output := securityProvisioningAuthorCommand(t, binary, env, "init", "--target", graphs[i], "--domain-sha256", enrollment.DomainSHA256,
				"--member-id", enrollment.MemberID, "--public-key", enrollment.PublicKey, "--json")
			if err := json.Unmarshal(output, &initialized); err != nil {
				t.Fatal("stopped initialization did not return its new Origin", err)
			}
			origin = initialized.Origin
		}
		decoded, err := hex.DecodeString(origin)
		if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != origin ||
			bytes.Equal(decoded, make([]byte, 16)) || slices.Contains(genesis.origins, origin) {
			t.Fatal("stopped initialization did not bind a distinct native Origin")
		}
		genesis.origins = append(genesis.origins, origin)
		plan.Authors = append(plan.Authors, author{Member: enrollment.MemberID, Origin: origin, Key: enrollment.PublicKey})
	}
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(operator, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	planFile := write("data-author-plan.json", raw)
	genesis.roster = write("data-author-roster.json", roster)
	proposal := securityProvisioningAuthorCommand(t, binary, environments[0], "propose-genesis", "--target", graphs[0], "--plan", planFile, "--roster", genesis.roster)
	proposalFile := write("data-author-proposal.bin", proposal)
	sign := []string{"--plan", planFile, "--roster", genesis.roster,
		"--proposal", proposalFile, "--operator-key-file", filepath.Join(operator, "data-signing-key.pem")}
	if plan.Receipt != nil {
		issuance := filepath.Join(operator, "receipt-issuance")
		if err := os.Mkdir(issuance, 0700); err != nil {
			t.Fatal("create independent Receipt issuance directory", err)
		}
		sign = append(sign, "--issuance-directory", issuance)
	}
	certificate := securityProvisioningAuthorCommand(t, binary, securityProvisioningEnvironment(""), "sign-genesis", sign...)
	genesis.certificate = write("data-author-certificate.bin", certificate)
	if format == "graph-only" {
		for i, env := range environments {
			securityProvisioningAuthorCommand(t, binary, env, "activate-genesis", "--target", graphs[i], "--certificate", genesis.certificate, "--roster", genesis.roster)
		}
	}
	return genesis
}

func securityProvisioningPublisher(t *testing.T, binary, config, state, mode string) (func(), func()) {
	t.Helper()
	// The functional Server already uses synthetic UTC. Select its explicitly
	// test-only publisher child too; the normal publisher CLI still owns the
	// advance-window operation above and keeps its production wall-clock guard.
	command := securityProvisioningOwnedCommand(t, binary, "controlled-membership-publisher", config, state, mode)
	command.Env = securityProvisioningEnvironment("")
	var logs bytes.Buffer
	command.Stdout, command.Stderr = &logs, &logs
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	joined := false
	check := func() {
		t.Helper()
		select {
		case err := <-done:
			joined = true
			t.Fatalf("operator publisher stopped before maintenance: %v\n%s", err, logs.Bytes())
		default:
		}
	}
	stop := securityProvisioningOwnedStop(t, command, done, &joined, &logs, 5*time.Second, "operator publisher failed clean stop", "operator publisher failed to join")
	t.Cleanup(stop)
	return check, stop
}

// A fixture process belongs to its bounded stop/join, including after a failed
// assertion. testing cancels t.Context before cleanup; CommandContext's default
// Kill would race that owner's graceful interrupt and erase its final evidence.
func securityProvisioningOwnedCommand(t *testing.T, binary string, args ...string) *exec.Cmd {
	t.Helper()
	return exec.Command(binary, args...)
}

func securityProvisioningOwnedStop(t *testing.T, command *exec.Cmd, done <-chan error, joined *bool, logs *bytes.Buffer, limit time.Duration, stopFailure, joinFailure string) func() {
	t.Helper()
	return func() {
		t.Helper()
		if *joined {
			return
		}
		_ = command.Process.Signal(os.Interrupt)
		select {
		case err := <-done:
			*joined = true
			if err != nil {
				t.Fatalf("%s: %v\n%s", stopFailure, err, logs.Bytes())
			}
			if t.Failed() && logs.Len() != 0 {
				t.Logf("owned process output after primary failure:\n%s", logs.Bytes())
			}
		case <-time.After(limit):
			_ = command.Process.Kill()
			<-done
			*joined = true
			t.Fatal(joinFailure)
		}
	}
}

func TestSecurityProvisioningOwnedProcessFailureCleanup(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("provisioning processes require Unix interrupt handling")
	}
	const childMarker = "security-provisioning-owned-process"
	const primaryFailure = "deliberate provisioning assertion failure"
	const retainedOutput = "owned worker completed its graceful stop"
	mode, directory := "", ""
	if n := len(os.Args); n >= 4 && os.Args[n-3] == childMarker {
		mode, directory = os.Args[n-2], os.Args[n-1]
	}
	writeMarker := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(directory, name), []byte(name+"\n"), 0600); err != nil {
			t.Fatal("owned process marker failed", err)
		}
	}
	if mode == "worker" {
		interrupts := make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt)
		writeMarker("ready")
		select {
		case <-interrupts:
			writeMarker("interrupted")
			if _, err := fmt.Fprintln(os.Stdout, retainedOutput); err != nil {
				t.Fatal("owned worker evidence write failed", err)
			}
			// Avoid testing's success output so the owner retains only this
			// fixed evidence alongside its deliberate primary failure.
			os.Exit(0)
		case <-time.After(10 * time.Second):
			t.Fatal("owned worker never received its interrupt")
		}
	}
	if mode == "owner" {
		command := securityProvisioningOwnedCommand(t, os.Args[0], "-test.run=^TestSecurityProvisioningOwnedProcessFailureCleanup$", "--", childMarker, "worker", directory)
		var logs bytes.Buffer
		command.Stdout, command.Stderr = &logs, &logs
		// Preserve any erroneous cancellation action while observing its
		// completion. This makes a regression to CommandContext deterministic:
		// its asynchronous Kill cannot lose the race to cleanup's interrupt.
		var canceled chan struct{}
		if original := command.Cancel; original != nil {
			canceled = make(chan struct{})
			command.Cancel = func() error {
				defer close(canceled)
				return original()
			}
		}
		if err := command.Start(); err != nil {
			t.Fatal("owned worker failed to start", err)
		}
		done := make(chan error, 1)
		go func() { done <- command.Wait() }()
		joined := false
		stop := securityProvisioningOwnedStop(t, command, done, &joined, &logs, 5*time.Second, "owned worker failed clean stop", "owned worker failed to join")
		t.Cleanup(func() {
			if t.Context().Err() == nil {
				t.Error("owned cleanup preceded test context cancellation")
			}
			if canceled != nil {
				select {
				case <-canceled:
				case <-time.After(5 * time.Second):
					t.Error("owned process cancellation did not settle")
				}
			}
			stop()
			writeMarker("joined")
		})
		for deadline := time.Now().Add(5 * time.Second); ; {
			if _, err := os.Stat(filepath.Join(directory, "ready")); err == nil {
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal("owned worker readiness marker failed", err)
			}
			if !time.Now().Before(deadline) {
				t.Fatal("owned worker never became ready")
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal(primaryFailure)
	}
	if mode != "" {
		t.Fatal("unknown owned process child mode")
	}
	directory = t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSecurityProvisioningOwnedProcessFailureCleanup$", "-test.v", "--", childMarker, "owner", directory)
	command.WaitDelay = time.Second
	output, err := command.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("owned failure child exceeded its bound: %v; exit=%v\n%s", ctx.Err(), err, output)
	}
	var exited *exec.ExitError
	diagnostics := regexp.MustCompile(`(?m)^[ \t]+[^\r\n]+\.go:[0-9]+: (.*)$`).FindAllSubmatch(output, -1)
	if !errors.As(err, &exited) || exited.ExitCode() != 1 || len(diagnostics) != 2 || string(diagnostics[0][1]) != primaryFailure || string(diagnostics[1][1]) != "owned process output after primary failure:" || bytes.Count(output, []byte(retainedOutput)) != 1 || bytes.Contains(output, []byte("DATA RACE")) || bytes.Contains(output, []byte("panic:")) {
		t.Fatalf("owned failure child lost its primary failure or failed cleanup: %v\n%s", err, output)
	}
	for _, name := range []string{"ready", "interrupted", "joined"} {
		value, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil || string(value) != name+"\n" {
			t.Fatalf("owned failure child did not finish %s: %v marker=%q\n%s", name, err, value, output)
		}
	}
}

func securityProvisioningBrowserControl(t *testing.T, issuer *oidcControlWireFixture) graphv1connect.LanternSecurityServiceClient {
	t.Helper()
	start := issuer.browserLoginStart(t, nil)
	response := wireBrowserDo(t, issuer.browserRequest(t, http.MethodGet, issuer.browserCallbackPath(t, start, "admin", false), start.Cookies(), ""))
	if response.StatusCode != http.StatusSeeOther {
		t.Fatal("browser bootstrap login failed", response.StatusCode)
	}
	cookies := response.Cookies()
	csrf := browserCookieValue(cookies, "__Host-lantern-csrf")
	return graphv1connect.NewLanternSecurityServiceClient(&http.Client{Transport: authWireRoundTripper{next: http.DefaultTransport, cookies: cookies, csrf: csrf}}, issuer.server.URL+"/browser")
}

func securityProvisioningBinary(t *testing.T, controlled bool, extraTags ...string) string {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native provisioning supports Linux and Darwin")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "lantern")
	args := []string{"build", "-o", binary, "./server/cmd"}
	if controlled {
		tags := append([]string{"lantern_test_time"}, extraTags...)
		args = []string{"test", "-c", "-tags=" + strings.Join(tags, ","), "-o", binary, "./server/cmd"}
	}
	command := exec.CommandContext(t.Context(), "go", args...)
	command.Dir = root
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("same-source CLI build failed: %v\n%s", err, output)
	}
	return binary
}

func securityProvisioningDirectory(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "state"), 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func securityProvisioningAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func securityProvisioningIntent(t *testing.T, root, issuer string, voters int, browser, api bool) map[string]any {
	t.Helper()
	input, err := securityProvisioningIntentWithAllocator(root, issuer, voters, browser, api, net.Listen)
	if err != nil {
		t.Fatal("reserve independent provisioning topology", err)
	}
	return input
}

func securityProvisioningIntentWithAllocator(root, issuer string, voters int, browser, api bool, listen func(string, string) (net.Listener, error)) (map[string]any, error) {
	input, release, err := securityProvisioningReserveIntent(root, issuer, voters, browser, api, listen)
	if err != nil {
		return nil, err
	}
	// Existing callers release the complete topology before returning.
	return input, release()
}

func securityProvisioningReserveIntent(root, issuer string, voters int, browser, api bool, listen func(string, string) (net.Listener, error)) (map[string]any, func() error, error) {
	origins, release, err := reserveSecurityWireOrigins(2*voters, listen)
	if err != nil {
		return nil, release, err
	}
	// The caller owns both endpoint families until its explicit release.
	profile := map[string]any{"issuer": issuer, "algorithms": []string{"EdDSA"}}
	if browser {
		profile["client_id"] = "admin"
	}
	if api {
		profile["api_audience"], profile["human_subject_namespace_qualified"] = "api", true
	}
	var nodes []map[string]string
	for i := 1; i <= voters; i++ {
		control, data := origins[2*(i-1)], origins[2*(i-1)+1]
		nodes = append(nodes, map[string]string{"name": fmt.Sprintf("node-%d", i), "control_origin": control, "control_listen": strings.TrimPrefix(control, "https://"), "data_origin": data, "data_listen": strings.TrimPrefix(data, "https://")})
	}
	return map[string]any{"material_root": filepath.Join(root, "trust"), "node": "node-1", "public_origin": "https://admin.example", "persistence_root": filepath.Join(root, "state"), "target_platform": runtime.GOOS, "tls_termination": "proxy", "trusted_proxy_ips": []string{"127.0.0.1"}, "initial_admin": map[string]string{"issuer": issuer, "subject": "admin"}, "nodes": nodes, "issuers": []map[string]any{profile}}, release, nil
}

func securityProvisioningDiagnostic(input map[string]any) string {
	nodes, ok := input["nodes"].([]map[string]string)
	if !ok {
		return "phase=provision-security-cli topology=unavailable"
	}
	controlOrigins, dataOrigins, origins := make(map[string]struct{}), make(map[string]struct{}), make(map[string]struct{})
	for _, node := range nodes {
		controlOrigins[node["control_origin"]] = struct{}{}
		dataOrigins[node["data_origin"]] = struct{}{}
		origins[node["control_origin"]], origins[node["data_origin"]] = struct{}{}, struct{}{}
	}
	// Only counts leave the helper; malformed origins or unrelated secret-bearing
	// input fields are never rendered, and cross-family duplicates stay visible.
	return fmt.Sprintf("phase=provision-security-cli nodes=%d distinct_control_origins=%d distinct_data_origins=%d distinct_origins=%d", len(nodes), len(controlOrigins), len(dataOrigins), len(origins))
}

func TestSecurityProvisioningIntentTopology(t *testing.T) {
	allocator := new(securityWirePortAllocator)
	input, err := securityProvisioningIntentWithAllocator("private-root", "https://idp.example", 3, true, true, allocator.listen)
	if err != nil {
		t.Fatal(err)
	}
	nodes := input["nodes"].([]map[string]string)
	if len(nodes) != 3 || allocator.calls != 6 || len(allocator.active) != 0 {
		t.Fatal("whole control/data topology was not allocated and released before returning")
	}
	for i, node := range nodes {
		for j, family := range []string{"control", "data"} {
			want := fmt.Sprintf("127.0.0.1:%d", 31000+2*i+j)
			if node[family+"_origin"] != "https://"+want || node[family+"_listen"] != want {
				t.Fatalf("node %d %s endpoint reused an earlier reservation", i+1, family)
			}
		}
	}
	for _, listener := range allocator.listeners {
		if listener.closeCalls != 1 {
			t.Fatalf("Close called %d times, want once", listener.closeCalls)
		}
	}
}

func TestSecurityProvisioningRetainedIntent(t *testing.T) {
	t.Run("held through provision and released once", func(t *testing.T) {
		allocator := new(securityWirePortAllocator)
		input, release, err := securityProvisioningReserveIntent("private-root", "https://idp.example", 3, true, true, allocator.listen)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := release(); err != nil {
				t.Error(err)
			}
		}()
		// Serializing the complete provisioning input must not release any
		// signed control/data endpoint before the provisioning phase ends.
		if _, err := json.Marshal(input); err != nil {
			t.Fatal(err)
		}
		if len(allocator.active) != 6 || allocator.calls != 6 {
			t.Fatal("provisioning did not retain the complete endpoint topology")
		}
		for _, listener := range allocator.listeners {
			if listener.closeCalls != 0 {
				t.Fatal("endpoint released during provisioning")
			}
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
		if err := release(); err != nil || len(allocator.active) != 0 {
			t.Fatal("retained intent release was not idempotent", err)
		}
		for _, listener := range allocator.listeners {
			if listener.closeCalls != 1 {
				t.Fatal("retained intent did not close each owned endpoint once")
			}
		}
	})
	t.Run("partial reservation failure", func(t *testing.T) {
		listenErr, closeErr := errors.New("allocate endpoint"), errors.New("close endpoint")
		allocator := &securityWirePortAllocator{failAt: 3, listenErr: listenErr, closeErr: closeErr}
		input, release, err := securityProvisioningReserveIntent("private-root", "https://idp.example", 3, true, true, allocator.listen)
		if input != nil || !errors.Is(err, listenErr) || !errors.Is(err, closeErr) || len(allocator.active) != 0 {
			t.Fatal("partial intent did not preserve allocation and cleanup errors", err)
		}
		if err := release(); err != nil {
			t.Fatal("partial failure cleanup was repeated", err)
		}
		for _, listener := range allocator.listeners {
			if listener.closeCalls != 1 {
				t.Fatal("partial intent did not close each owned endpoint once")
			}
		}
	})
	t.Run("immediate release compatibility", func(t *testing.T) {
		closeErr := errors.New("close endpoint")
		allocator := &securityWirePortAllocator{closeErr: closeErr}
		input, err := securityProvisioningIntentWithAllocator("private-root", "https://idp.example", 1, true, true, allocator.listen)
		if input == nil || !errors.Is(err, closeErr) || len(allocator.active) != 0 {
			t.Fatal("existing callers lost their immediate release or cleanup error", err)
		}
		for _, listener := range allocator.listeners {
			if listener.closeCalls != 1 {
				t.Fatal("immediate caller did not close each owned endpoint once")
			}
		}
	})
}

func TestSecurityProvisioningDiagnostic(t *testing.T) {
	secretOrigin := "https://secret-user:secret-password@127.0.0.1:31000/secret-path?secret-query#secret-fragment"
	input := map[string]any{
		"material_root": "secret-material", "issuers": "secret-credentials",
		"nodes": []map[string]string{
			{"name": "secret-node", "control_origin": secretOrigin, "data_origin": "%secret-malformed"},
			{"control_origin": "%secret-malformed", "data_origin": secretOrigin},
		},
	}
	got := securityProvisioningDiagnostic(input)
	want := "phase=provision-security-cli nodes=2 distinct_control_origins=2 distinct_data_origins=2 distinct_origins=2"
	if got != want {
		t.Fatalf("diagnostic = %q, want %q", got, want)
	}
}

func securityProvisioningEnvironment(raw string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "LANTERN_") {
			env = append(env, entry)
		}
	}
	return append(env, "LANTERN_AUTH_MODE=oidc", "LANTERN_SECURITY_CONFIG_JSON="+raw)
}

func securityProvisioningCommand(t *testing.T, binary string, env []string, args ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Env = env
	return command.CombinedOutput()
}

func securityProvisioningNodeInput(input map[string]any, node string) map[string]any {
	selected := make(map[string]any, len(input))
	for key, value := range input {
		selected[key] = value
	}
	selected["node"] = node
	return selected
}

func securityProvisioningLoad(t *testing.T, input map[string]any, node string) provider.SecurityConfig {
	t.Helper()
	raw, err := json.Marshal(securityProvisioningNodeInput(input, node))
	if err != nil {
		t.Fatal(err)
	}
	config, err := provider.LoadSecurityConfigJSON(string(raw), os.Environ())
	if err != nil {
		t.Fatal("current supplied configuration or immutable material rejected", err)
	}
	return config
}

func securityProvisioningSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(root, path)
		if info.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("nonprivate generated entry %s mode=%o", relative, info.Mode().Perm())
		}
		if entry.IsDir() {
			result[relative] = "directory"
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		result[relative] = fmt.Sprintf("%x", sha256.Sum256(raw))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func securityProvisioningStart(t *testing.T, binary string, env []string, origin string) func() {
	t.Helper()
	wait, stop := securityProvisioningLaunch(t, binary, env, origin)
	wait()
	return stop
}

// Launch the complete fixed cohort before waiting for quorum. Startup is
// intentionally unavailable while fewer than the original quorum are serving.
func securityProvisioningLaunch(t *testing.T, binary string, env []string, origin string) (func(), func()) {
	wait, stop, _ := securityProvisioningLaunchProcess(t, binary, env, origin)
	return wait, stop
}

func securityProvisioningLaunchProcess(t *testing.T, binary string, env []string, origin string) (func(), func(), *os.Process) {
	t.Helper()
	command := securityProvisioningOwnedCommand(t, binary)
	command.Env = env
	var logs bytes.Buffer
	command.Stdout, command.Stderr = &logs, &logs
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	joined := false
	stop := securityProvisioningOwnedStop(t, command, done, &joined, &logs, 10*time.Second, "controlled server failed clean shutdown", "controlled server failed to join")
	t.Cleanup(stop)
	wait := func() {
		client := &http.Client{Timeout: time.Second}
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
			select {
			case err := <-done:
				joined = true
				t.Fatalf("controlled server exited before readiness: %v\n%s", err, logs.Bytes())
			default:
			}
			request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+graphv1connect.LanternSecurityServiceGetAuthCapabilitiesProcedure, strings.NewReader("{}"))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Connect-Protocol-Version", "1")
			response, err := client.Do(request)
			if err == nil {
				var body struct {
					Ready bool `json:"ready"`
				}
				_ = json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&body)
				_ = response.Body.Close()
				if response.StatusCode == http.StatusOK && body.Ready {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		stop()
		t.Fatal("controlled server never became ready")
	}
	return wait, stop, command.Process
}

// The actual App child retains ordinary provisioning, current authorization and
// the public Connect path. Only its explicit test executable uses controlled
// loopback UTC and a private heap-control directory; this is not external Q or
// a memory-budget/performance measurement.
func TestBenchHeapAppRealWire(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("controlled native App requires Linux or Darwin")
	}
	// Finish both builds before allocating the signed endpoint topology.
	normal := securityProvisioningBinary(t, true)
	tagged := securityProvisioningBinary(t, true, "lantern_bench_heap")
	issuer := newOIDCWireIssuer(t)
	root := securityProvisioningDirectory(t)
	input, release, err := securityProvisioningReserveIntent(root, issuer.provider.URL, 1, true, true, net.Listen)
	if err != nil {
		t.Fatal("reserve controlled heap topology", err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Error("release controlled heap topology", err)
		}
	}()
	input["root_ca_pem"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.provider.Certificate().Raw}))
	input["private_origins"] = map[string][]string{issuer.provider.URL: {"127.0.0.1/32"}}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	env := securityProvisioningEnvironment(string(raw))
	operator := filepath.Join(root, "operator")
	if output, err := securityProvisioningCommand(t, tagged, env, "provision-security", "--operator-directory", operator); err != nil {
		t.Fatalf("controlled heap App provisioning failed: %v\n%s", err, output)
	}
	// Retain both families through provisioning, then release immediately
	// before the real bind. Release-to-init and later restart gaps remain.
	if err := release(); err != nil {
		t.Fatal("release controlled heap topology before initialization", err)
	}
	graph := filepath.Join(root, "graph")
	receiptEpoch := strings.Repeat("42", 16)
	env = append(env, "LANTERN_RECEIPT_MODE=restart", "LANTERN_DATA_DIR="+graph, "LANTERN_RECEIPT_EPOCH="+receiptEpoch,
		"LANTERN_RECEIPT_RETENTION=1h", "LANTERN_RECEIPT_MAX_ENTRIES=32", "LANTERN_RECEIPT_MAX_BYTES=1048576",
		"LANTERN_BACKUP_DIR="+filepath.Join(root, "backups"), "LANTERN_BACKUP_ENABLED=false", "LANTERN_BACKUP_RESTORE_ON_START=false",
		securityProvisioningAuthorCustodyEnv(t))
	if output, err := securityProvisioningCommand(t, normal, env, "init-security", "--data-author"); err != nil {
		t.Fatalf("controlled heap App initialization failed: %v\n%s", err, output)
	}
	genesis := securityProvisioningDataAuthors(t, normal, operator, []string{graph}, [][]string{env}, "receipt")
	address := securityProvisioningAddress(t)
	_, port, _ := net.SplitHostPort(address)
	origin := "http://" + address
	env = append(env, "LANTERN_PORT="+port, "LANTERN_METRICS_ADDR=", "LANTERN_DRAIN_DELAY_SECONDS=0")
	// Both executables use the same durable Graph and public Receipt epoch.
	// The first App receives the signed handoff before an ordinary restart.
	issuer.server = &httptest.Server{URL: origin}
	// A controlled-time executable without the observer tag ignores even a
	// complete test session; no production runtime setting enables this hook.
	normalDir, _ := securityProvisioningHeapSession(t, normal)
	firstEnv := append(slices.Clone(env), "LANTERN_TEST_BENCH_HEAP_DIR="+normalDir,
		"LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE="+genesis.certificate, "LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE="+genesis.roster)
	stop := securityProvisioningStart(t, normal, firstEnv, origin)
	if _, err := os.Lstat(filepath.Join(normalDir, benchheap.ReadyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("observer-free App consumed heap control input", err)
	}
	stop()

	var stopped securityProvisioningAuthorStatus
	status := securityProvisioningAuthorCommand(t, normal, env, "status", "--target", graph, "--json")
	if err := json.Unmarshal(status, &stopped); err != nil || stopped.Phase != "active" ||
		stopped.Epoch != 1 || stopped.Pending || stopped.Origin != genesis.origins[0] {
		t.Fatal("observer-free App did not settle the exact first D4 author cut", err)
	}
	directory, session := securityProvisioningHeapSession(t, tagged)
	wait, stop, process := securityProvisioningLaunchProcess(t, tagged, append(append([]string(nil), env...), "LANTERN_TEST_BENCH_HEAP_DIR="+directory), origin)
	wait()
	var ready benchheap.Ready
	securityProvisioningHeapRead(t, directory, benchheap.ReadyFile, &ready)
	if ready.Schema != benchheap.Schema || ready.Protocol != benchheap.Protocol || ready.Identity.Session != session || ready.Identity.PID != process.Pid || ready.Identity.StartNonce == session.RunNonce || ready.Identity.Validate() != nil {
		t.Fatal("heap readiness did not bind the actual App child and executable")
	}
	issuer.client = securityProvisioningBrowserControl(t, issuer)
	identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: issuer.provider.URL, Subject: "admin"}
	role := &pb.SecurityRole{Id: "heap_writer", Rules: []*pb.SecurityRule{
		{Id: "read", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "heap:"}},
		{Id: "write", Permission: pb.SecurityPermission_SECURITY_PERMISSION_WRITE, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "heap:"}},
		{Id: "receipt", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "heap:"}},
	}}
	if _, err := issuer.applyChanges(t, t.Context(), "", []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: role}}, {Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: role.Id}}}}); err != nil {
		t.Fatal("current administrator could not enroll heap wire fixture writer", err)
	}
	client := &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}
	data := graphv1connect.NewLanternServiceClient(client, origin)
	control := graphv1connect.NewLanternSecurityServiceClient(client, origin)
	token := issuer.token(t, "admin", nil)
	if _, err := control.GetCurrentPrincipal(t.Context(), securityWireRequest(token, &pb.GetCurrentPrincipalRequest{})); err != nil {
		t.Fatal("heap App lost guarded current-principal status", err)
	}
	if _, err := data.PutVertex(t.Context(), connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "heap:denied"}})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("heap observer bypassed ordinary data authentication", err)
	}
	capability, err := data.GetReceiptCapability(t.Context(), securityWireRequest(token, &pb.GetReceiptCapabilityRequest{}))
	if err != nil || !capability.Msg.GetEnabled() ||
		fmt.Sprintf("%x", capability.Msg.GetPolicy().GetDeploymentEpoch()) != receiptEpoch ||
		fmt.Sprintf("%x", capability.Msg.GetEndpoint().GetNodeId()) != genesis.origins[0] {
		t.Fatal("restarted App did not certify durable receipts for the initialized epoch and Origin", err)
	}
	securityProvisioningHeapPutReceipt(t, data, token, capability.Msg, 0x61, "heap:warmup")
	baseline := securityProvisioningHeapCut(t, directory, ready.Identity, process, "baseline", 1)
	securityProvisioningHeapPutReceipt(t, data, token, capability.Msg, 0x62, "heap:live")
	post := securityProvisioningHeapCut(t, directory, ready.Identity, process, "post", 2)
	if post.Before.Vertices != baseline.Before.Vertices+1 || post.Before.Public.Begun <= baseline.Before.Public.Begun {
		t.Fatal("App observer was not connected to the serving graph and public lifecycle")
	}
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/debug/pprof/heap", nil)
	response, err := client.Do(request)
	if err == nil {
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Fatal("private observer made a public profiling endpoint reachable", response.StatusCode)
		}
	} else {
		// CurrentOutput cannot authorize an unregistered HTTP route, so its
		// ErrAbortHandler refusal is an HTTP/2 INTERNAL_ERROR stream reset.
		// Accept that exact refusal, not an arbitrary network failure.
		var streamError http2.StreamError
		if !errors.As(err, &streamError) || streamError.Code != http2.ErrCodeInternal {
			t.Fatal("unexpected public profiling refusal", err)
		}
	}
	if _, err := control.GetCurrentPrincipal(t.Context(), securityWireRequest(token, &pb.GetCurrentPrincipalRequest{})); err != nil {
		t.Fatal("profiling refusal disrupted the guarded App", err)
	}
	stop()
}

func securityProvisioningHeapPutReceipt(t *testing.T, data graphv1connect.LanternServiceClient, token string, capability *pb.GetReceiptCapabilityResponse, seed byte, key string) {
	t.Helper()
	var epoch mutationreceipt.Epoch
	if len(capability.GetPolicy().GetDeploymentEpoch()) != len(epoch) || capability.GetEndpoint() == nil {
		t.Fatal("App receipt capability lacks exact epoch/endpoint")
	}
	copy(epoch[:], capability.GetPolicy().GetDeploymentEpoch())
	id, err := mutationreceipt.NewID(epoch, time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second), [24]byte{seed})
	if err != nil {
		t.Fatal(err)
	}
	request := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: "wire"}}}, ReceiptContext: &pb.MutationReceiptContext{OperationIds: [][]byte{id.Bytes()}, LogicalCallId: bytes.Repeat([]byte{seed}, 16), Endpoint: proto.Clone(capability.GetEndpoint()).(*pb.ReceiptEndpoint)}}
	result, err := data.PutVertices(t.Context(), securityWireRequest(token, request))
	if err != nil || len(result.Msg.GetOutcomes()) != 1 || result.Msg.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatal("tagged App did not execute guarded canonical receipt Put", err)
	}
	status, err := data.GetReceiptStatus(t.Context(), securityWireRequest(token, &pb.GetReceiptStatusRequest{OperationId: id.Bytes()}))
	if err != nil || status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED || !bytes.Equal(status.Msg.GetStatus().GetOperationId(), id.Bytes()) || status.Msg.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatal("tagged App receipt status did not confirm its original Put", err)
	}
}

func securityProvisioningHeapSession(t *testing.T, binary string) (string, benchheap.Session) {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	// Source/image/CID labels are deliberately synthetic test inputs. This test
	// proves live hook composition, not image/source qualification by a build owner.
	session := benchheap.Session{Schema: benchheap.Schema, Protocol: benchheap.Protocol, RunNonce: strings.Repeat("1", 64), SourceCommit: strings.Repeat("2", 40), SourceTree: strings.Repeat("3", 40), ImageID: "sha256:" + strings.Repeat("4", 64), ContainerID: strings.Repeat("5", 64), BinarySHA256: fmt.Sprintf("%x", sha256.Sum256(contents)), UID: os.Geteuid()}
	securityProvisioningHeapWrite(t, directory, benchheap.SessionFile, session)
	return directory, session
}

func securityProvisioningHeapWrite(t *testing.T, directory, name string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > benchheap.MaxInputBytes {
		t.Fatal("invalid bounded heap test input", err)
	}
	file, err := os.OpenFile(filepath.Join(directory, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.Write(raw)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		t.Fatal(err)
	}
}

func securityProvisioningHeapRead(t *testing.T, directory, name string, value any) {
	t.Helper()
	for deadline := time.Now().Add(benchheap.ControllerBudget); time.Now().Before(deadline); {
		path := filepath.Join(directory, name)
		info, err := os.Lstat(path)
		if err == nil {
			if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > benchheap.MaxOutputBytes {
				t.Fatal("heap App output was not a bounded private regular file", name)
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			raw, readErr := io.ReadAll(io.LimitReader(file, benchheap.MaxOutputBytes+1))
			if err := errors.Join(readErr, file.Close()); err != nil {
				t.Fatal(err)
			}
			if benchheap.Decode(raw, value, benchheap.MaxOutputBytes) != nil {
				t.Fatal("invalid bounded heap App output", name)
			}
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(benchheap.PollInterval)
	}
	t.Fatal("heap App output did not complete within its controller budget", name)
}

func securityProvisioningHeapCut(t *testing.T, directory string, identity benchheap.Identity, process *os.Process, phase string, ordinal int) benchheap.Completion {
	t.Helper()
	request := benchheap.Request{Schema: benchheap.Schema, Protocol: benchheap.Protocol, Identity: identity, Phase: phase, Ordinal: ordinal, CutNonce: strings.Repeat(fmt.Sprint(ordinal+5), 64), ExpectedReceipts: int64(ordinal)}
	if err := request.Validate(identity, ordinal); err != nil {
		t.Fatal(err)
	}
	securityProvisioningHeapWrite(t, directory, benchheap.RequestFile(phase), request)
	signal, err := benchheap.Signal()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Signal(signal); err != nil {
		t.Fatal(err)
	}
	var result benchheap.Completion
	securityProvisioningHeapRead(t, directory, benchheap.CompletionFile(phase), &result)
	if result.Schema != benchheap.Schema || result.Protocol != benchheap.Protocol || result.Request != request || result.Status != benchheap.StatusComplete || result.Reason != "" || len(result.Collections) != 2 || !benchheap.NativeIdle(result.Before) || !benchheap.NativeEqual(result.Before, result.After) || !benchheap.MemoryCoherent(result.Memory) || result.Collections[1].After.NumForcedGC-result.Collections[0].Before.NumForcedGC != 2 {
		t.Fatal("heap App cut did not finish exactly two bracketed collections", result.Status, result.Reason)
	}
	for _, collection := range result.Collections {
		if !benchheap.MemoryCoherent(collection.Before) || !benchheap.MemoryCoherent(collection.After) || collection.After.NumGC <= collection.Before.NumGC || collection.After.NumForcedGC-collection.Before.NumForcedGC != 1 || collection.ReturnedNS < collection.StartedNS {
			t.Fatal("heap App did not retain coherent immediate collection observations")
		}
	}
	if result.Memory != result.Collections[1].After {
		t.Fatal("heap App memory did not come from the second collection")
	}
	return result
}
