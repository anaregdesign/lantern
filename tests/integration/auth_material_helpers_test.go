package integration_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/provider"
)

type authorityWireMaterialMetadata struct {
	Profile        struct{ Generation [16]byte }          `json:"profile"`
	ProfileBinding string                                 `json:"profile_binding"`
	InitialAdmin   provider.SecurityMaterialAdministrator `json:"initial_admin"`
	Nodes          []struct {
		AuthorityFile string `json:"authority_file"`
	} `json:"nodes"`
}

// One explicit test-operator declaration feeds both the independent original
// bootstrap and every current startup input. It is never read from native state.
type authorityWireSeedIssuer struct {
	ConfigRevision                 uint64   `json:"config_revision"`
	EnvOwned                       bool     `json:"env_owned"`
	URL                            string   `json:"url"`
	Enabled                        bool     `json:"enabled"`
	ClientID                       string   `json:"client_id"`
	APIAudience                    string   `json:"api_audience"`
	RedirectURI                    string   `json:"redirect_uri"`
	Algorithms                     []string `json:"algorithms"`
	HumanSubjectNamespaceQualified bool     `json:"human_subject_namespace_qualified"`
}

func newAuthorityWireSeedIssuer(issuer string, humanQualified bool) *authorityWireSeedIssuer {
	callback := sha256.Sum256([]byte(issuer))
	return &authorityWireSeedIssuer{ConfigRevision: 1, EnvOwned: true, URL: issuer, Enabled: true,
		ClientID: "admin", APIAudience: "api", RedirectURI: fmt.Sprintf("https://admin.example/auth/callback/%x", callback),
		Algorithms: []string{"EdDSA"}, HumanSubjectNamespaceQualified: humanQualified}
}

func (issuer *authorityWireSeedIssuer) currentInput() map[string]any {
	// Historical revision/ownership and derived callback paths are not public
	// setup fields. The production parser derives and validates them normally.
	return map[string]any{"issuer": issuer.URL, "enabled": issuer.Enabled, "client_id": issuer.ClientID,
		"api_audience": issuer.APIAudience, "algorithms": append([]string(nil), issuer.Algorithms...),
		"human_subject_namespace_qualified": issuer.HumanSubjectNamespaceQualified}
}

type authorityWireMaterialNode struct {
	Name          string `json:"name"`
	ControlOrigin string `json:"control_origin"`
	DataOrigin    string `json:"data_origin"`
	ControlListen string `json:"control_listen"`
	DataListen    string `json:"data_listen"`
}

type authorityWirePublisher struct {
	Version            uint32
	End, CleanupBy     time.Time
	Interval, Lifetime time.Duration
	Streams            []authorityWirePublisherStream
}

type authorityWirePublisherStream struct {
	Kind, KeyFile, RootsFile string
	Initial                  []byte
	Targets, Certificates    []string
}

// Reserve public sockets before the independently exported CONTROL topology.
// The callback may export that topology or release an old CONTROL owner; it
// cannot run until every selected public server already owns its exact socket.
// No private-listener adoption or outgoing ephemeral-port exclusion is claimed.
func prepareCurrentGatePublicServers(count int, allocate func(int) (*httptest.Server, error), beforeControl func() error) (_ []*httptest.Server, release func(), err error) {
	var owned []*httptest.Server
	release = sync.OnceFunc(func() {
		for _, server := range owned {
			if server.Config != nil {
				server.Close()
			} else if server.Listener != nil {
				_ = server.Listener.Close()
			}
		}
	})
	complete := false
	defer func() {
		if !complete {
			release()
		}
	}()
	if count < 1 || allocate == nil || beforeControl == nil {
		return nil, release, errors.New("invalid current public reservation")
	}
	for id := 1; id <= count; id++ {
		server, allocateErr := allocate(id)
		if server != nil {
			owned = append(owned, server)
		}
		if allocateErr != nil {
			return nil, release, fmt.Errorf("reserve current public server %d: %w", id, allocateErr)
		}
		if server == nil || server.Listener == nil || server.Config == nil {
			return nil, release, fmt.Errorf("missing current public server %d", id)
		}
	}
	if err := beforeControl(); err != nil {
		return nil, release, err
	}
	complete = true
	return append([]*httptest.Server(nil), owned...), release, nil
}

func newCurrentGatePublicServer(id int, serving *nativeFixtureServingOptions, listen func(string, string) (net.Listener, error)) (*httptest.Server, error) {
	server := httptest.NewUnstartedServer(nil)
	if serving == nil || id != 1 {
		return server, nil
	}
	// This fixed physical/native public socket, including its replacement of
	// httptest's unused socket, is owned before CONTROL export as well.
	if err := server.Listener.Close(); err != nil {
		return server, err
	}
	listener, err := listen("tcp4", fmt.Sprintf("0.0.0.0:%d", serving.ListenPort))
	if err != nil {
		return server, fmt.Errorf("selected native TLS listener unavailable: %w", err)
	}
	server.Listener = listener
	return server, nil
}

func reserveSecurityWireOrigins(count int, listen func(string, string) (net.Listener, error)) ([]string, func() error, error) {
	var listeners []net.Listener
	release := func() error {
		owned := listeners
		listeners = nil
		var result error
		for i, listener := range owned {
			if err := listener.Close(); err != nil {
				result = errors.Join(result, fmt.Errorf("close independent security endpoint %d: %w", i+1, err))
			}
		}
		return result
	}
	origins := make([]string, 0, count)
	for i := 0; i < count; i++ {
		listener, err := listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, release, errors.Join(fmt.Errorf("reserve independent security endpoint %d: %w", i+1, err), release())
		}
		listeners = append(listeners, listener)
		origins = append(origins, "https://"+listener.Addr().String())
	}
	return origins, release, nil
}

// This is an independent operator fixture producer. It preserves the complete
// historical authority Image and keys, and supplies the same public material
// format that an independently provisioned deployment must satisfy.
func prepareAuthorityWireSecurityMaterial(t *testing.T, dir string) {
	t.Helper()
	prepareAuthorityWireSecurityMaterialWithDataOperator(t, dir, "")
}

func prepareAuthorityWireSecurityMaterialWithDataOperator(t *testing.T, dir, dataOperatorFile string) {
	t.Helper()
	metadata := readAuthorityWireMaterialMetadata(t, dir)
	materialRoot := filepath.Join(dir, "identity")
	if err := os.Mkdir(materialRoot, 0700); err != nil {
		t.Fatal("create-only independent identity material", err)
	}
	if err := os.Mkdir(filepath.Join(materialRoot, "nodes"), 0700); err != nil {
		t.Fatal(err)
	}
	var publisher *authorityWirePublisher
	var public ed25519.PublicKey
	var signing ed25519.PrivateKey
	var publicPEM, dataManifest []byte
	manifest := peerOperatorManifest{Version: 1, CohortRevision: 1, Domain: peerOperatorDomain{NamespaceFormat: "namespaced-v1", AuthMode: "oidc", SecurityGeneration: metadata.Profile.Generation, CurrentProfile: metadata.ProfileBinding}}
	publisherRaw, err := os.ReadFile(filepath.Join(dir, "publisher.json"))
	if err == nil {
		if dataOperatorFile != "" {
			t.Fatal("stopped Receipt authoring requires the independent original data operator")
		}
		publisher = new(authorityWirePublisher)
		if json.Unmarshal(publisherRaw, publisher) != nil || len(publisher.Streams) != 2 {
			t.Fatal("complete original operator publication required")
		}
		for _, stream := range publisher.Streams {
			if stream.Kind == "data" {
				dataManifest = stream.Initial
			}
		}
		var envelope struct {
			Payload peerOperatorManifest `json:"payload"`
		}
		if len(dataManifest) == 0 || json.Unmarshal(dataManifest, &envelope) != nil {
			t.Fatal("original signed data topology required")
		}
		manifest = envelope.Payload
		publicPEM, err = os.ReadFile(filepath.Join(dir, "data-operator.pub"))
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode(publicPEM)
		if block == nil {
			t.Fatal("original data verification key required")
		}
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		var ok bool
		public, ok = key.(ed25519.PublicKey)
		if err != nil || !ok {
			t.Fatal("original data verification key invalid", err)
		}
	} else if os.IsNotExist(err) {
		public, signing, err = ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		defer clear(signing)
		publicDER, err := x509.MarshalPKIXPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		publicPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})
		if _, err := rand.Read(manifest.Domain.Deployment[:]); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Fatal(err)
	}
	operator, err := os.ReadFile(filepath.Join(dir, "control-operator.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(operator)
	operatorDigest := sha256.Sum256(operator)
	var cursor [32]byte
	if _, err := rand.Read(cursor[:]); err != nil {
		t.Fatal(err)
	}
	cdc, _ := json.Marshal(map[string]any{"enabled": true, "current_version": 1, "keys": []any{map[string]any{"version": 1, "key": hex.EncodeToString(cursor[:])}}})
	clear(cursor[:])
	type originalAuthority struct {
		Membership struct {
			Self         peerOperatorMember `json:"self"`
			ManifestFile string             `json:"manifest_file"`
		} `json:"membership"`
		Listen      string                 `json:"listen_address"`
		Floors      string                 `json:"floors_file"`
		Participant struct{ PPath string } `json:"participant"`
	}
	originals := make([]originalAuthority, len(metadata.Nodes))
	materialNodes := make([]provider.SecurityMaterialNode, len(metadata.Nodes))
	var dataOrigins []string
	if publisher == nil {
		var release func() error
		dataOrigins, release, err = reserveSecurityWireOrigins(len(metadata.Nodes), net.Listen)
		if err != nil {
			t.Fatal(err)
		}
		// Keep the entire independent topology reserved while all node material
		// is written; sequential close/reallocate can reuse an earlier port.
		defer func() {
			if err := release(); err != nil {
				t.Fatal("release independent security endpoints", err)
			}
		}()
	}
	for i := range metadata.Nodes {
		name := fmt.Sprintf("node-%d", i+1)
		raw, err := os.ReadFile(filepath.Join(dir, name, "authority.json"))
		if err != nil || json.Unmarshal(raw, &originals[i]) != nil {
			t.Fatal("original authority input", err)
		}
		member := originals[i].Membership.Self
		if publisher == nil {
			member.Origin = dataOrigins[i]
			manifest.Members = append(manifest.Members, member)
		} else {
			found := false
			for _, original := range manifest.Members {
				if original.Identity == member.Identity && original.ID == member.ID && original.SPKI == member.SPKI {
					member, found = original, true
					break
				}
			}
			if !found {
				t.Fatal("original control/data workload identity drift")
			}
		}
		materialNodes[i] = provider.SecurityMaterialNode{Name: name, ControlOrigin: originals[i].Membership.Self.Origin, DataOrigin: member.Origin}
		control, err := os.ReadFile(originals[i].Membership.ManifestFile)
		var envelope struct {
			Payload struct {
				IssuedAt  time.Time `json:"issued_at"`
				ExpiresAt time.Time `json:"expires_at"`
			} `json:"payload"`
		}
		if err != nil || json.Unmarshal(control, &envelope) != nil {
			t.Fatal("original control manifest", err)
		}
		if i == 0 && publisher == nil {
			manifest.IssuedAt, manifest.ExpiresAt = envelope.Payload.IssuedAt, envelope.Payload.ExpiresAt
			roots, err := os.ReadFile(filepath.Join(dir, name, "roots.pem"))
			if err != nil {
				t.Fatal(err)
			}
			manifest.Domain.TrustDigest = sha256.Sum256(roots)
		} else if !manifest.IssuedAt.Equal(envelope.Payload.IssuedAt) || !manifest.ExpiresAt.Equal(envelope.Payload.ExpiresAt) {
			t.Fatal("original fixed cohort manifest interval drift")
		}
	}
	if publisher == nil {
		dataManifest = peerSecuritySign(t, manifest, signing)
		if dataOperatorFile != "" {
			encoded, err := x509.MarshalPKCS8PrivateKey(signing)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(encoded)
			key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded})
			defer clear(key)
			if err := createPrivateTestFile(dataOperatorFile, key); err != nil {
				t.Fatal("store the offline fixture data operator", err)
			}
		}
	}
	peerPin, _ := json.Marshal(map[string]any{"domain": manifest.Domain, "members": manifest.Members, "verification_key": public})
	for i, original := range originals {
		name := materialNodes[i].Name
		nodeDir := filepath.Join(materialRoot, "nodes", name)
		for _, path := range []string{nodeDir, filepath.Join(nodeDir, "membership")} {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := os.ReadFile(filepath.Join(dir, name, "authority.json"))
		var authority map[string]json.RawMessage
		if err != nil || json.Unmarshal(raw, &authority) != nil {
			t.Fatal(err)
		}
		var membership map[string]json.RawMessage
		if err := json.Unmarshal(authority["membership"], &membership); err != nil {
			t.Fatal(err)
		}
		membership["manifest_file"], _ = json.Marshal(filepath.Join(nodeDir, "membership", "control.json"))
		authority["membership"], _ = json.Marshal(membership)
		raw, _ = json.Marshal(authority)
		var peer provider.SecurityPeerMaterial
		if err := json.Unmarshal(peerPin, &peer); err != nil {
			t.Fatal(err)
		}
		state := filepath.Dir(original.Participant.PPath)
		peer.Identity, peer.State = original.Membership.Self.Identity, filepath.Join(state, "data-membership")
		peer.Certificate, peer.Key, peer.Roots = filepath.Join(nodeDir, "workload.pem"), filepath.Join(nodeDir, "workload-key.pem"), filepath.Join(nodeDir, "roots.pem")
		peer.OperatorKey, peer.Manifest = filepath.Join(nodeDir, "data-operator.pem"), filepath.Join(nodeDir, "membership", "data.json")
		document := provider.SecurityMaterial{Version: 1, Node: name, TargetPlatform: runtime.GOOS, Nodes: materialNodes, InitialAdmin: metadata.InitialAdmin,
			StatePaths: provider.SecurityMaterialStatePaths{PersistenceRoot: filepath.Join(dir, "state"), Directory: state, CustodyDirectory: filepath.Dir(original.Floors)},
			Authority:  raw, CDC: cdc, Peer: peer, SnapshotSpool: provider.GraphSnapshotSpoolConfig{Directory: filepath.Join(state, "snapshot-spool"), MaxDiskBytes: 128 << 20, MaxFrameBytes: 32 << 20}}
		documentRaw, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		for source, target := range map[string]string{"cert.pem": "workload.pem", "tls.key": "workload-key.pem", "roots.pem": "roots.pem", "membership.signed": "membership/control.json"} {
			value, err := os.ReadFile(filepath.Join(dir, name, source))
			if err != nil {
				t.Fatal(err)
			}
			if err := createPrivateTestFile(filepath.Join(nodeDir, target), value); err != nil {
				t.Fatal(err)
			}
		}
		for target, value := range map[string][]byte{"identity.json": documentRaw, "data-operator.pem": publicPEM, "membership/data.json": dataManifest} {
			if err := createPrivateTestFile(filepath.Join(nodeDir, target), value); err != nil {
				t.Fatal(err)
			}
		}
		complete, err := provider.SecurityMaterialCompletion(documentRaw, operatorDigest, operator)
		if err != nil {
			t.Fatal(err)
		}
		if err := createPrivateTestFile(filepath.Join(nodeDir, "COMPLETE"), complete); err != nil {
			t.Fatal(err)
		}
	}
	if publisher != nil {
		for i := range publisher.Streams {
			stream := &publisher.Streams[i]
			if stream.Kind != "control" && stream.Kind != "data" || len(stream.Targets) != len(materialNodes) || len(stream.Certificates) != len(materialNodes) {
				t.Fatal("original operator topology mismatch")
			}
			for j, node := range materialNodes {
				dir := filepath.Join(materialRoot, "nodes", node.Name)
				stream.Targets[j], stream.Certificates[j] = filepath.Join(dir, "membership", stream.Kind+".json"), filepath.Join(dir, "workload.pem")
			}
			stream.RootsFile = filepath.Join(materialRoot, "nodes", materialNodes[0].Name, "roots.pem")
		}
		updated, err := json.Marshal(publisher)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "publisher.json"), updated, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func readAuthorityWireMaterialMetadata(t *testing.T, dir string) authorityWireMaterialMetadata {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "provision.json"))
	var metadata authorityWireMaterialMetadata
	if err != nil || json.Unmarshal(raw, &metadata) != nil || len(metadata.Nodes) == 0 || metadata.ProfileBinding == "" || metadata.InitialAdmin.Issuer == "" || metadata.InitialAdmin.Subject == "" {
		t.Fatal("complete independent original material metadata required", err)
	}
	return metadata
}

func loadAuthorityWireSecurityConfig(t *testing.T, dir string, node int, providerURL, rootCAPEM string, configure ...func(map[string]any)) provider.SecurityConfig {
	t.Helper()
	current, nodes := authorityWireSecurityJSON(t, dir, node, providerURL, rootCAPEM, configure...)
	config, err := provider.LoadSecurityConfigJSON(string(current), os.Environ())
	if err != nil {
		t.Log(authorityWireMaterialDiagnostic(node, nodes))
		t.Fatal("same-input independent material validation", err)
	}
	return config
}

func authorityWireSecurityJSON(t *testing.T, dir string, node int, providerURL, rootCAPEM string, configure ...func(map[string]any)) ([]byte, []provider.SecurityMaterialNode) {
	t.Helper()
	metadata := readAuthorityWireMaterialMetadata(t, dir)
	name := fmt.Sprintf("node-%d", node)
	materialRoot := filepath.Join(dir, "identity")
	raw, err := os.ReadFile(filepath.Join(materialRoot, "nodes", name, "identity.json"))
	var document provider.SecurityMaterial
	if err != nil || json.Unmarshal(raw, &document) != nil || len(document.Nodes) != len(metadata.Nodes) {
		t.Fatal("complete original identity material required", err)
	}
	if !strings.Contains(rootCAPEM, "-----BEGIN CERTIFICATE-----") {
		value, err := os.ReadFile(rootCAPEM)
		if err != nil {
			t.Fatal(err)
		}
		rootCAPEM = string(value)
	}
	nodes := make([]authorityWireMaterialNode, len(document.Nodes))
	for i, endpoint := range document.Nodes {
		raw, err := os.ReadFile(filepath.Join(dir, endpoint.Name, "authority.json"))
		var original struct {
			Listen string `json:"listen_address"`
		}
		if err != nil || json.Unmarshal(raw, &original) != nil {
			t.Fatal(err)
		}
		data, err := url.Parse(endpoint.DataOrigin)
		if err != nil {
			t.Fatal(err)
		}
		nodes[i] = authorityWireMaterialNode{Name: endpoint.Name, ControlOrigin: endpoint.ControlOrigin, DataOrigin: endpoint.DataOrigin, ControlListen: original.Listen, DataListen: data.Host}
	}
	input := map[string]any{"public_origin": "https://admin.example", "material_root": materialRoot, "persistence_root": document.StatePaths.PersistenceRoot, "node": name, "target_platform": runtime.GOOS,
		"tls_termination": "proxy", "trusted_proxy_ips": []string{"127.0.0.1"}, "initial_admin": metadata.InitialAdmin, "nodes": nodes, "issuers": []any{}, "root_ca_pem": rootCAPEM,
		"private_origins": map[string][]string{providerURL: {"127.0.0.1/32"}}}
	for _, apply := range configure {
		if apply != nil {
			apply(input)
		}
	}
	current, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	return current, document.Nodes
}

func authorityWireMaterialDiagnostic(node int, nodes []provider.SecurityMaterialNode) string {
	controlOrigins, dataOrigins := make(map[string]struct{}), make(map[string]struct{})
	for _, endpoint := range nodes {
		controlOrigins[endpoint.ControlOrigin] = struct{}{}
		dataOrigins[endpoint.DataOrigin] = struct{}{}
	}
	// Count original origin identities without rendering URLs. Even malformed
	// userinfo, paths, queries or fragments cannot enter this diagnostic.
	return fmt.Sprintf("phase=load-security-config-json node=%d material_nodes=%d distinct_control_origins=%d distinct_data_origins=%d", node, len(nodes), len(controlOrigins), len(dataOrigins))
}

type securityWirePortAllocator struct {
	active    map[int]bool
	listeners []*securityWirePortListener
	calls     int
	failAt    int
	listenErr error
	closeErr  error
}

func (allocator *securityWirePortAllocator) listen(network, address string) (net.Listener, error) {
	if network != "tcp" || address != "127.0.0.1:0" {
		return nil, errors.New("unexpected independent endpoint allocation")
	}
	allocator.calls++
	if allocator.calls == allocator.failAt {
		return nil, allocator.listenErr
	}
	if allocator.active == nil {
		allocator.active = make(map[int]bool)
	}
	port := 31000
	for allocator.active[port] {
		port++
	}
	allocator.active[port] = true
	listener := &securityWirePortListener{allocator: allocator, port: port, closeErr: allocator.closeErr}
	allocator.listeners = append(allocator.listeners, listener)
	return listener, nil
}

type securityWirePortListener struct {
	allocator  *securityWirePortAllocator
	port       int
	closeCalls int
	closeErr   error
}

func (listener *securityWirePortListener) Accept() (net.Conn, error) {
	return nil, net.ErrClosed
}

func (listener *securityWirePortListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: listener.port}
}

func (listener *securityWirePortListener) Close() error {
	listener.closeCalls++
	delete(listener.allocator.active, listener.port)
	return listener.closeErr
}

func TestReserveSecurityWireOrigins(t *testing.T) {
	t.Run("HeldUntilRelease", func(t *testing.T) {
		allocator := new(securityWirePortAllocator)
		origins, release, err := reserveSecurityWireOrigins(3, allocator.listen)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := release(); err != nil {
				t.Error(err)
			}
		}()
		for i, origin := range origins {
			if want := fmt.Sprintf("https://127.0.0.1:%d", 31000+i); origin != want {
				t.Fatalf("origin %d = %q, want %q", i, origin, want)
			}
			if allocator.listeners[i].closeCalls != 0 {
				t.Fatal("endpoint released before material construction completed")
			}
		}
		if len(origins) != 3 || len(allocator.active) != 3 {
			t.Fatal("complete independent topology was not held")
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
		if err := release(); err != nil || len(allocator.active) != 0 {
			t.Fatal("idempotent release", err)
		}
		for _, listener := range allocator.listeners {
			if listener.closeCalls != 1 {
				t.Fatalf("Close called %d times, want once", listener.closeCalls)
			}
		}
		// This allocator immediately reuses freed ports, making early Close
		// deterministically produce duplicate origins instead of relying on OS luck.
		reused, err := allocator.listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if reused.Addr().String() != "127.0.0.1:31000" {
			t.Error("allocator did not reuse the freed endpoint")
		}
		if err := reused.Close(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("PartialFailure", func(t *testing.T) {
		listenErr, closeErr := errors.New("allocation failed"), errors.New("close failed")
		allocator := &securityWirePortAllocator{failAt: 3, listenErr: listenErr, closeErr: closeErr}
		origins, release, err := reserveSecurityWireOrigins(3, allocator.listen)
		if origins != nil || !errors.Is(err, listenErr) || !errors.Is(err, closeErr) {
			t.Fatalf("allocation and cleanup errors were not preserved: %v", err)
		}
		if allocator.calls != 3 || len(allocator.listeners) != 2 {
			t.Fatal("unexpected partial allocation")
		}
		if err := release(); err != nil {
			t.Fatal("already attempted closes must not repeat", err)
		}
		for _, listener := range allocator.listeners {
			if listener.closeCalls != 1 {
				t.Fatalf("Close called %d times after allocation failure, want once", listener.closeCalls)
			}
		}
	})
	t.Run("ReleaseFailure", func(t *testing.T) {
		closeErr := errors.New("close failed")
		allocator := &securityWirePortAllocator{closeErr: closeErr}
		_, release, err := reserveSecurityWireOrigins(3, allocator.listen)
		if err != nil {
			t.Fatal(err)
		}
		if err := release(); !errors.Is(err, closeErr) {
			t.Fatalf("cleanup error was not preserved: %v", err)
		}
		if err := release(); err != nil {
			t.Fatal("already attempted closes must not repeat", err)
		}
		for _, listener := range allocator.listeners {
			if listener.closeCalls != 1 {
				t.Fatalf("Close called %d times, want once", listener.closeCalls)
			}
		}
	})
}

func TestAuthorityWireMaterialDiagnostic(t *testing.T) {
	secretOrigin := "https://secret-user:secret-password@127.0.0.1:31000/secret-path?secret-query#secret-fragment"
	nodes := []provider.SecurityMaterialNode{
		{Name: "secret-node", ControlOrigin: "https://127.0.0.1:32000", DataOrigin: secretOrigin},
		{ControlOrigin: "https://127.0.0.1:32001", DataOrigin: secretOrigin},
		{ControlOrigin: "https://127.0.0.1:32002", DataOrigin: "%secret-malformed"},
	}
	got := authorityWireMaterialDiagnostic(2, nodes)
	want := "phase=load-security-config-json node=2 material_nodes=3 distinct_control_origins=3 distinct_data_origins=2"
	if got != want {
		t.Fatalf("diagnostic = %q, want %q", got, want)
	}
}

func TestPrepareCurrentGatePublicServers(t *testing.T) {
	t.Run("ReservedAcrossExportAndExactReuse", func(t *testing.T) {
		var allocated []*httptest.Server
		var listeners []net.Listener
		exported := false
		servers, release, err := prepareCurrentGatePublicServers(4, func(id int) (*httptest.Server, error) {
			if exported || id != len(allocated)+1 {
				t.Fatal("public allocation occurred after export or out of order")
			}
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			allocated = append(allocated, server)
			listeners = append(listeners, server.Listener)
			return server, nil
		}, func() error {
			if len(allocated) != 4 {
				t.Fatal("CONTROL export ran before all public and restart sockets were owned")
			}
			for _, listener := range listeners {
				contender, err := net.Listen("tcp", listener.Addr().String())
				if err == nil {
					_ = contender.Close()
					t.Fatal("export boundary lost an owned public socket")
				}
			}
			exported = true
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		for i, server := range servers {
			if server != allocated[i] || server.Listener != listeners[i] {
				t.Fatal("reservation was replaced before adoption")
			}
			address := server.Listener.Addr().String()
			server.Start()
			if server.Listener.Addr().String() != address || len(allocated) != 4 {
				t.Fatal("start reallocated the preowned public listener")
			}
			response, err := server.Client().Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				t.Fatal("adopted public server did not serve its selected handler")
			}
		}
		release()
		release()
	})
	t.Run("ReplacementReservedBeforeControlShutdown", func(t *testing.T) {
		control, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = control.Close() })
		var replacement *httptest.Server
		controlStopped := false
		servers, release, err := prepareCurrentGatePublicServers(1, func(int) (*httptest.Server, error) {
			if controlStopped {
				t.Fatal("replacement allocated after CONTROL shutdown")
			}
			replacement = httptest.NewUnstartedServer(nil)
			return replacement, nil
		}, func() error {
			contender, err := net.Listen("tcp", replacement.Listener.Addr().String())
			if err == nil {
				_ = contender.Close()
				t.Fatal("replacement was not reserved before CONTROL shutdown")
			}
			controlStopped = true
			return control.Close()
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		if !controlStopped || len(servers) != 1 || servers[0] != replacement {
			t.Fatal("same replacement was not retained across CONTROL shutdown")
		}
	})
	for _, returnedServerOnFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("PartialFailureCleanup/server=%t", returnedServerOnFailure), func(t *testing.T) {
			allocator := new(securityWirePortAllocator)
			failure := errors.New("fixture allocation failed")
			boundaryCalled := false
			servers, release, err := prepareCurrentGatePublicServers(4, func(id int) (*httptest.Server, error) {
				if id == 3 && !returnedServerOnFailure {
					return nil, failure
				}
				listener, err := allocator.listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				server := &httptest.Server{Listener: listener, Config: &http.Server{}}
				if id == 3 {
					return server, failure
				}
				return server, nil
			}, func() error { boundaryCalled = true; return nil })
			if !errors.Is(err, failure) || servers != nil || boundaryCalled || len(allocator.active) != 0 {
				t.Fatal("partial reservation failure advanced CONTROL or leaked a socket", err)
			}
			release()
			release()
			for _, listener := range allocator.listeners {
				if listener.closeCalls != 1 {
					t.Fatal("owned failure cleanup was not idempotent", listener.closeCalls)
				}
			}
		})
	}
	t.Run("ExportFailureAndPanicCleanup", func(t *testing.T) {
		for _, panics := range []bool{false, true} {
			allocator := new(securityWirePortAllocator)
			failure := errors.New("independent export failed")
			func() {
				defer func() {
					value := recover()
					if panics && value != failure || !panics && value != nil {
						t.Fatal("export panic changed", value)
					}
				}()
				servers, release, err := prepareCurrentGatePublicServers(4, func(int) (*httptest.Server, error) {
					listener, err := allocator.listen("tcp", "127.0.0.1:0")
					return &httptest.Server{Listener: listener, Config: &http.Server{}}, err
				}, func() error {
					if panics {
						panic(failure)
					}
					return failure
				})
				if servers != nil || !errors.Is(err, failure) {
					t.Fatal("independent export failure was suppressed", err)
				}
				release()
				release()
			}()
			if len(allocator.active) != 0 || len(allocator.listeners) != 4 {
				t.Fatal("export failure or panic leaked public reservations")
			}
			for _, listener := range allocator.listeners {
				if listener.closeCalls != 1 {
					t.Fatal("export failure cleanup repeated a close", listener.closeCalls)
				}
			}
		}
	})
}

func TestNewCurrentGatePublicServer(t *testing.T) {
	t.Run("PhysicalFixedSocketOwnedBeforeControlExport", func(t *testing.T) {
		allocator := new(securityWirePortAllocator)
		var fixed net.Listener
		servers, release, err := prepareCurrentGatePublicServers(1, func(id int) (*httptest.Server, error) {
			return newCurrentGatePublicServer(id, &nativeFixtureServingOptions{ListenPort: 18443}, func(network, address string) (net.Listener, error) {
				if network != "tcp4" || address != "0.0.0.0:18443" {
					t.Fatal("physical fixed public endpoint changed", network, address)
				}
				var err error
				fixed, err = allocator.listen("tcp", "127.0.0.1:0")
				return fixed, err
			})
		}, func() error {
			if fixed == nil || len(allocator.active) != 1 {
				t.Fatal("CONTROL export preceded fixed physical socket reservation")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		if servers[0].Listener != fixed {
			t.Fatal("physical fixed listener was not adopted exactly")
		}
		release()
		release()
		if len(allocator.active) != 0 || allocator.listeners[0].closeCalls != 1 {
			t.Fatal("fixed physical listener cleanup lost ownership")
		}
	})
	t.Run("OrdinaryAndSpareDoNotSelectPhysicalPort", func(t *testing.T) {
		for _, id := range []int{2, 3, 4} {
			server, err := newCurrentGatePublicServer(id, &nativeFixtureServingOptions{ListenPort: 18443}, func(string, string) (net.Listener, error) {
				t.Fatal("ordinary/spare public listener selected physical port")
				return nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			server.Close()
		}
	})
}
