package dataruntime

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// WithDataNamespace installs the public logical/physical boundary. Internal
// apply/restore and execution methods operate on physical identities; only the
// public API invokes this mapper. Lower-level graph fixtures may
// omit it. Production construction must install it before exposing handlers.
func (s *Executor) WithDataNamespace() *Executor {
	if s.namespaceFormat != "" {
		return s
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("data cursor entropy unavailable")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	s.namespaceCursor, err = cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	s.namespaceFormat = keyspace.Version
	return s
}

// Explicit descriptor rules keep ordinary value strings, JWT/receipt bytes,
// client IDs and metadata out of namespace conversion. A new public RPC needs
// an explicit entry, even when it has no identities. Schema coverage is tested.
var publicDataRequests = map[protoreflect.Name]bool{
	"MutateGraphRequest": true,
	"IlluminateRequest":  true, "GetVertexRequest": true, "GetVerticesRequest": true,
	"PutVertexRequest": true, "PutVerticesRequest": true, "DeleteVertexRequest": true,
	"DeleteVerticesRequest": true, "ScanVerticesRequest": true, "ScanVertexKeysRequest": true,
	"SearchVerticesRequest": true, "CountVerticesByPrefixRequest": true, "DeleteVerticesByPrefixRequest": true,
	"TopVerticesByDegreeRequest": true, "GetEdgeRequest": true, "GetEdgesRequest": true,
	"CreateEdgeRequest": true, "CreateEdgesRequest": true, "AddEdgeRequest": true, "AddEdgesRequest": true, "PutEdgeRequest": true, "PutEdgesRequest": true,
	"DeleteEdgeRequest": true, "DeleteEdgesRequest": true, "DeleteEdgeContributionRequest": true,
	"DeleteEdgeContributionsRequest": true, "DeleteEdgesByPrefixRequest": true, "ScanEdgesRequest": true,
	"GetServerStatusRequest": true, "GetReplicationStatusRequest": true, "GetReceiptCapabilityRequest": true,
	"GetReceiptStatusRequest": true, "GetReceiptStatusesRequest": true, "BackupSnapshotRequest": true,
}

type dataFieldKind uint8

const (
	identityField dataFieldKind = iota
	prefixField
)

var dataIdentityFields = map[protoreflect.FullName]map[protoreflect.Name]dataFieldKind{
	"graph.v1.Vertex": {"key": identityField}, "graph.v1.Edge": {"tail": identityField, "head": identityField},
	"graph.v1.EdgeKey": {"tail": identityField, "head": identityField}, "graph.v1.EdgeContributionKey": {"tail": identityField, "head": identityField},
	"graph.v1.IlluminateRequest": {"seed": identityField, "vertex_prefix": prefixField},
	"graph.v1.GetVertexRequest":  {"key": identityField}, "graph.v1.GetVerticesRequest": {"keys": identityField},
	"graph.v1.DeleteVertexRequest": {"key": identityField}, "graph.v1.DeleteVerticesRequest": {"keys": identityField},
	"graph.v1.GetVerticesResponse": {"missing": identityField},
	"graph.v1.ScanVerticesRequest": {"prefix": prefixField}, "graph.v1.ScanVertexKeysRequest": {"prefix": prefixField},
	"graph.v1.ScanVertexKeysResponse": {"keys": identityField},
	"graph.v1.SearchVerticesRequest":  {"prefix": prefixField}, "graph.v1.SearchHit": {"key": identityField},
	"graph.v1.CountVerticesByPrefixRequest": {"prefix": prefixField}, "graph.v1.DeleteVerticesByPrefixRequest": {"prefix": prefixField},
	"graph.v1.TopVerticesByDegreeRequest": {"prefix": prefixField}, "graph.v1.TopVerticesByDegreeResponse.Entry": {"key": identityField},
	"graph.v1.GetEdgeRequest": {"tail": identityField, "head": identityField}, "graph.v1.DeleteEdgeRequest": {"tail": identityField, "head": identityField},
	"graph.v1.DeleteEdgeContributionRequest": {"tail": identityField, "head": identityField},
	"graph.v1.ScanEdgesRequest":              {"tail_prefix": prefixField, "head_prefix": prefixField},
	"graph.v1.DeleteEdgesByPrefixRequest":    {"tail_prefix": prefixField, "head_prefix": prefixField},
	"graph.v1.BackupSnapshotRequest":         {"vertex_prefix": prefixField},
}

func encodeDataField(kind dataFieldKind, raw string) (string, error) {
	if kind == prefixField {
		prefix, err := keyspace.LogicalPrefix(raw).Encode()
		return string(prefix), err
	}
	key, err := keyspace.LogicalKey(raw).Encode()
	return string(key), err
}

func decodeDataField(kind dataFieldKind, raw string) (string, error) {
	if kind == prefixField {
		prefix, err := keyspace.PhysicalPrefix(raw).Decode()
		return string(prefix), err
	}
	key, err := keyspace.PhysicalKey(raw).Decode()
	return string(key), err
}

func mapDataIdentities(message protoreflect.Message, convert func(dataFieldKind, string) (string, error)) error {
	for name, kind := range dataIdentityFields[message.Descriptor().FullName()] {
		field := message.Descriptor().Fields().ByName(name)
		if field == nil || field.Kind() != protoreflect.StringKind {
			return errors.New("namespace schema mismatch")
		}
		if field.IsList() {
			list := message.Mutable(field).List()
			for i := range list.Len() {
				mapped, err := convert(kind, list.Get(i).String())
				if err != nil {
					return err
				}
				list.Set(i, protoreflect.ValueOfString(mapped))
			}
		} else {
			mapped, err := convert(kind, message.Get(field).String())
			if err != nil {
				return err
			}
			message.Set(field, protoreflect.ValueOfString(mapped))
		}
	}
	var failure error
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.Kind() != protoreflect.MessageKind || field.IsMap() {
			return true
		}
		if field.IsList() {
			for i := range value.List().Len() {
				if failure = mapDataIdentities(value.List().Get(i).Message(), convert); failure != nil {
					return false
				}
			}
		} else {
			failure = mapDataIdentities(value.Message(), convert)
		}
		return failure == nil
	})
	return failure
}

func dataCursorBinding(request proto.Message) ([]byte, error) {
	clone := proto.Clone(request)
	// Preserve the canonical ascending default in the encrypted outer scope.
	// Prefix/RPC/direction/policy bindings remain independent of this spelling.
	switch r := clone.(type) {
	case *pb.ScanVerticesRequest:
		if r.Order == pb.ScanOrder_SCAN_ORDER_UNSPECIFIED {
			r.Order = pb.ScanOrder_SCAN_ORDER_ASC
		}
	case *pb.ScanVertexKeysRequest:
		if r.Order == pb.ScanOrder_SCAN_ORDER_UNSPECIFIED {
			r.Order = pb.ScanOrder_SCAN_ORDER_ASC
		}
	}
	m := clone.ProtoReflect()
	for _, name := range []protoreflect.Name{"cursor", "limit"} {
		if field := m.Descriptor().Fields().ByName(name); field != nil {
			m.Clear(field)
		}
	}
	encoded, err := (proto.MarshalOptions{Deterministic: true}).Marshal(clone)
	return append([]byte(keyspace.Version+"\x00"+string(m.Descriptor().FullName())+"\x00"), encoded...), err
}

func dataCursorError(request proto.Message, stale bool, cause error) error {
	if _, search := request.(*pb.SearchVerticesRequest); search {
		if stale {
			return searchStatusError(connect.CodeAborted, pb.SearchErrorReason_SEARCH_CURSOR_STALE, "", cause)
		}
		return searchStatusError(connect.CodeInvalidArgument, pb.SearchErrorReason_SEARCH_CURSOR_INVALID, "", cause)
	}
	code := connect.CodeInvalidArgument
	if stale {
		code = connect.CodeAborted
	}
	return connect.NewError(code, cause)
}

func (s *Executor) mapDataRequest(request proto.Message, scope ...[32]byte) (proto.Message, []byte, error) {
	if !publicDataRequests[request.ProtoReflect().Descriptor().Name()] {
		return nil, nil, connect.NewError(connect.CodeUnimplemented, errors.New("RPC namespace boundary missing"))
	}
	// Check destructive guards in the logical domain. Adding data: must not
	// accidentally turn a prohibited whole-graph predicate into a prefix.
	switch r := request.(type) {
	case *pb.DeleteVerticesByPrefixRequest:
		if r.GetPrefix() == "" {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("prefix is required"))
		}
	case *pb.DeleteEdgesByPrefixRequest:
		if r.GetTailPrefix() == "" && r.GetHeadPrefix() == "" {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("an edge prefix is required"))
		}
	case *pb.TopVerticesByDegreeRequest:
		if r.GetPrefix() == "" {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("prefix is required"))
		}
	}
	var binding []byte
	if request.ProtoReflect().Descriptor().Fields().ByName("cursor") != nil {
		var err error
		binding, err = dataCursorBinding(request)
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid cursor binding"))
		}
		for _, cut := range scope {
			binding = append(binding, cut[:]...)
		}
	}
	cloned := cloneDataEnvelope(request.ProtoReflect()).Interface()
	m := cloned.ProtoReflect()
	if field := m.Descriptor().Fields().ByName("cursor"); field != nil {
		if cursor := m.Get(field).Bytes(); len(cursor) > 0 {
			if len(cursor) > 16<<10 || len(cursor) < s.namespaceCursor.NonceSize()+s.namespaceCursor.Overhead() {
				return nil, nil, dataCursorError(request, false, errors.New("invalid data cursor"))
			}
			plain, openErr := s.namespaceCursor.Open(nil, cursor[:s.namespaceCursor.NonceSize()], cursor[s.namespaceCursor.NonceSize():], binding)
			if openErr != nil {
				return nil, nil, dataCursorError(request, len(scope) > 0, errors.New("invalid data cursor scope"))
			}
			m.Set(field, protoreflect.ValueOfBytes(plain))
		}
	}
	if err := mapDataIdentities(m, encodeDataField); err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, keyspace.ErrInvalidKey)
	}
	return cloned, binding, nil
}

func (s *Executor) mapDataResponse(response proto.Message, binding []byte) (proto.Message, error) {
	// Search already owns the detached page and transfers it directly
	// through namespace mapping. Other responses can still contain
	// shared message envelopes.
	if _, owned := response.(*pb.SearchVerticesResponse); !owned {
		response = cloneDataEnvelope(response.ProtoReflect()).Interface()
	}
	m := response.ProtoReflect()
	if err := mapDataIdentities(m, decodeDataField); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("invalid internal data identity"))
	}
	if field := m.Descriptor().Fields().ByName("next_cursor"); field != nil {
		if cursor := m.Get(field).Bytes(); len(cursor) > 0 {
			nonce := make([]byte, s.namespaceCursor.NonceSize())
			if _, err := rand.Read(nonce); err != nil {
				return nil, connect.NewError(connect.CodeInternal, errors.New("data cursor entropy unavailable"))
			}
			sealed := s.namespaceCursor.Seal(nonce, nonce, cursor, binding)
			m.Set(field, protoreflect.ValueOfBytes(sealed))
		}
	}
	return response, nil
}

func invokePublic[Req, Resp any](ctx context.Context, req *Req, svc *Executor, fn func(context.Context, *Req) (*Resp, error)) (*Resp, error) {
	ctx = svc.captureRequestPolicy(ctx)
	message := any(req).(proto.Message)
	admission, err := svc.authorizeData(ctx, message)
	if err != nil {
		return nil, err
	}
	searchRequest, search := message.(*pb.SearchVerticesRequest)
	if search {
		ctx, err = svc.captureSearchPolicy(ctx)
		if err != nil {
			return nil, err
		}
	}
	// Replication status intentionally remains available during graph faults.
	// Other unary calls may await the one active install before their original
	// final authority/state checks; neither failed repair nor expiry is bypassed.
	if search && len(searchRequest.GetCursor()) == 0 {
		completion := svc.activeSnapshotInstall.Load()
		if completion != nil {
			var release func()
			ctx, release, err = svc.searchEngineForRequest(ctx).ReserveFreshSearchWait(ctx, searchRequestFromProto(searchRequest))
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, rpcwire.ContextError(ctxErr)
				}
				if _, accessErr := svc.dataQueryContext(ctx, message, admission); accessErr != nil {
					return nil, accessErr
				}
				if admission != nil {
					if authErr := admission.Check(ctx, svc.securityNow()); authErr != nil {
						return nil, connect.NewError(connect.CodeUnavailable, authErr)
					}
				}
				if policyErr := checkSearchPolicyOutput(ctx); policyErr != nil {
					return nil, policyErr
				}
				return nil, searchRPCError(err)
			}
			if release != nil {
				defer release()
			}
		}
		if err := waitForSnapshotInstall(ctx, completion, searchPolicyInvalidated(ctx)); err != nil {
			return nil, err
		}
	} else if _, diagnostic := message.(*pb.GetReplicationStatusRequest); !diagnostic {
		if err := svc.waitForActiveSnapshotInstall(ctx); err != nil {
			return nil, err
		}
	}
	ctx, err = svc.dataQueryContext(ctx, message, admission)
	if err != nil {
		return nil, err
	}
	blind := blindMutationRequired(admissionAccess(admission), any(req).(proto.Message))
	if svc.namespaceFormat == "" && !blind {
		response, callErr := fn(ctx, req)
		if checkErr := checkSearchPolicyOutput(ctx); checkErr != nil {
			return nil, checkErr
		}
		return response, callErr
	}
	var scope [][32]byte
	if admission != nil {
		scope = append(scope, admission.ScopeBinding())
	}
	mapped := any(req).(proto.Message)
	var binding []byte
	if svc.namespaceFormat != "" {
		mapped, binding, err = svc.mapDataRequest(mapped, scope...)
		if err != nil {
			return nil, err
		}
	}
	// The exact mapped batch and immutable access view are complete before
	// the final local admission. No control lock or I/O enters the graph lock.
	if admission != nil {
		if err := admission.Check(ctx, svc.securityNow()); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
	}
	response, err := fn(ctx, any(mapped).(*Req))
	if err != nil {
		if !blind || !blindReceiptDisposition(err) {
			return nil, err
		}
		response = new(Resp)
	}
	if admission != nil {
		if err := admission.Check(ctx, svc.securityNow()); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
	}
	logical := any(response).(proto.Message)
	if svc.namespaceFormat != "" {
		logical, err = svc.mapDataResponse(logical, binding)
		if err != nil {
			return nil, err
		}
	}
	if blind {
		logical, err = mutationAcceptanceResponse(logical)
		if err != nil {
			return nil, err
		}
	}
	if err := checkSearchPolicyOutput(ctx); err != nil {
		return nil, err
	}
	return any(logical).(*Resp), nil
}

// DataNamespaceFormat identifies the private graph representation. It does not
// grant a peer or public caller permission to read that representation.
func (s *Executor) DataNamespaceFormat() string { return s.namespaceFormat }
