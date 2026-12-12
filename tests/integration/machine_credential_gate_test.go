package integration_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

// The normal CLI provisions and performs the operator workflow. The serving
// child is the complete App linked with the repository's explicit test-only UTC
// source, with no external source or provider qualification.
func TestMachineCredentialConfiguredAppGate(t *testing.T) {
	if os.Getenv("LANTERN_MACHINE_CREDENTIAL_APP_GATE") != "1" {
		t.Skip("explicit controlled production App machine credential qualification")
	}
	supported := runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" || runtime.GOOS == "linux" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64")
	if !supported {
		t.Skip("controlled native App requires a supported native target")
	}
	cli, serving := securityProvisioningBinary(t, false), securityProvisioningBinary(t, true)
	issuer := newOIDCWireIssuer(t)
	root := securityProvisioningDirectory(t)
	runDir := machineCredentialPrivateRunDir(t)
	offline := filepath.Join(root, "offline")
	if err := os.Mkdir(offline, 0700); err != nil {
		t.Fatal(err)
	}
	signer := filepath.Join(offline, "signer.pem")
	publicKey := filepath.Join(root, "operator-public.pem")
	command := func(env []string, binary string, args ...string) []byte {
		t.Helper()
		output, err := securityProvisioningCommand(t, binary, env, args...)
		if err != nil {
			t.Fatalf("%s CLI operation failed: %v\n%s", args[0], err, output)
		}
		return output
	}
	offlineEnv := securityProvisioningEnvironment("")
	publicPEM := command(offlineEnv, cli, "machine-credential", "keygen", "--key-output", signer)
	machineCredentialGateFile(t, publicKey, publicPEM)

	input, releasePrivate, err := securityProvisioningReserveIntent(root, issuer.provider.URL, 3, true, true, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = releasePrivate() })
	public, releasePublic, err := reserveSecurityWireOrigins(3, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = releasePublic() })
	input["root_ca_pem"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.provider.Certificate().Raw}))
	input["private_origins"] = map[string][]string{issuer.provider.URL: {"127.0.0.1/32"}}
	nodes := input["nodes"].([]map[string]string)
	var sockets []string
	for i := range nodes {
		socket := filepath.Join(runDir, fmt.Sprintf("m%d.sock", i+1))
		nodes[i]["machine_operator_socket"] = socket
		sockets = append(sockets, socket)
	}
	encode := func(input map[string]any) []string {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return securityProvisioningEnvironment(string(raw))
	}
	operator := filepath.Join(root, "publisher")
	command(encode(input), cli, "provision-security", "--operator-directory", operator, "--machine-operator-public-key", publicKey)
	machineCredentialGateEnrollment(t, input, nodes, signer, publicPEM, operator)
	t.Log("normal CLI enrolled the exact offline public key into all three signed serving identities")

	if err := releasePrivate(); err != nil {
		t.Fatal(err)
	}
	type member struct {
		env     []string
		origin  string
		wait    func()
		stop    func()
		data    graphv1connect.LanternServiceClient
		control graphv1connect.LanternSecurityServiceClient
	}
	transport := &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}, Timeout: 10 * time.Second}
	var members []member
	var graphs []string
	var environments [][]string
	for i, node := range nodes {
		address := strings.TrimPrefix(public[i], "https://")
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			t.Fatal(err)
		}
		graph := filepath.Join(root, fmt.Sprintf("graph-%d", i+1))
		env := append(encode(securityProvisioningNodeInput(input, node["name"])),
			"LANTERN_DATA_DIR="+graph, "LANTERN_PORT="+port, "LANTERN_METRICS_ADDR=",
			"LANTERN_BACKUP_ENABLED=false", "LANTERN_BACKUP_RESTORE_ON_START=false", "LANTERN_DRAIN_DELAY_SECONDS=0", securityProvisioningAuthorCustodyEnv(t))
		origin := "http://" + address
		graphs, environments = append(graphs, graph), append(environments, env)
		members = append(members, member{env: env, origin: origin, control: graphv1connect.NewLanternSecurityServiceClient(transport, origin),
			data: graphv1connect.NewLanternServiceClient(transport, origin)})
	}
	checkPublisher, stopPublisher := securityProvisioningPublisher(t, serving, filepath.Join(operator, "publisher.json"), filepath.Join(operator, "state.json"), "init")
	for _, env := range environments {
		command(env, serving, "init-security")
	}
	securityProvisioningGraphAuthors(t, serving, operator, graphs, environments)
	if err := releasePublic(); err != nil {
		t.Fatal(err)
	}
	start := func(m *member) {
		m.wait, m.stop = securityProvisioningLaunch(t, serving, m.env, m.origin)
	}
	for i := range members {
		start(&members[i])
	}
	for i := range members {
		members[i].wait()
		machineCredentialGateHealth(t, members[i].origin)
	}
	checkPublisher()

	first := &members[0]
	issuer.client = first.control
	admin := issuer.token(t, "admin", nil)
	machine := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_MACHINE, MachineName: "app-gate-worker"}
	rule := &pb.SecurityRule{Id: "read", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA,
		Resource: &pb.SecurityRule_Prefix{Prefix: "machine-gate:allowed:"}}
	changes := []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "machine-gate-reader", Name: "Machine gate reader", Rules: []*pb.SecurityRule{rule}}}},
		{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: machine, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: machine, RoleId: "machine-gate-reader"}}},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := issuer.applyChanges(t, ctx, admin, changes); err != nil {
		t.Fatal("public management could not enroll scoped machine Principal", err)
	}
	const allowed = "machine-gate:allowed:vertex"
	const denied = "machine-gate:private:vertex"
	for _, key := range []string{allowed, denied} {
		if _, err := first.data.PutVertex(t.Context(), securityWireRequest(admin, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "selected"}}})); err != nil {
			t.Fatal("administrator could not seed through protected public ingress", err)
		}
	}
	t.Log("ordinary public management enrolled an active machine Principal with a literal-prefix read Role")

	op := func(args ...string) []byte {
		return command(offlineEnv, cli, append([]string{"machine-credential"}, args...)...)
	}
	status := func(socket, witness string) ([]byte, error) {
		return securityProvisioningCommand(t, cli, offlineEnv, "machine-credential", "status", "--socket", socket, "--change", witness)
	}
	type selectedChange struct {
		file, rawToken, digest string
		result                 []byte
	}
	choose := func(label, previous string, replacement bool) selectedChange {
		t.Helper()
		review := filepath.Join(offline, label+".review")
		machineCredentialGateFile(t, review, op("review", "--socket", sockets[0]))
		args := []string{"sign", "--review", review, "--operator-key", signer, "--machine", machine.MachineName}
		if previous != "" {
			args = append(args, "--previous", previous)
		}
		out := selectedChange{file: filepath.Join(offline, label+".change")}
		if replacement {
			tokenFile := filepath.Join(offline, label+".token")
			args = append(args, "--valid-for", "1h", "--secret-output", tokenFile)
			b := op(args...)
			raw, err := os.ReadFile(tokenFile)
			if err != nil || !bytes.HasPrefix(raw, []byte("lnt_m1_")) || bytes.Contains(b, raw) {
				t.Fatal("offline output lacked a private token or exposed raw credential in signed witness", err)
			}
			out.rawToken = string(raw)
			var witness struct {
				Change struct{ Replacement struct{ Digest string } }
			}
			if err := json.Unmarshal(b, &witness); err != nil || len(witness.Change.Replacement.Digest) != 64 {
				t.Fatal("signed replacement digest unavailable", err)
			}
			out.digest = witness.Change.Replacement.Digest
			machineCredentialGateFile(t, out.file, b)
		} else {
			machineCredentialGateFile(t, out.file, op(args...))
		}
		out.result = op("apply", "--socket", sockets[0], "--change", out.file)
		if retried := op("apply", "--socket", sockets[0], "--change", out.file); !bytes.Equal(retried, out.result) {
			t.Fatal("exact signed retry changed selected native slot")
		}
		for i, socket := range sockets {
			machineCredentialGateAwait(t, fmt.Sprintf("%s status on member %d", label, i+1), func() (bool, error) {
				result, err := status(socket, out.file)
				return err == nil && bytes.Equal(result, out.result), nil
			})
		}
		return out
	}
	expect := func(label, token, key string, want connect.Code) {
		t.Helper()
		machineCredentialGateAwait(t, label, func() (bool, error) {
			readCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			result, err := first.data.GetVertex(readCtx, securityWireRequest(token, &pb.GetVertexRequest{Key: key}))
			if want == 0 {
				if err == nil {
					return result.Msg.GetVertex().GetString_() == "selected", nil
				}
				switch connect.CodeOf(err) {
				case connect.CodeUnavailable, connect.CodeUnauthenticated:
					// The machine successor may already be selected while public
					// renewal for its new exact prefix is still settling.
					return false, nil
				default:
					return false, fmt.Errorf("expected authorized read, code %s", connect.CodeOf(err))
				}
			}
			if err == nil || connect.CodeOf(err) == connect.CodeUnavailable {
				return false, nil
			}
			return connect.CodeOf(err) == want, nil
		})
	}
	expect("public surface refuses anonymous credential", "", allowed, connect.CodeUnauthenticated)
	provisioned := choose("provision", "", true)
	expect("initial exact token use", provisioned.rawToken, allowed, 0)
	expect("literal-prefix scope refuses other data", provisioned.rawToken, denied, connect.CodePermissionDenied)
	if _, err := first.data.PutVertex(t.Context(), securityWireRequest(provisioned.rawToken, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: allowed, Value: &pb.Vertex_String_{String_: "changed"}}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("the machine's read-only role admitted a data write", connect.CodeOf(err))
	}
	t.Log("provisioned token admitted the selected live Vertex and refused out-of-prefix reads and writes")

	rotated := choose("rotate", provisioned.digest, true)
	expect("replacement token use", rotated.rawToken, allowed, 0)
	expect("predecessor retired", provisioned.rawToken, allowed, connect.CodeUnauthenticated)
	first.stop()
	start(first)
	first.wait()
	machineCredentialGateHealth(t, first.origin)
	if replay := op("status", "--socket", sockets[0], "--change", rotated.file); !bytes.Equal(replay, rotated.result) {
		t.Fatal("reopened App lost exact rotation result")
	}
	expect("replacement survives clean App reopen", rotated.rawToken, allowed, 0)
	expect("predecessor remains retired after reopen", provisioned.rawToken, allowed, connect.CodeUnauthenticated)
	t.Log("rotation committed once, and replacement/admission and exact status survived App restart")

	revoked := choose("revoke", rotated.digest, false)
	// Qualify the fresh public authority positively before relying on a
	// credential refusal, so the test cannot mistake owner outage for revoke.
	expect("authority stays available after revoke", admin, allowed, 0)
	expect("replacement revoked", rotated.rawToken, allowed, connect.CodeUnauthenticated)
	first.stop()
	start(first)
	first.wait()
	machineCredentialGateHealth(t, first.origin)
	if replay := op("status", "--socket", sockets[0], "--change", revoked.file); !bytes.Equal(replay, revoked.result) {
		t.Fatal("reopened App lost exact revocation result")
	}
	expect("authority stays available after revoked App restart", admin, allowed, 0)
	expect("revocation survives clean App reopen", rotated.rawToken, allowed, connect.CodeUnauthenticated)
	for i := range members {
		members[i].stop()
	}
	stopPublisher()
	t.Log("revocation denied the replacement before and after clean App restart while administrator data access remained available")
}

func machineCredentialPrivateRunDir(t *testing.T) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	directory, err := os.MkdirTemp(parent, "lm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

func machineCredentialGateFile(t *testing.T, path string, payload []byte) {
	t.Helper()
	if err := createPrivateTestFile(path, payload); err != nil {
		t.Fatal(err)
	}
}

func machineCredentialGateEnrollment(t *testing.T, input map[string]any, nodes []map[string]string, signer string, publicPEM []byte, operator string) {
	t.Helper()
	block, _ := pem.Decode(publicPEM)
	if block == nil || block.Type != "PUBLIC KEY" {
		t.Fatal("offline keygen did not export an SPKI public key")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	public := key.(ed25519.PublicKey)
	private, err := os.ReadFile(signer)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(private)
	for _, node := range nodes {
		config := securityProvisioningLoad(t, input, node["name"])
		var authority struct {
			Genesis struct{ MachineOperator [32]byte }
		}
		if err := json.Unmarshal(config.AuthorityJSON, &authority); err != nil || !bytes.Equal(authority.Genesis.MachineOperator[:], public) ||
			bytes.Contains(config.AuthorityJSON, private) || len(config.HistoricalImage.MachineCredentials) != 0 {
			t.Fatal("serving material did not preserve the public-only operator enrollment", err)
		}
	}
	if _, err := os.Stat(filepath.Join(operator, filepath.Base(signer))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("offline signer appeared in publisher custody")
	}
}

func machineCredentialGateHealth(t *testing.T, origin string) {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	machineCredentialGateAwait(t, "strict public Health", func() (bool, error) {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/grpc.health.v1.Health/Check", strings.NewReader("{}"))
		if err != nil {
			return false, err
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Connect-Protocol-Version", "1")
		response, err := client.Do(request)
		if err != nil {
			return false, nil
		}
		defer func() { _ = response.Body.Close() }()
		var body struct{ Status string }
		if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
			return false, nil
		}
		return response.StatusCode == http.StatusOK && (body.Status == "SERVING" || body.Status == "SERVING_STATUS_SERVING"), nil
	})
}

func machineCredentialGateAwait(t *testing.T, label string, check func() (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		ok, err := check()
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: qualification timeout", label)
		case <-tick.C:
		}
	}
}
