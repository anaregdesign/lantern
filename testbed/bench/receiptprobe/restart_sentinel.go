package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	graphv1 "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"google.golang.org/protobuf/proto"
)

const restartLoopback = "https://localhost:6380"

var restartContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Restart evidence contains only identities and effects from the disposable
// fixture. The Bearer credential stays in the verified HTTPS client.
type restartSentinel struct {
	Schema         int                        `json:"schema"`
	Policy         *graphv1.ReceiptPolicy     `json:"policy"`
	Endpoints      []*graphv1.ReceiptEndpoint `json:"endpoints"`
	VertexKey      string                     `json:"vertex_key"`
	OperationID    []byte                     `json:"operation_id"`
	LogicalCallID  []byte                     `json:"logical_call_id"`
	IntentSHA256   [sha256.Size]byte          `json:"intent_sha256"`
	DeadlineUnixMS uint64                     `json:"deadline_unix_ms"`
	ReceiptSHA256  string                     `json:"receipt_sha256"`
}

func runRestartSentinel(args []string, token string) error {
	flags := flag.NewFlagSet("restart-sentinel", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	stage := flags.String("stage", "", "record, health, or resume")
	ca := flags.String("ca-file", "", "PEM trust roots")
	endpoints := flags.String("endpoints", "", "three localhost HTTPS origins")
	container := flags.String("container", "", "exact replacement container ID")
	record := flags.String("record", "", "private Receipt evidence")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || token == "" {
		return errors.New("invalid restart sentinel arguments")
	}
	client, err := newVerifiedReceiptHTTPClient(*ca)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if *stage == "record" {
		if *container != "" || *record == "" {
			return errors.New("record requires three original endpoints and a new evidence file")
		}
		addresses, err := parseEndpoints(*endpoints)
		if err != nil || len(addresses) != 3 {
			return errors.New("record requires exactly three localhost HTTPS origins")
		}
		for _, address := range addresses {
			if !strings.HasPrefix(address, "https://localhost:") {
				return errors.New("only localhost HTTPS origins are allowed")
			}
		}
		return createRestartSentinel(ctx, client, addresses, token, *record)
	}
	if *endpoints != "" || !restartContainerID.MatchString(*container) ||
		(*stage == "health" && *record != "") || (*stage == "resume" && *record == "") ||
		(*stage != "health" && *stage != "resume") {
		return errors.New("resume requires the exact replacement container and sealed evidence")
	}
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != "localhost:6380" {
			return nil, errors.New("replacement transport is restricted to container loopback")
		}
		return dialRestartContainer(ctx, *container)
	}
	if err := restartHealth(ctx, client); err != nil || *stage == "health" {
		return err
	}
	return verifyRestartSentinel(ctx, client, token, *record)
}

func createRestartSentinel(ctx context.Context, client *http.Client, addresses []string, token, path string) (result error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() {
		result = errors.Join(result, file.Close())
	}()
	endpoints, err := discoverEndpoints(ctx, client, addresses, token, receiptVertexPut)
	if err != nil {
		return err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	node := &endpoints[0]
	operation, err := newReceiptOperation(node, receiptVertexPut, nonce, 1, "compose-restart")
	if err != nil {
		return err
	}
	put, err := node.client.PutVertex(ctx, authorizedRequest(operation.putVertexRequest, token))
	if err != nil || put == nil || put.Msg.GetOutcome() != graphv1.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		return errors.New("restart sentinel PutVertex did not return APPLIED_AND_LIVE")
	}
	digest, err := restartReceiptDigest(ctx, node.client, token, operation)
	if err != nil {
		return err
	}
	proof := restartSentinel{Schema: 1, Policy: node.capability.GetPolicy(),
		VertexKey: operation.putVertexRequest.GetVertex().GetKey(), OperationID: operation.operationID,
		LogicalCallID: operation.logicalCallID, IntentSHA256: operation.intentSHA256,
		DeadlineUnixMS: operation.deadlineUnixMS, ReceiptSHA256: digest}
	for _, endpoint := range endpoints {
		proof.Endpoints = append(proof.Endpoints, endpoint.capability.GetEndpoint())
	}
	if err := json.NewEncoder(file).Encode(proof); err != nil {
		return err
	}
	return file.Sync()
}

func verifyRestartSentinel(ctx context.Context, client *http.Client, token, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	closeErr := file.Close()
	if err != nil || closeErr != nil || len(raw) > 4096 {
		return errors.New("restart sentinel evidence is unreadable or oversized")
	}
	var proof restartSentinel
	if err := json.Unmarshal(raw, &proof); err != nil || proof.Schema != 1 || len(proof.Endpoints) != 3 ||
		len(proof.OperationID) != 49 || len(proof.LogicalCallID) != 16 || proof.VertexKey == "" ||
		proof.Policy == nil || proof.Endpoints[0] == nil {
		return errors.New("invalid restart sentinel evidence")
	}
	nodes, err := discoverEndpoints(ctx, client, []string{restartLoopback}, token, receiptVertexPut)
	if err != nil {
		return err
	}
	node := nodes[0]
	if !proto.Equal(node.capability.GetPolicy(), proof.Policy) || !proto.Equal(node.capability.GetEndpoint(), proof.Endpoints[0]) {
		return errors.New("replacement Receipt policy or endpoint generation changed")
	}
	operation := receiptOperation{family: receiptVertexPut, operationID: proof.OperationID,
		logicalCallID: proof.LogicalCallID, intentSHA256: proof.IntentSHA256, deadlineUnixMS: proof.DeadlineUnixMS, expectedItemCount: 1}
	digest, err := restartReceiptDigest(ctx, node.client, token, operation)
	if err != nil || digest != proof.ReceiptSHA256 {
		return errors.New("replacement did not retain the exact original Receipt")
	}
	read, err := graphv1connect.NewLanternServiceClient(client, restartLoopback).GetVertex(ctx,
		authorizedRequest(&graphv1.GetVertexRequest{Key: proof.VertexKey}, token))
	if err != nil || read == nil || read.Msg.GetVertex().GetKey() != proof.VertexKey || read.Msg.GetVertex().GetString_() != "receipt-bench" {
		return errors.New("replacement did not retain the original Vertex effect")
	}
	return nil
}

func restartReceiptDigest(ctx context.Context, client receiptClient, token string, operation receiptOperation) (string, error) {
	response, err := client.GetReceiptStatus(ctx,
		authorizedRequest(&graphv1.GetReceiptStatusRequest{OperationId: operation.operationID}, token))
	if err != nil {
		return "", fmt.Errorf("restart sentinel Receipt lookup: %w", err)
	}
	if err := verifyConfirmedStatus(response, operation); err != nil {
		return "", err
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(response.Msg.GetStatus().GetReceipt())
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func restartHealth(ctx context.Context, client *http.Client) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		restartLoopback+"/grpc.health.v1.Health/Check", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Connect-Protocol-Version", "1")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	var value struct{ Status string }
	if response.StatusCode != http.StatusOK || response.ProtoMajor != 2 ||
		json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&value) != nil ||
		(value.Status != "SERVING" && value.Status != "SERVING_STATUS_SERVING") {
		return errors.New("replacement public Health is not SERVING over verified HTTP/2")
	}
	return nil
}
