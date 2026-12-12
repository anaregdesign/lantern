package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	graphv1 "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"google.golang.org/protobuf/proto"
)

func TestRestartSentinelUsesTLSAndReadOnlyRecoveryThroughExactContainer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture requires Unix")
	}
	const token = "restart-fixture-credential"
	container := strings.Repeat("c", 64)
	cert, ca := restartTestTLS(t, "localhost")
	var admitted atomic.Int32
	var changeGeneration, hideReceipt atomic.Bool
	var mu sync.Mutex
	var vertex *graphv1.Vertex
	var receipt *graphv1.GetReceiptStatusResponse
	addresses := make([]string, 0, 3)
	for index := range 3 {
		capability := testReceiptEndpoint().capability
		capability.Endpoint.NodeId[0] = byte(index + 1)
		mux := http.NewServeMux()
		mux.Handle(graphv1connect.LanternServiceGetReceiptCapabilityProcedure,
			connect.NewUnaryHandler(graphv1connect.LanternServiceGetReceiptCapabilityProcedure,
				func(context.Context, *connect.Request[graphv1.GetReceiptCapabilityRequest]) (*connect.Response[graphv1.GetReceiptCapabilityResponse], error) {
					value := proto.CloneOf(capability)
					if changeGeneration.Load() {
						value.Endpoint.Generation[0]++
					}
					return connect.NewResponse(value), nil
				}))
		mux.Handle(graphv1connect.LanternServicePutVertexProcedure,
			connect.NewUnaryHandler(graphv1connect.LanternServicePutVertexProcedure,
				func(_ context.Context, request *connect.Request[graphv1.PutVertexRequest]) (*connect.Response[graphv1.PutVertexResponse], error) {
					if index != 0 || admitted.Add(1) != 1 {
						t.Error("expected one mutation on the original first member")
					}
					mu.Lock()
					defer mu.Unlock()
					vertex = proto.CloneOf(request.Msg.GetVertex())
					receiptContext := request.Msg.GetReceiptContext()
					if !request.Msg.GetIfAbsent() || !proto.Equal(receiptContext.GetEndpoint(), capability.GetEndpoint()) || len(receiptContext.GetOperationIds()) != 1 {
						t.Error("mutation did not bind the exact original endpoint")
						return nil, connect.NewError(connect.CodeInvalidArgument, nil)
					}
					id, err := mutationreceipt.DecodeID(receiptContext.GetOperationIds()[0])
					if err != nil {
						return nil, err
					}
					_, issued, err := id.EpochAndIssuedMillis()
					if err != nil {
						return nil, err
					}
					intent, err := vertexPutIntentSHA256(vertex)
					if err != nil {
						return nil, err
					}
					receipt = confirmedResponse(receiptOperation{family: receiptVertexPut, operationID: id.Bytes(),
						logicalCallID: receiptContext.GetLogicalCallId(), intentSHA256: intent,
						deadlineUnixMS: uint64(issued) + capability.GetPolicy().GetRetentionMs(), expectedItemCount: 1})
					return connect.NewResponse(&graphv1.PutVertexResponse{Outcome: graphv1.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}), nil
				}))
		mux.Handle(graphv1connect.LanternServiceGetReceiptStatusProcedure,
			connect.NewUnaryHandler(graphv1connect.LanternServiceGetReceiptStatusProcedure,
				func(_ context.Context, request *connect.Request[graphv1.GetReceiptStatusRequest]) (*connect.Response[graphv1.GetReceiptStatusResponse], error) {
					mu.Lock()
					defer mu.Unlock()
					if hideReceipt.Load() || !bytes.Equal(request.Msg.GetOperationId(), receipt.GetStatus().GetOperationId()) {
						return connect.NewResponse(&graphv1.GetReceiptStatusResponse{}), nil
					}
					return connect.NewResponse(proto.CloneOf(receipt)), nil
				}))
		mux.Handle(graphv1connect.LanternServiceGetVertexProcedure,
			connect.NewUnaryHandler(graphv1connect.LanternServiceGetVertexProcedure,
				func(_ context.Context, request *connect.Request[graphv1.GetVertexRequest]) (*connect.Response[graphv1.GetVertexResponse], error) {
					mu.Lock()
					defer mu.Unlock()
					if request.Msg.GetKey() != vertex.GetKey() {
						t.Error("did not recover the original Vertex")
					}
					return connect.NewResponse(&graphv1.GetVertexResponse{Vertex: proto.CloneOf(vertex)}), nil
				}))
		peer := startRestartTestPeer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor != 2 || r.TLS.ServerName != "localhost" {
				t.Error("expected verified localhost TLS with h2")
			}
			if r.URL.Path == "/grpc.health.v1.Health/Check" {
				if r.Header.Get("Authorization") != "" {
					t.Error("exempt Health unexpectedly included the credential")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"SERVING"}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+token {
				t.Error("protected request lacked the fixture credential")
			}
			mux.ServeHTTP(w, r)
		}))
		addresses = append(addresses, strings.Replace(peer.URL, "127.0.0.1", "localhost", 1))
		if index == 0 {
			t.Setenv("RESTART_TEST_ADDR", peer.Listener.Addr().String())
		}
	}
	work := t.TempDir()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RESTART_TEST_BINARY", program)
	t.Setenv("RESTART_TEST_ID", container)
	t.Setenv("LANTERN_BENCH_AUTH_TOKEN", token)
	t.Setenv("PATH", work+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(work, "docker"), []byte(`#!/bin/sh
set -eu
test "$*" = "exec -i $RESTART_TEST_ID /bin/busybox timeout 15 /bin/busybox nc -w 2 127.0.0.1 6380"
test -z "${LANTERN_BENCH_AUTH_TOKEN+present}"
RESTART_TEST_CHILD=1 exec "$RESTART_TEST_BINARY" -test.run '^TestRestartTunnelProcess$'
`), 0700); err != nil {
		t.Fatal(err)
	}
	proof := filepath.Join(work, "evidence.json")
	if err := runRestartSentinel([]string{"-stage", "record", "-ca-file", ca, "-endpoints", strings.Join(addresses, ","), "-record", proof}, token); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(proof); err != nil || bytes.Contains(data, []byte(token)) {
		t.Fatalf("restart evidence exposed credentials or was unreadable: %v", err)
	}
	resume := []string{"-stage", "resume", "-ca-file", ca, "-container", container, "-record", proof}
	if err := runRestartSentinel(resume, token); err != nil {
		t.Fatal(err)
	}
	changeGeneration.Store(true)
	if err := runRestartSentinel(resume, token); err == nil || !strings.Contains(err.Error(), "endpoint generation changed") {
		t.Fatalf("changed Receipt generation accepted: %v", err)
	}
	changeGeneration.Store(false)
	hideReceipt.Store(true)
	if err := runRestartSentinel(resume, token); err == nil || !strings.Contains(err.Error(), "exact original Receipt") {
		t.Fatalf("missing confirmed Receipt accepted: %v", err)
	}
	wrong, _ := restartTestTLS(t, "wrong.localhost")
	wrongPeer := startRestartTestPeer(t, wrong, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("invalid transport reached the public handler")
	}))
	t.Setenv("RESTART_TEST_ADDR", wrongPeer.Listener.Addr().String())
	if err := runRestartSentinel(resume, token); err == nil {
		t.Fatal("untrusted replacement TLS accepted")
	}
	if admitted.Load() != 1 {
		t.Fatal("restart evidence retried the original mutation")
	}
}

func startRestartTestPeer(t *testing.T, cert tls.Certificate, handler http.Handler) *httptest.Server {
	t.Helper()
	peer := httptest.NewUnstartedServer(handler)
	peer.EnableHTTP2 = true
	peer.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	peer.StartTLS()
	t.Cleanup(peer.Close)
	return peer
}

func restartTestTLS(t *testing.T, name string) (tls.Certificate, string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	model := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{name}, NotBefore: now.Add(-time.Minute),
		NotAfter: now.Add(time.Hour), BasicConstraintsValid: true, IsCA: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	raw, err := x509.CreateCertificate(rand.Reader, model, model, public, private)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: private}, ca
}

// The fake Docker executable forwards an opaque stream just as the real nc
// target does. The subprocess never receives the token in argv or env.
func TestRestartTunnelProcess(t *testing.T) {
	if os.Getenv("RESTART_TEST_CHILD") == "1" {
		addr := os.Getenv("RESTART_TEST_ADDR")
		connection, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			os.Exit(1)
		}
		go func() {
			_, _ = io.Copy(connection, os.Stdin)
			_ = connection.(*net.TCPConn).CloseWrite()
		}()
		_, _ = io.Copy(os.Stdout, connection)
		_ = connection.Close()
		os.Exit(0)
	}
}
