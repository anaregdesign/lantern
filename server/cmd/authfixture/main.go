// Command authfixture generates isolated, short-lived local conformance trust.
// It can supervise a production Server; it does not bypass clock fences or qualify a provider.
package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/oidc"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/security"

	"github.com/anaregdesign/lantern/core/privatefile"
)

type fixtureNode struct {
	// Fixed by independent original provisioning, never by a peer response.
	originalMember  uint32
	StartupFile     string `json:"startup_file,omitempty"`
	initialized     bool
	RestartPrepared bool              `json:"restart_prepared,omitempty"`
	Name            string            `json:"name"`
	PublicOrigin    string            `json:"public_origin"`
	PeerOrigin      string            `json:"peer_origin"`
	Environment     map[string]string `json:"environment"`
}
type fixture struct {
	authorityProfile *pb.CurrentAuthorityProfile

	security       *fixtureAuthorityInput
	dataMembership peerauth.Manifest
	dataOperator   ed25519.PrivateKey
	compose        bool

	launches             []*fixtureLaunch
	receiptLaunch        *receiptHALaunch
	queryStop            func()
	qualifyGraphOnly     bool
	prepareGraphOnly     bool
	graphOnlyGenesis     *fixtureGraphOnlyGenesis
	graphOnlyFault       *graphOnlyFault
	Nodes                []fixtureNode                `json:"nodes"`
	CAFile               string                       `json:"ca_file"`
	TokenFile            string                       `json:"token_file"`
	HeadWriterTokenFile  string                       `json:"head_writer_token_file,omitempty"`
	ClientCertFile       string                       `json:"client_cert_file"`
	ClientKeyFile        string                       `json:"client_key_file"`
	Query                *queryFixture                `json:"protected_query,omitempty"`
	GraphOnlyProof       *fixtureGraphOnlyProof       `json:"oidc_graph_only_proof,omitempty"`
	GraphOnlyFaultProof  *fixtureGraphOnlyFaultProof  `json:"oidc_graph_only_fault_proof,omitempty"`
	GraphOnlyPreparation *fixtureGraphOnlyPreparation `json:"oidc_graph_only_preparation,omitempty"`
}

func main() {
	privateInput := flag.String("private-input", "", "write one bounded stdin fixture input into a new private file")
	directory := flag.String("directory", "", "new private local fixture directory")
	compose := flag.Bool("compose", false, "generate the fixed three-node Compose benchmark topology")
	renew := flag.Bool("renew", false, "renew only the existing operator-signed Compose membership")
	restartNode := flag.String("restart-node", "", "explicitly prepare one owned Compose workload for restart")
	renewEvery := flag.Duration("renew-every", 0, "optional owned renewal interval (30s through 2m)")
	allocatedNodes := flag.Int("allocated-nodes", 0, "supervise 1..8 children that retain their port-zero listeners")
	publicPorts := flag.String("public-ports", "", "comma-separated public loopback ports")
	peerPorts := flag.String("peer-ports", "", "comma-separated private loopback ports; empty disables HA")
	mode := flag.String("mode", "oidc", "off or oidc")
	bootstrapAuthors := flag.String("bootstrap-data-authors", "", "initialize the generated native authors using this Server binary before returning fixture metadata")
	retainAuthorOperator := flag.String("retain-data-author-operator-key", "", "new private offline file for the original three-member OIDC Receipt fixture operator key")
	prepareAuthors := flag.String("prepare-data-author-startup", "", "prepare signed author inputs for first startup using a Server binary or Compose fixture runner")
	tokensFile := flag.String("tokens-file", "", "optional private JSON array of canonical machine tokens")
	serverBinary := flag.String("serve", "", "supervise the production Server binary until shutdown")
	overridesFile := flag.String("overrides-file", "", "optional per-node JSON configuration overrides")
	publicMTLS := flag.Bool("public-mtls", false, "require a separate local client certificate on public listeners")
	receiptHA := flag.Bool("receipt-ha", false, "four-node native receipt HA with a separate control participant and controlled data relay")
	qualifyGraphOnly := flag.Bool("qualify-oidc-graph-only", false, "prepare or supervise exactly three OIDC GraphOnly Apps for qualification")
	qualifyGraphOnlyFault := flag.Bool("qualify-oidc-graph-only-fault", false, "observe data partition, donor departure and intact rejoin in three supervised OIDC GraphOnly Apps")
	edgeCreate := flag.Bool("edge-create", false, "qualify standalone existing-endpoint Create under Vertex-derived Head authority")
	headEdge := flag.Bool("head-edge", false, "qualify standalone Head write-only handling with a separate machine Role")
	transportProbe := flag.Bool("transport-probe", false, "standalone scoped transport probe with a localhost-only certificate")
	authorityProvisioner := flag.String("authority-provisioner", "", "optional same-source security test binary for independent original provisioning; otherwise use this checkout")
	protectedQuery := flag.Bool("protected-query", false, "opt-in standalone OFF/OIDC query preparation with matched verified TLS and a local JWT issuer")
	receipt := flag.Bool("receipt", false, "enable native Receipts for OIDC nodes or an unsupervised three-member OFF author preparation")
	publicFailure := flag.Bool("failure-report-fd3", false, "also write the bounded supervision failure record to inherited descriptor 3")
	readyTimeout := flag.Duration("ready-timeout", time.Minute, "bounded verified-TLS production readiness wait")
	flag.Parse()
	if *qualifyGraphOnlyFault {
		if *allocatedNodes != graphFaultMembers || *mode != "oidc" || *serverBinary == "" || *receipt || *receiptHA ||
			*overridesFile != "" || *prepareAuthors != "" {
			fmt.Fprintln(os.Stderr, "authfixture: GraphOnly fault proof requires the three supervised original OIDC GraphOnly Apps")
			os.Exit(1)
		}
		*qualifyGraphOnly = true
	}
	if *qualifyGraphOnly && *prepareAuthors != "" {
		request := graphOnlyPreparationRequest{
			directory: *directory, binary: *prepareAuthors, exporter: *authorityProvisioner,
			mode: *mode, publicPorts: *publicPorts, peerPorts: *peerPorts, timeout: *readyTimeout,
		}
		if err := runOIDCGraphOnlyPreparation(request, flag.CommandLine, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "authfixture: OIDC GraphOnly preparation:", err)
			os.Exit(1)
		}
		return
	}
	if *retainAuthorOperator != "" && *bootstrapAuthors == "" {
		fmt.Fprintln(os.Stderr, "authfixture: retaining the original data-author operator requires author bootstrap")
		os.Exit(1)
	}
	if *qualifyGraphOnly && (*allocatedNodes != 3 || *mode != "oidc" || *serverBinary == "" || *receipt || *receiptHA || *overridesFile != "") {
		fmt.Fprintln(os.Stderr, "authfixture: OIDC GraphOnly proof requires three supervised native GraphOnly members without overrides")
		os.Exit(1)
	}
	var report *os.File
	if *publicFailure {
		var err error
		report, err = openFixtureFailureReport()
		if err != nil {
			fmt.Fprintln(os.Stderr, "authfixture_failure:configuration")
			os.Exit(1)
		}
		defer func() { _ = report.Close() }()
	}
	if *privateInput != "" {
		valid := flag.NArg() == 0
		flag.Visit(func(value *flag.Flag) {
			if value.Name != "private-input" {
				valid = false
			}
		})
		if !valid || writePrivateInput(*privateInput, os.Stdin) != nil {
			fmt.Fprintln(os.Stderr, "authfixture: private_input_failed")
			os.Exit(1)
		}
		return
	}
	if *compose && *prepareAuthors != "" {
		valid := flag.NArg() == 0 && *directory != "" && filepath.IsAbs(*prepareAuthors) &&
			*readyTimeout >= time.Second && *readyTimeout <= 5*time.Minute
		flag.Visit(func(value *flag.Flag) {
			switch value.Name {
			case "compose", "directory", "prepare-data-author-startup", "ready-timeout":
			default:
				valid = false
			}
		})
		if !valid {
			fmt.Fprintln(os.Stderr, "authfixture: Compose author preparation requires an existing directory, absolute runner and optional bounded timeout")
			os.Exit(1)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		bounded, stop := context.WithTimeout(ctx, *readyTimeout)
		defer stop()
		if err := prepareComposeDataAuthors(bounded, *directory, *prepareAuthors); err != nil {
			fmt.Fprintln(os.Stderr, "authfixture: Compose author preparation:", err)
			os.Exit(1)
		}
		return
	}
	if *restartNode != "" {
		if *allocatedNodes != 0 || !*compose || *directory == "" || *renew || *renewEvery != 0 || *publicPorts != "" || *peerPorts != "" || *serverBinary != "" || *bootstrapAuthors != "" || *prepareAuthors != "" || *tokensFile != "" || *publicMTLS || *receipt || *receiptHA || *edgeCreate || *headEdge || *transportProbe || *protectedQuery || *overridesFile != "" || flag.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "authfixture: restart requires only -compose -restart-node -directory")
			os.Exit(1)
		}
		if err := prepareComposeRestart(*directory, *restartNode); err != nil {
			fmt.Fprintln(os.Stderr, "authfixture: explicit workload restart preparation failed")
			os.Exit(1)
		}
		return
	}
	if *renew {
		if *allocatedNodes != 0 || !*compose || *directory == "" || *publicPorts != "" || *peerPorts != "" || *serverBinary != "" || *bootstrapAuthors != "" || *prepareAuthors != "" || *tokensFile != "" || *publicMTLS || *receipt || *receiptHA || *edgeCreate || *headEdge || *transportProbe || *protectedQuery || *overridesFile != "" || flag.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "authfixture: renewal requires only -compose -renew -directory")
			os.Exit(1)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		if err := runComposeRenewal(ctx, *directory, *renewEvery); err != nil {
			fmt.Fprintln(os.Stderr, "authfixture: membership renewal failed")
			os.Exit(1)
		}
		return
	}
	public, err := ports(*publicPorts)
	var launches []*fixtureLaunch
	var receiptLaunch *receiptHALaunch
	var graphFault *graphOnlyFault
	launchCtx, launchCancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer launchCancel()
	defer func() {
		closeFixtureLaunches(launches)
		receiptLaunch.close()
		graphFault.close()
	}()
	if *allocatedNodes != 0 {
		if *allocatedNodes < 1 || *allocatedNodes > 8 || *publicPorts != "" || *peerPorts != "" || *serverBinary == "" || *compose || *renew || *restartNode != "" || *edgeCreate || *headEdge || *transportProbe || *protectedQuery || flag.NArg() != 0 {
			err = errors.New("allocated-nodes requires supervised local fixtures and no explicit ports")
		} else {
			public = make([]int, *allocatedNodes)
		}
	}
	if *renewEvery != 0 {
		err = errors.New("renew-every requires -compose -renew")
	}
	if err == nil && len(public) == 0 {
		err = errors.New("public ports required")
	}
	var peer []int
	if err == nil && *peerPorts != "" {
		peer, err = ports(*peerPorts)
	}
	if err == nil && len(peer) != 0 && len(peer) != len(public) {
		err = errors.New("peer/public port count differs")
	}
	if err == nil && *bootstrapAuthors != "" && (*serverBinary != "" || *compose || *allocatedNodes != 0 || *overridesFile != "") {
		err = errors.New("bootstrap-data-authors requires a generated unsupervised local fixture")
	}
	if err == nil && *retainAuthorOperator != "" && (*bootstrapAuthors == "" || *mode != "oidc" || !*receipt || len(public) != 3 || len(peer) != 3) {
		err = errors.New("retaining the original data-author operator requires an unsupervised three-member OIDC Receipt author bootstrap")
	}
	if err == nil && *prepareAuthors != "" && (!filepath.IsAbs(*prepareAuthors) || *bootstrapAuthors != "" ||
		*serverBinary != "" || *compose || *allocatedNodes != 0 || *overridesFile != "" || *mode != "off" ||
		len(peer) == 0 || *receipt && len(peer) != 3 || *readyTimeout < time.Second || *readyTimeout > 5*time.Minute || flag.NArg() != 0) {
		err = errors.New("prepare-data-author-startup requires an absolute Server binary and an unsupervised OFF peer fixture with three members in Receipt mode")
	}
	if err == nil && *compose {
		if len(public) != 3 || len(peer) != 0 || *serverBinary != "" || *publicMTLS || *overridesFile != "" || flag.NArg() != 0 {
			err = errors.New("compose requires three public ports and no local peer ports/supervision/overrides")
		} else {
			peer = []int{6381, 6382, 6383}
		}
	}
	if err == nil && len(public) > 1 && len(peer) == 0 && *allocatedNodes == 0 && !*protectedQuery {
		err = errors.New("multiple nodes require the private workload plane")
	}
	if err == nil && *receiptHA && (*compose || *mode != "oidc" || !*receipt || *allocatedNodes != 4 || *serverBinary == "" || *publicMTLS || *overridesFile != "") {
		err = errors.New("receipt-ha requires four allocated OIDC nodes, receipts and production supervision")
	}
	if err == nil && *edgeCreate && (*compose || *mode != "oidc" || len(public) != 1 || len(peer) != 0 || *serverBinary == "") {
		err = errors.New("edge-create requires one supervised standalone OIDC node")
	}
	if err == nil && *headEdge && (*compose || *mode != "oidc" || !*receipt || len(public) != 1 || len(peer) != 0 || *serverBinary == "" || *edgeCreate) {
		err = errors.New("head-edge requires one supervised standalone OIDC receipt node")
	}
	if err == nil && *transportProbe && (*compose || *mode != "oidc" || len(public) != 1 || len(peer) != 0 || *serverBinary == "" || *publicMTLS || *receipt || *edgeCreate || *headEdge || *overridesFile != "") {
		err = errors.New("transport probe requires one supervised standalone OIDC node")
	}
	queryCount := 1
	if *protectedQuery {
		queryCount = 3
	}
	if err == nil && *protectedQuery && (*compose || len(public) != queryCount || len(peer) != 0 || *serverBinary == "" || *publicMTLS || *receipt || *receiptHA || *edgeCreate || *headEdge || *transportProbe || *tokensFile != "" || *overridesFile != "" || flag.NArg() != 0) {
		err = errors.New("protected query requires its exact supervised OFF/OIDC node count and no other profile or overrides")
	}
	var result fixture
	setupCtx := launchCtx
	setupCancel := func() {}
	if *receiptHA {
		// Leave configuration-frame margin inside the production child's fixed
		// one-minute preconfiguration lifetime. Never extend its watchdog.
		setupCtx, setupCancel = context.WithTimeout(launchCtx, min(*readyTimeout, 50*time.Second))
		defer setupCancel()
	}
	if err == nil && *allocatedNodes != 0 {
		if *receiptHA {
			receiptLaunch, public, peer, err = reserveReceiptHALaunch(setupCtx, *serverBinary, *directory, *readyTimeout)
		} else {
			launches, public, peer, err = reserveFixtureCohort(launchCtx, *serverBinary, *directory, *allocatedNodes, *allocatedNodes > 1 || *mode == "oidc", *readyTimeout)
		}
	}
	if err == nil && *qualifyGraphOnlyFault {
		graphFault, peer, err = reserveGraphOnlyFault(launchCtx)
	}
	if err == nil {
		if *protectedQuery {
			result, err = generateQueryFixture(launchCtx, *directory, public, *mode, *serverBinary, *authorityProvisioner)
		} else {
			result, err = generateTopologyProfile(*directory, public, peer, *mode, *tokensFile, *compose, *transportProbe)
		}
	}
	result.launches = launches
	result.receiptLaunch = receiptLaunch
	result.qualifyGraphOnly = *qualifyGraphOnly
	result.graphOnlyFault = graphFault
	if err == nil && graphFault != nil {
		err = graphFault.bindNodes(&result)
	}
	if *allocatedNodes == 1 && *mode == "oidc" && len(result.Nodes) == 1 {
		// One fixed data member still requires its owned workload socket. It
		// remains standalone for existing-endpoint Create and Head fixtures.
		result.Nodes[0].PeerOrigin = ""
	}
	if err == nil && receiptLaunch != nil {
		err = receiptLaunch.bindNodes(&result)
	}
	if result.queryStop != nil {
		defer result.queryStop()
	}
	if err == nil && *publicMTLS {
		for i := range result.Nodes {
			result.Nodes[i].Environment["LANTERN_TLS_CLIENT_CA_FILE"] = result.CAFile
		}
	}
	if err == nil && *receipt {
		if *prepareAuthors != "" {
			err = addFixtureOFFAuthorReceipts(&result)
		} else {
			err = addFixtureReceipts(&result, *directory)
		}
	}
	if err == nil && *edgeCreate {
		err = addFixtureEdgeCreate(&result)
	}
	if err == nil && *headEdge {
		err = addFixtureHeadEdge(&result, *directory)
	}
	if err == nil && *mode == "oidc" && !*protectedQuery {
		err = provisionFixtureAuthority(setupCtx, &result, *directory, *authorityProvisioner)
	}
	if err == nil {
		err = setupCtx.Err()
	}
	setupCancel()
	if err == nil && *compose {
		err = exportComposeFixture(&result, *directory)
	}
	if err == nil && *bootstrapAuthors != "" {
		if !filepath.IsAbs(*bootstrapAuthors) || len(result.dataMembership.Members) == 0 || *readyTimeout < time.Second || *readyTimeout > 5*time.Minute {
			err = errors.New("bootstrap-data-authors requires an absolute Server binary, signed workload roster and bounded readiness timeout")
		} else {
			var retained ed25519.PrivateKey
			if *retainAuthorOperator != "" {
				retained = append(ed25519.PrivateKey(nil), result.dataOperator...)
			}
			initialization, stop := context.WithTimeout(launchCtx, *readyTimeout)
			err = initializeFixtureNodes(initialization, &result, *bootstrapAuthors, *directory, nil)
			stop()
			if err == nil && len(retained) != 0 {
				err = retainFixtureOperatorKey(*directory, *retainAuthorOperator, retained)
			}
			clear(retained)
		}
	}
	if err == nil && *prepareAuthors != "" {
		preparation, stop := context.WithTimeout(launchCtx, *readyTimeout)
		err = initializeFixtureDataAuthors(preparation, &result, *prepareAuthors, *directory, nil, true)
		stop()
	}
	if err == nil && *serverBinary != "" {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		if *receiptHA {
			err = serveReceiptHAFixture(ctx, result, *serverBinary, *directory, os.Stdin, os.Stdout, *readyTimeout)
		} else {
			err = serveFixture(ctx, result, *serverBinary, *directory, *overridesFile, os.Stdin, os.Stdout, *readyTimeout)
		}
		if err == nil {
			return
		}
	}
	if err != nil {
		if *protectedQuery && result.Query != nil {
			cause := err
			for errors.Unwrap(cause) != nil {
				cause = errors.Unwrap(cause)
			}
			_, _ = writeFile(*directory, "query-supervision-failure.log", []byte(cause.Error()+"\n"))
		}
		closeFixtureLaunches(launches)
		launches = nil
		receiptLaunch.close()
		graphFault.close()
		if *serverBinary != "" {
			writeFixtureFailure(os.Stderr, err)
			if report != nil {
				writeFixtureFailure(report, err)
			}
		} else {
			fmt.Fprintln(os.Stderr, "authfixture:", err)
		}
		os.Exit(1)
	}
	if err = json.NewEncoder(os.Stdout).Encode(result); err != nil {
		os.Exit(1)
	}
	clear(result.dataOperator)
}
func ports(raw string) ([]int, error) {
	if raw == "" {
		return nil, nil
	}
	seen := map[int]bool{}
	var result []int
	for _, part := range strings.Split(raw, ",") {
		number, err := strconv.Atoi(part)
		if err != nil || number < 1 || number > 65535 || strconv.Itoa(number) != part || seen[number] {
			return nil, errors.New("ports must be distinct canonical numbers")
		}
		seen[number] = true
		result = append(result, number)
	}
	if len(result) > 8 {
		return nil, errors.New("at most eight fixture nodes")
	}
	return result, nil
}
func writeFile(dir, name string, raw []byte) (string, error) {
	path := filepath.Join(dir, name)
	file, err := privatefile.Create(path, os.O_WRONLY)
	if err != nil {
		return "", err
	}
	_, err = file.Write(raw)
	err = errors.Join(err, file.Close())
	return path, err
}
func writeJSON(dir, name string, value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return writeFile(dir, name, raw)
}
func writeKey(dir, name string, key any, private bool) (string, error) {
	var raw []byte
	var err error
	kind := "PUBLIC KEY"
	if private {
		kind = "PRIVATE KEY"
		raw, err = x509.MarshalPKCS8PrivateKey(key)
	} else {
		raw, err = x509.MarshalPKIXPublicKey(key)
	}
	if err != nil {
		return "", err
	}
	return writeFile(dir, name, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: raw}))
}
func certificate(dir, name, identity string, ca *x509.Certificate, signer crypto.Signer, dns ...string) (string, string, [32]byte, error) {
	return certificateWithAddresses(dir, name, identity, ca, signer, []net.IP{net.ParseIP("127.0.0.1")}, dns...)
}

func certificateWithAddresses(dir, name, identity string, ca *x509.Certificate, signer crypto.Signer, addresses []net.IP, dns ...string) (string, string, [32]byte, error) {
	var private crypto.Signer
	var err error
	if identity == "" {
		private, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	} else {
		_, private, err = ed25519.GenerateKey(rand.Reader)
	}
	if err != nil {
		return "", "", [32]byte{}, err
	}
	now := time.Now().UTC()
	template := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: name}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), DNSNames: []string{"localhost"}, IPAddresses: addresses, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	template.DNSNames = append(template.DNSNames, dns...)
	if identity != "" {
		uri, err := url.Parse(identity)
		if err != nil {
			return "", "", [32]byte{}, err
		}
		template.URIs = []*url.URL{uri}
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, ca, private.Public(), signer)
	if err != nil {
		return "", "", [32]byte{}, err
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		return "", "", [32]byte{}, err
	}
	certFile, err := writeFile(dir, name+".pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}))
	if err != nil {
		return "", "", [32]byte{}, err
	}
	keyFile, err := writeKey(dir, name+".key", private, true)
	return certFile, keyFile, sha256.Sum256(cert.RawSubjectPublicKeyInfo), err
}
func randomID() ([16]byte, error) {
	var result [16]byte
	_, err := rand.Read(result[:])
	return result, err
}
func generate(dir string, publicPorts, peerPorts []int, mode, tokensFile string) (fixture, error) {
	return generateTopology(dir, publicPorts, peerPorts, mode, tokensFile, false)
}
func generateTopology(dir string, publicPorts, peerPorts []int, mode, tokensFile string, compose bool) (fixture, error) {
	return generateTopologyProfile(dir, publicPorts, peerPorts, mode, tokensFile, compose, false)
}

func generateTopologyProfile(dir string, publicPorts, peerPorts []int, mode, tokensFile string, compose, transportProbe bool) (fixture, error) {
	if !filepath.IsAbs(dir) || mode != "oidc" && mode != "off" || compose && (len(publicPorts) != 3 || len(peerPorts) != 3) {
		return fixture{}, errors.New("absolute fixture directory and exact mode required")
	}
	if transportProbe && (mode != "oidc" || compose || len(publicPorts) != 1 || len(peerPorts) != 0) {
		return fixture{}, errors.New("transport probe requires standalone OIDC")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return fixture{}, errors.New("fixture directory must be new")
	}
	now := time.Now().UTC()
	caPrivate, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fixture{}, err
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Lantern local conformance CA"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	caRaw, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caPrivate.PublicKey, caPrivate)
	if err != nil {
		return fixture{}, err
	}
	ca, err := x509.ParseCertificate(caRaw)
	if err != nil {
		return fixture{}, err
	}
	caFile, err := writeFile(dir, "ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caRaw}))
	if err != nil {
		return fixture{}, err
	}
	result := fixture{CAFile: caFile}
	result.ClientCertFile, result.ClientKeyFile, _, err = certificate(dir, "public-client", "", ca, caPrivate)
	if err != nil {
		return fixture{}, err
	}
	issuer := "https://fixture-idp.invalid"
	roles := fixtureRoles()
	if transportProbe {
		roles = transportProbeRoles()
	}
	if mode == "oidc" {
		result.security = &fixtureAuthorityInput{AdminSubjects: []string{"fixture-admin"}, HumanSubjectNamespaceQualified: true, Roles: roles, Issuer: &security.Issuer{URL: issuer, ConfigRevision: 1, Enabled: true, EnvOwned: true, ClientID: "fixture-admin", APIAudience: "lantern-fixture", RedirectURI: "https://localhost:" + strconv.Itoa(publicPorts[0]) + oidc.CallbackPath(issuer), Algorithms: []string{"EdDSA"}, HumanSubjectNamespaceQualified: true}}
		var tokens []string
		if tokensFile != "" {
			raw, err := os.ReadFile(tokensFile)
			if err != nil {
				return fixture{}, err
			}
			if err = json.Unmarshal(raw, &tokens); err != nil {
				return fixture{}, err
			}
		} else {
			var raw [32]byte
			if _, err = rand.Read(raw[:]); err != nil {
				return fixture{}, err
			}
			tokens = []string{"lnt_m1_" + base64.RawURLEncoding.EncodeToString(raw[:])}
		}
		if len(tokens) == 0 || len(tokens) > 4 {
			return fixture{}, errors.New("one to four machine credentials required")
		}
		machine := map[string]any{"name": "fixture-client", "role_ids": []string{"fixture_data"}}
		var credentials []map[string]any
		for _, token := range tokens {
			if !strings.HasPrefix(token, "lnt_m1_") {
				return fixture{}, errors.New("canonical lnt_m1_ fixture credentials required")
			}
			raw, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimPrefix(token, "lnt_m1_"))
			if err != nil || len(raw) != 32 {
				return fixture{}, errors.New("canonical machine credential required")
			}
			credentials = append(credentials, map[string]any{"token": token, "created_at": now.Add(-time.Minute), "expires_at": now.Add(time.Hour)})
		}
		machine["credentials"] = credentials
		result.security.Machines = []map[string]any{machine}
		result.TokenFile, err = writeJSON(dir, "tokens.json", tokens)
		if err != nil {
			return fixture{}, err
		}
	}
	var cursorKey [32]byte
	if _, err := rand.Read(cursorKey[:]); err != nil {
		return fixture{}, err
	}
	cursorFile, err := writeJSON(dir, "cdc-keys.json", map[string]any{"current_version": 1, "keys": []any{map[string]any{"version": 1, "key": hex.EncodeToString(cursorKey[:])}}})
	if err != nil {
		return fixture{}, err
	}
	deployment, err := randomID()
	if err != nil {
		return fixture{}, err
	}
	operatorPublic, operatorPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fixture{}, err
	}
	if compose {
		if _, err := writeKey(dir, "operator.key", operatorPrivate, true); err != nil {
			return fixture{}, err
		}
	}
	operatorFile, err := writeKey(dir, "operator.pub", operatorPublic, false)
	if err != nil {
		return fixture{}, err
	}
	domain := peerauth.Domain{Deployment: deployment, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: sha256.Sum256(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caRaw}))}
	membership := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain, IssuedAt: now, ExpiresAt: now.Add(peerauth.MaxMembershipLifetime)}
	for index, port := range publicPorts {
		name := fmt.Sprintf("node-%d", index)
		publicOrigin := "https://localhost:" + strconv.Itoa(port)
		serviceName := "localhost"
		if compose {
			serviceName = fmt.Sprintf("lantern-%d", index)
		}
		var certFile, keyFile string
		if transportProbe {
			certFile, keyFile, _, err = certificateWithAddresses(dir, name+"-public", "", ca, caPrivate, nil)
		} else {
			certFile, keyFile, _, err = certificate(dir, name+"-public", "", ca, caPrivate, serviceName)
		}
		if err != nil {
			return fixture{}, err
		}
		env := map[string]string{"LANTERN_PORT": strconv.Itoa(port), "LANTERN_TLS_CERT_FILE": certFile, "LANTERN_TLS_KEY_FILE": keyFile, "LANTERN_METRICS_ADDR": "", "LANTERN_LOG_LEVEL": "warn", "LANTERN_CDC_CURSOR_KEY_RING_FILE": cursorFile}
		nodeID, err := randomID()
		if err != nil {
			return fixture{}, err
		}
		env["LANTERN_NODE_ID"] = hex.EncodeToString(nodeID[:])
		if !compose {
			env["LANTERN_DATA_DIR"] = filepath.Join(dir, name+"-graph")
		}
		node := fixtureNode{Name: name, PublicOrigin: publicOrigin, Environment: env}
		if mode == "oidc" {
			env["LANTERN_AUTH_MODE"] = "oidc"
		}

		if len(peerPorts) > 0 {
			identity := "spiffe://lantern.fixture/" + name
			peerCert, peerKey, spki, err := certificate(dir, name+"-peer", identity, ca, caPrivate, serviceName)
			if err != nil {
				return fixture{}, err
			}
			memberID, err := randomID()
			if err != nil {
				return fixture{}, err
			}
			node.PeerOrigin = "https://localhost:" + strconv.Itoa(peerPorts[index])
			if compose {
				node.PeerOrigin = "https://" + serviceName + ":6381"
			}
			membership.Members = append(membership.Members, peerauth.Member{ID: memberID, Identity: identity, SPKI: spki, Origin: node.PeerOrigin})
			env["LANTERN_PEER_LISTEN_ADDR"] = "127.0.0.1:" + strconv.Itoa(peerPorts[index])
			env["LANTERN_PEER_DEPLOYMENT"] = hex.EncodeToString(deployment[:])
			env["LANTERN_PEER_MEMBERSHIP_MODE"] = "fresh"
			env["LANTERN_PEER_MEMBERSHIP_FILE"] = filepath.Join(dir, "membership.json")
			env["LANTERN_PEER_MEMBERSHIP_STATE_FILE"] = filepath.Join(dir, name+"-membership.state")
			env["LANTERN_PEER_OPERATOR_PUBLIC_KEY_FILE"] = operatorFile
			env["LANTERN_PEER_WORKLOAD_ID"] = identity
			env["LANTERN_PEER_CERT_FILE"] = peerCert
			env["LANTERN_PEER_KEY_FILE"] = peerKey
			env["LANTERN_PEER_TRUST_CA_FILE"] = caFile
			spool := composeGraphSnapshotSpoolDirectory
			if !compose {
				spool = filepath.Join(dir, name+"-graph-snapshot-spool")
				if err := os.Mkdir(spool, 0700); err != nil {
					return fixture{}, err
				}
				spool, err = filepath.EvalSymlinks(spool)
				if err != nil {
					return fixture{}, err
				}
			}
			env["LANTERN_GRAPH_SNAPSHOT_SPOOL_DIR"] = spool
			env["LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_DISK_BYTES"] = "134217728"
			env["LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_FRAME_BYTES"] = "33554432"
		}
		result.Nodes = append(result.Nodes, node)
	}
	if len(peerPorts) > 0 {
		signed, err := peerauth.SignManifest(membership, operatorPrivate)
		if err != nil {
			return fixture{}, err
		}
		if _, err = writeFile(dir, "membership.json", signed); err != nil {
			return fixture{}, err
		}
	}
	result.dataMembership, result.dataOperator, result.compose = membership, operatorPrivate, compose

	return result, nil
}
func fixtureRoles() []security.Role {
	prefix := ""
	role := security.Role{ID: "fixture_data", Name: "Local conformance data client"}
	for _, permission := range []security.Permission{security.Read, security.Write} {
		role.Rules = append(role.Rules, security.PermissionRule{ID: string(permission), Permission: permission, Resource: security.DataResource, Prefix: &prefix})
	}
	role.Rules = append(role.Rules,
		security.PermissionRule{ID: "operations_read", Permission: security.Read, Resource: security.OperationsResource},
		security.PermissionRule{ID: "schema_read", Permission: security.Read, Resource: security.SchemaResource})
	return []security.Role{role}
}
