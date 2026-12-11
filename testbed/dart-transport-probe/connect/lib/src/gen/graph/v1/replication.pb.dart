// This is a generated file - do not edit.
//
// Generated from graph/v1/replication.proto.

// @dart = 3.3

// ignore_for_file: annotate_overrides, camel_case_types, comment_references
// ignore_for_file: constant_identifier_names
// ignore_for_file: curly_braces_in_flow_control_structures
// ignore_for_file: deprecated_member_use_from_same_package, library_prefixes
// ignore_for_file: non_constant_identifier_names

import 'dart:async' as $async;
import 'dart:core' as $core;

import 'package:fixnum/fixnum.dart' as $fixnum;
import 'package:protobuf/protobuf.dart' as $pb;

import '../../google/protobuf/timestamp.pb.dart' as $1;
import 'graph.pb.dart' as $0;
import 'replication.pbenum.dart';

export 'package:protobuf/protobuf.dart' show GeneratedMessageGenericExtensions;

export 'replication.pbenum.dart';

/// HLCTimestamp is the wire form of core/hlc.Timestamp. All replicated
/// mutations carry one of these as their causal coordinate.
///
///   wall_ns: physical wall-clock component, nanoseconds since Unix epoch.
///   logical: per-tick logical counter, incremented on collision.
///   node_id: non-zero 16-byte origin node identifier (matches core/hlc.NodeID).
///
/// The triple (wall_ns, logical, node_id) gives a strict total order; see
/// docs/replication.md §5 and core/hlc/hlc.go.
class HLCTimestamp extends $pb.GeneratedMessage {
  factory HLCTimestamp({
    $fixnum.Int64? wallNs,
    $core.int? logical,
    $core.List<$core.int>? nodeId,
  }) {
    final result = create();
    if (wallNs != null) result.wallNs = wallNs;
    if (logical != null) result.logical = logical;
    if (nodeId != null) result.nodeId = nodeId;
    return result;
  }

  HLCTimestamp._();

  factory HLCTimestamp.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory HLCTimestamp.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'HLCTimestamp',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aInt64(1, _omitFieldNames ? '' : 'wallNs')
    ..a<$core.int>(2, _omitFieldNames ? '' : 'logical', $pb.PbFieldType.OU3)
    ..a<$core.List<$core.int>>(
        3, _omitFieldNames ? '' : 'nodeId', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  HLCTimestamp clone() => HLCTimestamp()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  HLCTimestamp copyWith(void Function(HLCTimestamp) updates) =>
      super.copyWith((message) => updates(message as HLCTimestamp))
          as HLCTimestamp;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static HLCTimestamp create() => HLCTimestamp._();
  @$core.override
  HLCTimestamp createEmptyInstance() => create();
  static $pb.PbList<HLCTimestamp> createRepeated() =>
      $pb.PbList<HLCTimestamp>();
  @$core.pragma('dart2js:noInline')
  static HLCTimestamp getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<HLCTimestamp>(create);
  static HLCTimestamp? _defaultInstance;

  @$pb.TagNumber(1)
  $fixnum.Int64 get wallNs => $_getI64(0);
  @$pb.TagNumber(1)
  set wallNs($fixnum.Int64 value) => $_setInt64(0, value);
  @$pb.TagNumber(1)
  $core.bool hasWallNs() => $_has(0);
  @$pb.TagNumber(1)
  void clearWallNs() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.int get logical => $_getIZ(1);
  @$pb.TagNumber(2)
  set logical($core.int value) => $_setUnsignedInt32(1, value);
  @$pb.TagNumber(2)
  $core.bool hasLogical() => $_has(1);
  @$pb.TagNumber(2)
  void clearLogical() => $_clearField(2);

  @$pb.TagNumber(3)
  $core.List<$core.int> get nodeId => $_getN(2);
  @$pb.TagNumber(3)
  set nodeId($core.List<$core.int> value) => $_setBytes(2, value);
  @$pb.TagNumber(3)
  $core.bool hasNodeId() => $_has(2);
  @$pb.TagNumber(3)
  void clearNodeId() => $_clearField(3);
}

enum MutationOp_Op {
  putVertex,
  putVertices,
  deleteVertex,
  deleteVertices,
  deleteVerticesByPrefix,
  addEdge,
  addEdges,
  putEdge,
  putEdges,
  deleteEdge,
  deleteEdges,
  deleteEdgesByPrefix,
  replicatedPutVertices,
  replicatedPutEdges,
  replicatedReceiptEdgeDelete,
  replicatedReceiptVertexPut,
  replicatedReceiptVertexDelete,
  replicatedReceiptEdgeAdd,
  deleteEdgeContribution,
  deleteEdgeContributions,
  replicatedReceiptEdgeContributionDelete,
  edgeCreateEffect,
  graphMutation,
  notSet
}

/// MutationOp is the discriminated payload of a single mutation. Each
/// variant mirrors the request message of the corresponding write RPC so the
/// existing server handlers can be reused verbatim when applying replicated
/// mutations.
///
/// Singular variants (PutVertex, AddEdge, ...) are retained as distinct
/// arms — they are the wire form chosen by the client and round-tripping
/// them faithfully simplifies CDC consumers that mirror RPC semantics.
class MutationOp extends $pb.GeneratedMessage {
  factory MutationOp({
    $0.PutVertexRequest? putVertex,
    $0.PutVerticesRequest? putVertices,
    $0.DeleteVertexRequest? deleteVertex,
    $0.DeleteVerticesRequest? deleteVertices,
    $0.DeleteVerticesByPrefixRequest? deleteVerticesByPrefix,
    $0.AddEdgeRequest? addEdge,
    $0.AddEdgesRequest? addEdges,
    $0.PutEdgeRequest? putEdge,
    $0.PutEdgesRequest? putEdges,
    $0.DeleteEdgeRequest? deleteEdge,
    $0.DeleteEdgesRequest? deleteEdges,
    $0.DeleteEdgesByPrefixRequest? deleteEdgesByPrefix,
    ReplicatedPutVertices? replicatedPutVertices,
    ReplicatedPutEdges? replicatedPutEdges,
    ReplicatedReceiptEdgeDelete? replicatedReceiptEdgeDelete,
    ReplicatedReceiptVertexPut? replicatedReceiptVertexPut,
    ReplicatedReceiptVertexDelete? replicatedReceiptVertexDelete,
    ReplicatedReceiptEdgeAdd? replicatedReceiptEdgeAdd,
    $0.DeleteEdgeContributionRequest? deleteEdgeContribution,
    $0.DeleteEdgeContributionsRequest? deleteEdgeContributions,
    ReplicatedReceiptEdgeContributionDelete?
        replicatedReceiptEdgeContributionDelete,
    EdgeCreateEffect? edgeCreateEffect,
    $core.bool? noEndpointCreation,
    ReplicatedGraphMutation? graphMutation,
  }) {
    final result = create();
    if (putVertex != null) result.putVertex = putVertex;
    if (putVertices != null) result.putVertices = putVertices;
    if (deleteVertex != null) result.deleteVertex = deleteVertex;
    if (deleteVertices != null) result.deleteVertices = deleteVertices;
    if (deleteVerticesByPrefix != null)
      result.deleteVerticesByPrefix = deleteVerticesByPrefix;
    if (addEdge != null) result.addEdge = addEdge;
    if (addEdges != null) result.addEdges = addEdges;
    if (putEdge != null) result.putEdge = putEdge;
    if (putEdges != null) result.putEdges = putEdges;
    if (deleteEdge != null) result.deleteEdge = deleteEdge;
    if (deleteEdges != null) result.deleteEdges = deleteEdges;
    if (deleteEdgesByPrefix != null)
      result.deleteEdgesByPrefix = deleteEdgesByPrefix;
    if (replicatedPutVertices != null)
      result.replicatedPutVertices = replicatedPutVertices;
    if (replicatedPutEdges != null)
      result.replicatedPutEdges = replicatedPutEdges;
    if (replicatedReceiptEdgeDelete != null)
      result.replicatedReceiptEdgeDelete = replicatedReceiptEdgeDelete;
    if (replicatedReceiptVertexPut != null)
      result.replicatedReceiptVertexPut = replicatedReceiptVertexPut;
    if (replicatedReceiptVertexDelete != null)
      result.replicatedReceiptVertexDelete = replicatedReceiptVertexDelete;
    if (replicatedReceiptEdgeAdd != null)
      result.replicatedReceiptEdgeAdd = replicatedReceiptEdgeAdd;
    if (deleteEdgeContribution != null)
      result.deleteEdgeContribution = deleteEdgeContribution;
    if (deleteEdgeContributions != null)
      result.deleteEdgeContributions = deleteEdgeContributions;
    if (replicatedReceiptEdgeContributionDelete != null)
      result.replicatedReceiptEdgeContributionDelete =
          replicatedReceiptEdgeContributionDelete;
    if (edgeCreateEffect != null) result.edgeCreateEffect = edgeCreateEffect;
    if (noEndpointCreation != null)
      result.noEndpointCreation = noEndpointCreation;
    if (graphMutation != null) result.graphMutation = graphMutation;
    return result;
  }

  MutationOp._();

  factory MutationOp.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory MutationOp.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static const $core.Map<$core.int, MutationOp_Op> _MutationOp_OpByTag = {
    1: MutationOp_Op.putVertex,
    2: MutationOp_Op.putVertices,
    3: MutationOp_Op.deleteVertex,
    4: MutationOp_Op.deleteVertices,
    5: MutationOp_Op.deleteVerticesByPrefix,
    6: MutationOp_Op.addEdge,
    7: MutationOp_Op.addEdges,
    8: MutationOp_Op.putEdge,
    9: MutationOp_Op.putEdges,
    10: MutationOp_Op.deleteEdge,
    11: MutationOp_Op.deleteEdges,
    12: MutationOp_Op.deleteEdgesByPrefix,
    13: MutationOp_Op.replicatedPutVertices,
    14: MutationOp_Op.replicatedPutEdges,
    15: MutationOp_Op.replicatedReceiptEdgeDelete,
    16: MutationOp_Op.replicatedReceiptVertexPut,
    17: MutationOp_Op.replicatedReceiptVertexDelete,
    18: MutationOp_Op.replicatedReceiptEdgeAdd,
    19: MutationOp_Op.deleteEdgeContribution,
    20: MutationOp_Op.deleteEdgeContributions,
    21: MutationOp_Op.replicatedReceiptEdgeContributionDelete,
    22: MutationOp_Op.edgeCreateEffect,
    24: MutationOp_Op.graphMutation,
    0: MutationOp_Op.notSet
  };
  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'MutationOp',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..oo(0, [
      1,
      2,
      3,
      4,
      5,
      6,
      7,
      8,
      9,
      10,
      11,
      12,
      13,
      14,
      15,
      16,
      17,
      18,
      19,
      20,
      21,
      22,
      24
    ])
    ..aOM<$0.PutVertexRequest>(1, _omitFieldNames ? '' : 'putVertex',
        subBuilder: $0.PutVertexRequest.create)
    ..aOM<$0.PutVerticesRequest>(2, _omitFieldNames ? '' : 'putVertices',
        subBuilder: $0.PutVerticesRequest.create)
    ..aOM<$0.DeleteVertexRequest>(3, _omitFieldNames ? '' : 'deleteVertex',
        subBuilder: $0.DeleteVertexRequest.create)
    ..aOM<$0.DeleteVerticesRequest>(4, _omitFieldNames ? '' : 'deleteVertices',
        subBuilder: $0.DeleteVerticesRequest.create)
    ..aOM<$0.DeleteVerticesByPrefixRequest>(
        5, _omitFieldNames ? '' : 'deleteVerticesByPrefix',
        subBuilder: $0.DeleteVerticesByPrefixRequest.create)
    ..aOM<$0.AddEdgeRequest>(6, _omitFieldNames ? '' : 'addEdge',
        subBuilder: $0.AddEdgeRequest.create)
    ..aOM<$0.AddEdgesRequest>(7, _omitFieldNames ? '' : 'addEdges',
        subBuilder: $0.AddEdgesRequest.create)
    ..aOM<$0.PutEdgeRequest>(8, _omitFieldNames ? '' : 'putEdge',
        subBuilder: $0.PutEdgeRequest.create)
    ..aOM<$0.PutEdgesRequest>(9, _omitFieldNames ? '' : 'putEdges',
        subBuilder: $0.PutEdgesRequest.create)
    ..aOM<$0.DeleteEdgeRequest>(10, _omitFieldNames ? '' : 'deleteEdge',
        subBuilder: $0.DeleteEdgeRequest.create)
    ..aOM<$0.DeleteEdgesRequest>(11, _omitFieldNames ? '' : 'deleteEdges',
        subBuilder: $0.DeleteEdgesRequest.create)
    ..aOM<$0.DeleteEdgesByPrefixRequest>(
        12, _omitFieldNames ? '' : 'deleteEdgesByPrefix',
        subBuilder: $0.DeleteEdgesByPrefixRequest.create)
    ..aOM<ReplicatedPutVertices>(
        13, _omitFieldNames ? '' : 'replicatedPutVertices',
        subBuilder: ReplicatedPutVertices.create)
    ..aOM<ReplicatedPutEdges>(14, _omitFieldNames ? '' : 'replicatedPutEdges',
        subBuilder: ReplicatedPutEdges.create)
    ..aOM<ReplicatedReceiptEdgeDelete>(
        15, _omitFieldNames ? '' : 'replicatedReceiptEdgeDelete',
        subBuilder: ReplicatedReceiptEdgeDelete.create)
    ..aOM<ReplicatedReceiptVertexPut>(
        16, _omitFieldNames ? '' : 'replicatedReceiptVertexPut',
        subBuilder: ReplicatedReceiptVertexPut.create)
    ..aOM<ReplicatedReceiptVertexDelete>(
        17, _omitFieldNames ? '' : 'replicatedReceiptVertexDelete',
        subBuilder: ReplicatedReceiptVertexDelete.create)
    ..aOM<ReplicatedReceiptEdgeAdd>(
        18, _omitFieldNames ? '' : 'replicatedReceiptEdgeAdd',
        subBuilder: ReplicatedReceiptEdgeAdd.create)
    ..aOM<$0.DeleteEdgeContributionRequest>(
        19, _omitFieldNames ? '' : 'deleteEdgeContribution',
        subBuilder: $0.DeleteEdgeContributionRequest.create)
    ..aOM<$0.DeleteEdgeContributionsRequest>(
        20, _omitFieldNames ? '' : 'deleteEdgeContributions',
        subBuilder: $0.DeleteEdgeContributionsRequest.create)
    ..aOM<ReplicatedReceiptEdgeContributionDelete>(
        21, _omitFieldNames ? '' : 'replicatedReceiptEdgeContributionDelete',
        subBuilder: ReplicatedReceiptEdgeContributionDelete.create)
    ..aOM<EdgeCreateEffect>(22, _omitFieldNames ? '' : 'edgeCreateEffect',
        subBuilder: EdgeCreateEffect.create)
    ..aOB(23, _omitFieldNames ? '' : 'noEndpointCreation')
    ..aOM<ReplicatedGraphMutation>(24, _omitFieldNames ? '' : 'graphMutation',
        subBuilder: ReplicatedGraphMutation.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  MutationOp clone() => MutationOp()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  MutationOp copyWith(void Function(MutationOp) updates) =>
      super.copyWith((message) => updates(message as MutationOp)) as MutationOp;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static MutationOp create() => MutationOp._();
  @$core.override
  MutationOp createEmptyInstance() => create();
  static $pb.PbList<MutationOp> createRepeated() => $pb.PbList<MutationOp>();
  @$core.pragma('dart2js:noInline')
  static MutationOp getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<MutationOp>(create);
  static MutationOp? _defaultInstance;

  MutationOp_Op whichOp() => _MutationOp_OpByTag[$_whichOneof(0)]!;
  void clearOp() => $_clearField($_whichOneof(0));

  @$pb.TagNumber(1)
  $0.PutVertexRequest get putVertex => $_getN(0);
  @$pb.TagNumber(1)
  set putVertex($0.PutVertexRequest value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasPutVertex() => $_has(0);
  @$pb.TagNumber(1)
  void clearPutVertex() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.PutVertexRequest ensurePutVertex() => $_ensure(0);

  @$pb.TagNumber(2)
  $0.PutVerticesRequest get putVertices => $_getN(1);
  @$pb.TagNumber(2)
  set putVertices($0.PutVerticesRequest value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasPutVertices() => $_has(1);
  @$pb.TagNumber(2)
  void clearPutVertices() => $_clearField(2);
  @$pb.TagNumber(2)
  $0.PutVerticesRequest ensurePutVertices() => $_ensure(1);

  @$pb.TagNumber(3)
  $0.DeleteVertexRequest get deleteVertex => $_getN(2);
  @$pb.TagNumber(3)
  set deleteVertex($0.DeleteVertexRequest value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasDeleteVertex() => $_has(2);
  @$pb.TagNumber(3)
  void clearDeleteVertex() => $_clearField(3);
  @$pb.TagNumber(3)
  $0.DeleteVertexRequest ensureDeleteVertex() => $_ensure(2);

  @$pb.TagNumber(4)
  $0.DeleteVerticesRequest get deleteVertices => $_getN(3);
  @$pb.TagNumber(4)
  set deleteVertices($0.DeleteVerticesRequest value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasDeleteVertices() => $_has(3);
  @$pb.TagNumber(4)
  void clearDeleteVertices() => $_clearField(4);
  @$pb.TagNumber(4)
  $0.DeleteVerticesRequest ensureDeleteVertices() => $_ensure(3);

  @$pb.TagNumber(5)
  $0.DeleteVerticesByPrefixRequest get deleteVerticesByPrefix => $_getN(4);
  @$pb.TagNumber(5)
  set deleteVerticesByPrefix($0.DeleteVerticesByPrefixRequest value) =>
      $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasDeleteVerticesByPrefix() => $_has(4);
  @$pb.TagNumber(5)
  void clearDeleteVerticesByPrefix() => $_clearField(5);
  @$pb.TagNumber(5)
  $0.DeleteVerticesByPrefixRequest ensureDeleteVerticesByPrefix() =>
      $_ensure(4);

  @$pb.TagNumber(6)
  $0.AddEdgeRequest get addEdge => $_getN(5);
  @$pb.TagNumber(6)
  set addEdge($0.AddEdgeRequest value) => $_setField(6, value);
  @$pb.TagNumber(6)
  $core.bool hasAddEdge() => $_has(5);
  @$pb.TagNumber(6)
  void clearAddEdge() => $_clearField(6);
  @$pb.TagNumber(6)
  $0.AddEdgeRequest ensureAddEdge() => $_ensure(5);

  @$pb.TagNumber(7)
  $0.AddEdgesRequest get addEdges => $_getN(6);
  @$pb.TagNumber(7)
  set addEdges($0.AddEdgesRequest value) => $_setField(7, value);
  @$pb.TagNumber(7)
  $core.bool hasAddEdges() => $_has(6);
  @$pb.TagNumber(7)
  void clearAddEdges() => $_clearField(7);
  @$pb.TagNumber(7)
  $0.AddEdgesRequest ensureAddEdges() => $_ensure(6);

  @$pb.TagNumber(8)
  $0.PutEdgeRequest get putEdge => $_getN(7);
  @$pb.TagNumber(8)
  set putEdge($0.PutEdgeRequest value) => $_setField(8, value);
  @$pb.TagNumber(8)
  $core.bool hasPutEdge() => $_has(7);
  @$pb.TagNumber(8)
  void clearPutEdge() => $_clearField(8);
  @$pb.TagNumber(8)
  $0.PutEdgeRequest ensurePutEdge() => $_ensure(7);

  @$pb.TagNumber(9)
  $0.PutEdgesRequest get putEdges => $_getN(8);
  @$pb.TagNumber(9)
  set putEdges($0.PutEdgesRequest value) => $_setField(9, value);
  @$pb.TagNumber(9)
  $core.bool hasPutEdges() => $_has(8);
  @$pb.TagNumber(9)
  void clearPutEdges() => $_clearField(9);
  @$pb.TagNumber(9)
  $0.PutEdgesRequest ensurePutEdges() => $_ensure(8);

  @$pb.TagNumber(10)
  $0.DeleteEdgeRequest get deleteEdge => $_getN(9);
  @$pb.TagNumber(10)
  set deleteEdge($0.DeleteEdgeRequest value) => $_setField(10, value);
  @$pb.TagNumber(10)
  $core.bool hasDeleteEdge() => $_has(9);
  @$pb.TagNumber(10)
  void clearDeleteEdge() => $_clearField(10);
  @$pb.TagNumber(10)
  $0.DeleteEdgeRequest ensureDeleteEdge() => $_ensure(9);

  @$pb.TagNumber(11)
  $0.DeleteEdgesRequest get deleteEdges => $_getN(10);
  @$pb.TagNumber(11)
  set deleteEdges($0.DeleteEdgesRequest value) => $_setField(11, value);
  @$pb.TagNumber(11)
  $core.bool hasDeleteEdges() => $_has(10);
  @$pb.TagNumber(11)
  void clearDeleteEdges() => $_clearField(11);
  @$pb.TagNumber(11)
  $0.DeleteEdgesRequest ensureDeleteEdges() => $_ensure(10);

  @$pb.TagNumber(12)
  $0.DeleteEdgesByPrefixRequest get deleteEdgesByPrefix => $_getN(11);
  @$pb.TagNumber(12)
  set deleteEdgesByPrefix($0.DeleteEdgesByPrefixRequest value) =>
      $_setField(12, value);
  @$pb.TagNumber(12)
  $core.bool hasDeleteEdgesByPrefix() => $_has(11);
  @$pb.TagNumber(12)
  void clearDeleteEdgesByPrefix() => $_clearField(12);
  @$pb.TagNumber(12)
  $0.DeleteEdgesByPrefixRequest ensureDeleteEdgesByPrefix() => $_ensure(11);

  /// Put batches accepted by the server use an ordered, outcome-bearing wire
  /// form. Live payloads and causal barriers remain interleaved in original
  /// request order, so duplicate identities replay exactly as committed even
  /// when the receiver's wall clock differs from the origin's.
  @$pb.TagNumber(13)
  ReplicatedPutVertices get replicatedPutVertices => $_getN(12);
  @$pb.TagNumber(13)
  set replicatedPutVertices(ReplicatedPutVertices value) =>
      $_setField(13, value);
  @$pb.TagNumber(13)
  $core.bool hasReplicatedPutVertices() => $_has(12);
  @$pb.TagNumber(13)
  void clearReplicatedPutVertices() => $_clearField(13);
  @$pb.TagNumber(13)
  ReplicatedPutVertices ensureReplicatedPutVertices() => $_ensure(12);

  @$pb.TagNumber(14)
  ReplicatedPutEdges get replicatedPutEdges => $_getN(13);
  @$pb.TagNumber(14)
  set replicatedPutEdges(ReplicatedPutEdges value) => $_setField(14, value);
  @$pb.TagNumber(14)
  $core.bool hasReplicatedPutEdges() => $_has(13);
  @$pb.TagNumber(14)
  void clearReplicatedPutEdges() => $_clearField(14);
  @$pb.TagNumber(14)
  ReplicatedPutEdges ensureReplicatedPutEdges() => $_ensure(13);

  /// Receipt-bearing exact Edge Delete. A new oneof arm is intentional:
  /// peers unaware of this contract reject the unknown operation instead
  /// of applying a graph-only Delete and advancing the origin watermark.
  @$pb.TagNumber(15)
  ReplicatedReceiptEdgeDelete get replicatedReceiptEdgeDelete => $_getN(14);
  @$pb.TagNumber(15)
  set replicatedReceiptEdgeDelete(ReplicatedReceiptEdgeDelete value) =>
      $_setField(15, value);
  @$pb.TagNumber(15)
  $core.bool hasReplicatedReceiptEdgeDelete() => $_has(14);
  @$pb.TagNumber(15)
  void clearReplicatedReceiptEdgeDelete() => $_clearField(15);
  @$pb.TagNumber(15)
  ReplicatedReceiptEdgeDelete ensureReplicatedReceiptEdgeDelete() =>
      $_ensure(14);

  /// Receipt-bearing Vertex Put/Delete envelopes retain each original
  /// request position and the receiver-local graph projection.
  @$pb.TagNumber(16)
  ReplicatedReceiptVertexPut get replicatedReceiptVertexPut => $_getN(15);
  @$pb.TagNumber(16)
  set replicatedReceiptVertexPut(ReplicatedReceiptVertexPut value) =>
      $_setField(16, value);
  @$pb.TagNumber(16)
  $core.bool hasReplicatedReceiptVertexPut() => $_has(15);
  @$pb.TagNumber(16)
  void clearReplicatedReceiptVertexPut() => $_clearField(16);
  @$pb.TagNumber(16)
  ReplicatedReceiptVertexPut ensureReplicatedReceiptVertexPut() => $_ensure(15);

  @$pb.TagNumber(17)
  ReplicatedReceiptVertexDelete get replicatedReceiptVertexDelete => $_getN(16);
  @$pb.TagNumber(17)
  set replicatedReceiptVertexDelete(ReplicatedReceiptVertexDelete value) =>
      $_setField(17, value);
  @$pb.TagNumber(17)
  $core.bool hasReplicatedReceiptVertexDelete() => $_has(16);
  @$pb.TagNumber(17)
  void clearReplicatedReceiptVertexDelete() => $_clearField(17);
  @$pb.TagNumber(17)
  ReplicatedReceiptVertexDelete ensureReplicatedReceiptVertexDelete() =>
      $_ensure(16);

  /// Receipt-bearing additive Edge contribution. The receipt and original
  /// ContribID remain origin-authoritative while each relay records its own
  /// accepted projection.
  @$pb.TagNumber(18)
  ReplicatedReceiptEdgeAdd get replicatedReceiptEdgeAdd => $_getN(17);
  @$pb.TagNumber(18)
  set replicatedReceiptEdgeAdd(ReplicatedReceiptEdgeAdd value) =>
      $_setField(18, value);
  @$pb.TagNumber(18)
  $core.bool hasReplicatedReceiptEdgeAdd() => $_has(17);
  @$pb.TagNumber(18)
  void clearReplicatedReceiptEdgeAdd() => $_clearField(18);
  @$pb.TagNumber(18)
  ReplicatedReceiptEdgeAdd ensureReplicatedReceiptEdgeAdd() => $_ensure(17);

  @$pb.TagNumber(19)
  $0.DeleteEdgeContributionRequest get deleteEdgeContribution => $_getN(18);
  @$pb.TagNumber(19)
  set deleteEdgeContribution($0.DeleteEdgeContributionRequest value) =>
      $_setField(19, value);
  @$pb.TagNumber(19)
  $core.bool hasDeleteEdgeContribution() => $_has(18);
  @$pb.TagNumber(19)
  void clearDeleteEdgeContribution() => $_clearField(19);
  @$pb.TagNumber(19)
  $0.DeleteEdgeContributionRequest ensureDeleteEdgeContribution() =>
      $_ensure(18);

  @$pb.TagNumber(20)
  $0.DeleteEdgeContributionsRequest get deleteEdgeContributions => $_getN(19);
  @$pb.TagNumber(20)
  set deleteEdgeContributions($0.DeleteEdgeContributionsRequest value) =>
      $_setField(20, value);
  @$pb.TagNumber(20)
  $core.bool hasDeleteEdgeContributions() => $_has(19);
  @$pb.TagNumber(20)
  void clearDeleteEdgeContributions() => $_clearField(20);
  @$pb.TagNumber(20)
  $0.DeleteEdgeContributionsRequest ensureDeleteEdgeContributions() =>
      $_ensure(19);

  /// Independent receipt family; the target ContribID is not the
  /// deletion operation's receipt identity.
  @$pb.TagNumber(21)
  ReplicatedReceiptEdgeContributionDelete
      get replicatedReceiptEdgeContributionDelete => $_getN(20);
  @$pb.TagNumber(21)
  set replicatedReceiptEdgeContributionDelete(
          ReplicatedReceiptEdgeContributionDelete value) =>
      $_setField(21, value);
  @$pb.TagNumber(21)
  $core.bool hasReplicatedReceiptEdgeContributionDelete() => $_has(20);
  @$pb.TagNumber(21)
  void clearReplicatedReceiptEdgeContributionDelete() => $_clearField(21);
  @$pb.TagNumber(21)
  ReplicatedReceiptEdgeContributionDelete
      ensureReplicatedReceiptEdgeContributionDelete() => $_ensure(20);

  /// Local WAL/CDC accepted-effect evidence. Peer apply rejects this arm:
  /// local absence is not a cluster-wide absence proof.
  @$pb.TagNumber(22)
  EdgeCreateEffect get edgeCreateEffect => $_getN(21);
  @$pb.TagNumber(22)
  set edgeCreateEffect(EdgeCreateEffect value) => $_setField(22, value);
  @$pb.TagNumber(22)
  $core.bool hasEdgeCreateEffect() => $_has(21);
  @$pb.TagNumber(22)
  void clearEdgeCreateEffect() => $_clearField(22);
  @$pb.TagNumber(22)
  EdgeCreateEffect ensureEdgeCreateEffect() => $_ensure(21);

  /// Immutable origin effect for Edge Add/Put: replay may update Edge sources
  /// but must never insert, revive, or extend either endpoint Vertex. Origin
  /// liveness is checked separately; peers never re-evaluate that condition.
  /// Only Edge Add/Put and receipt Edge Add arms may carry this flag.
  @$pb.TagNumber(23)
  $core.bool get noEndpointCreation => $_getBF(22);
  @$pb.TagNumber(23)
  set noEndpointCreation($core.bool value) => $_setBool(22, value);
  @$pb.TagNumber(23)
  $core.bool hasNoEndpointCreation() => $_has(22);
  @$pb.TagNumber(23)
  void clearNoEndpointCreation() => $_clearField(23);

  @$pb.TagNumber(24)
  ReplicatedGraphMutation get graphMutation => $_getN(23);
  @$pb.TagNumber(24)
  set graphMutation(ReplicatedGraphMutation value) => $_setField(24, value);
  @$pb.TagNumber(24)
  $core.bool hasGraphMutation() => $_has(23);
  @$pb.TagNumber(24)
  void clearGraphMutation() => $_clearField(24);
  @$pb.TagNumber(24)
  ReplicatedGraphMutation ensureGraphMutation() => $_ensure(23);
}

/// One immutable origin item. Put outcomes come from the original receipt;
/// edge_accepted records origin acceptance independently of receiver projection.
class ReplicatedGraphMutationItem extends $pb.GeneratedMessage {
  factory ReplicatedGraphMutationItem({
    $0.GraphMutationItem? original,
    $0.MutationReceipt? receipt,
    $core.bool? lifecycleReduced,
    $core.bool? edgeAccepted,
  }) {
    final result = create();
    if (original != null) result.original = original;
    if (receipt != null) result.receipt = receipt;
    if (lifecycleReduced != null) result.lifecycleReduced = lifecycleReduced;
    if (edgeAccepted != null) result.edgeAccepted = edgeAccepted;
    return result;
  }

  ReplicatedGraphMutationItem._();

  factory ReplicatedGraphMutationItem.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedGraphMutationItem.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedGraphMutationItem',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<$0.GraphMutationItem>(1, _omitFieldNames ? '' : 'original',
        subBuilder: $0.GraphMutationItem.create)
    ..aOM<$0.MutationReceipt>(2, _omitFieldNames ? '' : 'receipt',
        subBuilder: $0.MutationReceipt.create)
    ..aOB(3, _omitFieldNames ? '' : 'lifecycleReduced')
    ..aOB(4, _omitFieldNames ? '' : 'edgeAccepted')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedGraphMutationItem clone() =>
      ReplicatedGraphMutationItem()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedGraphMutationItem copyWith(
          void Function(ReplicatedGraphMutationItem) updates) =>
      super.copyWith(
              (message) => updates(message as ReplicatedGraphMutationItem))
          as ReplicatedGraphMutationItem;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedGraphMutationItem create() =>
      ReplicatedGraphMutationItem._();
  @$core.override
  ReplicatedGraphMutationItem createEmptyInstance() => create();
  static $pb.PbList<ReplicatedGraphMutationItem> createRepeated() =>
      $pb.PbList<ReplicatedGraphMutationItem>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedGraphMutationItem getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedGraphMutationItem>(create);
  static ReplicatedGraphMutationItem? _defaultInstance;

  @$pb.TagNumber(1)
  $0.GraphMutationItem get original => $_getN(0);
  @$pb.TagNumber(1)
  set original($0.GraphMutationItem value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasOriginal() => $_has(0);
  @$pb.TagNumber(1)
  void clearOriginal() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.GraphMutationItem ensureOriginal() => $_ensure(0);

  @$pb.TagNumber(2)
  $0.MutationReceipt get receipt => $_getN(1);
  @$pb.TagNumber(2)
  set receipt($0.MutationReceipt value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasReceipt() => $_has(1);
  @$pb.TagNumber(2)
  void clearReceipt() => $_clearField(2);
  @$pb.TagNumber(2)
  $0.MutationReceipt ensureReceipt() => $_ensure(1);

  @$pb.TagNumber(3)
  $core.bool get lifecycleReduced => $_getBF(2);
  @$pb.TagNumber(3)
  set lifecycleReduced($core.bool value) => $_setBool(2, value);
  @$pb.TagNumber(3)
  $core.bool hasLifecycleReduced() => $_has(2);
  @$pb.TagNumber(3)
  void clearLifecycleReduced() => $_clearField(3);

  @$pb.TagNumber(4)
  $core.bool get edgeAccepted => $_getBF(3);
  @$pb.TagNumber(4)
  set edgeAccepted($core.bool value) => $_setBool(3, value);
  @$pb.TagNumber(4)
  $core.bool hasEdgeAccepted() => $_has(3);
  @$pb.TagNumber(4)
  void clearEdgeAccepted() => $_clearField(4);
}

enum GraphMutationProjection_Effect { putVertex, addEdge, notSet }

class GraphMutationProjection extends $pb.GeneratedMessage {
  factory GraphMutationProjection({
    $core.int? itemIndex,
    ReplicatedPutVertex? putVertex,
    $core.bool? addEdge,
  }) {
    final result = create();
    if (itemIndex != null) result.itemIndex = itemIndex;
    if (putVertex != null) result.putVertex = putVertex;
    if (addEdge != null) result.addEdge = addEdge;
    return result;
  }

  GraphMutationProjection._();

  factory GraphMutationProjection.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory GraphMutationProjection.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static const $core.Map<$core.int, GraphMutationProjection_Effect>
      _GraphMutationProjection_EffectByTag = {
    2: GraphMutationProjection_Effect.putVertex,
    3: GraphMutationProjection_Effect.addEdge,
    0: GraphMutationProjection_Effect.notSet
  };
  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'GraphMutationProjection',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..oo(0, [2, 3])
    ..a<$core.int>(1, _omitFieldNames ? '' : 'itemIndex', $pb.PbFieldType.OU3)
    ..aOM<ReplicatedPutVertex>(2, _omitFieldNames ? '' : 'putVertex',
        subBuilder: ReplicatedPutVertex.create)
    ..aOB(3, _omitFieldNames ? '' : 'addEdge')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  GraphMutationProjection clone() =>
      GraphMutationProjection()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  GraphMutationProjection copyWith(
          void Function(GraphMutationProjection) updates) =>
      super.copyWith((message) => updates(message as GraphMutationProjection))
          as GraphMutationProjection;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static GraphMutationProjection create() => GraphMutationProjection._();
  @$core.override
  GraphMutationProjection createEmptyInstance() => create();
  static $pb.PbList<GraphMutationProjection> createRepeated() =>
      $pb.PbList<GraphMutationProjection>();
  @$core.pragma('dart2js:noInline')
  static GraphMutationProjection getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<GraphMutationProjection>(create);
  static GraphMutationProjection? _defaultInstance;

  GraphMutationProjection_Effect whichEffect() =>
      _GraphMutationProjection_EffectByTag[$_whichOneof(0)]!;
  void clearEffect() => $_clearField($_whichOneof(0));

  @$pb.TagNumber(1)
  $core.int get itemIndex => $_getIZ(0);
  @$pb.TagNumber(1)
  set itemIndex($core.int value) => $_setUnsignedInt32(0, value);
  @$pb.TagNumber(1)
  $core.bool hasItemIndex() => $_has(0);
  @$pb.TagNumber(1)
  void clearItemIndex() => $_clearField(1);

  @$pb.TagNumber(2)
  ReplicatedPutVertex get putVertex => $_getN(1);
  @$pb.TagNumber(2)
  set putVertex(ReplicatedPutVertex value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasPutVertex() => $_has(1);
  @$pb.TagNumber(2)
  void clearPutVertex() => $_clearField(2);
  @$pb.TagNumber(2)
  ReplicatedPutVertex ensurePutVertex() => $_ensure(1);

  @$pb.TagNumber(3)
  $core.bool get addEdge => $_getBF(2);
  @$pb.TagNumber(3)
  set addEdge($core.bool value) => $_setBool(2, value);
  @$pb.TagNumber(3)
  $core.bool hasAddEdge() => $_has(2);
  @$pb.TagNumber(3)
  void clearAddEdge() => $_clearField(3);
}

/// One origin identity outside this message binds the whole mixed call.
/// Relays preserve items; local WAL records the accepted receiver projection.
class ReplicatedGraphMutation extends $pb.GeneratedMessage {
  factory ReplicatedGraphMutation({
    $core.int? version,
    $core.List<$core.int>? deploymentEpoch,
    $core.List<$core.int>? policyFingerprint,
    $core.Iterable<ReplicatedGraphMutationItem>? items,
    $core.Iterable<GraphMutationProjection>? projection,
  }) {
    final result = create();
    if (version != null) result.version = version;
    if (deploymentEpoch != null) result.deploymentEpoch = deploymentEpoch;
    if (policyFingerprint != null) result.policyFingerprint = policyFingerprint;
    if (items != null) result.items.addAll(items);
    if (projection != null) result.projection.addAll(projection);
    return result;
  }

  ReplicatedGraphMutation._();

  factory ReplicatedGraphMutation.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedGraphMutation.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedGraphMutation',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.int>(1, _omitFieldNames ? '' : 'version', $pb.PbFieldType.OU3)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'deploymentEpoch', $pb.PbFieldType.OY)
    ..a<$core.List<$core.int>>(
        3, _omitFieldNames ? '' : 'policyFingerprint', $pb.PbFieldType.OY)
    ..pc<ReplicatedGraphMutationItem>(
        4, _omitFieldNames ? '' : 'items', $pb.PbFieldType.PM,
        subBuilder: ReplicatedGraphMutationItem.create)
    ..pc<GraphMutationProjection>(
        5, _omitFieldNames ? '' : 'projection', $pb.PbFieldType.PM,
        subBuilder: GraphMutationProjection.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedGraphMutation clone() =>
      ReplicatedGraphMutation()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedGraphMutation copyWith(
          void Function(ReplicatedGraphMutation) updates) =>
      super.copyWith((message) => updates(message as ReplicatedGraphMutation))
          as ReplicatedGraphMutation;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedGraphMutation create() => ReplicatedGraphMutation._();
  @$core.override
  ReplicatedGraphMutation createEmptyInstance() => create();
  static $pb.PbList<ReplicatedGraphMutation> createRepeated() =>
      $pb.PbList<ReplicatedGraphMutation>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedGraphMutation getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedGraphMutation>(create);
  static ReplicatedGraphMutation? _defaultInstance;

  @$pb.TagNumber(1)
  $core.int get version => $_getIZ(0);
  @$pb.TagNumber(1)
  set version($core.int value) => $_setUnsignedInt32(0, value);
  @$pb.TagNumber(1)
  $core.bool hasVersion() => $_has(0);
  @$pb.TagNumber(1)
  void clearVersion() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get deploymentEpoch => $_getN(1);
  @$pb.TagNumber(2)
  set deploymentEpoch($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasDeploymentEpoch() => $_has(1);
  @$pb.TagNumber(2)
  void clearDeploymentEpoch() => $_clearField(2);

  @$pb.TagNumber(3)
  $core.List<$core.int> get policyFingerprint => $_getN(2);
  @$pb.TagNumber(3)
  set policyFingerprint($core.List<$core.int> value) => $_setBytes(2, value);
  @$pb.TagNumber(3)
  $core.bool hasPolicyFingerprint() => $_has(2);
  @$pb.TagNumber(3)
  void clearPolicyFingerprint() => $_clearField(3);

  @$pb.TagNumber(4)
  $pb.PbList<ReplicatedGraphMutationItem> get items => $_getList(3);

  @$pb.TagNumber(5)
  $pb.PbList<GraphMutationProjection> get projection => $_getList(4);
}

/// Retains the origin decision; restore never re-evaluates rejected positions.
class EdgeCreateEffectItem extends $pb.GeneratedMessage {
  factory EdgeCreateEffectItem({
    $0.Edge? original,
    $0.CreateEdgeOutcome? outcome,
    $0.MutationReceipt? receipt,
  }) {
    final result = create();
    if (original != null) result.original = original;
    if (outcome != null) result.outcome = outcome;
    if (receipt != null) result.receipt = receipt;
    return result;
  }

  EdgeCreateEffectItem._();

  factory EdgeCreateEffectItem.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory EdgeCreateEffectItem.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'EdgeCreateEffectItem',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<$0.Edge>(1, _omitFieldNames ? '' : 'original',
        subBuilder: $0.Edge.create)
    ..e<$0.CreateEdgeOutcome>(
        2, _omitFieldNames ? '' : 'outcome', $pb.PbFieldType.OE,
        defaultOrMaker: $0.CreateEdgeOutcome.CREATE_EDGE_OUTCOME_UNSPECIFIED,
        valueOf: $0.CreateEdgeOutcome.valueOf,
        enumValues: $0.CreateEdgeOutcome.values)
    ..aOM<$0.MutationReceipt>(3, _omitFieldNames ? '' : 'receipt',
        subBuilder: $0.MutationReceipt.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  EdgeCreateEffectItem clone() =>
      EdgeCreateEffectItem()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  EdgeCreateEffectItem copyWith(void Function(EdgeCreateEffectItem) updates) =>
      super.copyWith((message) => updates(message as EdgeCreateEffectItem))
          as EdgeCreateEffectItem;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static EdgeCreateEffectItem create() => EdgeCreateEffectItem._();
  @$core.override
  EdgeCreateEffectItem createEmptyInstance() => create();
  static $pb.PbList<EdgeCreateEffectItem> createRepeated() =>
      $pb.PbList<EdgeCreateEffectItem>();
  @$core.pragma('dart2js:noInline')
  static EdgeCreateEffectItem getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<EdgeCreateEffectItem>(create);
  static EdgeCreateEffectItem? _defaultInstance;

  @$pb.TagNumber(1)
  $0.Edge get original => $_getN(0);
  @$pb.TagNumber(1)
  set original($0.Edge value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasOriginal() => $_has(0);
  @$pb.TagNumber(1)
  void clearOriginal() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.Edge ensureOriginal() => $_ensure(0);

  @$pb.TagNumber(2)
  $0.CreateEdgeOutcome get outcome => $_getN(1);
  @$pb.TagNumber(2)
  set outcome($0.CreateEdgeOutcome value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasOutcome() => $_has(1);
  @$pb.TagNumber(2)
  void clearOutcome() => $_clearField(2);

  @$pb.TagNumber(3)
  $0.MutationReceipt get receipt => $_getN(2);
  @$pb.TagNumber(3)
  set receipt($0.MutationReceipt value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasReceipt() => $_has(2);
  @$pb.TagNumber(3)
  void clearReceipt() => $_clearField(3);
  @$pb.TagNumber(3)
  $0.MutationReceipt ensureReceipt() => $_ensure(2);
}

/// Receipt fields are all present or all absent. No receiver may treat this as
/// an unconditional Put/Add, fabricate endpoints, or overwrite a live Edge.
class EdgeCreateEffect extends $pb.GeneratedMessage {
  factory EdgeCreateEffect({
    $core.Iterable<EdgeCreateEffectItem>? items,
    $core.List<$core.int>? deploymentEpoch,
    $core.List<$core.int>? policyFingerprint,
  }) {
    final result = create();
    if (items != null) result.items.addAll(items);
    if (deploymentEpoch != null) result.deploymentEpoch = deploymentEpoch;
    if (policyFingerprint != null) result.policyFingerprint = policyFingerprint;
    return result;
  }

  EdgeCreateEffect._();

  factory EdgeCreateEffect.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory EdgeCreateEffect.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'EdgeCreateEffect',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..pc<EdgeCreateEffectItem>(
        1, _omitFieldNames ? '' : 'items', $pb.PbFieldType.PM,
        subBuilder: EdgeCreateEffectItem.create)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'deploymentEpoch', $pb.PbFieldType.OY)
    ..a<$core.List<$core.int>>(
        3, _omitFieldNames ? '' : 'policyFingerprint', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  EdgeCreateEffect clone() => EdgeCreateEffect()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  EdgeCreateEffect copyWith(void Function(EdgeCreateEffect) updates) =>
      super.copyWith((message) => updates(message as EdgeCreateEffect))
          as EdgeCreateEffect;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static EdgeCreateEffect create() => EdgeCreateEffect._();
  @$core.override
  EdgeCreateEffect createEmptyInstance() => create();
  static $pb.PbList<EdgeCreateEffect> createRepeated() =>
      $pb.PbList<EdgeCreateEffect>();
  @$core.pragma('dart2js:noInline')
  static EdgeCreateEffect getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<EdgeCreateEffect>(create);
  static EdgeCreateEffect? _defaultInstance;

  @$pb.TagNumber(1)
  $pb.PbList<EdgeCreateEffectItem> get items => $_getList(0);

  @$pb.TagNumber(2)
  $core.List<$core.int> get deploymentEpoch => $_getN(1);
  @$pb.TagNumber(2)
  set deploymentEpoch($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasDeploymentEpoch() => $_has(1);
  @$pb.TagNumber(2)
  void clearDeploymentEpoch() => $_clearField(2);

  @$pb.TagNumber(3)
  $core.List<$core.int> get policyFingerprint => $_getN(2);
  @$pb.TagNumber(3)
  set policyFingerprint($core.List<$core.int> value) => $_setBytes(2, value);
  @$pb.TagNumber(3)
  $core.bool hasPolicyFingerprint() => $_has(2);
  @$pb.TagNumber(3)
  void clearPolicyFingerprint() => $_clearField(3);
}

/// One request-index-aligned item in a receipt-bearing Edge Delete. The
/// receipt retains the original result even when a later mutation changes the
/// graph. An accepted item may have existed=false yet create a causal floor.
class ReplicatedReceiptEdgeDeleteItem extends $pb.GeneratedMessage {
  factory ReplicatedReceiptEdgeDeleteItem({
    $0.EdgeKey? key,
    $0.MutationReceipt? receipt,
    $core.bool? causallyAccepted,
  }) {
    final result = create();
    if (key != null) result.key = key;
    if (receipt != null) result.receipt = receipt;
    if (causallyAccepted != null) result.causallyAccepted = causallyAccepted;
    return result;
  }

  ReplicatedReceiptEdgeDeleteItem._();

  factory ReplicatedReceiptEdgeDeleteItem.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptEdgeDeleteItem.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptEdgeDeleteItem',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<$0.EdgeKey>(1, _omitFieldNames ? '' : 'key',
        subBuilder: $0.EdgeKey.create)
    ..aOM<$0.MutationReceipt>(2, _omitFieldNames ? '' : 'receipt',
        subBuilder: $0.MutationReceipt.create)
    ..aOB(3, _omitFieldNames ? '' : 'causallyAccepted')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeDeleteItem clone() =>
      ReplicatedReceiptEdgeDeleteItem()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeDeleteItem copyWith(
          void Function(ReplicatedReceiptEdgeDeleteItem) updates) =>
      super.copyWith(
              (message) => updates(message as ReplicatedReceiptEdgeDeleteItem))
          as ReplicatedReceiptEdgeDeleteItem;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeDeleteItem create() =>
      ReplicatedReceiptEdgeDeleteItem._();
  @$core.override
  ReplicatedReceiptEdgeDeleteItem createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptEdgeDeleteItem> createRepeated() =>
      $pb.PbList<ReplicatedReceiptEdgeDeleteItem>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeDeleteItem getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedReceiptEdgeDeleteItem>(
          create);
  static ReplicatedReceiptEdgeDeleteItem? _defaultInstance;

  @$pb.TagNumber(1)
  $0.EdgeKey get key => $_getN(0);
  @$pb.TagNumber(1)
  set key($0.EdgeKey value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasKey() => $_has(0);
  @$pb.TagNumber(1)
  void clearKey() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.EdgeKey ensureKey() => $_ensure(0);

  @$pb.TagNumber(2)
  $0.MutationReceipt get receipt => $_getN(1);
  @$pb.TagNumber(2)
  set receipt($0.MutationReceipt value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasReceipt() => $_has(1);
  @$pb.TagNumber(2)
  void clearReceipt() => $_clearField(2);
  @$pb.TagNumber(2)
  $0.MutationReceipt ensureReceipt() => $_ensure(1);

  @$pb.TagNumber(3)
  $core.bool get causallyAccepted => $_getBF(2);
  @$pb.TagNumber(3)
  set causallyAccepted($core.bool value) => $_setBool(2, value);
  @$pb.TagNumber(3)
  $core.bool hasCausallyAccepted() => $_has(2);
  @$pb.TagNumber(3)
  void clearCausallyAccepted() => $_clearField(3);
}

/// A complete, ordered logical call. Mutation.seq/origin/hlc outside this
/// message are the sole causal coordinate. Receipt epoch and policy are kept
/// alongside the graph transition; no-op calls still consume that sequence.
/// Receipt-aware peers persist and relay this arm without projecting it into a
/// graph-only Delete.
class ReplicatedReceiptEdgeDelete extends $pb.GeneratedMessage {
  factory ReplicatedReceiptEdgeDelete({
    $core.List<$core.int>? deploymentEpoch,
    $core.List<$core.int>? policyFingerprint,
    $1.Timestamp? tombstoneExpiration,
    $core.Iterable<ReplicatedReceiptEdgeDeleteItem>? items,
  }) {
    final result = create();
    if (deploymentEpoch != null) result.deploymentEpoch = deploymentEpoch;
    if (policyFingerprint != null) result.policyFingerprint = policyFingerprint;
    if (tombstoneExpiration != null)
      result.tombstoneExpiration = tombstoneExpiration;
    if (items != null) result.items.addAll(items);
    return result;
  }

  ReplicatedReceiptEdgeDelete._();

  factory ReplicatedReceiptEdgeDelete.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptEdgeDelete.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptEdgeDelete',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'deploymentEpoch', $pb.PbFieldType.OY)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'policyFingerprint', $pb.PbFieldType.OY)
    ..aOM<$1.Timestamp>(3, _omitFieldNames ? '' : 'tombstoneExpiration',
        subBuilder: $1.Timestamp.create)
    ..pc<ReplicatedReceiptEdgeDeleteItem>(
        4, _omitFieldNames ? '' : 'items', $pb.PbFieldType.PM,
        subBuilder: ReplicatedReceiptEdgeDeleteItem.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeDelete clone() =>
      ReplicatedReceiptEdgeDelete()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeDelete copyWith(
          void Function(ReplicatedReceiptEdgeDelete) updates) =>
      super.copyWith(
              (message) => updates(message as ReplicatedReceiptEdgeDelete))
          as ReplicatedReceiptEdgeDelete;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeDelete create() =>
      ReplicatedReceiptEdgeDelete._();
  @$core.override
  ReplicatedReceiptEdgeDelete createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptEdgeDelete> createRepeated() =>
      $pb.PbList<ReplicatedReceiptEdgeDelete>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeDelete getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedReceiptEdgeDelete>(create);
  static ReplicatedReceiptEdgeDelete? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get deploymentEpoch => $_getN(0);
  @$pb.TagNumber(1)
  set deploymentEpoch($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasDeploymentEpoch() => $_has(0);
  @$pb.TagNumber(1)
  void clearDeploymentEpoch() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get policyFingerprint => $_getN(1);
  @$pb.TagNumber(2)
  set policyFingerprint($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasPolicyFingerprint() => $_has(1);
  @$pb.TagNumber(2)
  void clearPolicyFingerprint() => $_clearField(2);

  @$pb.TagNumber(3)
  $1.Timestamp get tombstoneExpiration => $_getN(2);
  @$pb.TagNumber(3)
  set tombstoneExpiration($1.Timestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasTombstoneExpiration() => $_has(2);
  @$pb.TagNumber(3)
  void clearTombstoneExpiration() => $_clearField(3);
  @$pb.TagNumber(3)
  $1.Timestamp ensureTombstoneExpiration() => $_ensure(2);

  @$pb.TagNumber(4)
  $pb.PbList<ReplicatedReceiptEdgeDeleteItem> get items => $_getList(3);
}

class ReplicatedReceiptEdgeContributionDeleteItem extends $pb.GeneratedMessage {
  factory ReplicatedReceiptEdgeContributionDeleteItem({
    $0.EdgeContributionKey? key,
    $0.MutationReceipt? receipt,
    $core.bool? causallyAccepted,
  }) {
    final result = create();
    if (key != null) result.key = key;
    if (receipt != null) result.receipt = receipt;
    if (causallyAccepted != null) result.causallyAccepted = causallyAccepted;
    return result;
  }

  ReplicatedReceiptEdgeContributionDeleteItem._();

  factory ReplicatedReceiptEdgeContributionDeleteItem.fromBuffer(
          $core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptEdgeContributionDeleteItem.fromJson(
          $core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptEdgeContributionDeleteItem',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<$0.EdgeContributionKey>(1, _omitFieldNames ? '' : 'key',
        subBuilder: $0.EdgeContributionKey.create)
    ..aOM<$0.MutationReceipt>(2, _omitFieldNames ? '' : 'receipt',
        subBuilder: $0.MutationReceipt.create)
    ..aOB(3, _omitFieldNames ? '' : 'causallyAccepted')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeContributionDeleteItem clone() =>
      ReplicatedReceiptEdgeContributionDeleteItem()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeContributionDeleteItem copyWith(
          void Function(ReplicatedReceiptEdgeContributionDeleteItem) updates) =>
      super.copyWith((message) =>
              updates(message as ReplicatedReceiptEdgeContributionDeleteItem))
          as ReplicatedReceiptEdgeContributionDeleteItem;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeContributionDeleteItem create() =>
      ReplicatedReceiptEdgeContributionDeleteItem._();
  @$core.override
  ReplicatedReceiptEdgeContributionDeleteItem createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptEdgeContributionDeleteItem>
      createRepeated() =>
          $pb.PbList<ReplicatedReceiptEdgeContributionDeleteItem>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeContributionDeleteItem getDefault() =>
      _defaultInstance ??= $pb.GeneratedMessage.$_defaultFor<
          ReplicatedReceiptEdgeContributionDeleteItem>(create);
  static ReplicatedReceiptEdgeContributionDeleteItem? _defaultInstance;

  @$pb.TagNumber(1)
  $0.EdgeContributionKey get key => $_getN(0);
  @$pb.TagNumber(1)
  set key($0.EdgeContributionKey value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasKey() => $_has(0);
  @$pb.TagNumber(1)
  void clearKey() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.EdgeContributionKey ensureKey() => $_ensure(0);

  @$pb.TagNumber(2)
  $0.MutationReceipt get receipt => $_getN(1);
  @$pb.TagNumber(2)
  set receipt($0.MutationReceipt value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasReceipt() => $_has(1);
  @$pb.TagNumber(2)
  void clearReceipt() => $_clearField(2);
  @$pb.TagNumber(2)
  $0.MutationReceipt ensureReceipt() => $_ensure(1);

  @$pb.TagNumber(3)
  $core.bool get causallyAccepted => $_getBF(2);
  @$pb.TagNumber(3)
  set causallyAccepted($core.bool value) => $_setBool(2, value);
  @$pb.TagNumber(3)
  $core.bool hasCausallyAccepted() => $_has(2);
  @$pb.TagNumber(3)
  void clearCausallyAccepted() => $_clearField(3);
}

class ReplicatedReceiptEdgeContributionDelete extends $pb.GeneratedMessage {
  factory ReplicatedReceiptEdgeContributionDelete({
    $core.List<$core.int>? deploymentEpoch,
    $core.List<$core.int>? policyFingerprint,
    $1.Timestamp? tombstoneExpiration,
    $core.Iterable<ReplicatedReceiptEdgeContributionDeleteItem>? items,
  }) {
    final result = create();
    if (deploymentEpoch != null) result.deploymentEpoch = deploymentEpoch;
    if (policyFingerprint != null) result.policyFingerprint = policyFingerprint;
    if (tombstoneExpiration != null)
      result.tombstoneExpiration = tombstoneExpiration;
    if (items != null) result.items.addAll(items);
    return result;
  }

  ReplicatedReceiptEdgeContributionDelete._();

  factory ReplicatedReceiptEdgeContributionDelete.fromBuffer(
          $core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptEdgeContributionDelete.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptEdgeContributionDelete',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'deploymentEpoch', $pb.PbFieldType.OY)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'policyFingerprint', $pb.PbFieldType.OY)
    ..aOM<$1.Timestamp>(3, _omitFieldNames ? '' : 'tombstoneExpiration',
        subBuilder: $1.Timestamp.create)
    ..pc<ReplicatedReceiptEdgeContributionDeleteItem>(
        4, _omitFieldNames ? '' : 'items', $pb.PbFieldType.PM,
        subBuilder: ReplicatedReceiptEdgeContributionDeleteItem.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeContributionDelete clone() =>
      ReplicatedReceiptEdgeContributionDelete()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeContributionDelete copyWith(
          void Function(ReplicatedReceiptEdgeContributionDelete) updates) =>
      super.copyWith((message) =>
              updates(message as ReplicatedReceiptEdgeContributionDelete))
          as ReplicatedReceiptEdgeContributionDelete;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeContributionDelete create() =>
      ReplicatedReceiptEdgeContributionDelete._();
  @$core.override
  ReplicatedReceiptEdgeContributionDelete createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptEdgeContributionDelete> createRepeated() =>
      $pb.PbList<ReplicatedReceiptEdgeContributionDelete>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeContributionDelete getDefault() =>
      _defaultInstance ??= $pb.GeneratedMessage.$_defaultFor<
          ReplicatedReceiptEdgeContributionDelete>(create);
  static ReplicatedReceiptEdgeContributionDelete? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get deploymentEpoch => $_getN(0);
  @$pb.TagNumber(1)
  set deploymentEpoch($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasDeploymentEpoch() => $_has(0);
  @$pb.TagNumber(1)
  void clearDeploymentEpoch() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get policyFingerprint => $_getN(1);
  @$pb.TagNumber(2)
  set policyFingerprint($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasPolicyFingerprint() => $_has(1);
  @$pb.TagNumber(2)
  void clearPolicyFingerprint() => $_clearField(2);

  @$pb.TagNumber(3)
  $1.Timestamp get tombstoneExpiration => $_getN(2);
  @$pb.TagNumber(3)
  set tombstoneExpiration($1.Timestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasTombstoneExpiration() => $_has(2);
  @$pb.TagNumber(3)
  void clearTombstoneExpiration() => $_clearField(3);
  @$pb.TagNumber(3)
  $1.Timestamp ensureTombstoneExpiration() => $_ensure(2);

  @$pb.TagNumber(4)
  $pb.PbList<ReplicatedReceiptEdgeContributionDeleteItem> get items =>
      $_getList(3);
}

/// One request-index-aligned item in a receipt-bearing Vertex Put. Original
/// retains the complete semantic intent. Accepted is omitted when this receiver
/// has no graph effect; when present it is either a live value or an explicit
/// causal barrier and is never re-evaluated against if_absent.
class ReplicatedReceiptVertexPutItem extends $pb.GeneratedMessage {
  factory ReplicatedReceiptVertexPutItem({
    $0.Vertex? original,
    $0.MutationReceipt? receipt,
    ReplicatedPutVertex? accepted,
    $core.bool? lifecycleReduced,
  }) {
    final result = create();
    if (original != null) result.original = original;
    if (receipt != null) result.receipt = receipt;
    if (accepted != null) result.accepted = accepted;
    if (lifecycleReduced != null) result.lifecycleReduced = lifecycleReduced;
    return result;
  }

  ReplicatedReceiptVertexPutItem._();

  factory ReplicatedReceiptVertexPutItem.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptVertexPutItem.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptVertexPutItem',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<$0.Vertex>(1, _omitFieldNames ? '' : 'original',
        subBuilder: $0.Vertex.create)
    ..aOM<$0.MutationReceipt>(2, _omitFieldNames ? '' : 'receipt',
        subBuilder: $0.MutationReceipt.create)
    ..aOM<ReplicatedPutVertex>(3, _omitFieldNames ? '' : 'accepted',
        subBuilder: ReplicatedPutVertex.create)
    ..aOB(4, _omitFieldNames ? '' : 'lifecycleReduced')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptVertexPutItem clone() =>
      ReplicatedReceiptVertexPutItem()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptVertexPutItem copyWith(
          void Function(ReplicatedReceiptVertexPutItem) updates) =>
      super.copyWith(
              (message) => updates(message as ReplicatedReceiptVertexPutItem))
          as ReplicatedReceiptVertexPutItem;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptVertexPutItem create() =>
      ReplicatedReceiptVertexPutItem._();
  @$core.override
  ReplicatedReceiptVertexPutItem createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptVertexPutItem> createRepeated() =>
      $pb.PbList<ReplicatedReceiptVertexPutItem>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptVertexPutItem getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedReceiptVertexPutItem>(create);
  static ReplicatedReceiptVertexPutItem? _defaultInstance;

  @$pb.TagNumber(1)
  $0.Vertex get original => $_getN(0);
  @$pb.TagNumber(1)
  set original($0.Vertex value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasOriginal() => $_has(0);
  @$pb.TagNumber(1)
  void clearOriginal() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.Vertex ensureOriginal() => $_ensure(0);

  @$pb.TagNumber(2)
  $0.MutationReceipt get receipt => $_getN(1);
  @$pb.TagNumber(2)
  set receipt($0.MutationReceipt value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasReceipt() => $_has(1);
  @$pb.TagNumber(2)
  void clearReceipt() => $_clearField(2);
  @$pb.TagNumber(2)
  $0.MutationReceipt ensureReceipt() => $_ensure(1);

  @$pb.TagNumber(3)
  ReplicatedPutVertex get accepted => $_getN(2);
  @$pb.TagNumber(3)
  set accepted(ReplicatedPutVertex value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasAccepted() => $_has(2);
  @$pb.TagNumber(3)
  void clearAccepted() => $_clearField(3);
  @$pb.TagNumber(3)
  ReplicatedPutVertex ensureAccepted() => $_ensure(2);

  /// Immutable origin application-time effect, preserved on replay/status.
  @$pb.TagNumber(4)
  $core.bool get lifecycleReduced => $_getBF(3);
  @$pb.TagNumber(4)
  set lifecycleReduced($core.bool value) => $_setBool(3, value);
  @$pb.TagNumber(4)
  $core.bool hasLifecycleReduced() => $_has(3);
  @$pb.TagNumber(4)
  void clearLifecycleReduced() => $_clearField(4);
}

/// A complete ordered conditional Vertex Put call. A call with no accepted
/// graph effects still consumes Mutation.seq and persists every exact result.
class ReplicatedReceiptVertexPut extends $pb.GeneratedMessage {
  factory ReplicatedReceiptVertexPut({
    $core.List<$core.int>? deploymentEpoch,
    $core.List<$core.int>? policyFingerprint,
    $core.bool? ifAbsent,
    $core.Iterable<ReplicatedReceiptVertexPutItem>? items,
  }) {
    final result = create();
    if (deploymentEpoch != null) result.deploymentEpoch = deploymentEpoch;
    if (policyFingerprint != null) result.policyFingerprint = policyFingerprint;
    if (ifAbsent != null) result.ifAbsent = ifAbsent;
    if (items != null) result.items.addAll(items);
    return result;
  }

  ReplicatedReceiptVertexPut._();

  factory ReplicatedReceiptVertexPut.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptVertexPut.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptVertexPut',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'deploymentEpoch', $pb.PbFieldType.OY)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'policyFingerprint', $pb.PbFieldType.OY)
    ..aOB(3, _omitFieldNames ? '' : 'ifAbsent')
    ..pc<ReplicatedReceiptVertexPutItem>(
        4, _omitFieldNames ? '' : 'items', $pb.PbFieldType.PM,
        subBuilder: ReplicatedReceiptVertexPutItem.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptVertexPut clone() =>
      ReplicatedReceiptVertexPut()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptVertexPut copyWith(
          void Function(ReplicatedReceiptVertexPut) updates) =>
      super.copyWith(
              (message) => updates(message as ReplicatedReceiptVertexPut))
          as ReplicatedReceiptVertexPut;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptVertexPut create() => ReplicatedReceiptVertexPut._();
  @$core.override
  ReplicatedReceiptVertexPut createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptVertexPut> createRepeated() =>
      $pb.PbList<ReplicatedReceiptVertexPut>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptVertexPut getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedReceiptVertexPut>(create);
  static ReplicatedReceiptVertexPut? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get deploymentEpoch => $_getN(0);
  @$pb.TagNumber(1)
  set deploymentEpoch($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasDeploymentEpoch() => $_has(0);
  @$pb.TagNumber(1)
  void clearDeploymentEpoch() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get policyFingerprint => $_getN(1);
  @$pb.TagNumber(2)
  set policyFingerprint($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasPolicyFingerprint() => $_has(1);
  @$pb.TagNumber(2)
  void clearPolicyFingerprint() => $_clearField(2);

  @$pb.TagNumber(3)
  $core.bool get ifAbsent => $_getBF(2);
  @$pb.TagNumber(3)
  set ifAbsent($core.bool value) => $_setBool(2, value);
  @$pb.TagNumber(3)
  $core.bool hasIfAbsent() => $_has(2);
  @$pb.TagNumber(3)
  void clearIfAbsent() => $_clearField(3);

  @$pb.TagNumber(4)
  $pb.PbList<ReplicatedReceiptVertexPutItem> get items => $_getList(3);
}

/// One request-index-aligned item in a receipt-bearing exact Vertex Delete.
/// causally_accepted may be true when existed=false because the Delete still
/// installs an identity floor.
class ReplicatedReceiptVertexDeleteItem extends $pb.GeneratedMessage {
  factory ReplicatedReceiptVertexDeleteItem({
    $core.String? key,
    $0.MutationReceipt? receipt,
    $core.bool? causallyAccepted,
  }) {
    final result = create();
    if (key != null) result.key = key;
    if (receipt != null) result.receipt = receipt;
    if (causallyAccepted != null) result.causallyAccepted = causallyAccepted;
    return result;
  }

  ReplicatedReceiptVertexDeleteItem._();

  factory ReplicatedReceiptVertexDeleteItem.fromBuffer(
          $core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptVertexDeleteItem.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptVertexDeleteItem',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'key')
    ..aOM<$0.MutationReceipt>(2, _omitFieldNames ? '' : 'receipt',
        subBuilder: $0.MutationReceipt.create)
    ..aOB(3, _omitFieldNames ? '' : 'causallyAccepted')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptVertexDeleteItem clone() =>
      ReplicatedReceiptVertexDeleteItem()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptVertexDeleteItem copyWith(
          void Function(ReplicatedReceiptVertexDeleteItem) updates) =>
      super.copyWith((message) =>
              updates(message as ReplicatedReceiptVertexDeleteItem))
          as ReplicatedReceiptVertexDeleteItem;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptVertexDeleteItem create() =>
      ReplicatedReceiptVertexDeleteItem._();
  @$core.override
  ReplicatedReceiptVertexDeleteItem createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptVertexDeleteItem> createRepeated() =>
      $pb.PbList<ReplicatedReceiptVertexDeleteItem>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptVertexDeleteItem getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedReceiptVertexDeleteItem>(
          create);
  static ReplicatedReceiptVertexDeleteItem? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get key => $_getSZ(0);
  @$pb.TagNumber(1)
  set key($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasKey() => $_has(0);
  @$pb.TagNumber(1)
  void clearKey() => $_clearField(1);

  @$pb.TagNumber(2)
  $0.MutationReceipt get receipt => $_getN(1);
  @$pb.TagNumber(2)
  set receipt($0.MutationReceipt value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasReceipt() => $_has(1);
  @$pb.TagNumber(2)
  void clearReceipt() => $_clearField(2);
  @$pb.TagNumber(2)
  $0.MutationReceipt ensureReceipt() => $_ensure(1);

  @$pb.TagNumber(3)
  $core.bool get causallyAccepted => $_getBF(2);
  @$pb.TagNumber(3)
  set causallyAccepted($core.bool value) => $_setBool(2, value);
  @$pb.TagNumber(3)
  $core.bool hasCausallyAccepted() => $_has(2);
  @$pb.TagNumber(3)
  void clearCausallyAccepted() => $_clearField(3);
}

/// A complete ordered exact Vertex Delete call. Prefix Delete is deliberately
/// excluded from the receipt-capable mutation families.
class ReplicatedReceiptVertexDelete extends $pb.GeneratedMessage {
  factory ReplicatedReceiptVertexDelete({
    $core.List<$core.int>? deploymentEpoch,
    $core.List<$core.int>? policyFingerprint,
    $1.Timestamp? tombstoneExpiration,
    $core.Iterable<ReplicatedReceiptVertexDeleteItem>? items,
  }) {
    final result = create();
    if (deploymentEpoch != null) result.deploymentEpoch = deploymentEpoch;
    if (policyFingerprint != null) result.policyFingerprint = policyFingerprint;
    if (tombstoneExpiration != null)
      result.tombstoneExpiration = tombstoneExpiration;
    if (items != null) result.items.addAll(items);
    return result;
  }

  ReplicatedReceiptVertexDelete._();

  factory ReplicatedReceiptVertexDelete.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptVertexDelete.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptVertexDelete',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'deploymentEpoch', $pb.PbFieldType.OY)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'policyFingerprint', $pb.PbFieldType.OY)
    ..aOM<$1.Timestamp>(3, _omitFieldNames ? '' : 'tombstoneExpiration',
        subBuilder: $1.Timestamp.create)
    ..pc<ReplicatedReceiptVertexDeleteItem>(
        4, _omitFieldNames ? '' : 'items', $pb.PbFieldType.PM,
        subBuilder: ReplicatedReceiptVertexDeleteItem.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptVertexDelete clone() =>
      ReplicatedReceiptVertexDelete()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptVertexDelete copyWith(
          void Function(ReplicatedReceiptVertexDelete) updates) =>
      super.copyWith(
              (message) => updates(message as ReplicatedReceiptVertexDelete))
          as ReplicatedReceiptVertexDelete;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptVertexDelete create() =>
      ReplicatedReceiptVertexDelete._();
  @$core.override
  ReplicatedReceiptVertexDelete createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptVertexDelete> createRepeated() =>
      $pb.PbList<ReplicatedReceiptVertexDelete>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptVertexDelete getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedReceiptVertexDelete>(create);
  static ReplicatedReceiptVertexDelete? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get deploymentEpoch => $_getN(0);
  @$pb.TagNumber(1)
  set deploymentEpoch($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasDeploymentEpoch() => $_has(0);
  @$pb.TagNumber(1)
  void clearDeploymentEpoch() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get policyFingerprint => $_getN(1);
  @$pb.TagNumber(2)
  set policyFingerprint($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasPolicyFingerprint() => $_has(1);
  @$pb.TagNumber(2)
  void clearPolicyFingerprint() => $_clearField(2);

  @$pb.TagNumber(3)
  $1.Timestamp get tombstoneExpiration => $_getN(2);
  @$pb.TagNumber(3)
  set tombstoneExpiration($1.Timestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasTombstoneExpiration() => $_has(2);
  @$pb.TagNumber(3)
  void clearTombstoneExpiration() => $_clearField(3);
  @$pb.TagNumber(3)
  $1.Timestamp ensureTombstoneExpiration() => $_ensure(2);

  @$pb.TagNumber(4)
  $pb.PbList<ReplicatedReceiptVertexDeleteItem> get items => $_getList(3);
}

/// One request-index-aligned receipt-bearing Add contribution.
class ReplicatedReceiptEdgeAddItem extends $pb.GeneratedMessage {
  factory ReplicatedReceiptEdgeAddItem({
    $0.Edge? original,
    $core.List<$core.int>? contribId,
    $0.MutationReceipt? receipt,
    $core.bool? causallyAccepted,
  }) {
    final result = create();
    if (original != null) result.original = original;
    if (contribId != null) result.contribId = contribId;
    if (receipt != null) result.receipt = receipt;
    if (causallyAccepted != null) result.causallyAccepted = causallyAccepted;
    return result;
  }

  ReplicatedReceiptEdgeAddItem._();

  factory ReplicatedReceiptEdgeAddItem.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptEdgeAddItem.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptEdgeAddItem',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<$0.Edge>(1, _omitFieldNames ? '' : 'original',
        subBuilder: $0.Edge.create)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'contribId', $pb.PbFieldType.OY)
    ..aOM<$0.MutationReceipt>(3, _omitFieldNames ? '' : 'receipt',
        subBuilder: $0.MutationReceipt.create)
    ..aOB(4, _omitFieldNames ? '' : 'causallyAccepted')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeAddItem clone() =>
      ReplicatedReceiptEdgeAddItem()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeAddItem copyWith(
          void Function(ReplicatedReceiptEdgeAddItem) updates) =>
      super.copyWith(
              (message) => updates(message as ReplicatedReceiptEdgeAddItem))
          as ReplicatedReceiptEdgeAddItem;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeAddItem create() =>
      ReplicatedReceiptEdgeAddItem._();
  @$core.override
  ReplicatedReceiptEdgeAddItem createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptEdgeAddItem> createRepeated() =>
      $pb.PbList<ReplicatedReceiptEdgeAddItem>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeAddItem getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedReceiptEdgeAddItem>(create);
  static ReplicatedReceiptEdgeAddItem? _defaultInstance;

  @$pb.TagNumber(1)
  $0.Edge get original => $_getN(0);
  @$pb.TagNumber(1)
  set original($0.Edge value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasOriginal() => $_has(0);
  @$pb.TagNumber(1)
  void clearOriginal() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.Edge ensureOriginal() => $_ensure(0);

  @$pb.TagNumber(2)
  $core.List<$core.int> get contribId => $_getN(1);
  @$pb.TagNumber(2)
  set contribId($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasContribId() => $_has(1);
  @$pb.TagNumber(2)
  void clearContribId() => $_clearField(2);

  @$pb.TagNumber(3)
  $0.MutationReceipt get receipt => $_getN(2);
  @$pb.TagNumber(3)
  set receipt($0.MutationReceipt value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasReceipt() => $_has(2);
  @$pb.TagNumber(3)
  void clearReceipt() => $_clearField(3);
  @$pb.TagNumber(3)
  $0.MutationReceipt ensureReceipt() => $_ensure(2);

  @$pb.TagNumber(4)
  $core.bool get causallyAccepted => $_getBF(3);
  @$pb.TagNumber(4)
  set causallyAccepted($core.bool value) => $_setBool(3, value);
  @$pb.TagNumber(4)
  $core.bool hasCausallyAccepted() => $_has(3);
  @$pb.TagNumber(4)
  void clearCausallyAccepted() => $_clearField(4);
}

/// A complete ordered additive Edge call. Effective-weight receipt results are
/// fixed by the origin; causally_accepted is recomputed by every receiver.
class ReplicatedReceiptEdgeAdd extends $pb.GeneratedMessage {
  factory ReplicatedReceiptEdgeAdd({
    $core.List<$core.int>? deploymentEpoch,
    $core.List<$core.int>? policyFingerprint,
    $core.Iterable<ReplicatedReceiptEdgeAddItem>? items,
  }) {
    final result = create();
    if (deploymentEpoch != null) result.deploymentEpoch = deploymentEpoch;
    if (policyFingerprint != null) result.policyFingerprint = policyFingerprint;
    if (items != null) result.items.addAll(items);
    return result;
  }

  ReplicatedReceiptEdgeAdd._();

  factory ReplicatedReceiptEdgeAdd.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedReceiptEdgeAdd.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedReceiptEdgeAdd',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'deploymentEpoch', $pb.PbFieldType.OY)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'policyFingerprint', $pb.PbFieldType.OY)
    ..pc<ReplicatedReceiptEdgeAddItem>(
        3, _omitFieldNames ? '' : 'items', $pb.PbFieldType.PM,
        subBuilder: ReplicatedReceiptEdgeAddItem.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeAdd clone() =>
      ReplicatedReceiptEdgeAdd()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedReceiptEdgeAdd copyWith(
          void Function(ReplicatedReceiptEdgeAdd) updates) =>
      super.copyWith((message) => updates(message as ReplicatedReceiptEdgeAdd))
          as ReplicatedReceiptEdgeAdd;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeAdd create() => ReplicatedReceiptEdgeAdd._();
  @$core.override
  ReplicatedReceiptEdgeAdd createEmptyInstance() => create();
  static $pb.PbList<ReplicatedReceiptEdgeAdd> createRepeated() =>
      $pb.PbList<ReplicatedReceiptEdgeAdd>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedReceiptEdgeAdd getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedReceiptEdgeAdd>(create);
  static ReplicatedReceiptEdgeAdd? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get deploymentEpoch => $_getN(0);
  @$pb.TagNumber(1)
  set deploymentEpoch($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasDeploymentEpoch() => $_has(0);
  @$pb.TagNumber(1)
  void clearDeploymentEpoch() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get policyFingerprint => $_getN(1);
  @$pb.TagNumber(2)
  set policyFingerprint($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasPolicyFingerprint() => $_has(1);
  @$pb.TagNumber(2)
  void clearPolicyFingerprint() => $_clearField(2);

  @$pb.TagNumber(3)
  $pb.PbList<ReplicatedReceiptEdgeAddItem> get items => $_getList(2);
}

class VertexCausalBarrier extends $pb.GeneratedMessage {
  factory VertexCausalBarrier({
    $core.String? key,
  }) {
    final result = create();
    if (key != null) result.key = key;
    return result;
  }

  VertexCausalBarrier._();

  factory VertexCausalBarrier.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory VertexCausalBarrier.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'VertexCausalBarrier',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'key')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  VertexCausalBarrier clone() => VertexCausalBarrier()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  VertexCausalBarrier copyWith(void Function(VertexCausalBarrier) updates) =>
      super.copyWith((message) => updates(message as VertexCausalBarrier))
          as VertexCausalBarrier;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static VertexCausalBarrier create() => VertexCausalBarrier._();
  @$core.override
  VertexCausalBarrier createEmptyInstance() => create();
  static $pb.PbList<VertexCausalBarrier> createRepeated() =>
      $pb.PbList<VertexCausalBarrier>();
  @$core.pragma('dart2js:noInline')
  static VertexCausalBarrier getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<VertexCausalBarrier>(create);
  static VertexCausalBarrier? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get key => $_getSZ(0);
  @$pb.TagNumber(1)
  set key($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasKey() => $_has(0);
  @$pb.TagNumber(1)
  void clearKey() => $_clearField(1);
}

enum ReplicatedPutVertex_Outcome { live, causalBarrier, notSet }

class ReplicatedPutVertex extends $pb.GeneratedMessage {
  factory ReplicatedPutVertex({
    $0.Vertex? live,
    VertexCausalBarrier? causalBarrier,
  }) {
    final result = create();
    if (live != null) result.live = live;
    if (causalBarrier != null) result.causalBarrier = causalBarrier;
    return result;
  }

  ReplicatedPutVertex._();

  factory ReplicatedPutVertex.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedPutVertex.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static const $core.Map<$core.int, ReplicatedPutVertex_Outcome>
      _ReplicatedPutVertex_OutcomeByTag = {
    1: ReplicatedPutVertex_Outcome.live,
    2: ReplicatedPutVertex_Outcome.causalBarrier,
    0: ReplicatedPutVertex_Outcome.notSet
  };
  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedPutVertex',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..oo(0, [1, 2])
    ..aOM<$0.Vertex>(1, _omitFieldNames ? '' : 'live',
        subBuilder: $0.Vertex.create)
    ..aOM<VertexCausalBarrier>(2, _omitFieldNames ? '' : 'causalBarrier',
        subBuilder: VertexCausalBarrier.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedPutVertex clone() => ReplicatedPutVertex()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedPutVertex copyWith(void Function(ReplicatedPutVertex) updates) =>
      super.copyWith((message) => updates(message as ReplicatedPutVertex))
          as ReplicatedPutVertex;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedPutVertex create() => ReplicatedPutVertex._();
  @$core.override
  ReplicatedPutVertex createEmptyInstance() => create();
  static $pb.PbList<ReplicatedPutVertex> createRepeated() =>
      $pb.PbList<ReplicatedPutVertex>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedPutVertex getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedPutVertex>(create);
  static ReplicatedPutVertex? _defaultInstance;

  ReplicatedPutVertex_Outcome whichOutcome() =>
      _ReplicatedPutVertex_OutcomeByTag[$_whichOneof(0)]!;
  void clearOutcome() => $_clearField($_whichOneof(0));

  @$pb.TagNumber(1)
  $0.Vertex get live => $_getN(0);
  @$pb.TagNumber(1)
  set live($0.Vertex value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasLive() => $_has(0);
  @$pb.TagNumber(1)
  void clearLive() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.Vertex ensureLive() => $_ensure(0);

  @$pb.TagNumber(2)
  VertexCausalBarrier get causalBarrier => $_getN(1);
  @$pb.TagNumber(2)
  set causalBarrier(VertexCausalBarrier value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasCausalBarrier() => $_has(1);
  @$pb.TagNumber(2)
  void clearCausalBarrier() => $_clearField(2);
  @$pb.TagNumber(2)
  VertexCausalBarrier ensureCausalBarrier() => $_ensure(1);
}

class ReplicatedPutVertices extends $pb.GeneratedMessage {
  factory ReplicatedPutVertices({
    $core.Iterable<ReplicatedPutVertex>? entries,
  }) {
    final result = create();
    if (entries != null) result.entries.addAll(entries);
    return result;
  }

  ReplicatedPutVertices._();

  factory ReplicatedPutVertices.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedPutVertices.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedPutVertices',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..pc<ReplicatedPutVertex>(
        1, _omitFieldNames ? '' : 'entries', $pb.PbFieldType.PM,
        subBuilder: ReplicatedPutVertex.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedPutVertices clone() =>
      ReplicatedPutVertices()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedPutVertices copyWith(
          void Function(ReplicatedPutVertices) updates) =>
      super.copyWith((message) => updates(message as ReplicatedPutVertices))
          as ReplicatedPutVertices;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedPutVertices create() => ReplicatedPutVertices._();
  @$core.override
  ReplicatedPutVertices createEmptyInstance() => create();
  static $pb.PbList<ReplicatedPutVertices> createRepeated() =>
      $pb.PbList<ReplicatedPutVertices>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedPutVertices getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedPutVertices>(create);
  static ReplicatedPutVertices? _defaultInstance;

  @$pb.TagNumber(1)
  $pb.PbList<ReplicatedPutVertex> get entries => $_getList(0);
}

class EdgeCausalBarrier extends $pb.GeneratedMessage {
  factory EdgeCausalBarrier({
    $core.String? tail,
    $core.String? head,
  }) {
    final result = create();
    if (tail != null) result.tail = tail;
    if (head != null) result.head = head;
    return result;
  }

  EdgeCausalBarrier._();

  factory EdgeCausalBarrier.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory EdgeCausalBarrier.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'EdgeCausalBarrier',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'tail')
    ..aOS(2, _omitFieldNames ? '' : 'head')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  EdgeCausalBarrier clone() => EdgeCausalBarrier()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  EdgeCausalBarrier copyWith(void Function(EdgeCausalBarrier) updates) =>
      super.copyWith((message) => updates(message as EdgeCausalBarrier))
          as EdgeCausalBarrier;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static EdgeCausalBarrier create() => EdgeCausalBarrier._();
  @$core.override
  EdgeCausalBarrier createEmptyInstance() => create();
  static $pb.PbList<EdgeCausalBarrier> createRepeated() =>
      $pb.PbList<EdgeCausalBarrier>();
  @$core.pragma('dart2js:noInline')
  static EdgeCausalBarrier getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<EdgeCausalBarrier>(create);
  static EdgeCausalBarrier? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get tail => $_getSZ(0);
  @$pb.TagNumber(1)
  set tail($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasTail() => $_has(0);
  @$pb.TagNumber(1)
  void clearTail() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.String get head => $_getSZ(1);
  @$pb.TagNumber(2)
  set head($core.String value) => $_setString(1, value);
  @$pb.TagNumber(2)
  $core.bool hasHead() => $_has(1);
  @$pb.TagNumber(2)
  void clearHead() => $_clearField(2);
}

enum ReplicatedPutEdge_Outcome { live, causalBarrier, notSet }

class ReplicatedPutEdge extends $pb.GeneratedMessage {
  factory ReplicatedPutEdge({
    $0.Edge? live,
    EdgeCausalBarrier? causalBarrier,
  }) {
    final result = create();
    if (live != null) result.live = live;
    if (causalBarrier != null) result.causalBarrier = causalBarrier;
    return result;
  }

  ReplicatedPutEdge._();

  factory ReplicatedPutEdge.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedPutEdge.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static const $core.Map<$core.int, ReplicatedPutEdge_Outcome>
      _ReplicatedPutEdge_OutcomeByTag = {
    1: ReplicatedPutEdge_Outcome.live,
    2: ReplicatedPutEdge_Outcome.causalBarrier,
    0: ReplicatedPutEdge_Outcome.notSet
  };
  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedPutEdge',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..oo(0, [1, 2])
    ..aOM<$0.Edge>(1, _omitFieldNames ? '' : 'live', subBuilder: $0.Edge.create)
    ..aOM<EdgeCausalBarrier>(2, _omitFieldNames ? '' : 'causalBarrier',
        subBuilder: EdgeCausalBarrier.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedPutEdge clone() => ReplicatedPutEdge()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedPutEdge copyWith(void Function(ReplicatedPutEdge) updates) =>
      super.copyWith((message) => updates(message as ReplicatedPutEdge))
          as ReplicatedPutEdge;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedPutEdge create() => ReplicatedPutEdge._();
  @$core.override
  ReplicatedPutEdge createEmptyInstance() => create();
  static $pb.PbList<ReplicatedPutEdge> createRepeated() =>
      $pb.PbList<ReplicatedPutEdge>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedPutEdge getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedPutEdge>(create);
  static ReplicatedPutEdge? _defaultInstance;

  ReplicatedPutEdge_Outcome whichOutcome() =>
      _ReplicatedPutEdge_OutcomeByTag[$_whichOneof(0)]!;
  void clearOutcome() => $_clearField($_whichOneof(0));

  @$pb.TagNumber(1)
  $0.Edge get live => $_getN(0);
  @$pb.TagNumber(1)
  set live($0.Edge value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasLive() => $_has(0);
  @$pb.TagNumber(1)
  void clearLive() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.Edge ensureLive() => $_ensure(0);

  @$pb.TagNumber(2)
  EdgeCausalBarrier get causalBarrier => $_getN(1);
  @$pb.TagNumber(2)
  set causalBarrier(EdgeCausalBarrier value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasCausalBarrier() => $_has(1);
  @$pb.TagNumber(2)
  void clearCausalBarrier() => $_clearField(2);
  @$pb.TagNumber(2)
  EdgeCausalBarrier ensureCausalBarrier() => $_ensure(1);
}

class ReplicatedPutEdges extends $pb.GeneratedMessage {
  factory ReplicatedPutEdges({
    $core.Iterable<ReplicatedPutEdge>? entries,
  }) {
    final result = create();
    if (entries != null) result.entries.addAll(entries);
    return result;
  }

  ReplicatedPutEdges._();

  factory ReplicatedPutEdges.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ReplicatedPutEdges.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ReplicatedPutEdges',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..pc<ReplicatedPutEdge>(
        1, _omitFieldNames ? '' : 'entries', $pb.PbFieldType.PM,
        subBuilder: ReplicatedPutEdge.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedPutEdges clone() => ReplicatedPutEdges()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ReplicatedPutEdges copyWith(void Function(ReplicatedPutEdges) updates) =>
      super.copyWith((message) => updates(message as ReplicatedPutEdges))
          as ReplicatedPutEdges;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ReplicatedPutEdges create() => ReplicatedPutEdges._();
  @$core.override
  ReplicatedPutEdges createEmptyInstance() => create();
  static $pb.PbList<ReplicatedPutEdges> createRepeated() =>
      $pb.PbList<ReplicatedPutEdges>();
  @$core.pragma('dart2js:noInline')
  static ReplicatedPutEdges getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ReplicatedPutEdges>(create);
  static ReplicatedPutEdges? _defaultInstance;

  @$pb.TagNumber(1)
  $pb.PbList<ReplicatedPutEdge> get entries => $_getList(0);
}

/// Mutation is the unit of replication: a sequenced, HLC-stamped,
/// origin-tagged graph write. `seq` is an origin-local committed sequence,
/// independent of the relay log's replica-local Entry.Seq, and is contiguous
/// within a single origin.
///
///   seq:    per-origin contiguous sequence number, assigned at local commit.
///   hlc:    causal timestamp stamped at append time.
///   origin: 16-byte node identifier of the node that first accepted the
///           write; mirrors hlc.node_id but is kept as an explicit field so
///           anti-entropy can index by origin without inspecting the HLC.
///   op:     the actual write payload (see MutationOp).
class Mutation extends $pb.GeneratedMessage {
  factory Mutation({
    $fixnum.Int64? seq,
    HLCTimestamp? hlc,
    $core.List<$core.int>? origin,
    MutationOp? op,
    $1.Timestamp? tombstoneExpiration,
    $core.String? namespaceFormat,
    $core.List<$core.int>? d4OriginalProof,
  }) {
    final result = create();
    if (seq != null) result.seq = seq;
    if (hlc != null) result.hlc = hlc;
    if (origin != null) result.origin = origin;
    if (op != null) result.op = op;
    if (tombstoneExpiration != null)
      result.tombstoneExpiration = tombstoneExpiration;
    if (namespaceFormat != null) result.namespaceFormat = namespaceFormat;
    if (d4OriginalProof != null) result.d4OriginalProof = d4OriginalProof;
    return result;
  }

  Mutation._();

  factory Mutation.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory Mutation.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'Mutation',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$fixnum.Int64>(1, _omitFieldNames ? '' : 'seq', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..aOM<HLCTimestamp>(2, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..a<$core.List<$core.int>>(
        3, _omitFieldNames ? '' : 'origin', $pb.PbFieldType.OY)
    ..aOM<MutationOp>(4, _omitFieldNames ? '' : 'op',
        subBuilder: MutationOp.create)
    ..aOM<$1.Timestamp>(5, _omitFieldNames ? '' : 'tombstoneExpiration',
        subBuilder: $1.Timestamp.create)
    ..aOS(6, _omitFieldNames ? '' : 'namespaceFormat')
    ..a<$core.List<$core.int>>(
        7, _omitFieldNames ? '' : 'd4OriginalProof', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  Mutation clone() => Mutation()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  Mutation copyWith(void Function(Mutation) updates) =>
      super.copyWith((message) => updates(message as Mutation)) as Mutation;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static Mutation create() => Mutation._();
  @$core.override
  Mutation createEmptyInstance() => create();
  static $pb.PbList<Mutation> createRepeated() => $pb.PbList<Mutation>();
  @$core.pragma('dart2js:noInline')
  static Mutation getDefault() =>
      _defaultInstance ??= $pb.GeneratedMessage.$_defaultFor<Mutation>(create);
  static Mutation? _defaultInstance;

  @$pb.TagNumber(1)
  $fixnum.Int64 get seq => $_getI64(0);
  @$pb.TagNumber(1)
  set seq($fixnum.Int64 value) => $_setInt64(0, value);
  @$pb.TagNumber(1)
  $core.bool hasSeq() => $_has(0);
  @$pb.TagNumber(1)
  void clearSeq() => $_clearField(1);

  @$pb.TagNumber(2)
  HLCTimestamp get hlc => $_getN(1);
  @$pb.TagNumber(2)
  set hlc(HLCTimestamp value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasHlc() => $_has(1);
  @$pb.TagNumber(2)
  void clearHlc() => $_clearField(2);
  @$pb.TagNumber(2)
  HLCTimestamp ensureHlc() => $_ensure(1);

  @$pb.TagNumber(3)
  $core.List<$core.int> get origin => $_getN(2);
  @$pb.TagNumber(3)
  set origin($core.List<$core.int> value) => $_setBytes(2, value);
  @$pb.TagNumber(3)
  $core.bool hasOrigin() => $_has(2);
  @$pb.TagNumber(3)
  void clearOrigin() => $_clearField(3);

  @$pb.TagNumber(4)
  MutationOp get op => $_getN(3);
  @$pb.TagNumber(4)
  set op(MutationOp value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasOp() => $_has(3);
  @$pb.TagNumber(4)
  void clearOp() => $_clearField(4);
  @$pb.TagNumber(4)
  MutationOp ensureOp() => $_ensure(3);

  /// The origin's absolute D4 tombstone deadline for an exact-identity
  /// DeleteVertex/Vertices, DeleteEdge/Edges, or DeleteEdgeContribution(s).
  /// It is sampled once with the
  /// graph effect and retained unchanged by relay and WAL replay. A receiver
  /// with tombstone retention enabled must reject a Delete without it rather
  /// than extend the deadline from its own wall clock. Other operations omit it.
  @$pb.TagNumber(5)
  $1.Timestamp get tombstoneExpiration => $_getN(4);
  @$pb.TagNumber(5)
  set tombstoneExpiration($1.Timestamp value) => $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasTombstoneExpiration() => $_has(4);
  @$pb.TagNumber(5)
  void clearTombstoneExpiration() => $_clearField(5);
  @$pb.TagNumber(5)
  $1.Timestamp ensureTombstoneExpiration() => $_ensure(4);

  /// Physical storage domain of every graph identity. Public logical keys are
  /// encoded only at ingress; peer apply and WAL never encode them again.
  /// Unknown/missing formats are refused by namespaced production runtimes.
  @$pb.TagNumber(6)
  $core.String get namespaceFormat => $_getSZ(5);
  @$pb.TagNumber(6)
  set namespaceFormat($core.String value) => $_setString(5, value);
  @$pb.TagNumber(6)
  $core.bool hasNamespaceFormat() => $_has(5);
  @$pb.TagNumber(6)
  void clearNamespaceFormat() => $_clearField(6);

  /// Canonical D4 proof signed by the originating workload. Each relay
  /// preserves these bytes independently of its TLS identity and projection.
  @$pb.TagNumber(7)
  $core.List<$core.int> get d4OriginalProof => $_getN(6);
  @$pb.TagNumber(7)
  set d4OriginalProof($core.List<$core.int> value) => $_setBytes(6, value);
  @$pb.TagNumber(7)
  $core.bool hasD4OriginalProof() => $_has(6);
  @$pb.TagNumber(7)
  void clearD4OriginalProof() => $_clearField(7);
}

/// SubscribeRequest opens a stream of replicated mutations starting at
/// the per-origin cursor in `from_seq_per_origin`.
///
/// Under the leaderless Subscribe contract (#415, B-3), every replica's
/// local mutation log carries entries from every cluster origin (each
/// stamped with its writer's HLC NodeID). A consumer can therefore pick
/// any one replica and see every committed cluster mutation; on failover
/// to a different replica it resumes by passing the highest `seq` it
/// has already observed FOR EACH origin.
///
/// Semantics:
///
///   - Empty map (or unset field) requests every entry the server still
///     retains. This is the new-consumer / cold-start case.
///   - For each origin key present in the map, the server delivers only
///     entries with `seq >= from_seq_per_origin[origin]` for that
///     origin. Entries for origins NOT in the map are delivered from
///     the oldest retained entry; this lets a consumer that has only
///     ever talked to a subset of replicas naturally pick up entries
///     from a newly-joined origin.
///   - A truncated responder-local log returns FAILED_PRECONDITION; the
///     portable origin cursor cannot recover evicted entries. Identity-only
///     consumers use an explicit checkpoint to revalidate resident keys.
///
/// Keys are 32-character lowercase hexadecimal encodings of the 16-byte
/// HLC NodeID (matching `HLCTimestamp.node_id` and `Mutation.origin`).
/// Hex was chosen over raw bytes because proto3 map keys forbid `bytes`
/// and because the hex form already appears in `lantern_replication_*`
/// Prometheus labels and in admin UI surfaces, keeping the consumer
/// debug experience uniform across wire, metrics, and UI.
class SubscribeRequest extends $pb.GeneratedMessage {
  factory SubscribeRequest({
    $core.Iterable<$core.MapEntry<$core.String, $fixnum.Int64>>?
        fromSeqPerOrigin,
    $fixnum.Int64? fromLocalSeq,
    SubscribeProjection? projection,
    $core.bool? bootstrap,
    $core.bool? acceptReceiptEnvelopes,
    $core.String? namespaceFormat,
    $core.bool? acceptGraphMutations,
  }) {
    final result = create();
    if (fromSeqPerOrigin != null)
      result.fromSeqPerOrigin.addEntries(fromSeqPerOrigin);
    if (fromLocalSeq != null) result.fromLocalSeq = fromLocalSeq;
    if (projection != null) result.projection = projection;
    if (bootstrap != null) result.bootstrap = bootstrap;
    if (acceptReceiptEnvelopes != null)
      result.acceptReceiptEnvelopes = acceptReceiptEnvelopes;
    if (namespaceFormat != null) result.namespaceFormat = namespaceFormat;
    if (acceptGraphMutations != null)
      result.acceptGraphMutations = acceptGraphMutations;
    return result;
  }

  SubscribeRequest._();

  factory SubscribeRequest.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SubscribeRequest.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SubscribeRequest',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..m<$core.String, $fixnum.Int64>(
        1, _omitFieldNames ? '' : 'fromSeqPerOrigin',
        entryClassName: 'SubscribeRequest.FromSeqPerOriginEntry',
        keyFieldType: $pb.PbFieldType.OS,
        valueFieldType: $pb.PbFieldType.OU6,
        packageName: const $pb.PackageName('graph.v1'))
    ..a<$fixnum.Int64>(
        2, _omitFieldNames ? '' : 'fromLocalSeq', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..e<SubscribeProjection>(
        3, _omitFieldNames ? '' : 'projection', $pb.PbFieldType.OE,
        defaultOrMaker: SubscribeProjection.SUBSCRIBE_PROJECTION_UNSPECIFIED,
        valueOf: SubscribeProjection.valueOf,
        enumValues: SubscribeProjection.values)
    ..aOB(4, _omitFieldNames ? '' : 'bootstrap')
    ..aOB(5, _omitFieldNames ? '' : 'acceptReceiptEnvelopes')
    ..aOS(6, _omitFieldNames ? '' : 'namespaceFormat')
    ..aOB(7, _omitFieldNames ? '' : 'acceptGraphMutations')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SubscribeRequest clone() => SubscribeRequest()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SubscribeRequest copyWith(void Function(SubscribeRequest) updates) =>
      super.copyWith((message) => updates(message as SubscribeRequest))
          as SubscribeRequest;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SubscribeRequest create() => SubscribeRequest._();
  @$core.override
  SubscribeRequest createEmptyInstance() => create();
  static $pb.PbList<SubscribeRequest> createRepeated() =>
      $pb.PbList<SubscribeRequest>();
  @$core.pragma('dart2js:noInline')
  static SubscribeRequest getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SubscribeRequest>(create);
  static SubscribeRequest? _defaultInstance;

  /// Per-origin resume cursor. Keys are 32-char lowercase hex of the
  /// 16-byte HLC NodeID; values are the next origin `seq` the consumer
  /// expects from that origin.
  @$pb.TagNumber(1)
  $pb.PbMap<$core.String, $fixnum.Int64> get fromSeqPerOrigin => $_getMap(0);

  /// Next entry in this responder's replica-local mutation log. This is only
  /// valid when resuming against the SAME responder that emitted
  /// SnapshotHeader.cutoff_local_seq; zero uses the portable per-origin path.
  /// Keeping the two sequence domains separate prevents a stale per-origin
  /// cursor from bypassing ring-buffer gap detection.
  @$pb.TagNumber(2)
  $fixnum.Int64 get fromLocalSeq => $_getI64(1);
  @$pb.TagNumber(2)
  set fromLocalSeq($fixnum.Int64 value) => $_setInt64(1, value);
  @$pb.TagNumber(2)
  $core.bool hasFromLocalSeq() => $_has(1);
  @$pb.TagNumber(2)
  void clearFromLocalSeq() => $_clearField(2);

  /// The zero value preserves the full Mutation stream used by peers.
  @$pb.TagNumber(3)
  SubscribeProjection get projection => $_getN(2);
  @$pb.TagNumber(3)
  set projection(SubscribeProjection value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasProjection() => $_has(2);
  @$pb.TagNumber(3)
  void clearProjection() => $_clearField(3);

  /// Identity-only cold start/recovery: atomically register the live tail and
  /// send its contiguous per-origin checkpoint before any identity chunk.
  /// Requires an empty cursor and from_local_seq == 0.
  @$pb.TagNumber(4)
  $core.bool get bootstrap => $_getBF(3);
  @$pb.TagNumber(4)
  set bootstrap($core.bool value) => $_setBool(3, value);
  @$pb.TagNumber(4)
  $core.bool hasBootstrap() => $_has(3);
  @$pb.TagNumber(4)
  void clearBootstrap() => $_clearField(4);

  /// Full-Mutation consumers must explicitly accept receipt-bearing oneof
  /// arms before the server can send one. Old full-mutation peers/consumers
  /// omit this field and fail closed instead of losing receipt metadata.
  @$pb.TagNumber(5)
  $core.bool get acceptReceiptEnvelopes => $_getBF(4);
  @$pb.TagNumber(5)
  set acceptReceiptEnvelopes($core.bool value) => $_setBool(4, value);
  @$pb.TagNumber(5)
  $core.bool hasAcceptReceiptEnvelopes() => $_has(4);
  @$pb.TagNumber(5)
  void clearAcceptReceiptEnvelopes() => $_clearField(5);

  /// Explicit physical-key format; peer sessions must match before transfer.
  @$pb.TagNumber(6)
  $core.String get namespaceFormat => $_getSZ(5);
  @$pb.TagNumber(6)
  set namespaceFormat($core.String value) => $_setString(5, value);
  @$pb.TagNumber(6)
  $core.bool hasNamespaceFormat() => $_has(5);
  @$pb.TagNumber(6)
  void clearNamespaceFormat() => $_clearField(6);

  /// Full consumers must separately opt in to the indivisible mixed arm.
  @$pb.TagNumber(7)
  $core.bool get acceptGraphMutations => $_getBF(6);
  @$pb.TagNumber(7)
  set acceptGraphMutations($core.bool value) => $_setBool(6, value);
  @$pb.TagNumber(7)
  $core.bool hasAcceptGraphMutations() => $_has(6);
  @$pb.TagNumber(7)
  void clearAcceptGraphMutations() => $_clearField(7);
}

/// A bootstrap checkpoint is the responder's contiguous publication cut,
/// not a cluster-wide consensus or freshness barrier.
class IdentityCheckpoint extends $pb.GeneratedMessage {
  factory IdentityCheckpoint({
    $core.Iterable<$core.MapEntry<$core.String, $fixnum.Int64>>?
        lastSeqPerOrigin,
  }) {
    final result = create();
    if (lastSeqPerOrigin != null)
      result.lastSeqPerOrigin.addEntries(lastSeqPerOrigin);
    return result;
  }

  IdentityCheckpoint._();

  factory IdentityCheckpoint.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory IdentityCheckpoint.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'IdentityCheckpoint',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..m<$core.String, $fixnum.Int64>(
        1, _omitFieldNames ? '' : 'lastSeqPerOrigin',
        entryClassName: 'IdentityCheckpoint.LastSeqPerOriginEntry',
        keyFieldType: $pb.PbFieldType.OS,
        valueFieldType: $pb.PbFieldType.OU6,
        packageName: const $pb.PackageName('graph.v1'))
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  IdentityCheckpoint clone() => IdentityCheckpoint()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  IdentityCheckpoint copyWith(void Function(IdentityCheckpoint) updates) =>
      super.copyWith((message) => updates(message as IdentityCheckpoint))
          as IdentityCheckpoint;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static IdentityCheckpoint create() => IdentityCheckpoint._();
  @$core.override
  IdentityCheckpoint createEmptyInstance() => create();
  static $pb.PbList<IdentityCheckpoint> createRepeated() =>
      $pb.PbList<IdentityCheckpoint>();
  @$core.pragma('dart2js:noInline')
  static IdentityCheckpoint getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<IdentityCheckpoint>(create);
  static IdentityCheckpoint? _defaultInstance;

  @$pb.TagNumber(1)
  $pb.PbMap<$core.String, $fixnum.Int64> get lastSeqPerOrigin => $_getMap(0);
}

/// One bounded fragment of an origin mutation's exact graph identities.
/// Final empty chunks are valid: they close a mutation with no identities.
/// No graph value, edge weight, contribution ID, or auth metadata is present.
class IdentityChunk extends $pb.GeneratedMessage {
  factory IdentityChunk({
    $core.List<$core.int>? origin,
    $fixnum.Int64? seq,
    HLCTimestamp? hlc,
    IdentityOperation? operation,
    $core.int? chunkIndex,
    $core.bool? isLast,
    $core.Iterable<$core.String>? vertexKeys,
    $core.Iterable<$0.EdgeKey>? edgeKeys,
    $core.int? firstItemIndex,
  }) {
    final result = create();
    if (origin != null) result.origin = origin;
    if (seq != null) result.seq = seq;
    if (hlc != null) result.hlc = hlc;
    if (operation != null) result.operation = operation;
    if (chunkIndex != null) result.chunkIndex = chunkIndex;
    if (isLast != null) result.isLast = isLast;
    if (vertexKeys != null) result.vertexKeys.addAll(vertexKeys);
    if (edgeKeys != null) result.edgeKeys.addAll(edgeKeys);
    if (firstItemIndex != null) result.firstItemIndex = firstItemIndex;
    return result;
  }

  IdentityChunk._();

  factory IdentityChunk.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory IdentityChunk.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'IdentityChunk',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'origin', $pb.PbFieldType.OY)
    ..a<$fixnum.Int64>(2, _omitFieldNames ? '' : 'seq', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..aOM<HLCTimestamp>(3, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..e<IdentityOperation>(
        4, _omitFieldNames ? '' : 'operation', $pb.PbFieldType.OE,
        defaultOrMaker: IdentityOperation.IDENTITY_OPERATION_UNSPECIFIED,
        valueOf: IdentityOperation.valueOf,
        enumValues: IdentityOperation.values)
    ..a<$core.int>(5, _omitFieldNames ? '' : 'chunkIndex', $pb.PbFieldType.OU3)
    ..aOB(6, _omitFieldNames ? '' : 'isLast')
    ..pPS(7, _omitFieldNames ? '' : 'vertexKeys')
    ..pc<$0.EdgeKey>(8, _omitFieldNames ? '' : 'edgeKeys', $pb.PbFieldType.PM,
        subBuilder: $0.EdgeKey.create)
    ..a<$core.int>(
        9, _omitFieldNames ? '' : 'firstItemIndex', $pb.PbFieldType.OU3)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  IdentityChunk clone() => IdentityChunk()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  IdentityChunk copyWith(void Function(IdentityChunk) updates) =>
      super.copyWith((message) => updates(message as IdentityChunk))
          as IdentityChunk;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static IdentityChunk create() => IdentityChunk._();
  @$core.override
  IdentityChunk createEmptyInstance() => create();
  static $pb.PbList<IdentityChunk> createRepeated() =>
      $pb.PbList<IdentityChunk>();
  @$core.pragma('dart2js:noInline')
  static IdentityChunk getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<IdentityChunk>(create);
  static IdentityChunk? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get origin => $_getN(0);
  @$pb.TagNumber(1)
  set origin($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasOrigin() => $_has(0);
  @$pb.TagNumber(1)
  void clearOrigin() => $_clearField(1);

  @$pb.TagNumber(2)
  $fixnum.Int64 get seq => $_getI64(1);
  @$pb.TagNumber(2)
  set seq($fixnum.Int64 value) => $_setInt64(1, value);
  @$pb.TagNumber(2)
  $core.bool hasSeq() => $_has(1);
  @$pb.TagNumber(2)
  void clearSeq() => $_clearField(2);

  @$pb.TagNumber(3)
  HLCTimestamp get hlc => $_getN(2);
  @$pb.TagNumber(3)
  set hlc(HLCTimestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasHlc() => $_has(2);
  @$pb.TagNumber(3)
  void clearHlc() => $_clearField(3);
  @$pb.TagNumber(3)
  HLCTimestamp ensureHlc() => $_ensure(2);

  @$pb.TagNumber(4)
  IdentityOperation get operation => $_getN(3);
  @$pb.TagNumber(4)
  set operation(IdentityOperation value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasOperation() => $_has(3);
  @$pb.TagNumber(4)
  void clearOperation() => $_clearField(4);

  @$pb.TagNumber(5)
  $core.int get chunkIndex => $_getIZ(4);
  @$pb.TagNumber(5)
  set chunkIndex($core.int value) => $_setUnsignedInt32(4, value);
  @$pb.TagNumber(5)
  $core.bool hasChunkIndex() => $_has(4);
  @$pb.TagNumber(5)
  void clearChunkIndex() => $_clearField(5);

  @$pb.TagNumber(6)
  $core.bool get isLast => $_getBF(5);
  @$pb.TagNumber(6)
  set isLast($core.bool value) => $_setBool(5, value);
  @$pb.TagNumber(6)
  $core.bool hasIsLast() => $_has(5);
  @$pb.TagNumber(6)
  void clearIsLast() => $_clearField(6);

  @$pb.TagNumber(7)
  $pb.PbList<$core.String> get vertexKeys => $_getList(6);

  @$pb.TagNumber(8)
  $pb.PbList<$0.EdgeKey> get edgeKeys => $_getList(7);

  @$pb.TagNumber(9)
  $core.int get firstItemIndex => $_getIZ(8);
  @$pb.TagNumber(9)
  set firstItemIndex($core.int value) => $_setUnsignedInt32(8, value);
  @$pb.TagNumber(9)
  $core.bool hasFirstItemIndex() => $_has(8);
  @$pb.TagNumber(9)
  void clearFirstItemIndex() => $_clearField(9);
}

enum SubscribeResponse_Event { mutation, checkpoint, identityChunk, notSet }

/// Exactly one frame variant is set. Existing default full-Mutation peers
/// receive the same field-1 payload as before.
class SubscribeResponse extends $pb.GeneratedMessage {
  factory SubscribeResponse({
    Mutation? mutation,
    IdentityCheckpoint? checkpoint,
    IdentityChunk? identityChunk,
  }) {
    final result = create();
    if (mutation != null) result.mutation = mutation;
    if (checkpoint != null) result.checkpoint = checkpoint;
    if (identityChunk != null) result.identityChunk = identityChunk;
    return result;
  }

  SubscribeResponse._();

  factory SubscribeResponse.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SubscribeResponse.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static const $core.Map<$core.int, SubscribeResponse_Event>
      _SubscribeResponse_EventByTag = {
    1: SubscribeResponse_Event.mutation,
    2: SubscribeResponse_Event.checkpoint,
    3: SubscribeResponse_Event.identityChunk,
    0: SubscribeResponse_Event.notSet
  };
  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SubscribeResponse',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..oo(0, [1, 2, 3])
    ..aOM<Mutation>(1, _omitFieldNames ? '' : 'mutation',
        subBuilder: Mutation.create)
    ..aOM<IdentityCheckpoint>(2, _omitFieldNames ? '' : 'checkpoint',
        subBuilder: IdentityCheckpoint.create)
    ..aOM<IdentityChunk>(3, _omitFieldNames ? '' : 'identityChunk',
        subBuilder: IdentityChunk.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SubscribeResponse clone() => SubscribeResponse()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SubscribeResponse copyWith(void Function(SubscribeResponse) updates) =>
      super.copyWith((message) => updates(message as SubscribeResponse))
          as SubscribeResponse;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SubscribeResponse create() => SubscribeResponse._();
  @$core.override
  SubscribeResponse createEmptyInstance() => create();
  static $pb.PbList<SubscribeResponse> createRepeated() =>
      $pb.PbList<SubscribeResponse>();
  @$core.pragma('dart2js:noInline')
  static SubscribeResponse getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SubscribeResponse>(create);
  static SubscribeResponse? _defaultInstance;

  SubscribeResponse_Event whichEvent() =>
      _SubscribeResponse_EventByTag[$_whichOneof(0)]!;
  void clearEvent() => $_clearField($_whichOneof(0));

  @$pb.TagNumber(1)
  Mutation get mutation => $_getN(0);
  @$pb.TagNumber(1)
  set mutation(Mutation value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasMutation() => $_has(0);
  @$pb.TagNumber(1)
  void clearMutation() => $_clearField(1);
  @$pb.TagNumber(1)
  Mutation ensureMutation() => $_ensure(0);

  @$pb.TagNumber(2)
  IdentityCheckpoint get checkpoint => $_getN(1);
  @$pb.TagNumber(2)
  set checkpoint(IdentityCheckpoint value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasCheckpoint() => $_has(1);
  @$pb.TagNumber(2)
  void clearCheckpoint() => $_clearField(2);
  @$pb.TagNumber(2)
  IdentityCheckpoint ensureCheckpoint() => $_ensure(1);

  @$pb.TagNumber(3)
  IdentityChunk get identityChunk => $_getN(2);
  @$pb.TagNumber(3)
  set identityChunk(IdentityChunk value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasIdentityChunk() => $_has(2);
  @$pb.TagNumber(3)
  void clearIdentityChunk() => $_clearField(3);
  @$pb.TagNumber(3)
  IdentityChunk ensureIdentityChunk() => $_ensure(2);
}

/// SnapshotRequest opens a server-streaming snapshot at a single cutoff.
/// The receiver must explicitly request the donor's durable format and
/// validate the same format in the first header before applying any body frame.
/// An unspecified format is invalid. A different supported format cannot prove
/// continuity of the receiver's selected durable profile.
class SnapshotRequest extends $pb.GeneratedMessage {
  factory SnapshotRequest({
    SnapshotFormat? requiredFormat,
    $core.String? namespaceFormat,
    $core.int? maxFrameBytes,
    $core.bool? receiptOriginSection,
    $core.bool? graphOriginSection,
  }) {
    final result = create();
    if (requiredFormat != null) result.requiredFormat = requiredFormat;
    if (namespaceFormat != null) result.namespaceFormat = namespaceFormat;
    if (maxFrameBytes != null) result.maxFrameBytes = maxFrameBytes;
    if (receiptOriginSection != null)
      result.receiptOriginSection = receiptOriginSection;
    if (graphOriginSection != null)
      result.graphOriginSection = graphOriginSection;
    return result;
  }

  SnapshotRequest._();

  factory SnapshotRequest.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotRequest.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotRequest',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..e<SnapshotFormat>(
        1, _omitFieldNames ? '' : 'requiredFormat', $pb.PbFieldType.OE,
        defaultOrMaker: SnapshotFormat.SNAPSHOT_FORMAT_UNSPECIFIED,
        valueOf: SnapshotFormat.valueOf,
        enumValues: SnapshotFormat.values)
    ..aOS(2, _omitFieldNames ? '' : 'namespaceFormat')
    ..a<$core.int>(
        3, _omitFieldNames ? '' : 'maxFrameBytes', $pb.PbFieldType.OU3)
    ..aOB(4, _omitFieldNames ? '' : 'receiptOriginSection')
    ..aOB(5, _omitFieldNames ? '' : 'graphOriginSection')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotRequest clone() => SnapshotRequest()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotRequest copyWith(void Function(SnapshotRequest) updates) =>
      super.copyWith((message) => updates(message as SnapshotRequest))
          as SnapshotRequest;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotRequest create() => SnapshotRequest._();
  @$core.override
  SnapshotRequest createEmptyInstance() => create();
  static $pb.PbList<SnapshotRequest> createRepeated() =>
      $pb.PbList<SnapshotRequest>();
  @$core.pragma('dart2js:noInline')
  static SnapshotRequest getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotRequest>(create);
  static SnapshotRequest? _defaultInstance;

  @$pb.TagNumber(1)
  SnapshotFormat get requiredFormat => $_getN(0);
  @$pb.TagNumber(1)
  set requiredFormat(SnapshotFormat value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasRequiredFormat() => $_has(0);
  @$pb.TagNumber(1)
  void clearRequiredFormat() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.String get namespaceFormat => $_getSZ(1);
  @$pb.TagNumber(2)
  set namespaceFormat($core.String value) => $_setString(1, value);
  @$pb.TagNumber(2)
  $core.bool hasNamespaceFormat() => $_has(1);
  @$pb.TagNumber(2)
  void clearNamespaceFormat() => $_clearField(2);

  /// Optional receiving limit for the encoded bytes of a SnapshotResponse.
  /// The donor uses the smaller of this limit and its serving limit.
  @$pb.TagNumber(3)
  $core.int get maxFrameBytes => $_getIZ(2);
  @$pb.TagNumber(3)
  set maxFrameBytes($core.int value) => $_setUnsignedInt32(2, value);
  @$pb.TagNumber(3)
  $core.bool hasMaxFrameBytes() => $_has(2);
  @$pb.TagNumber(3)
  void clearMaxFrameBytes() => $_clearField(3);

  /// Require a counted Origin section before the body of a native RECEIPT Snapshot.
  @$pb.TagNumber(4)
  $core.bool get receiptOriginSection => $_getBF(3);
  @$pb.TagNumber(4)
  set receiptOriginSection($core.bool value) => $_setBool(3, value);
  @$pb.TagNumber(4)
  $core.bool hasReceiptOriginSection() => $_has(3);
  @$pb.TagNumber(4)
  void clearReceiptOriginSection() => $_clearField(4);

  /// Require a counted sequence frontier in a native GRAPH_ONLY_V1 Snapshot.
  @$pb.TagNumber(5)
  $core.bool get graphOriginSection => $_getBF(4);
  @$pb.TagNumber(5)
  set graphOriginSection($core.bool value) => $_setBool(4, value);
  @$pb.TagNumber(5)
  $core.bool hasGraphOriginSection() => $_has(4);
  @$pb.TagNumber(5)
  void clearGraphOriginSection() => $_clearField(5);
}

/// Receipt metadata for one RECEIPT publication cut. This message is
/// required exactly when an RPC Snapshot header's format is RECEIPT and is
/// absent from GRAPH_ONLY_V1. active_policy names the writable Store epoch.
/// retired_policies contains every represented read-only epoch, sorted strictly
/// by raw deployment_epoch bytes; it cannot contain active_policy's epoch.
/// Every retired policy has at least one row in the following receipt stream.
/// origin_cutoffs is sorted by raw origin bytes and must exactly match
/// cutoff_seq_per_origin; the full rows retain each origin's HLC as well as its
/// sequence. clock_high_water_unix_ms is the active Store's sole clock
/// authority, applies to every retired epoch, and must not exceed
/// floor(SnapshotHeader.cutoff_hlc.wall_ns / 1ms).
class SnapshotReceiptMetadata extends $pb.GeneratedMessage {
  factory SnapshotReceiptMetadata({
    $0.ReceiptPolicy? activePolicy,
    $fixnum.Int64? clockHighWaterUnixMs,
    $core.Iterable<OriginState>? originCutoffs,
    $core.Iterable<$0.ReceiptPolicy>? retiredPolicies,
    SnapshotOriginSection? originSection,
  }) {
    final result = create();
    if (activePolicy != null) result.activePolicy = activePolicy;
    if (clockHighWaterUnixMs != null)
      result.clockHighWaterUnixMs = clockHighWaterUnixMs;
    if (originCutoffs != null) result.originCutoffs.addAll(originCutoffs);
    if (retiredPolicies != null) result.retiredPolicies.addAll(retiredPolicies);
    if (originSection != null) result.originSection = originSection;
    return result;
  }

  SnapshotReceiptMetadata._();

  factory SnapshotReceiptMetadata.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotReceiptMetadata.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotReceiptMetadata',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<$0.ReceiptPolicy>(1, _omitFieldNames ? '' : 'activePolicy',
        subBuilder: $0.ReceiptPolicy.create)
    ..a<$fixnum.Int64>(
        2, _omitFieldNames ? '' : 'clockHighWaterUnixMs', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..pc<OriginState>(
        3, _omitFieldNames ? '' : 'originCutoffs', $pb.PbFieldType.PM,
        subBuilder: OriginState.create)
    ..pc<$0.ReceiptPolicy>(
        4, _omitFieldNames ? '' : 'retiredPolicies', $pb.PbFieldType.PM,
        subBuilder: $0.ReceiptPolicy.create)
    ..aOM<SnapshotOriginSection>(5, _omitFieldNames ? '' : 'originSection',
        subBuilder: SnapshotOriginSection.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotReceiptMetadata clone() =>
      SnapshotReceiptMetadata()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotReceiptMetadata copyWith(
          void Function(SnapshotReceiptMetadata) updates) =>
      super.copyWith((message) => updates(message as SnapshotReceiptMetadata))
          as SnapshotReceiptMetadata;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotReceiptMetadata create() => SnapshotReceiptMetadata._();
  @$core.override
  SnapshotReceiptMetadata createEmptyInstance() => create();
  static $pb.PbList<SnapshotReceiptMetadata> createRepeated() =>
      $pb.PbList<SnapshotReceiptMetadata>();
  @$core.pragma('dart2js:noInline')
  static SnapshotReceiptMetadata getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotReceiptMetadata>(create);
  static SnapshotReceiptMetadata? _defaultInstance;

  @$pb.TagNumber(1)
  $0.ReceiptPolicy get activePolicy => $_getN(0);
  @$pb.TagNumber(1)
  set activePolicy($0.ReceiptPolicy value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasActivePolicy() => $_has(0);
  @$pb.TagNumber(1)
  void clearActivePolicy() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.ReceiptPolicy ensureActivePolicy() => $_ensure(0);

  @$pb.TagNumber(2)
  $fixnum.Int64 get clockHighWaterUnixMs => $_getI64(1);
  @$pb.TagNumber(2)
  set clockHighWaterUnixMs($fixnum.Int64 value) => $_setInt64(1, value);
  @$pb.TagNumber(2)
  $core.bool hasClockHighWaterUnixMs() => $_has(1);
  @$pb.TagNumber(2)
  void clearClockHighWaterUnixMs() => $_clearField(2);

  @$pb.TagNumber(3)
  $pb.PbList<OriginState> get originCutoffs => $_getList(2);

  @$pb.TagNumber(4)
  $pb.PbList<$0.ReceiptPolicy> get retiredPolicies => $_getList(3);

  /// When present, Origin rows follow the header in ordered chunks. Both
  /// origin_cutoffs and SnapshotHeader.cutoff_seq_per_origin are then empty.
  @$pb.TagNumber(5)
  SnapshotOriginSection get originSection => $_getN(4);
  @$pb.TagNumber(5)
  set originSection(SnapshotOriginSection value) => $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasOriginSection() => $_has(4);
  @$pb.TagNumber(5)
  void clearOriginSection() => $_clearField(5);
  @$pb.TagNumber(5)
  SnapshotOriginSection ensureOriginSection() => $_ensure(4);
}

class SnapshotOriginSection extends $pb.GeneratedMessage {
  factory SnapshotOriginSection({
    $fixnum.Int64? count,
    $core.List<$core.int>? sha256,
  }) {
    final result = create();
    if (count != null) result.count = count;
    if (sha256 != null) result.sha256 = sha256;
    return result;
  }

  SnapshotOriginSection._();

  factory SnapshotOriginSection.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotOriginSection.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotOriginSection',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$fixnum.Int64>(1, _omitFieldNames ? '' : 'count', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'sha256', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotOriginSection clone() =>
      SnapshotOriginSection()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotOriginSection copyWith(
          void Function(SnapshotOriginSection) updates) =>
      super.copyWith((message) => updates(message as SnapshotOriginSection))
          as SnapshotOriginSection;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotOriginSection create() => SnapshotOriginSection._();
  @$core.override
  SnapshotOriginSection createEmptyInstance() => create();
  static $pb.PbList<SnapshotOriginSection> createRepeated() =>
      $pb.PbList<SnapshotOriginSection>();
  @$core.pragma('dart2js:noInline')
  static SnapshotOriginSection getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotOriginSection>(create);
  static SnapshotOriginSection? _defaultInstance;

  @$pb.TagNumber(1)
  $fixnum.Int64 get count => $_getI64(0);
  @$pb.TagNumber(1)
  set count($fixnum.Int64 value) => $_setInt64(0, value);
  @$pb.TagNumber(1)
  $core.bool hasCount() => $_has(0);
  @$pb.TagNumber(1)
  void clearCount() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get sha256 => $_getN(1);
  @$pb.TagNumber(2)
  set sha256($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasSha256() => $_has(1);
  @$pb.TagNumber(2)
  void clearSha256() => $_clearField(2);
}

/// Origin rows are strictly ordered by their raw identity across all chunks.
/// Each row contains the 16-byte Origin, uint64 sequence, int64 HLC wall
/// nanoseconds, uint32 HLC logical counter and 16-byte HLC NodeID. The HLC
/// NodeID equals the Origin. A GRAPH_ONLY_V1 row with a sequence-only
/// recovery point uses all zero bytes for the HLC. RECEIPT requires an HLC.
/// Integers are big-endian.
class SnapshotOriginChunk extends $pb.GeneratedMessage {
  factory SnapshotOriginChunk({
    $fixnum.Int64? start,
    $core.List<$core.int>? rows,
  }) {
    final result = create();
    if (start != null) result.start = start;
    if (rows != null) result.rows = rows;
    return result;
  }

  SnapshotOriginChunk._();

  factory SnapshotOriginChunk.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotOriginChunk.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotOriginChunk',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$fixnum.Int64>(1, _omitFieldNames ? '' : 'start', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'rows', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotOriginChunk clone() => SnapshotOriginChunk()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotOriginChunk copyWith(void Function(SnapshotOriginChunk) updates) =>
      super.copyWith((message) => updates(message as SnapshotOriginChunk))
          as SnapshotOriginChunk;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotOriginChunk create() => SnapshotOriginChunk._();
  @$core.override
  SnapshotOriginChunk createEmptyInstance() => create();
  static $pb.PbList<SnapshotOriginChunk> createRepeated() =>
      $pb.PbList<SnapshotOriginChunk>();
  @$core.pragma('dart2js:noInline')
  static SnapshotOriginChunk getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotOriginChunk>(create);
  static SnapshotOriginChunk? _defaultInstance;

  @$pb.TagNumber(1)
  $fixnum.Int64 get start => $_getI64(0);
  @$pb.TagNumber(1)
  set start($fixnum.Int64 value) => $_setInt64(0, value);
  @$pb.TagNumber(1)
  $core.bool hasStart() => $_has(0);
  @$pb.TagNumber(1)
  void clearStart() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get rows => $_getN(1);
  @$pb.TagNumber(2)
  set rows($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasRows() => $_has(1);
  @$pb.TagNumber(2)
  void clearRows() => $_clearField(2);
}

/// Native counted Snapshots include an exact bounded D4 retirement section
/// after the Origin section. SHA-256 covers the concatenated canonical rows.
class SnapshotRetiredD4Section extends $pb.GeneratedMessage {
  factory SnapshotRetiredD4Section({
    $fixnum.Int64? count,
    $core.List<$core.int>? sha256,
  }) {
    final result = create();
    if (count != null) result.count = count;
    if (sha256 != null) result.sha256 = sha256;
    return result;
  }

  SnapshotRetiredD4Section._();

  factory SnapshotRetiredD4Section.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotRetiredD4Section.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotRetiredD4Section',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$fixnum.Int64>(1, _omitFieldNames ? '' : 'count', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'sha256', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotRetiredD4Section clone() =>
      SnapshotRetiredD4Section()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotRetiredD4Section copyWith(
          void Function(SnapshotRetiredD4Section) updates) =>
      super.copyWith((message) => updates(message as SnapshotRetiredD4Section))
          as SnapshotRetiredD4Section;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotRetiredD4Section create() => SnapshotRetiredD4Section._();
  @$core.override
  SnapshotRetiredD4Section createEmptyInstance() => create();
  static $pb.PbList<SnapshotRetiredD4Section> createRepeated() =>
      $pb.PbList<SnapshotRetiredD4Section>();
  @$core.pragma('dart2js:noInline')
  static SnapshotRetiredD4Section getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotRetiredD4Section>(create);
  static SnapshotRetiredD4Section? _defaultInstance;

  @$pb.TagNumber(1)
  $fixnum.Int64 get count => $_getI64(0);
  @$pb.TagNumber(1)
  set count($fixnum.Int64 value) => $_setInt64(0, value);
  @$pb.TagNumber(1)
  $core.bool hasCount() => $_has(0);
  @$pb.TagNumber(1)
  void clearCount() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get sha256 => $_getN(1);
  @$pb.TagNumber(2)
  set sha256($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasSha256() => $_has(1);
  @$pb.TagNumber(2)
  void clearSha256() => $_clearField(2);
}

/// Rows are ordered by family and bucket. Each row has a one-byte floor family,
/// a big-endian uint16 bucket, and the retired HLC as int64 wall ns, uint32
/// logical counter, and 16-byte Graph Origin. All integers are big-endian.
class SnapshotRetiredD4Chunk extends $pb.GeneratedMessage {
  factory SnapshotRetiredD4Chunk({
    $fixnum.Int64? start,
    $core.List<$core.int>? rows,
  }) {
    final result = create();
    if (start != null) result.start = start;
    if (rows != null) result.rows = rows;
    return result;
  }

  SnapshotRetiredD4Chunk._();

  factory SnapshotRetiredD4Chunk.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotRetiredD4Chunk.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotRetiredD4Chunk',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$fixnum.Int64>(1, _omitFieldNames ? '' : 'start', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'rows', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotRetiredD4Chunk clone() =>
      SnapshotRetiredD4Chunk()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotRetiredD4Chunk copyWith(
          void Function(SnapshotRetiredD4Chunk) updates) =>
      super.copyWith((message) => updates(message as SnapshotRetiredD4Chunk))
          as SnapshotRetiredD4Chunk;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotRetiredD4Chunk create() => SnapshotRetiredD4Chunk._();
  @$core.override
  SnapshotRetiredD4Chunk createEmptyInstance() => create();
  static $pb.PbList<SnapshotRetiredD4Chunk> createRepeated() =>
      $pb.PbList<SnapshotRetiredD4Chunk>();
  @$core.pragma('dart2js:noInline')
  static SnapshotRetiredD4Chunk getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotRetiredD4Chunk>(create);
  static SnapshotRetiredD4Chunk? _defaultInstance;

  @$pb.TagNumber(1)
  $fixnum.Int64 get start => $_getI64(0);
  @$pb.TagNumber(1)
  set start($fixnum.Int64 value) => $_setInt64(0, value);
  @$pb.TagNumber(1)
  $core.bool hasStart() => $_has(0);
  @$pb.TagNumber(1)
  void clearStart() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get rows => $_getN(1);
  @$pb.TagNumber(2)
  set rows($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasRows() => $_has(1);
  @$pb.TagNumber(2)
  void clearRows() => $_clearField(2);
}

/// SnapshotHeader is always the FIRST SnapshotResponse on the wire. It
/// freezes the per-origin watermark and the snapshot-open HLC the server
/// used to materialise the snapshot.
///
/// A bootstrapping graph-only peer advances the cutoffs only after a verified
/// footer. A RECEIPT receiver must stage and atomically install its graph,
/// active Store, retired catalog, epoch policies, and clock image before
/// advancing these cutoffs. A reserved tail resumes against the same
/// responder with `from_local_seq = cutoff_local_seq+1`. An ordinary
/// reconnect uses the portable per-origin cursor.
///
/// Keys in `cutoff_seq_per_origin` are 32-char lowercase hex of the
/// 16-byte HLC NodeID, matching `SubscribeRequest.from_seq_per_origin`.
/// Values are the local seq of the last entry the server had applied
/// from each origin when the snapshot started. The map is empty for an
/// empty frontier and when the header declares a separate Origin section.
///
/// RECEIPT is strict: every frame and recursively nested message must have
/// no unknown protobuf fields or typed-nil oneof wrapper. Every nonzero graph
/// HLC must be at or below cutoff_hlc and at or below the matching full origin
/// row; a graph HLC whose origin is absent from that vector is invalid.
class SnapshotHeader extends $pb.GeneratedMessage {
  factory SnapshotHeader({
    $core.Iterable<$core.MapEntry<$core.String, $fixnum.Int64>>?
        cutoffSeqPerOrigin,
    HLCTimestamp? cutoffHlc,
    $fixnum.Int64? cutoffLocalSeq,
    SnapshotFormat? format,
    SnapshotReceiptMetadata? receiptMetadata,
    SnapshotOriginSection? graphOriginSection,
    SnapshotRetiredD4Section? retiredD4Section,
    $core.String? namespaceFormat,
  }) {
    final result = create();
    if (cutoffSeqPerOrigin != null)
      result.cutoffSeqPerOrigin.addEntries(cutoffSeqPerOrigin);
    if (cutoffHlc != null) result.cutoffHlc = cutoffHlc;
    if (cutoffLocalSeq != null) result.cutoffLocalSeq = cutoffLocalSeq;
    if (format != null) result.format = format;
    if (receiptMetadata != null) result.receiptMetadata = receiptMetadata;
    if (graphOriginSection != null)
      result.graphOriginSection = graphOriginSection;
    if (retiredD4Section != null) result.retiredD4Section = retiredD4Section;
    if (namespaceFormat != null) result.namespaceFormat = namespaceFormat;
    return result;
  }

  SnapshotHeader._();

  factory SnapshotHeader.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotHeader.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotHeader',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..m<$core.String, $fixnum.Int64>(
        1, _omitFieldNames ? '' : 'cutoffSeqPerOrigin',
        entryClassName: 'SnapshotHeader.CutoffSeqPerOriginEntry',
        keyFieldType: $pb.PbFieldType.OS,
        valueFieldType: $pb.PbFieldType.OU6,
        packageName: const $pb.PackageName('graph.v1'))
    ..aOM<HLCTimestamp>(2, _omitFieldNames ? '' : 'cutoffHlc',
        subBuilder: HLCTimestamp.create)
    ..a<$fixnum.Int64>(
        3, _omitFieldNames ? '' : 'cutoffLocalSeq', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..e<SnapshotFormat>(4, _omitFieldNames ? '' : 'format', $pb.PbFieldType.OE,
        defaultOrMaker: SnapshotFormat.SNAPSHOT_FORMAT_UNSPECIFIED,
        valueOf: SnapshotFormat.valueOf,
        enumValues: SnapshotFormat.values)
    ..aOM<SnapshotReceiptMetadata>(5, _omitFieldNames ? '' : 'receiptMetadata',
        subBuilder: SnapshotReceiptMetadata.create)
    ..aOM<SnapshotOriginSection>(6, _omitFieldNames ? '' : 'graphOriginSection',
        subBuilder: SnapshotOriginSection.create)
    ..aOM<SnapshotRetiredD4Section>(
        7, _omitFieldNames ? '' : 'retiredD4Section',
        subBuilder: SnapshotRetiredD4Section.create)
    ..aOS(20, _omitFieldNames ? '' : 'namespaceFormat')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotHeader clone() => SnapshotHeader()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotHeader copyWith(void Function(SnapshotHeader) updates) =>
      super.copyWith((message) => updates(message as SnapshotHeader))
          as SnapshotHeader;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotHeader create() => SnapshotHeader._();
  @$core.override
  SnapshotHeader createEmptyInstance() => create();
  static $pb.PbList<SnapshotHeader> createRepeated() =>
      $pb.PbList<SnapshotHeader>();
  @$core.pragma('dart2js:noInline')
  static SnapshotHeader getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotHeader>(create);
  static SnapshotHeader? _defaultInstance;

  @$pb.TagNumber(1)
  $pb.PbMap<$core.String, $fixnum.Int64> get cutoffSeqPerOrigin => $_getMap(0);

  @$pb.TagNumber(2)
  HLCTimestamp get cutoffHlc => $_getN(1);
  @$pb.TagNumber(2)
  set cutoffHlc(HLCTimestamp value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasCutoffHlc() => $_has(1);
  @$pb.TagNumber(2)
  void clearCutoffHlc() => $_clearField(2);
  @$pb.TagNumber(2)
  HLCTimestamp ensureCutoffHlc() => $_ensure(1);

  /// Replica-local mutation-log position at snapshot open. It is deliberately
  /// separate from the portable per-origin watermarks and only resumes a tail
  /// against the same responder.
  @$pb.TagNumber(3)
  $fixnum.Int64 get cutoffLocalSeq => $_getI64(2);
  @$pb.TagNumber(3)
  set cutoffLocalSeq($fixnum.Int64 value) => $_setInt64(2, value);
  @$pb.TagNumber(3)
  $core.bool hasCutoffLocalSeq() => $_has(2);
  @$pb.TagNumber(3)
  void clearCutoffLocalSeq() => $_clearField(3);

  /// Required. Reject an unspecified or mismatched format before changing
  /// any local state.
  @$pb.TagNumber(4)
  SnapshotFormat get format => $_getN(3);
  @$pb.TagNumber(4)
  set format(SnapshotFormat value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasFormat() => $_has(3);
  @$pb.TagNumber(4)
  void clearFormat() => $_clearField(4);

  /// Required and complete for RECEIPT; absent for graph-only formats.
  /// Deployment epochs and policy fingerprints are carried inside the active
  /// and retired policies.
  @$pb.TagNumber(5)
  SnapshotReceiptMetadata get receiptMetadata => $_getN(4);
  @$pb.TagNumber(5)
  set receiptMetadata(SnapshotReceiptMetadata value) => $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasReceiptMetadata() => $_has(4);
  @$pb.TagNumber(5)
  void clearReceiptMetadata() => $_clearField(5);
  @$pb.TagNumber(5)
  SnapshotReceiptMetadata ensureReceiptMetadata() => $_ensure(4);

  /// GRAPH_ONLY_V1 Origin rows follow the header when present. The inline
  /// cutoff_seq_per_origin map is empty in this case.
  @$pb.TagNumber(6)
  SnapshotOriginSection get graphOriginSection => $_getN(5);
  @$pb.TagNumber(6)
  set graphOriginSection(SnapshotOriginSection value) => $_setField(6, value);
  @$pb.TagNumber(6)
  $core.bool hasGraphOriginSection() => $_has(5);
  @$pb.TagNumber(6)
  void clearGraphOriginSection() => $_clearField(6);
  @$pb.TagNumber(6)
  SnapshotOriginSection ensureGraphOriginSection() => $_ensure(5);

  /// Required with a counted Origin section in either native format, including
  /// when the selected cut contains no retired D4 rows.
  @$pb.TagNumber(7)
  SnapshotRetiredD4Section get retiredD4Section => $_getN(6);
  @$pb.TagNumber(7)
  set retiredD4Section(SnapshotRetiredD4Section value) => $_setField(7, value);
  @$pb.TagNumber(7)
  $core.bool hasRetiredD4Section() => $_has(6);
  @$pb.TagNumber(7)
  void clearRetiredD4Section() => $_clearField(7);
  @$pb.TagNumber(7)
  SnapshotRetiredD4Section ensureRetiredD4Section() => $_ensure(6);

  @$pb.TagNumber(20)
  $core.String get namespaceFormat => $_getSZ(7);
  @$pb.TagNumber(20)
  set namespaceFormat($core.String value) => $_setString(7, value);
  @$pb.TagNumber(20)
  $core.bool hasNamespaceFormat() => $_has(7);
  @$pb.TagNumber(20)
  void clearNamespaceFormat() => $_clearField(20);
}

/// SnapshotFooter is always the LAST SnapshotResponse on the wire. It carries
/// the running counts the server actually streamed so receivers can detect
/// truncation (channel-close, send-error mid-stream) without re-walking
/// their freshly-imported state.
class SnapshotFooter extends $pb.GeneratedMessage {
  factory SnapshotFooter({
    $fixnum.Int64? vertexCount,
    $fixnum.Int64? edgeCount,
    $fixnum.Int64? vertexCausalBarrierCount,
    $fixnum.Int64? edgeCausalBarrierCount,
    $fixnum.Int64? vertexTombstoneCount,
    $fixnum.Int64? edgeTombstoneCount,
    $fixnum.Int64? activeReceiptCount,
    $fixnum.Int64? originCount,
    $fixnum.Int64? retiredEpochCount,
    $fixnum.Int64? retiredReceiptCount,
    $fixnum.Int64? edgeContributionTombstoneCount,
  }) {
    final result = create();
    if (vertexCount != null) result.vertexCount = vertexCount;
    if (edgeCount != null) result.edgeCount = edgeCount;
    if (vertexCausalBarrierCount != null)
      result.vertexCausalBarrierCount = vertexCausalBarrierCount;
    if (edgeCausalBarrierCount != null)
      result.edgeCausalBarrierCount = edgeCausalBarrierCount;
    if (vertexTombstoneCount != null)
      result.vertexTombstoneCount = vertexTombstoneCount;
    if (edgeTombstoneCount != null)
      result.edgeTombstoneCount = edgeTombstoneCount;
    if (activeReceiptCount != null)
      result.activeReceiptCount = activeReceiptCount;
    if (originCount != null) result.originCount = originCount;
    if (retiredEpochCount != null) result.retiredEpochCount = retiredEpochCount;
    if (retiredReceiptCount != null)
      result.retiredReceiptCount = retiredReceiptCount;
    if (edgeContributionTombstoneCount != null)
      result.edgeContributionTombstoneCount = edgeContributionTombstoneCount;
    return result;
  }

  SnapshotFooter._();

  factory SnapshotFooter.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotFooter.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotFooter',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$fixnum.Int64>(
        1, _omitFieldNames ? '' : 'vertexCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        2, _omitFieldNames ? '' : 'edgeCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(3, _omitFieldNames ? '' : 'vertexCausalBarrierCount',
        $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        4, _omitFieldNames ? '' : 'edgeCausalBarrierCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        5, _omitFieldNames ? '' : 'vertexTombstoneCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        6, _omitFieldNames ? '' : 'edgeTombstoneCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        7, _omitFieldNames ? '' : 'activeReceiptCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        8, _omitFieldNames ? '' : 'originCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        9, _omitFieldNames ? '' : 'retiredEpochCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        10, _omitFieldNames ? '' : 'retiredReceiptCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$fixnum.Int64>(
        11,
        _omitFieldNames ? '' : 'edgeContributionTombstoneCount',
        $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotFooter clone() => SnapshotFooter()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotFooter copyWith(void Function(SnapshotFooter) updates) =>
      super.copyWith((message) => updates(message as SnapshotFooter))
          as SnapshotFooter;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotFooter create() => SnapshotFooter._();
  @$core.override
  SnapshotFooter createEmptyInstance() => create();
  static $pb.PbList<SnapshotFooter> createRepeated() =>
      $pb.PbList<SnapshotFooter>();
  @$core.pragma('dart2js:noInline')
  static SnapshotFooter getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotFooter>(create);
  static SnapshotFooter? _defaultInstance;

  @$pb.TagNumber(1)
  $fixnum.Int64 get vertexCount => $_getI64(0);
  @$pb.TagNumber(1)
  set vertexCount($fixnum.Int64 value) => $_setInt64(0, value);
  @$pb.TagNumber(1)
  $core.bool hasVertexCount() => $_has(0);
  @$pb.TagNumber(1)
  void clearVertexCount() => $_clearField(1);

  /// Count logical Edges. Each consecutive Source sequence contributes one.
  @$pb.TagNumber(2)
  $fixnum.Int64 get edgeCount => $_getI64(1);
  @$pb.TagNumber(2)
  set edgeCount($fixnum.Int64 value) => $_setInt64(1, value);
  @$pb.TagNumber(2)
  $core.bool hasEdgeCount() => $_has(1);
  @$pb.TagNumber(2)
  void clearEdgeCount() => $_clearField(2);

  @$pb.TagNumber(3)
  $fixnum.Int64 get vertexCausalBarrierCount => $_getI64(2);
  @$pb.TagNumber(3)
  set vertexCausalBarrierCount($fixnum.Int64 value) => $_setInt64(2, value);
  @$pb.TagNumber(3)
  $core.bool hasVertexCausalBarrierCount() => $_has(2);
  @$pb.TagNumber(3)
  void clearVertexCausalBarrierCount() => $_clearField(3);

  @$pb.TagNumber(4)
  $fixnum.Int64 get edgeCausalBarrierCount => $_getI64(3);
  @$pb.TagNumber(4)
  set edgeCausalBarrierCount($fixnum.Int64 value) => $_setInt64(3, value);
  @$pb.TagNumber(4)
  $core.bool hasEdgeCausalBarrierCount() => $_has(3);
  @$pb.TagNumber(4)
  void clearEdgeCausalBarrierCount() => $_clearField(4);

  @$pb.TagNumber(5)
  $fixnum.Int64 get vertexTombstoneCount => $_getI64(4);
  @$pb.TagNumber(5)
  set vertexTombstoneCount($fixnum.Int64 value) => $_setInt64(4, value);
  @$pb.TagNumber(5)
  $core.bool hasVertexTombstoneCount() => $_has(4);
  @$pb.TagNumber(5)
  void clearVertexTombstoneCount() => $_clearField(5);

  @$pb.TagNumber(6)
  $fixnum.Int64 get edgeTombstoneCount => $_getI64(5);
  @$pb.TagNumber(6)
  set edgeTombstoneCount($fixnum.Int64 value) => $_setInt64(5, value);
  @$pb.TagNumber(6)
  $core.bool hasEdgeTombstoneCount() => $_has(5);
  @$pb.TagNumber(6)
  void clearEdgeTombstoneCount() => $_clearField(6);

  @$pb.TagNumber(7)
  $fixnum.Int64 get activeReceiptCount => $_getI64(6);
  @$pb.TagNumber(7)
  set activeReceiptCount($fixnum.Int64 value) => $_setInt64(6, value);
  @$pb.TagNumber(7)
  $core.bool hasActiveReceiptCount() => $_has(6);
  @$pb.TagNumber(7)
  void clearActiveReceiptCount() => $_clearField(7);

  /// Cross-checks receipt_metadata.origin_cutoffs and the graph cutoff map.
  @$pb.TagNumber(8)
  $fixnum.Int64 get originCount => $_getI64(7);
  @$pb.TagNumber(8)
  set originCount($fixnum.Int64 value) => $_setInt64(7, value);
  @$pb.TagNumber(8)
  $core.bool hasOriginCount() => $_has(7);
  @$pb.TagNumber(8)
  void clearOriginCount() => $_clearField(8);

  /// Independently cross-check the represented retired policy set and rows.
  @$pb.TagNumber(9)
  $fixnum.Int64 get retiredEpochCount => $_getI64(8);
  @$pb.TagNumber(9)
  set retiredEpochCount($fixnum.Int64 value) => $_setInt64(8, value);
  @$pb.TagNumber(9)
  $core.bool hasRetiredEpochCount() => $_has(8);
  @$pb.TagNumber(9)
  void clearRetiredEpochCount() => $_clearField(9);

  @$pb.TagNumber(10)
  $fixnum.Int64 get retiredReceiptCount => $_getI64(9);
  @$pb.TagNumber(10)
  set retiredReceiptCount($fixnum.Int64 value) => $_setInt64(9, value);
  @$pb.TagNumber(10)
  $core.bool hasRetiredReceiptCount() => $_has(9);
  @$pb.TagNumber(10)
  void clearRetiredReceiptCount() => $_clearField(10);

  @$pb.TagNumber(11)
  $fixnum.Int64 get edgeContributionTombstoneCount => $_getI64(10);
  @$pb.TagNumber(11)
  set edgeContributionTombstoneCount($fixnum.Int64 value) =>
      $_setInt64(10, value);
  @$pb.TagNumber(11)
  $core.bool hasEdgeContributionTombstoneCount() => $_has(10);
  @$pb.TagNumber(11)
  void clearEdgeContributionTombstoneCount() => $_clearField(11);
}

/// Contribution metadata is present exactly for an AddEdge receipt. Keeping
/// it in a message preserves presence and leaves room for later contribution
/// metadata without changing the receipt row's identity fields.
class SnapshotReceiptContribution extends $pb.GeneratedMessage {
  factory SnapshotReceiptContribution({
    $core.List<$core.int>? contributionId,
  }) {
    final result = create();
    if (contributionId != null) result.contributionId = contributionId;
    return result;
  }

  SnapshotReceiptContribution._();

  factory SnapshotReceiptContribution.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotReceiptContribution.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotReceiptContribution',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'contributionId', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotReceiptContribution clone() =>
      SnapshotReceiptContribution()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotReceiptContribution copyWith(
          void Function(SnapshotReceiptContribution) updates) =>
      super.copyWith(
              (message) => updates(message as SnapshotReceiptContribution))
          as SnapshotReceiptContribution;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotReceiptContribution create() =>
      SnapshotReceiptContribution._();
  @$core.override
  SnapshotReceiptContribution createEmptyInstance() => create();
  static $pb.PbList<SnapshotReceiptContribution> createRepeated() =>
      $pb.PbList<SnapshotReceiptContribution>();
  @$core.pragma('dart2js:noInline')
  static SnapshotReceiptContribution getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotReceiptContribution>(create);
  static SnapshotReceiptContribution? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get contributionId => $_getN(0);
  @$pb.TagNumber(1)
  set contributionId($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasContributionId() => $_has(0);
  @$pb.TagNumber(1)
  void clearContributionId() => $_clearField(1);
}

/// One unexpired active or retired Store row in a RECEIPT image. The epoch is
/// self-identifying inside operation_id. All rows are ordered strictly by raw
/// operation_id bytes, which is canonical epoch+ID order for version-1 IDs.
/// original_result is the exact opaque result bytes retained by the Store; it
/// is not recomputed from the graph at snapshot time.
class SnapshotReceiptResource extends $pb.GeneratedMessage {
  factory SnapshotReceiptResource({
    $core.String? logicalKey,
    $core.String? logicalHead,
  }) {
    final result = create();
    if (logicalKey != null) result.logicalKey = logicalKey;
    if (logicalHead != null) result.logicalHead = logicalHead;
    return result;
  }

  SnapshotReceiptResource._();

  factory SnapshotReceiptResource.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotReceiptResource.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotReceiptResource',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'logicalKey')
    ..aOS(2, _omitFieldNames ? '' : 'logicalHead')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotReceiptResource clone() =>
      SnapshotReceiptResource()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotReceiptResource copyWith(
          void Function(SnapshotReceiptResource) updates) =>
      super.copyWith((message) => updates(message as SnapshotReceiptResource))
          as SnapshotReceiptResource;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotReceiptResource create() => SnapshotReceiptResource._();
  @$core.override
  SnapshotReceiptResource createEmptyInstance() => create();
  static $pb.PbList<SnapshotReceiptResource> createRepeated() =>
      $pb.PbList<SnapshotReceiptResource>();
  @$core.pragma('dart2js:noInline')
  static SnapshotReceiptResource getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotReceiptResource>(create);
  static SnapshotReceiptResource? _defaultInstance;

  /// Authoritative original logical identities. A missing message denotes
  /// unproven legacy evidence, never permission to read arbitrary resources.
  @$pb.TagNumber(1)
  $core.String get logicalKey => $_getSZ(0);
  @$pb.TagNumber(1)
  set logicalKey($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasLogicalKey() => $_has(0);
  @$pb.TagNumber(1)
  void clearLogicalKey() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.String get logicalHead => $_getSZ(1);
  @$pb.TagNumber(2)
  set logicalHead($core.String value) => $_setString(1, value);
  @$pb.TagNumber(2)
  $core.bool hasLogicalHead() => $_has(1);
  @$pb.TagNumber(2)
  void clearLogicalHead() => $_clearField(2);
}

class SnapshotReceipt extends $pb.GeneratedMessage {
  factory SnapshotReceipt({
    $core.List<$core.int>? operationId,
    $core.List<$core.int>? logicalCallId,
    $core.int? itemIndex,
    $core.int? itemCount,
    SnapshotReceiptKind? kind,
    $core.List<$core.int>? intentSha256,
    $fixnum.Int64? deadlineUnixMs,
    $core.List<$core.int>? originalResult,
    SnapshotReceiptContribution? contribution,
    SnapshotReceiptResource? resource,
    $core.bool? lifecycleReduced,
  }) {
    final result = create();
    if (operationId != null) result.operationId = operationId;
    if (logicalCallId != null) result.logicalCallId = logicalCallId;
    if (itemIndex != null) result.itemIndex = itemIndex;
    if (itemCount != null) result.itemCount = itemCount;
    if (kind != null) result.kind = kind;
    if (intentSha256 != null) result.intentSha256 = intentSha256;
    if (deadlineUnixMs != null) result.deadlineUnixMs = deadlineUnixMs;
    if (originalResult != null) result.originalResult = originalResult;
    if (contribution != null) result.contribution = contribution;
    if (resource != null) result.resource = resource;
    if (lifecycleReduced != null) result.lifecycleReduced = lifecycleReduced;
    return result;
  }

  SnapshotReceipt._();

  factory SnapshotReceipt.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotReceipt.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotReceipt',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'operationId', $pb.PbFieldType.OY)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'logicalCallId', $pb.PbFieldType.OY)
    ..a<$core.int>(3, _omitFieldNames ? '' : 'itemIndex', $pb.PbFieldType.OU3)
    ..a<$core.int>(4, _omitFieldNames ? '' : 'itemCount', $pb.PbFieldType.OU3)
    ..e<SnapshotReceiptKind>(
        5, _omitFieldNames ? '' : 'kind', $pb.PbFieldType.OE,
        defaultOrMaker: SnapshotReceiptKind.SNAPSHOT_RECEIPT_KIND_UNSPECIFIED,
        valueOf: SnapshotReceiptKind.valueOf,
        enumValues: SnapshotReceiptKind.values)
    ..a<$core.List<$core.int>>(
        6, _omitFieldNames ? '' : 'intentSha256', $pb.PbFieldType.OY)
    ..a<$fixnum.Int64>(
        7, _omitFieldNames ? '' : 'deadlineUnixMs', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$core.List<$core.int>>(
        8, _omitFieldNames ? '' : 'originalResult', $pb.PbFieldType.OY)
    ..aOM<SnapshotReceiptContribution>(9, _omitFieldNames ? '' : 'contribution',
        subBuilder: SnapshotReceiptContribution.create)
    ..aOM<SnapshotReceiptResource>(10, _omitFieldNames ? '' : 'resource',
        subBuilder: SnapshotReceiptResource.create)
    ..aOB(11, _omitFieldNames ? '' : 'lifecycleReduced')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotReceipt clone() => SnapshotReceipt()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotReceipt copyWith(void Function(SnapshotReceipt) updates) =>
      super.copyWith((message) => updates(message as SnapshotReceipt))
          as SnapshotReceipt;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotReceipt create() => SnapshotReceipt._();
  @$core.override
  SnapshotReceipt createEmptyInstance() => create();
  static $pb.PbList<SnapshotReceipt> createRepeated() =>
      $pb.PbList<SnapshotReceipt>();
  @$core.pragma('dart2js:noInline')
  static SnapshotReceipt getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotReceipt>(create);
  static SnapshotReceipt? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get operationId => $_getN(0);
  @$pb.TagNumber(1)
  set operationId($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasOperationId() => $_has(0);
  @$pb.TagNumber(1)
  void clearOperationId() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get logicalCallId => $_getN(1);
  @$pb.TagNumber(2)
  set logicalCallId($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasLogicalCallId() => $_has(1);
  @$pb.TagNumber(2)
  void clearLogicalCallId() => $_clearField(2);

  @$pb.TagNumber(3)
  $core.int get itemIndex => $_getIZ(2);
  @$pb.TagNumber(3)
  set itemIndex($core.int value) => $_setUnsignedInt32(2, value);
  @$pb.TagNumber(3)
  $core.bool hasItemIndex() => $_has(2);
  @$pb.TagNumber(3)
  void clearItemIndex() => $_clearField(3);

  @$pb.TagNumber(4)
  $core.int get itemCount => $_getIZ(3);
  @$pb.TagNumber(4)
  set itemCount($core.int value) => $_setUnsignedInt32(3, value);
  @$pb.TagNumber(4)
  $core.bool hasItemCount() => $_has(3);
  @$pb.TagNumber(4)
  void clearItemCount() => $_clearField(4);

  @$pb.TagNumber(5)
  SnapshotReceiptKind get kind => $_getN(4);
  @$pb.TagNumber(5)
  set kind(SnapshotReceiptKind value) => $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasKind() => $_has(4);
  @$pb.TagNumber(5)
  void clearKind() => $_clearField(5);

  @$pb.TagNumber(6)
  $core.List<$core.int> get intentSha256 => $_getN(5);
  @$pb.TagNumber(6)
  set intentSha256($core.List<$core.int> value) => $_setBytes(5, value);
  @$pb.TagNumber(6)
  $core.bool hasIntentSha256() => $_has(5);
  @$pb.TagNumber(6)
  void clearIntentSha256() => $_clearField(6);

  @$pb.TagNumber(7)
  $fixnum.Int64 get deadlineUnixMs => $_getI64(6);
  @$pb.TagNumber(7)
  set deadlineUnixMs($fixnum.Int64 value) => $_setInt64(6, value);
  @$pb.TagNumber(7)
  $core.bool hasDeadlineUnixMs() => $_has(6);
  @$pb.TagNumber(7)
  void clearDeadlineUnixMs() => $_clearField(7);

  @$pb.TagNumber(8)
  $core.List<$core.int> get originalResult => $_getN(7);
  @$pb.TagNumber(8)
  set originalResult($core.List<$core.int> value) => $_setBytes(7, value);
  @$pb.TagNumber(8)
  $core.bool hasOriginalResult() => $_has(7);
  @$pb.TagNumber(8)
  void clearOriginalResult() => $_clearField(8);

  @$pb.TagNumber(9)
  SnapshotReceiptContribution get contribution => $_getN(8);
  @$pb.TagNumber(9)
  set contribution(SnapshotReceiptContribution value) => $_setField(9, value);
  @$pb.TagNumber(9)
  $core.bool hasContribution() => $_has(8);
  @$pb.TagNumber(9)
  void clearContribution() => $_clearField(9);
  @$pb.TagNumber(9)
  SnapshotReceiptContribution ensureContribution() => $_ensure(8);

  @$pb.TagNumber(10)
  SnapshotReceiptResource get resource => $_getN(9);
  @$pb.TagNumber(10)
  set resource(SnapshotReceiptResource value) => $_setField(10, value);
  @$pb.TagNumber(10)
  $core.bool hasResource() => $_has(9);
  @$pb.TagNumber(10)
  void clearResource() => $_clearField(10);
  @$pb.TagNumber(10)
  SnapshotReceiptResource ensureResource() => $_ensure(9);

  @$pb.TagNumber(11)
  $core.bool get lifecycleReduced => $_getBF(10);
  @$pb.TagNumber(11)
  set lifecycleReduced($core.bool value) => $_setBool(10, value);
  @$pb.TagNumber(11)
  $core.bool hasLifecycleReduced() => $_has(10);
  @$pb.TagNumber(11)
  void clearLifecycleReduced() => $_clearField(11);
}

/// SnapshotVertex is the snapshot-time representation of a single live
/// vertex. The HLC field carries the last LWW timestamp the source node
/// recorded for the key (zero when the vertex has never been touched by a
/// replicated Put, i.e. local-only writes); receivers feed it back through
/// PutVertexWithExpirationHLC so subsequent older replays (#182) are
/// correctly rejected.
class SnapshotVertex extends $pb.GeneratedMessage {
  factory SnapshotVertex({
    $0.Vertex? vertex,
    HLCTimestamp? hlc,
  }) {
    final result = create();
    if (vertex != null) result.vertex = vertex;
    if (hlc != null) result.hlc = hlc;
    return result;
  }

  SnapshotVertex._();

  factory SnapshotVertex.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotVertex.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotVertex',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<$0.Vertex>(1, _omitFieldNames ? '' : 'vertex',
        subBuilder: $0.Vertex.create)
    ..aOM<HLCTimestamp>(2, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotVertex clone() => SnapshotVertex()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotVertex copyWith(void Function(SnapshotVertex) updates) =>
      super.copyWith((message) => updates(message as SnapshotVertex))
          as SnapshotVertex;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotVertex create() => SnapshotVertex._();
  @$core.override
  SnapshotVertex createEmptyInstance() => create();
  static $pb.PbList<SnapshotVertex> createRepeated() =>
      $pb.PbList<SnapshotVertex>();
  @$core.pragma('dart2js:noInline')
  static SnapshotVertex getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotVertex>(create);
  static SnapshotVertex? _defaultInstance;

  @$pb.TagNumber(1)
  $0.Vertex get vertex => $_getN(0);
  @$pb.TagNumber(1)
  set vertex($0.Vertex value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasVertex() => $_has(0);
  @$pb.TagNumber(1)
  void clearVertex() => $_clearField(1);
  @$pb.TagNumber(1)
  $0.Vertex ensureVertex() => $_ensure(0);

  @$pb.TagNumber(2)
  HLCTimestamp get hlc => $_getN(1);
  @$pb.TagNumber(2)
  set hlc(HLCTimestamp value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasHlc() => $_has(1);
  @$pb.TagNumber(2)
  void clearHlc() => $_clearField(2);
  @$pb.TagNumber(2)
  HLCTimestamp ensureHlc() => $_ensure(1);
}

/// SnapshotVertexCausalBarrier carries the retained LWW floor of a PutVertex
/// that was accepted but already expired at its final application instant. It
/// has no Vertex payload because the overwrite must remain absent; receivers
/// record only (key, hlc) and reject later strictly-older live writes.
class SnapshotVertexCausalBarrier extends $pb.GeneratedMessage {
  factory SnapshotVertexCausalBarrier({
    $core.String? key,
    HLCTimestamp? hlc,
  }) {
    final result = create();
    if (key != null) result.key = key;
    if (hlc != null) result.hlc = hlc;
    return result;
  }

  SnapshotVertexCausalBarrier._();

  factory SnapshotVertexCausalBarrier.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotVertexCausalBarrier.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotVertexCausalBarrier',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'key')
    ..aOM<HLCTimestamp>(2, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotVertexCausalBarrier clone() =>
      SnapshotVertexCausalBarrier()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotVertexCausalBarrier copyWith(
          void Function(SnapshotVertexCausalBarrier) updates) =>
      super.copyWith(
              (message) => updates(message as SnapshotVertexCausalBarrier))
          as SnapshotVertexCausalBarrier;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotVertexCausalBarrier create() =>
      SnapshotVertexCausalBarrier._();
  @$core.override
  SnapshotVertexCausalBarrier createEmptyInstance() => create();
  static $pb.PbList<SnapshotVertexCausalBarrier> createRepeated() =>
      $pb.PbList<SnapshotVertexCausalBarrier>();
  @$core.pragma('dart2js:noInline')
  static SnapshotVertexCausalBarrier getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotVertexCausalBarrier>(create);
  static SnapshotVertexCausalBarrier? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get key => $_getSZ(0);
  @$pb.TagNumber(1)
  set key($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasKey() => $_has(0);
  @$pb.TagNumber(1)
  void clearKey() => $_clearField(1);

  @$pb.TagNumber(2)
  HLCTimestamp get hlc => $_getN(1);
  @$pb.TagNumber(2)
  set hlc(HLCTimestamp value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasHlc() => $_has(1);
  @$pb.TagNumber(2)
  void clearHlc() => $_clearField(2);
  @$pb.TagNumber(2)
  HLCTimestamp ensureHlc() => $_ensure(1);
}

/// SnapshotEdgeContribution is one finite source Add (or LWW Put) inside an
/// edge's weight bucket. Snapshot preserves the per-contribution decomposition
/// so that the receiver's ContribID dedup (#182) keeps suppressing duplicates
/// when peer-pump later re-delivers the same contribution from the live tail.
///
///   contrib_id: 24-byte ContribID for a replicated Add. Empty denotes the
///               single Put row, or a local-only legacy contribution with no
///               dedup identity.
class SnapshotEdgeContribution extends $pb.GeneratedMessage {
  factory SnapshotEdgeContribution({
    $core.double? weight,
    $1.Timestamp? expiration,
    $core.List<$core.int>? contribId,
    HLCTimestamp? hlc,
  }) {
    final result = create();
    if (weight != null) result.weight = weight;
    if (expiration != null) result.expiration = expiration;
    if (contribId != null) result.contribId = contribId;
    if (hlc != null) result.hlc = hlc;
    return result;
  }

  SnapshotEdgeContribution._();

  factory SnapshotEdgeContribution.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotEdgeContribution.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotEdgeContribution',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.double>(1, _omitFieldNames ? '' : 'weight', $pb.PbFieldType.OF)
    ..aOM<$1.Timestamp>(2, _omitFieldNames ? '' : 'expiration',
        subBuilder: $1.Timestamp.create)
    ..a<$core.List<$core.int>>(
        3, _omitFieldNames ? '' : 'contribId', $pb.PbFieldType.OY)
    ..aOM<HLCTimestamp>(4, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeContribution clone() =>
      SnapshotEdgeContribution()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeContribution copyWith(
          void Function(SnapshotEdgeContribution) updates) =>
      super.copyWith((message) => updates(message as SnapshotEdgeContribution))
          as SnapshotEdgeContribution;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeContribution create() => SnapshotEdgeContribution._();
  @$core.override
  SnapshotEdgeContribution createEmptyInstance() => create();
  static $pb.PbList<SnapshotEdgeContribution> createRepeated() =>
      $pb.PbList<SnapshotEdgeContribution>();
  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeContribution getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotEdgeContribution>(create);
  static SnapshotEdgeContribution? _defaultInstance;

  @$pb.TagNumber(1)
  $core.double get weight => $_getN(0);
  @$pb.TagNumber(1)
  set weight($core.double value) => $_setFloat(0, value);
  @$pb.TagNumber(1)
  $core.bool hasWeight() => $_has(0);
  @$pb.TagNumber(1)
  void clearWeight() => $_clearField(1);

  /// Absolute expiration. An absent timestamp means a permanent contribution.
  @$pb.TagNumber(2)
  $1.Timestamp get expiration => $_getN(1);
  @$pb.TagNumber(2)
  set expiration($1.Timestamp value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasExpiration() => $_has(1);
  @$pb.TagNumber(2)
  void clearExpiration() => $_clearField(2);
  @$pb.TagNumber(2)
  $1.Timestamp ensureExpiration() => $_ensure(1);

  @$pb.TagNumber(3)
  $core.List<$core.int> get contribId => $_getN(2);
  @$pb.TagNumber(3)
  set contribId($core.List<$core.int> value) => $_setBytes(2, value);
  @$pb.TagNumber(3)
  $core.bool hasContribId() => $_has(2);
  @$pb.TagNumber(3)
  void clearContribId() => $_clearField(3);

  /// Original Add causal position (required for nonzero contrib_id). A reset
  /// delivered after this Add retains it iff this HLC is newer than the reset;
  /// the enclosing edge's Put HLC cannot stand in for it.
  @$pb.TagNumber(4)
  HLCTimestamp get hlc => $_getN(3);
  @$pb.TagNumber(4)
  set hlc(HLCTimestamp value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasHlc() => $_has(3);
  @$pb.TagNumber(4)
  void clearHlc() => $_clearField(4);
  @$pb.TagNumber(4)
  HLCTimestamp ensureHlc() => $_ensure(3);
}

/// SnapshotEdgeDerivedAggregate is a folded edge value imported from a
/// graph-only backup. That backup retains the effective weight and its latest
/// expiration, but not the original contributions. A non-finite weight here is
/// an aggregate, never a new Put/Add source; only graph-only Snapshot relays
/// may carry it. RECEIPT Snapshots preserve finite sources instead. Later
/// finite Add contributions keep their own identity, causal position, and TTL
/// inside this variant, rather than being folded into the restored base.
class SnapshotEdgeDerivedAggregate extends $pb.GeneratedMessage {
  factory SnapshotEdgeDerivedAggregate({
    $core.double? weight,
    $1.Timestamp? expiration,
    $core.Iterable<SnapshotEdgeContribution>? adds,
  }) {
    final result = create();
    if (weight != null) result.weight = weight;
    if (expiration != null) result.expiration = expiration;
    if (adds != null) result.adds.addAll(adds);
    return result;
  }

  SnapshotEdgeDerivedAggregate._();

  factory SnapshotEdgeDerivedAggregate.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotEdgeDerivedAggregate.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotEdgeDerivedAggregate',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.double>(1, _omitFieldNames ? '' : 'weight', $pb.PbFieldType.OF)
    ..aOM<$1.Timestamp>(2, _omitFieldNames ? '' : 'expiration',
        subBuilder: $1.Timestamp.create)
    ..pc<SnapshotEdgeContribution>(
        3, _omitFieldNames ? '' : 'adds', $pb.PbFieldType.PM,
        subBuilder: SnapshotEdgeContribution.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeDerivedAggregate clone() =>
      SnapshotEdgeDerivedAggregate()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeDerivedAggregate copyWith(
          void Function(SnapshotEdgeDerivedAggregate) updates) =>
      super.copyWith(
              (message) => updates(message as SnapshotEdgeDerivedAggregate))
          as SnapshotEdgeDerivedAggregate;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeDerivedAggregate create() =>
      SnapshotEdgeDerivedAggregate._();
  @$core.override
  SnapshotEdgeDerivedAggregate createEmptyInstance() => create();
  static $pb.PbList<SnapshotEdgeDerivedAggregate> createRepeated() =>
      $pb.PbList<SnapshotEdgeDerivedAggregate>();
  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeDerivedAggregate getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotEdgeDerivedAggregate>(create);
  static SnapshotEdgeDerivedAggregate? _defaultInstance;

  @$pb.TagNumber(1)
  $core.double get weight => $_getN(0);
  @$pb.TagNumber(1)
  set weight($core.double value) => $_setFloat(0, value);
  @$pb.TagNumber(1)
  $core.bool hasWeight() => $_has(0);
  @$pb.TagNumber(1)
  void clearWeight() => $_clearField(1);

  @$pb.TagNumber(2)
  $1.Timestamp get expiration => $_getN(1);
  @$pb.TagNumber(2)
  set expiration($1.Timestamp value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasExpiration() => $_has(1);
  @$pb.TagNumber(2)
  void clearExpiration() => $_clearField(2);
  @$pb.TagNumber(2)
  $1.Timestamp ensureExpiration() => $_ensure(1);

  @$pb.TagNumber(3)
  $pb.PbList<SnapshotEdgeContribution> get adds => $_getList(2);
}

/// SnapshotEdge is the snapshot-time representation of a single live edge.
/// `hlc` carries the winning Put floor, including a retained causal barrier
/// (zero when no Put has happened). Exactly one representation is present:
/// nonempty finite-source contributions, OR a derived aggregate with zero
/// ordinary contributions. Each Add carries its own original HLC.
class SnapshotEdge extends $pb.GeneratedMessage {
  factory SnapshotEdge({
    $core.String? tail,
    $core.String? head,
    HLCTimestamp? hlc,
    $core.Iterable<SnapshotEdgeContribution>? contributions,
    SnapshotEdgeDerivedAggregate? derivedAggregate,
    $core.bool? noEndpointCreation,
    $core.int? sourcePart,
    $core.bool? lastSourcePart,
  }) {
    final result = create();
    if (tail != null) result.tail = tail;
    if (head != null) result.head = head;
    if (hlc != null) result.hlc = hlc;
    if (contributions != null) result.contributions.addAll(contributions);
    if (derivedAggregate != null) result.derivedAggregate = derivedAggregate;
    if (noEndpointCreation != null)
      result.noEndpointCreation = noEndpointCreation;
    if (sourcePart != null) result.sourcePart = sourcePart;
    if (lastSourcePart != null) result.lastSourcePart = lastSourcePart;
    return result;
  }

  SnapshotEdge._();

  factory SnapshotEdge.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotEdge.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotEdge',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'tail')
    ..aOS(2, _omitFieldNames ? '' : 'head')
    ..aOM<HLCTimestamp>(3, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..pc<SnapshotEdgeContribution>(
        4, _omitFieldNames ? '' : 'contributions', $pb.PbFieldType.PM,
        subBuilder: SnapshotEdgeContribution.create)
    ..aOM<SnapshotEdgeDerivedAggregate>(
        5, _omitFieldNames ? '' : 'derivedAggregate',
        subBuilder: SnapshotEdgeDerivedAggregate.create)
    ..aOB(6, _omitFieldNames ? '' : 'noEndpointCreation')
    ..a<$core.int>(7, _omitFieldNames ? '' : 'sourcePart', $pb.PbFieldType.OU3)
    ..aOB(8, _omitFieldNames ? '' : 'lastSourcePart')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdge clone() => SnapshotEdge()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdge copyWith(void Function(SnapshotEdge) updates) =>
      super.copyWith((message) => updates(message as SnapshotEdge))
          as SnapshotEdge;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotEdge create() => SnapshotEdge._();
  @$core.override
  SnapshotEdge createEmptyInstance() => create();
  static $pb.PbList<SnapshotEdge> createRepeated() =>
      $pb.PbList<SnapshotEdge>();
  @$core.pragma('dart2js:noInline')
  static SnapshotEdge getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotEdge>(create);
  static SnapshotEdge? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get tail => $_getSZ(0);
  @$pb.TagNumber(1)
  set tail($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasTail() => $_has(0);
  @$pb.TagNumber(1)
  void clearTail() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.String get head => $_getSZ(1);
  @$pb.TagNumber(2)
  set head($core.String value) => $_setString(1, value);
  @$pb.TagNumber(2)
  $core.bool hasHead() => $_has(1);
  @$pb.TagNumber(2)
  void clearHead() => $_clearField(2);

  @$pb.TagNumber(3)
  HLCTimestamp get hlc => $_getN(2);
  @$pb.TagNumber(3)
  set hlc(HLCTimestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasHlc() => $_has(2);
  @$pb.TagNumber(3)
  void clearHlc() => $_clearField(3);
  @$pb.TagNumber(3)
  HLCTimestamp ensureHlc() => $_ensure(2);

  @$pb.TagNumber(4)
  $pb.PbList<SnapshotEdgeContribution> get contributions => $_getList(3);

  /// Optional non-finite graph-only backup aggregate occupying the single
  /// zero-ContribID Put/base slot. Ordinary contributions must be empty when
  /// present; only derived_aggregate.adds can accompany this base.
  @$pb.TagNumber(5)
  SnapshotEdgeDerivedAggregate get derivedAggregate => $_getN(4);
  @$pb.TagNumber(5)
  set derivedAggregate(SnapshotEdgeDerivedAggregate value) =>
      $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasDerivedAggregate() => $_has(4);
  @$pb.TagNumber(5)
  void clearDerivedAggregate() => $_clearField(5);
  @$pb.TagNumber(5)
  SnapshotEdgeDerivedAggregate ensureDerivedAggregate() => $_ensure(4);

  /// Private retained history may precede either explicit endpoint. Installing
  /// these sources must never create or extend a Vertex. Public graph exports
  /// remain referentially closed.
  @$pb.TagNumber(6)
  $core.bool get noEndpointCreation => $_getBF(5);
  @$pb.TagNumber(6)
  set noEndpointCreation($core.bool value) => $_setBool(5, value);
  @$pb.TagNumber(6)
  $core.bool hasNoEndpointCreation() => $_has(5);
  @$pb.TagNumber(6)
  void clearNoEndpointCreation() => $_clearField(6);

  /// Zero represents a complete Edge. A split Edge starts at one, and
  /// subsequent frames increment this number and repeat the same Edge
  /// identity, Put floor and endpoint mode. No other frame may intervene.
  @$pb.TagNumber(7)
  $core.int get sourcePart => $_getIZ(6);
  @$pb.TagNumber(7)
  set sourcePart($core.int value) => $_setUnsignedInt32(6, value);
  @$pb.TagNumber(7)
  $core.bool hasSourcePart() => $_has(6);
  @$pb.TagNumber(7)
  void clearSourcePart() => $_clearField(7);

  /// Set only on the final part of a split Edge. The initial part may carry
  /// the reset or derived aggregate. All later parts carry identified Adds.
  @$pb.TagNumber(8)
  $core.bool get lastSourcePart => $_getBF(7);
  @$pb.TagNumber(8)
  set lastSourcePart($core.bool value) => $_setBool(7, value);
  @$pb.TagNumber(8)
  $core.bool hasLastSourcePart() => $_has(7);
  @$pb.TagNumber(8)
  void clearLastSourcePart() => $_clearField(8);
}

/// SnapshotEdgeCausalBarrier is the edge sibling of
/// SnapshotVertexCausalBarrier. It carries no contribution and must not create
/// endpoint vertices or an edge bucket when replayed.
class SnapshotEdgeCausalBarrier extends $pb.GeneratedMessage {
  factory SnapshotEdgeCausalBarrier({
    $core.String? tail,
    $core.String? head,
    HLCTimestamp? hlc,
  }) {
    final result = create();
    if (tail != null) result.tail = tail;
    if (head != null) result.head = head;
    if (hlc != null) result.hlc = hlc;
    return result;
  }

  SnapshotEdgeCausalBarrier._();

  factory SnapshotEdgeCausalBarrier.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotEdgeCausalBarrier.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotEdgeCausalBarrier',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'tail')
    ..aOS(2, _omitFieldNames ? '' : 'head')
    ..aOM<HLCTimestamp>(3, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeCausalBarrier clone() =>
      SnapshotEdgeCausalBarrier()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeCausalBarrier copyWith(
          void Function(SnapshotEdgeCausalBarrier) updates) =>
      super.copyWith((message) => updates(message as SnapshotEdgeCausalBarrier))
          as SnapshotEdgeCausalBarrier;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeCausalBarrier create() => SnapshotEdgeCausalBarrier._();
  @$core.override
  SnapshotEdgeCausalBarrier createEmptyInstance() => create();
  static $pb.PbList<SnapshotEdgeCausalBarrier> createRepeated() =>
      $pb.PbList<SnapshotEdgeCausalBarrier>();
  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeCausalBarrier getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotEdgeCausalBarrier>(create);
  static SnapshotEdgeCausalBarrier? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get tail => $_getSZ(0);
  @$pb.TagNumber(1)
  set tail($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasTail() => $_has(0);
  @$pb.TagNumber(1)
  void clearTail() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.String get head => $_getSZ(1);
  @$pb.TagNumber(2)
  set head($core.String value) => $_setString(1, value);
  @$pb.TagNumber(2)
  $core.bool hasHead() => $_has(1);
  @$pb.TagNumber(2)
  void clearHead() => $_clearField(2);

  @$pb.TagNumber(3)
  HLCTimestamp get hlc => $_getN(2);
  @$pb.TagNumber(3)
  set hlc(HLCTimestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasHlc() => $_has(2);
  @$pb.TagNumber(3)
  void clearHlc() => $_clearField(3);
  @$pb.TagNumber(3)
  HLCTimestamp ensureHlc() => $_ensure(2);
}

/// SnapshotVertexTombstone and SnapshotEdgeTombstone carry active Delete
/// floors. Unlike causal Put barriers these have an absolute D4 deadline;
/// receivers must preserve it rather than starting a fresh TTL at bootstrap.
class SnapshotVertexTombstone extends $pb.GeneratedMessage {
  factory SnapshotVertexTombstone({
    $core.String? key,
    HLCTimestamp? hlc,
    $1.Timestamp? expiration,
  }) {
    final result = create();
    if (key != null) result.key = key;
    if (hlc != null) result.hlc = hlc;
    if (expiration != null) result.expiration = expiration;
    return result;
  }

  SnapshotVertexTombstone._();

  factory SnapshotVertexTombstone.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotVertexTombstone.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotVertexTombstone',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'key')
    ..aOM<HLCTimestamp>(2, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..aOM<$1.Timestamp>(3, _omitFieldNames ? '' : 'expiration',
        subBuilder: $1.Timestamp.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotVertexTombstone clone() =>
      SnapshotVertexTombstone()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotVertexTombstone copyWith(
          void Function(SnapshotVertexTombstone) updates) =>
      super.copyWith((message) => updates(message as SnapshotVertexTombstone))
          as SnapshotVertexTombstone;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotVertexTombstone create() => SnapshotVertexTombstone._();
  @$core.override
  SnapshotVertexTombstone createEmptyInstance() => create();
  static $pb.PbList<SnapshotVertexTombstone> createRepeated() =>
      $pb.PbList<SnapshotVertexTombstone>();
  @$core.pragma('dart2js:noInline')
  static SnapshotVertexTombstone getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotVertexTombstone>(create);
  static SnapshotVertexTombstone? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get key => $_getSZ(0);
  @$pb.TagNumber(1)
  set key($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasKey() => $_has(0);
  @$pb.TagNumber(1)
  void clearKey() => $_clearField(1);

  @$pb.TagNumber(2)
  HLCTimestamp get hlc => $_getN(1);
  @$pb.TagNumber(2)
  set hlc(HLCTimestamp value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasHlc() => $_has(1);
  @$pb.TagNumber(2)
  void clearHlc() => $_clearField(2);
  @$pb.TagNumber(2)
  HLCTimestamp ensureHlc() => $_ensure(1);

  @$pb.TagNumber(3)
  $1.Timestamp get expiration => $_getN(2);
  @$pb.TagNumber(3)
  set expiration($1.Timestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasExpiration() => $_has(2);
  @$pb.TagNumber(3)
  void clearExpiration() => $_clearField(3);
  @$pb.TagNumber(3)
  $1.Timestamp ensureExpiration() => $_ensure(2);
}

class SnapshotEdgeTombstone extends $pb.GeneratedMessage {
  factory SnapshotEdgeTombstone({
    $core.String? tail,
    $core.String? head,
    HLCTimestamp? hlc,
    $1.Timestamp? expiration,
  }) {
    final result = create();
    if (tail != null) result.tail = tail;
    if (head != null) result.head = head;
    if (hlc != null) result.hlc = hlc;
    if (expiration != null) result.expiration = expiration;
    return result;
  }

  SnapshotEdgeTombstone._();

  factory SnapshotEdgeTombstone.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotEdgeTombstone.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotEdgeTombstone',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'tail')
    ..aOS(2, _omitFieldNames ? '' : 'head')
    ..aOM<HLCTimestamp>(3, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..aOM<$1.Timestamp>(4, _omitFieldNames ? '' : 'expiration',
        subBuilder: $1.Timestamp.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeTombstone clone() =>
      SnapshotEdgeTombstone()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeTombstone copyWith(
          void Function(SnapshotEdgeTombstone) updates) =>
      super.copyWith((message) => updates(message as SnapshotEdgeTombstone))
          as SnapshotEdgeTombstone;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeTombstone create() => SnapshotEdgeTombstone._();
  @$core.override
  SnapshotEdgeTombstone createEmptyInstance() => create();
  static $pb.PbList<SnapshotEdgeTombstone> createRepeated() =>
      $pb.PbList<SnapshotEdgeTombstone>();
  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeTombstone getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotEdgeTombstone>(create);
  static SnapshotEdgeTombstone? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get tail => $_getSZ(0);
  @$pb.TagNumber(1)
  set tail($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasTail() => $_has(0);
  @$pb.TagNumber(1)
  void clearTail() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.String get head => $_getSZ(1);
  @$pb.TagNumber(2)
  set head($core.String value) => $_setString(1, value);
  @$pb.TagNumber(2)
  $core.bool hasHead() => $_has(1);
  @$pb.TagNumber(2)
  void clearHead() => $_clearField(2);

  @$pb.TagNumber(3)
  HLCTimestamp get hlc => $_getN(2);
  @$pb.TagNumber(3)
  set hlc(HLCTimestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasHlc() => $_has(2);
  @$pb.TagNumber(3)
  void clearHlc() => $_clearField(3);
  @$pb.TagNumber(3)
  HLCTimestamp ensureHlc() => $_ensure(2);

  @$pb.TagNumber(4)
  $1.Timestamp get expiration => $_getN(3);
  @$pb.TagNumber(4)
  set expiration($1.Timestamp value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasExpiration() => $_has(3);
  @$pb.TagNumber(4)
  void clearExpiration() => $_clearField(4);
  @$pb.TagNumber(4)
  $1.Timestamp ensureExpiration() => $_ensure(3);
}

/// Remove-wins floor for one Add identity. expiration is its absolute D4
/// retention deadline, never the edge's data expiration.
class SnapshotEdgeContributionTombstone extends $pb.GeneratedMessage {
  factory SnapshotEdgeContributionTombstone({
    $core.String? tail,
    $core.String? head,
    $core.List<$core.int>? contribId,
    HLCTimestamp? hlc,
    $1.Timestamp? expiration,
  }) {
    final result = create();
    if (tail != null) result.tail = tail;
    if (head != null) result.head = head;
    if (contribId != null) result.contribId = contribId;
    if (hlc != null) result.hlc = hlc;
    if (expiration != null) result.expiration = expiration;
    return result;
  }

  SnapshotEdgeContributionTombstone._();

  factory SnapshotEdgeContributionTombstone.fromBuffer(
          $core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotEdgeContributionTombstone.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotEdgeContributionTombstone',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'tail')
    ..aOS(2, _omitFieldNames ? '' : 'head')
    ..a<$core.List<$core.int>>(
        3, _omitFieldNames ? '' : 'contribId', $pb.PbFieldType.OY)
    ..aOM<HLCTimestamp>(4, _omitFieldNames ? '' : 'hlc',
        subBuilder: HLCTimestamp.create)
    ..aOM<$1.Timestamp>(5, _omitFieldNames ? '' : 'expiration',
        subBuilder: $1.Timestamp.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeContributionTombstone clone() =>
      SnapshotEdgeContributionTombstone()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotEdgeContributionTombstone copyWith(
          void Function(SnapshotEdgeContributionTombstone) updates) =>
      super.copyWith((message) =>
              updates(message as SnapshotEdgeContributionTombstone))
          as SnapshotEdgeContributionTombstone;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeContributionTombstone create() =>
      SnapshotEdgeContributionTombstone._();
  @$core.override
  SnapshotEdgeContributionTombstone createEmptyInstance() => create();
  static $pb.PbList<SnapshotEdgeContributionTombstone> createRepeated() =>
      $pb.PbList<SnapshotEdgeContributionTombstone>();
  @$core.pragma('dart2js:noInline')
  static SnapshotEdgeContributionTombstone getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotEdgeContributionTombstone>(
          create);
  static SnapshotEdgeContributionTombstone? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get tail => $_getSZ(0);
  @$pb.TagNumber(1)
  set tail($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasTail() => $_has(0);
  @$pb.TagNumber(1)
  void clearTail() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.String get head => $_getSZ(1);
  @$pb.TagNumber(2)
  set head($core.String value) => $_setString(1, value);
  @$pb.TagNumber(2)
  $core.bool hasHead() => $_has(1);
  @$pb.TagNumber(2)
  void clearHead() => $_clearField(2);

  @$pb.TagNumber(3)
  $core.List<$core.int> get contribId => $_getN(2);
  @$pb.TagNumber(3)
  set contribId($core.List<$core.int> value) => $_setBytes(2, value);
  @$pb.TagNumber(3)
  $core.bool hasContribId() => $_has(2);
  @$pb.TagNumber(3)
  void clearContribId() => $_clearField(3);

  @$pb.TagNumber(4)
  HLCTimestamp get hlc => $_getN(3);
  @$pb.TagNumber(4)
  set hlc(HLCTimestamp value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasHlc() => $_has(3);
  @$pb.TagNumber(4)
  void clearHlc() => $_clearField(4);
  @$pb.TagNumber(4)
  HLCTimestamp ensureHlc() => $_ensure(3);

  @$pb.TagNumber(5)
  $1.Timestamp get expiration => $_getN(4);
  @$pb.TagNumber(5)
  set expiration($1.Timestamp value) => $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasExpiration() => $_has(4);
  @$pb.TagNumber(5)
  void clearExpiration() => $_clearField(5);
  @$pb.TagNumber(5)
  $1.Timestamp ensureExpiration() => $_ensure(4);
}

enum SnapshotResponse_Entry {
  header,
  vertex,
  edge,
  footer,
  vertexCausalBarrier,
  edgeCausalBarrier,
  vertexTombstone,
  edgeTombstone,
  receipt,
  edgeContributionTombstone,
  originChunk,
  retiredD4Chunk,
  notSet
}

/// SnapshotResponse is the union type streamed from `rpc Snapshot`. The frame
/// order is always: exactly one SnapshotHeader; for RECEIPT, zero or more
/// SnapshotReceipt frames; then zero or more SnapshotVertexCausalBarrier
/// frames, zero or more SnapshotEdgeCausalBarrier frames, zero or more
/// SnapshotVertexTombstone frames, zero or more SnapshotEdgeTombstone and
/// SnapshotEdgeContributionTombstone frames, zero or more SnapshotVertex
/// frames, zero or more SnapshotEdge frames; then
/// exactly one SnapshotFooter. Receivers MUST treat any other order as a
/// protocol violation.
class SnapshotResponse extends $pb.GeneratedMessage {
  factory SnapshotResponse({
    SnapshotHeader? header,
    SnapshotVertex? vertex,
    SnapshotEdge? edge,
    SnapshotFooter? footer,
    SnapshotVertexCausalBarrier? vertexCausalBarrier,
    SnapshotEdgeCausalBarrier? edgeCausalBarrier,
    SnapshotVertexTombstone? vertexTombstone,
    SnapshotEdgeTombstone? edgeTombstone,
    SnapshotReceipt? receipt,
    SnapshotEdgeContributionTombstone? edgeContributionTombstone,
    SnapshotOriginChunk? originChunk,
    SnapshotRetiredD4Chunk? retiredD4Chunk,
  }) {
    final result = create();
    if (header != null) result.header = header;
    if (vertex != null) result.vertex = vertex;
    if (edge != null) result.edge = edge;
    if (footer != null) result.footer = footer;
    if (vertexCausalBarrier != null)
      result.vertexCausalBarrier = vertexCausalBarrier;
    if (edgeCausalBarrier != null) result.edgeCausalBarrier = edgeCausalBarrier;
    if (vertexTombstone != null) result.vertexTombstone = vertexTombstone;
    if (edgeTombstone != null) result.edgeTombstone = edgeTombstone;
    if (receipt != null) result.receipt = receipt;
    if (edgeContributionTombstone != null)
      result.edgeContributionTombstone = edgeContributionTombstone;
    if (originChunk != null) result.originChunk = originChunk;
    if (retiredD4Chunk != null) result.retiredD4Chunk = retiredD4Chunk;
    return result;
  }

  SnapshotResponse._();

  factory SnapshotResponse.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SnapshotResponse.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static const $core.Map<$core.int, SnapshotResponse_Entry>
      _SnapshotResponse_EntryByTag = {
    1: SnapshotResponse_Entry.header,
    2: SnapshotResponse_Entry.vertex,
    3: SnapshotResponse_Entry.edge,
    4: SnapshotResponse_Entry.footer,
    5: SnapshotResponse_Entry.vertexCausalBarrier,
    6: SnapshotResponse_Entry.edgeCausalBarrier,
    7: SnapshotResponse_Entry.vertexTombstone,
    8: SnapshotResponse_Entry.edgeTombstone,
    9: SnapshotResponse_Entry.receipt,
    10: SnapshotResponse_Entry.edgeContributionTombstone,
    11: SnapshotResponse_Entry.originChunk,
    12: SnapshotResponse_Entry.retiredD4Chunk,
    0: SnapshotResponse_Entry.notSet
  };
  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SnapshotResponse',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..oo(0, [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12])
    ..aOM<SnapshotHeader>(1, _omitFieldNames ? '' : 'header',
        subBuilder: SnapshotHeader.create)
    ..aOM<SnapshotVertex>(2, _omitFieldNames ? '' : 'vertex',
        subBuilder: SnapshotVertex.create)
    ..aOM<SnapshotEdge>(3, _omitFieldNames ? '' : 'edge',
        subBuilder: SnapshotEdge.create)
    ..aOM<SnapshotFooter>(4, _omitFieldNames ? '' : 'footer',
        subBuilder: SnapshotFooter.create)
    ..aOM<SnapshotVertexCausalBarrier>(
        5, _omitFieldNames ? '' : 'vertexCausalBarrier',
        subBuilder: SnapshotVertexCausalBarrier.create)
    ..aOM<SnapshotEdgeCausalBarrier>(
        6, _omitFieldNames ? '' : 'edgeCausalBarrier',
        subBuilder: SnapshotEdgeCausalBarrier.create)
    ..aOM<SnapshotVertexTombstone>(7, _omitFieldNames ? '' : 'vertexTombstone',
        subBuilder: SnapshotVertexTombstone.create)
    ..aOM<SnapshotEdgeTombstone>(8, _omitFieldNames ? '' : 'edgeTombstone',
        subBuilder: SnapshotEdgeTombstone.create)
    ..aOM<SnapshotReceipt>(9, _omitFieldNames ? '' : 'receipt',
        subBuilder: SnapshotReceipt.create)
    ..aOM<SnapshotEdgeContributionTombstone>(
        10, _omitFieldNames ? '' : 'edgeContributionTombstone',
        subBuilder: SnapshotEdgeContributionTombstone.create)
    ..aOM<SnapshotOriginChunk>(11, _omitFieldNames ? '' : 'originChunk',
        subBuilder: SnapshotOriginChunk.create)
    ..aOM<SnapshotRetiredD4Chunk>(12, _omitFieldNames ? '' : 'retiredD4Chunk',
        subBuilder: SnapshotRetiredD4Chunk.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotResponse clone() => SnapshotResponse()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SnapshotResponse copyWith(void Function(SnapshotResponse) updates) =>
      super.copyWith((message) => updates(message as SnapshotResponse))
          as SnapshotResponse;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SnapshotResponse create() => SnapshotResponse._();
  @$core.override
  SnapshotResponse createEmptyInstance() => create();
  static $pb.PbList<SnapshotResponse> createRepeated() =>
      $pb.PbList<SnapshotResponse>();
  @$core.pragma('dart2js:noInline')
  static SnapshotResponse getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SnapshotResponse>(create);
  static SnapshotResponse? _defaultInstance;

  SnapshotResponse_Entry whichEntry() =>
      _SnapshotResponse_EntryByTag[$_whichOneof(0)]!;
  void clearEntry() => $_clearField($_whichOneof(0));

  @$pb.TagNumber(1)
  SnapshotHeader get header => $_getN(0);
  @$pb.TagNumber(1)
  set header(SnapshotHeader value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasHeader() => $_has(0);
  @$pb.TagNumber(1)
  void clearHeader() => $_clearField(1);
  @$pb.TagNumber(1)
  SnapshotHeader ensureHeader() => $_ensure(0);

  @$pb.TagNumber(2)
  SnapshotVertex get vertex => $_getN(1);
  @$pb.TagNumber(2)
  set vertex(SnapshotVertex value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasVertex() => $_has(1);
  @$pb.TagNumber(2)
  void clearVertex() => $_clearField(2);
  @$pb.TagNumber(2)
  SnapshotVertex ensureVertex() => $_ensure(1);

  @$pb.TagNumber(3)
  SnapshotEdge get edge => $_getN(2);
  @$pb.TagNumber(3)
  set edge(SnapshotEdge value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasEdge() => $_has(2);
  @$pb.TagNumber(3)
  void clearEdge() => $_clearField(3);
  @$pb.TagNumber(3)
  SnapshotEdge ensureEdge() => $_ensure(2);

  @$pb.TagNumber(4)
  SnapshotFooter get footer => $_getN(3);
  @$pb.TagNumber(4)
  set footer(SnapshotFooter value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasFooter() => $_has(3);
  @$pb.TagNumber(4)
  void clearFooter() => $_clearField(4);
  @$pb.TagNumber(4)
  SnapshotFooter ensureFooter() => $_ensure(3);

  @$pb.TagNumber(5)
  SnapshotVertexCausalBarrier get vertexCausalBarrier => $_getN(4);
  @$pb.TagNumber(5)
  set vertexCausalBarrier(SnapshotVertexCausalBarrier value) =>
      $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasVertexCausalBarrier() => $_has(4);
  @$pb.TagNumber(5)
  void clearVertexCausalBarrier() => $_clearField(5);
  @$pb.TagNumber(5)
  SnapshotVertexCausalBarrier ensureVertexCausalBarrier() => $_ensure(4);

  @$pb.TagNumber(6)
  SnapshotEdgeCausalBarrier get edgeCausalBarrier => $_getN(5);
  @$pb.TagNumber(6)
  set edgeCausalBarrier(SnapshotEdgeCausalBarrier value) =>
      $_setField(6, value);
  @$pb.TagNumber(6)
  $core.bool hasEdgeCausalBarrier() => $_has(5);
  @$pb.TagNumber(6)
  void clearEdgeCausalBarrier() => $_clearField(6);
  @$pb.TagNumber(6)
  SnapshotEdgeCausalBarrier ensureEdgeCausalBarrier() => $_ensure(5);

  @$pb.TagNumber(7)
  SnapshotVertexTombstone get vertexTombstone => $_getN(6);
  @$pb.TagNumber(7)
  set vertexTombstone(SnapshotVertexTombstone value) => $_setField(7, value);
  @$pb.TagNumber(7)
  $core.bool hasVertexTombstone() => $_has(6);
  @$pb.TagNumber(7)
  void clearVertexTombstone() => $_clearField(7);
  @$pb.TagNumber(7)
  SnapshotVertexTombstone ensureVertexTombstone() => $_ensure(6);

  @$pb.TagNumber(8)
  SnapshotEdgeTombstone get edgeTombstone => $_getN(7);
  @$pb.TagNumber(8)
  set edgeTombstone(SnapshotEdgeTombstone value) => $_setField(8, value);
  @$pb.TagNumber(8)
  $core.bool hasEdgeTombstone() => $_has(7);
  @$pb.TagNumber(8)
  void clearEdgeTombstone() => $_clearField(8);
  @$pb.TagNumber(8)
  SnapshotEdgeTombstone ensureEdgeTombstone() => $_ensure(7);

  @$pb.TagNumber(9)
  SnapshotReceipt get receipt => $_getN(8);
  @$pb.TagNumber(9)
  set receipt(SnapshotReceipt value) => $_setField(9, value);
  @$pb.TagNumber(9)
  $core.bool hasReceipt() => $_has(8);
  @$pb.TagNumber(9)
  void clearReceipt() => $_clearField(9);
  @$pb.TagNumber(9)
  SnapshotReceipt ensureReceipt() => $_ensure(8);

  @$pb.TagNumber(10)
  SnapshotEdgeContributionTombstone get edgeContributionTombstone => $_getN(9);
  @$pb.TagNumber(10)
  set edgeContributionTombstone(SnapshotEdgeContributionTombstone value) =>
      $_setField(10, value);
  @$pb.TagNumber(10)
  $core.bool hasEdgeContributionTombstone() => $_has(9);
  @$pb.TagNumber(10)
  void clearEdgeContributionTombstone() => $_clearField(10);
  @$pb.TagNumber(10)
  SnapshotEdgeContributionTombstone ensureEdgeContributionTombstone() =>
      $_ensure(9);

  @$pb.TagNumber(11)
  SnapshotOriginChunk get originChunk => $_getN(10);
  @$pb.TagNumber(11)
  set originChunk(SnapshotOriginChunk value) => $_setField(11, value);
  @$pb.TagNumber(11)
  $core.bool hasOriginChunk() => $_has(10);
  @$pb.TagNumber(11)
  void clearOriginChunk() => $_clearField(11);
  @$pb.TagNumber(11)
  SnapshotOriginChunk ensureOriginChunk() => $_ensure(10);

  @$pb.TagNumber(12)
  SnapshotRetiredD4Chunk get retiredD4Chunk => $_getN(11);
  @$pb.TagNumber(12)
  set retiredD4Chunk(SnapshotRetiredD4Chunk value) => $_setField(12, value);
  @$pb.TagNumber(12)
  $core.bool hasRetiredD4Chunk() => $_has(11);
  @$pb.TagNumber(12)
  void clearRetiredD4Chunk() => $_clearField(12);
  @$pb.TagNumber(12)
  SnapshotRetiredD4Chunk ensureRetiredD4Chunk() => $_ensure(11);
}

enum PeerStatusRequest_OriginScope { responderOriginOnly, origin, notSet }

/// PeerStatusRequest selects the full committed vector when origin_scope is
/// absent. An explicit point selection returns at most one OriginState.
class PeerStatusRequest extends $pb.GeneratedMessage {
  factory PeerStatusRequest({
    $core.String? namespaceFormat,
    $core.bool? responderOriginOnly,
    $core.List<$core.int>? origin,
  }) {
    final result = create();
    if (namespaceFormat != null) result.namespaceFormat = namespaceFormat;
    if (responderOriginOnly != null)
      result.responderOriginOnly = responderOriginOnly;
    if (origin != null) result.origin = origin;
    return result;
  }

  PeerStatusRequest._();

  factory PeerStatusRequest.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory PeerStatusRequest.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static const $core.Map<$core.int, PeerStatusRequest_OriginScope>
      _PeerStatusRequest_OriginScopeByTag = {
    2: PeerStatusRequest_OriginScope.responderOriginOnly,
    3: PeerStatusRequest_OriginScope.origin,
    0: PeerStatusRequest_OriginScope.notSet
  };
  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'PeerStatusRequest',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..oo(0, [2, 3])
    ..aOS(1, _omitFieldNames ? '' : 'namespaceFormat')
    ..aOB(2, _omitFieldNames ? '' : 'responderOriginOnly')
    ..a<$core.List<$core.int>>(
        3, _omitFieldNames ? '' : 'origin', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  PeerStatusRequest clone() => PeerStatusRequest()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  PeerStatusRequest copyWith(void Function(PeerStatusRequest) updates) =>
      super.copyWith((message) => updates(message as PeerStatusRequest))
          as PeerStatusRequest;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static PeerStatusRequest create() => PeerStatusRequest._();
  @$core.override
  PeerStatusRequest createEmptyInstance() => create();
  static $pb.PbList<PeerStatusRequest> createRepeated() =>
      $pb.PbList<PeerStatusRequest>();
  @$core.pragma('dart2js:noInline')
  static PeerStatusRequest getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<PeerStatusRequest>(create);
  static PeerStatusRequest? _defaultInstance;

  PeerStatusRequest_OriginScope whichOriginScope() =>
      _PeerStatusRequest_OriginScopeByTag[$_whichOneof(0)]!;
  void clearOriginScope() => $_clearField($_whichOneof(0));

  @$pb.TagNumber(1)
  $core.String get namespaceFormat => $_getSZ(0);
  @$pb.TagNumber(1)
  set namespaceFormat($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasNamespaceFormat() => $_has(0);
  @$pb.TagNumber(1)
  void clearNamespaceFormat() => $_clearField(1);

  /// Selects the responder's own Origin. Must be true when present.
  @$pb.TagNumber(2)
  $core.bool get responderOriginOnly => $_getBF(1);
  @$pb.TagNumber(2)
  set responderOriginOnly($core.bool value) => $_setBool(1, value);
  @$pb.TagNumber(2)
  $core.bool hasResponderOriginOnly() => $_has(1);
  @$pb.TagNumber(2)
  void clearResponderOriginOnly() => $_clearField(2);

  /// Selects the exact nonzero 16-byte HLC NodeID.
  @$pb.TagNumber(3)
  $core.List<$core.int> get origin => $_getN(2);
  @$pb.TagNumber(3)
  set origin($core.List<$core.int> value) => $_setBytes(2, value);
  @$pb.TagNumber(3)
  $core.bool hasOrigin() => $_has(2);
  @$pb.TagNumber(3)
  void clearOrigin() => $_clearField(3);
}

/// OriginState is the responder's last-applied position for a single
/// origin. origin is the 16-byte HLC NodeID; last_seq is the highest
/// per-origin seq ever passed through ApplyMutation (or appended to the
/// local log for the responder's own origin); last_hlc is the HLC of
/// that last-applied mutation.
class OriginState extends $pb.GeneratedMessage {
  factory OriginState({
    $core.List<$core.int>? origin,
    $fixnum.Int64? lastSeq,
    HLCTimestamp? lastHlc,
  }) {
    final result = create();
    if (origin != null) result.origin = origin;
    if (lastSeq != null) result.lastSeq = lastSeq;
    if (lastHlc != null) result.lastHlc = lastHlc;
    return result;
  }

  OriginState._();

  factory OriginState.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory OriginState.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'OriginState',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'origin', $pb.PbFieldType.OY)
    ..a<$fixnum.Int64>(2, _omitFieldNames ? '' : 'lastSeq', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..aOM<HLCTimestamp>(3, _omitFieldNames ? '' : 'lastHlc',
        subBuilder: HLCTimestamp.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  OriginState clone() => OriginState()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  OriginState copyWith(void Function(OriginState) updates) =>
      super.copyWith((message) => updates(message as OriginState))
          as OriginState;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static OriginState create() => OriginState._();
  @$core.override
  OriginState createEmptyInstance() => create();
  static $pb.PbList<OriginState> createRepeated() => $pb.PbList<OriginState>();
  @$core.pragma('dart2js:noInline')
  static OriginState getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<OriginState>(create);
  static OriginState? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get origin => $_getN(0);
  @$pb.TagNumber(1)
  set origin($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasOrigin() => $_has(0);
  @$pb.TagNumber(1)
  void clearOrigin() => $_clearField(1);

  @$pb.TagNumber(2)
  $fixnum.Int64 get lastSeq => $_getI64(1);
  @$pb.TagNumber(2)
  set lastSeq($fixnum.Int64 value) => $_setInt64(1, value);
  @$pb.TagNumber(2)
  $core.bool hasLastSeq() => $_has(1);
  @$pb.TagNumber(2)
  void clearLastSeq() => $_clearField(2);

  @$pb.TagNumber(3)
  HLCTimestamp get lastHlc => $_getN(2);
  @$pb.TagNumber(3)
  set lastHlc(HLCTimestamp value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasLastHlc() => $_has(2);
  @$pb.TagNumber(3)
  void clearLastHlc() => $_clearField(3);
  @$pb.TagNumber(3)
  HLCTimestamp ensureLastHlc() => $_ensure(2);
}

/// PeerStatusResponse carries the requested committed Origin states. An
/// empty result for a point request means the Origin is absent from the
/// verified cut. Order is unspecified for the complete vector.
///
/// self_origin names the responder's OWN 16-byte HLC NodeID so that
/// anti-entropy callers can pick out the row that represents this
/// peer's own writes without having to pre-configure peer NodeIDs.
class PeerStatusResponse extends $pb.GeneratedMessage {
  factory PeerStatusResponse({
    $core.List<$core.int>? selfOrigin,
    $core.Iterable<OriginState>? origins,
    $core.String? searchConfigFingerprint,
    SnapshotFormat? requiredSnapshotFormat,
    NativeResumeLimits? nativeResume,
    $core.String? namespaceFormat,
  }) {
    final result = create();
    if (selfOrigin != null) result.selfOrigin = selfOrigin;
    if (origins != null) result.origins.addAll(origins);
    if (searchConfigFingerprint != null)
      result.searchConfigFingerprint = searchConfigFingerprint;
    if (requiredSnapshotFormat != null)
      result.requiredSnapshotFormat = requiredSnapshotFormat;
    if (nativeResume != null) result.nativeResume = nativeResume;
    if (namespaceFormat != null) result.namespaceFormat = namespaceFormat;
    return result;
  }

  PeerStatusResponse._();

  factory PeerStatusResponse.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory PeerStatusResponse.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'PeerStatusResponse',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.List<$core.int>>(
        1, _omitFieldNames ? '' : 'selfOrigin', $pb.PbFieldType.OY)
    ..pc<OriginState>(2, _omitFieldNames ? '' : 'origins', $pb.PbFieldType.PM,
        subBuilder: OriginState.create)
    ..aOS(3, _omitFieldNames ? '' : 'searchConfigFingerprint')
    ..e<SnapshotFormat>(
        4, _omitFieldNames ? '' : 'requiredSnapshotFormat', $pb.PbFieldType.OE,
        defaultOrMaker: SnapshotFormat.SNAPSHOT_FORMAT_UNSPECIFIED,
        valueOf: SnapshotFormat.valueOf,
        enumValues: SnapshotFormat.values)
    ..aOM<NativeResumeLimits>(5, _omitFieldNames ? '' : 'nativeResume',
        subBuilder: NativeResumeLimits.create)
    ..aOS(20, _omitFieldNames ? '' : 'namespaceFormat')
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  PeerStatusResponse clone() => PeerStatusResponse()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  PeerStatusResponse copyWith(void Function(PeerStatusResponse) updates) =>
      super.copyWith((message) => updates(message as PeerStatusResponse))
          as PeerStatusResponse;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static PeerStatusResponse create() => PeerStatusResponse._();
  @$core.override
  PeerStatusResponse createEmptyInstance() => create();
  static $pb.PbList<PeerStatusResponse> createRepeated() =>
      $pb.PbList<PeerStatusResponse>();
  @$core.pragma('dart2js:noInline')
  static PeerStatusResponse getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<PeerStatusResponse>(create);
  static PeerStatusResponse? _defaultInstance;

  @$pb.TagNumber(1)
  $core.List<$core.int> get selfOrigin => $_getN(0);
  @$pb.TagNumber(1)
  set selfOrigin($core.List<$core.int> value) => $_setBytes(0, value);
  @$pb.TagNumber(1)
  $core.bool hasSelfOrigin() => $_has(0);
  @$pb.TagNumber(1)
  void clearSelfOrigin() => $_clearField(1);

  @$pb.TagNumber(2)
  $pb.PbList<OriginState> get origins => $_getList(1);

  /// Fingerprint of every search setting that can change capabilities or
  /// ordered results. Replicas compare this before declaring themselves ready;
  /// empty means the responder cannot prove search-config compatibility.
  @$pb.TagNumber(3)
  $core.String get searchConfigFingerprint => $_getSZ(2);
  @$pb.TagNumber(3)
  set searchConfigFingerprint($core.String value) => $_setString(2, value);
  @$pb.TagNumber(3)
  $core.bool hasSearchConfigFingerprint() => $_has(2);
  @$pb.TagNumber(3)
  void clearSearchConfigFingerprint() => $_clearField(3);

  /// The explicit Snapshot format required to preserve the responder's
  /// durable state. Graph-only responders advertise GRAPH_ONLY_V1, and
  /// Receipt responders advertise RECEIPT.
  @$pb.TagNumber(4)
  SnapshotFormat get requiredSnapshotFormat => $_getN(3);
  @$pb.TagNumber(4)
  set requiredSnapshotFormat(SnapshotFormat value) => $_setField(4, value);
  @$pb.TagNumber(4)
  $core.bool hasRequiredSnapshotFormat() => $_has(3);
  @$pb.TagNumber(4)
  void clearRequiredSnapshotFormat() => $_clearField(4);

  /// Present on authenticated peer status when the responder accepts counted
  /// Resume requests for the same durable state profile.
  @$pb.TagNumber(5)
  NativeResumeLimits get nativeResume => $_getN(4);
  @$pb.TagNumber(5)
  set nativeResume(NativeResumeLimits value) => $_setField(5, value);
  @$pb.TagNumber(5)
  $core.bool hasNativeResume() => $_has(4);
  @$pb.TagNumber(5)
  void clearNativeResume() => $_clearField(5);
  @$pb.TagNumber(5)
  NativeResumeLimits ensureNativeResume() => $_ensure(4);

  @$pb.TagNumber(20)
  $core.String get namespaceFormat => $_getSZ(5);
  @$pb.TagNumber(20)
  set namespaceFormat($core.String value) => $_setString(5, value);
  @$pb.TagNumber(20)
  $core.bool hasNamespaceFormat() => $_has(5);
  @$pb.TagNumber(20)
  void clearNamespaceFormat() => $_clearField(20);
}

class NativeResumeLimits extends $pb.GeneratedMessage {
  factory NativeResumeLimits({
    $core.int? maxFrameBytes,
    $fixnum.Int64? maxOrigins,
  }) {
    final result = create();
    if (maxFrameBytes != null) result.maxFrameBytes = maxFrameBytes;
    if (maxOrigins != null) result.maxOrigins = maxOrigins;
    return result;
  }

  NativeResumeLimits._();

  factory NativeResumeLimits.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory NativeResumeLimits.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'NativeResumeLimits',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$core.int>(
        1, _omitFieldNames ? '' : 'maxFrameBytes', $pb.PbFieldType.OU3)
    ..a<$fixnum.Int64>(
        2, _omitFieldNames ? '' : 'maxOrigins', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  NativeResumeLimits clone() => NativeResumeLimits()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  NativeResumeLimits copyWith(void Function(NativeResumeLimits) updates) =>
      super.copyWith((message) => updates(message as NativeResumeLimits))
          as NativeResumeLimits;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static NativeResumeLimits create() => NativeResumeLimits._();
  @$core.override
  NativeResumeLimits createEmptyInstance() => create();
  static $pb.PbList<NativeResumeLimits> createRepeated() =>
      $pb.PbList<NativeResumeLimits>();
  @$core.pragma('dart2js:noInline')
  static NativeResumeLimits getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<NativeResumeLimits>(create);
  static NativeResumeLimits? _defaultInstance;

  @$pb.TagNumber(1)
  $core.int get maxFrameBytes => $_getIZ(0);
  @$pb.TagNumber(1)
  set maxFrameBytes($core.int value) => $_setUnsignedInt32(0, value);
  @$pb.TagNumber(1)
  $core.bool hasMaxFrameBytes() => $_has(0);
  @$pb.TagNumber(1)
  void clearMaxFrameBytes() => $_clearField(1);

  @$pb.TagNumber(2)
  $fixnum.Int64 get maxOrigins => $_getI64(1);
  @$pb.TagNumber(2)
  set maxOrigins($fixnum.Int64 value) => $_setInt64(1, value);
  @$pb.TagNumber(2)
  $core.bool hasMaxOrigins() => $_has(1);
  @$pb.TagNumber(2)
  void clearMaxOrigins() => $_clearField(2);
}

enum SubscribeWithResumeRequest_Frame { header, chunk, seal, notSet }

/// Private binary native Subscribe requests send exactly one header, contiguous
/// Origin chunks, one seal, then close the request side. The responder checks
/// the complete upload before certifying retained history and registering live
/// delivery. This request carries neither a replica-local position nor a
/// Snapshot tail reservation.
class SubscribeWithResumeRequest extends $pb.GeneratedMessage {
  factory SubscribeWithResumeRequest({
    ResumeUploadHeader? header,
    ResumeUploadChunk? chunk,
    ResumeUploadSeal? seal,
  }) {
    final result = create();
    if (header != null) result.header = header;
    if (chunk != null) result.chunk = chunk;
    if (seal != null) result.seal = seal;
    return result;
  }

  SubscribeWithResumeRequest._();

  factory SubscribeWithResumeRequest.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SubscribeWithResumeRequest.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static const $core.Map<$core.int, SubscribeWithResumeRequest_Frame>
      _SubscribeWithResumeRequest_FrameByTag = {
    1: SubscribeWithResumeRequest_Frame.header,
    2: SubscribeWithResumeRequest_Frame.chunk,
    3: SubscribeWithResumeRequest_Frame.seal,
    0: SubscribeWithResumeRequest_Frame.notSet
  };
  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SubscribeWithResumeRequest',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..oo(0, [1, 2, 3])
    ..aOM<ResumeUploadHeader>(1, _omitFieldNames ? '' : 'header',
        subBuilder: ResumeUploadHeader.create)
    ..aOM<ResumeUploadChunk>(2, _omitFieldNames ? '' : 'chunk',
        subBuilder: ResumeUploadChunk.create)
    ..aOM<ResumeUploadSeal>(3, _omitFieldNames ? '' : 'seal',
        subBuilder: ResumeUploadSeal.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SubscribeWithResumeRequest clone() =>
      SubscribeWithResumeRequest()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SubscribeWithResumeRequest copyWith(
          void Function(SubscribeWithResumeRequest) updates) =>
      super.copyWith(
              (message) => updates(message as SubscribeWithResumeRequest))
          as SubscribeWithResumeRequest;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SubscribeWithResumeRequest create() => SubscribeWithResumeRequest._();
  @$core.override
  SubscribeWithResumeRequest createEmptyInstance() => create();
  static $pb.PbList<SubscribeWithResumeRequest> createRepeated() =>
      $pb.PbList<SubscribeWithResumeRequest>();
  @$core.pragma('dart2js:noInline')
  static SubscribeWithResumeRequest getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SubscribeWithResumeRequest>(create);
  static SubscribeWithResumeRequest? _defaultInstance;

  SubscribeWithResumeRequest_Frame whichFrame() =>
      _SubscribeWithResumeRequest_FrameByTag[$_whichOneof(0)]!;
  void clearFrame() => $_clearField($_whichOneof(0));

  @$pb.TagNumber(1)
  ResumeUploadHeader get header => $_getN(0);
  @$pb.TagNumber(1)
  set header(ResumeUploadHeader value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasHeader() => $_has(0);
  @$pb.TagNumber(1)
  void clearHeader() => $_clearField(1);
  @$pb.TagNumber(1)
  ResumeUploadHeader ensureHeader() => $_ensure(0);

  @$pb.TagNumber(2)
  ResumeUploadChunk get chunk => $_getN(1);
  @$pb.TagNumber(2)
  set chunk(ResumeUploadChunk value) => $_setField(2, value);
  @$pb.TagNumber(2)
  $core.bool hasChunk() => $_has(1);
  @$pb.TagNumber(2)
  void clearChunk() => $_clearField(2);
  @$pb.TagNumber(2)
  ResumeUploadChunk ensureChunk() => $_ensure(1);

  @$pb.TagNumber(3)
  ResumeUploadSeal get seal => $_getN(2);
  @$pb.TagNumber(3)
  set seal(ResumeUploadSeal value) => $_setField(3, value);
  @$pb.TagNumber(3)
  $core.bool hasSeal() => $_has(2);
  @$pb.TagNumber(3)
  void clearSeal() => $_clearField(3);
  @$pb.TagNumber(3)
  ResumeUploadSeal ensureSeal() => $_ensure(2);
}

class ResumeUploadHeader extends $pb.GeneratedMessage {
  factory ResumeUploadHeader({
    $core.String? namespaceFormat,
    $core.bool? acceptGraphMutations,
    $core.bool? acceptReceiptEnvelopes,
    $core.List<$core.int>? excludedGraphOrigin,
    $fixnum.Int64? originCount,
    $core.List<$core.int>? originSha256,
  }) {
    final result = create();
    if (namespaceFormat != null) result.namespaceFormat = namespaceFormat;
    if (acceptGraphMutations != null)
      result.acceptGraphMutations = acceptGraphMutations;
    if (acceptReceiptEnvelopes != null)
      result.acceptReceiptEnvelopes = acceptReceiptEnvelopes;
    if (excludedGraphOrigin != null)
      result.excludedGraphOrigin = excludedGraphOrigin;
    if (originCount != null) result.originCount = originCount;
    if (originSha256 != null) result.originSha256 = originSha256;
    return result;
  }

  ResumeUploadHeader._();

  factory ResumeUploadHeader.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ResumeUploadHeader.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ResumeUploadHeader',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOS(1, _omitFieldNames ? '' : 'namespaceFormat')
    ..aOB(2, _omitFieldNames ? '' : 'acceptGraphMutations')
    ..aOB(3, _omitFieldNames ? '' : 'acceptReceiptEnvelopes')
    ..a<$core.List<$core.int>>(
        4, _omitFieldNames ? '' : 'excludedGraphOrigin', $pb.PbFieldType.OY)
    ..a<$fixnum.Int64>(
        5, _omitFieldNames ? '' : 'originCount', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$core.List<$core.int>>(
        6, _omitFieldNames ? '' : 'originSha256', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ResumeUploadHeader clone() => ResumeUploadHeader()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ResumeUploadHeader copyWith(void Function(ResumeUploadHeader) updates) =>
      super.copyWith((message) => updates(message as ResumeUploadHeader))
          as ResumeUploadHeader;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ResumeUploadHeader create() => ResumeUploadHeader._();
  @$core.override
  ResumeUploadHeader createEmptyInstance() => create();
  static $pb.PbList<ResumeUploadHeader> createRepeated() =>
      $pb.PbList<ResumeUploadHeader>();
  @$core.pragma('dart2js:noInline')
  static ResumeUploadHeader getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ResumeUploadHeader>(create);
  static ResumeUploadHeader? _defaultInstance;

  @$pb.TagNumber(1)
  $core.String get namespaceFormat => $_getSZ(0);
  @$pb.TagNumber(1)
  set namespaceFormat($core.String value) => $_setString(0, value);
  @$pb.TagNumber(1)
  $core.bool hasNamespaceFormat() => $_has(0);
  @$pb.TagNumber(1)
  void clearNamespaceFormat() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.bool get acceptGraphMutations => $_getBF(1);
  @$pb.TagNumber(2)
  set acceptGraphMutations($core.bool value) => $_setBool(1, value);
  @$pb.TagNumber(2)
  $core.bool hasAcceptGraphMutations() => $_has(1);
  @$pb.TagNumber(2)
  void clearAcceptGraphMutations() => $_clearField(2);

  @$pb.TagNumber(3)
  $core.bool get acceptReceiptEnvelopes => $_getBF(2);
  @$pb.TagNumber(3)
  set acceptReceiptEnvelopes($core.bool value) => $_setBool(2, value);
  @$pb.TagNumber(3)
  $core.bool hasAcceptReceiptEnvelopes() => $_has(2);
  @$pb.TagNumber(3)
  void clearAcceptReceiptEnvelopes() => $_clearField(3);

  /// Optional GraphOnly self exclusion. When present, this is a nonzero
  /// 16-byte Origin that also appears in the counted section.
  @$pb.TagNumber(4)
  $core.List<$core.int> get excludedGraphOrigin => $_getN(3);
  @$pb.TagNumber(4)
  set excludedGraphOrigin($core.List<$core.int> value) => $_setBytes(3, value);
  @$pb.TagNumber(4)
  $core.bool hasExcludedGraphOrigin() => $_has(3);
  @$pb.TagNumber(4)
  void clearExcludedGraphOrigin() => $_clearField(4);

  @$pb.TagNumber(5)
  $fixnum.Int64 get originCount => $_getI64(4);
  @$pb.TagNumber(5)
  set originCount($fixnum.Int64 value) => $_setInt64(4, value);
  @$pb.TagNumber(5)
  $core.bool hasOriginCount() => $_has(4);
  @$pb.TagNumber(5)
  void clearOriginCount() => $_clearField(5);

  /// SHA-256 over the complete ordered raw row section, including the empty
  /// section's digest when origin_count is zero.
  @$pb.TagNumber(6)
  $core.List<$core.int> get originSha256 => $_getN(5);
  @$pb.TagNumber(6)
  set originSha256($core.List<$core.int> value) => $_setBytes(5, value);
  @$pb.TagNumber(6)
  $core.bool hasOriginSha256() => $_has(5);
  @$pb.TagNumber(6)
  void clearOriginSha256() => $_clearField(6);
}

class ResumeUploadChunk extends $pb.GeneratedMessage {
  factory ResumeUploadChunk({
    $fixnum.Int64? start,
    $core.List<$core.int>? rows,
  }) {
    final result = create();
    if (start != null) result.start = start;
    if (rows != null) result.rows = rows;
    return result;
  }

  ResumeUploadChunk._();

  factory ResumeUploadChunk.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ResumeUploadChunk.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ResumeUploadChunk',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..a<$fixnum.Int64>(1, _omitFieldNames ? '' : 'start', $pb.PbFieldType.OU6,
        defaultOrMaker: $fixnum.Int64.ZERO)
    ..a<$core.List<$core.int>>(
        2, _omitFieldNames ? '' : 'rows', $pb.PbFieldType.OY)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ResumeUploadChunk clone() => ResumeUploadChunk()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ResumeUploadChunk copyWith(void Function(ResumeUploadChunk) updates) =>
      super.copyWith((message) => updates(message as ResumeUploadChunk))
          as ResumeUploadChunk;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ResumeUploadChunk create() => ResumeUploadChunk._();
  @$core.override
  ResumeUploadChunk createEmptyInstance() => create();
  static $pb.PbList<ResumeUploadChunk> createRepeated() =>
      $pb.PbList<ResumeUploadChunk>();
  @$core.pragma('dart2js:noInline')
  static ResumeUploadChunk getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ResumeUploadChunk>(create);
  static ResumeUploadChunk? _defaultInstance;

  /// Zero-based row offset. Rows are 24 bytes each: 16-byte Origin followed
  /// by the last committed uint64 sequence in big-endian order.
  @$pb.TagNumber(1)
  $fixnum.Int64 get start => $_getI64(0);
  @$pb.TagNumber(1)
  set start($fixnum.Int64 value) => $_setInt64(0, value);
  @$pb.TagNumber(1)
  $core.bool hasStart() => $_has(0);
  @$pb.TagNumber(1)
  void clearStart() => $_clearField(1);

  @$pb.TagNumber(2)
  $core.List<$core.int> get rows => $_getN(1);
  @$pb.TagNumber(2)
  set rows($core.List<$core.int> value) => $_setBytes(1, value);
  @$pb.TagNumber(2)
  $core.bool hasRows() => $_has(1);
  @$pb.TagNumber(2)
  void clearRows() => $_clearField(2);
}

class ResumeUploadSeal extends $pb.GeneratedMessage {
  factory ResumeUploadSeal() => create();

  ResumeUploadSeal._();

  factory ResumeUploadSeal.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory ResumeUploadSeal.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'ResumeUploadSeal',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ResumeUploadSeal clone() => ResumeUploadSeal()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  ResumeUploadSeal copyWith(void Function(ResumeUploadSeal) updates) =>
      super.copyWith((message) => updates(message as ResumeUploadSeal))
          as ResumeUploadSeal;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static ResumeUploadSeal create() => ResumeUploadSeal._();
  @$core.override
  ResumeUploadSeal createEmptyInstance() => create();
  static $pb.PbList<ResumeUploadSeal> createRepeated() =>
      $pb.PbList<ResumeUploadSeal>();
  @$core.pragma('dart2js:noInline')
  static ResumeUploadSeal getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<ResumeUploadSeal>(create);
  static ResumeUploadSeal? _defaultInstance;
}

class SubscribeWithResumeResponse extends $pb.GeneratedMessage {
  factory SubscribeWithResumeResponse({
    Mutation? mutation,
  }) {
    final result = create();
    if (mutation != null) result.mutation = mutation;
    return result;
  }

  SubscribeWithResumeResponse._();

  factory SubscribeWithResumeResponse.fromBuffer($core.List<$core.int> data,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromBuffer(data, registry);
  factory SubscribeWithResumeResponse.fromJson($core.String json,
          [$pb.ExtensionRegistry registry = $pb.ExtensionRegistry.EMPTY]) =>
      create()..mergeFromJson(json, registry);

  static final $pb.BuilderInfo _i = $pb.BuilderInfo(
      _omitMessageNames ? '' : 'SubscribeWithResumeResponse',
      package: const $pb.PackageName(_omitMessageNames ? '' : 'graph.v1'),
      createEmptyInstance: create)
    ..aOM<Mutation>(1, _omitFieldNames ? '' : 'mutation',
        subBuilder: Mutation.create)
    ..hasRequiredFields = false;

  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SubscribeWithResumeResponse clone() =>
      SubscribeWithResumeResponse()..mergeFromMessage(this);
  @$core.Deprecated('See https://github.com/google/protobuf.dart/issues/998.')
  SubscribeWithResumeResponse copyWith(
          void Function(SubscribeWithResumeResponse) updates) =>
      super.copyWith(
              (message) => updates(message as SubscribeWithResumeResponse))
          as SubscribeWithResumeResponse;

  @$core.override
  $pb.BuilderInfo get info_ => _i;

  @$core.pragma('dart2js:noInline')
  static SubscribeWithResumeResponse create() =>
      SubscribeWithResumeResponse._();
  @$core.override
  SubscribeWithResumeResponse createEmptyInstance() => create();
  static $pb.PbList<SubscribeWithResumeResponse> createRepeated() =>
      $pb.PbList<SubscribeWithResumeResponse>();
  @$core.pragma('dart2js:noInline')
  static SubscribeWithResumeResponse getDefault() => _defaultInstance ??=
      $pb.GeneratedMessage.$_defaultFor<SubscribeWithResumeResponse>(create);
  static SubscribeWithResumeResponse? _defaultInstance;

  @$pb.TagNumber(1)
  Mutation get mutation => $_getN(0);
  @$pb.TagNumber(1)
  set mutation(Mutation value) => $_setField(1, value);
  @$pb.TagNumber(1)
  $core.bool hasMutation() => $_has(0);
  @$pb.TagNumber(1)
  void clearMutation() => $_clearField(1);
  @$pb.TagNumber(1)
  Mutation ensureMutation() => $_ensure(0);
}

/// LanternReplicationService carries the peer-to-peer (and CDC) replication
/// surface. It is intentionally a separate service from LanternService so
/// that operators can route, throttle, secure, or even disable replication
/// independently of the public read/write API.
///
/// NOTE — deviation from the original RFC: the Subscribe RPC was originally
/// specified to live on LanternService. The realised proto split introduces
/// a cyclic file import between graph.proto and replication.proto when both
/// the request/response messages and the RPC live on opposite sides of the
/// boundary. Hosting Subscribe on a dedicated service keeps the import
/// graph one-way (replication.proto → graph.proto) and is documented as
/// part of #178's implementation in docs/replication.md.
class LanternReplicationServiceApi {
  final $pb.RpcClient _client;

  LanternReplicationServiceApi(this._client);

  /// Subscribe streams replicated mutations to a peer (or CDC consumer)
  /// starting at the supplied per-origin cursor. A same-responder snapshot
  /// resume also supplies `from_local_seq`; the server replays retained entries
  /// from that local position first, then streams live mutations.
  ///
  /// If the requested replica-local replay window has been evicted, the call
  /// fails with FAILED_PRECONDITION ("gapped") and the caller must
  /// snapshot + resubscribe. Slow consumers whose channel backs up may
  /// also have the stream terminated with FAILED_PRECONDITION — the
  /// remedy is the same.
  ///
  /// No HTTP gateway annotation: replication is intentionally exposed
  /// only as Connect server-streaming (consumed by replication pumps on
  /// peer nodes, never directly from browsers).
  $async.Future<SubscribeResponse> subscribe(
          $pb.ClientContext? ctx, SubscribeRequest request) =>
      _client.invoke<SubscribeResponse>(ctx, 'LanternReplicationService',
          'Subscribe', request, SubscribeResponse());

  /// Snapshot streams a point-in-time, causally-consistent dump of every
  /// live vertex and edge to a bootstrapping peer. RECEIPT additionally
  /// carries the active receipt policy/rows, every bounded retired epoch policy
  /// and row, the active Store clock high-water, and full origin cutoffs from
  /// the same publication cut. The first frame is a SnapshotHeader; the last
  /// frame is a counted SnapshotFooter.
  ///
  /// Bootstrap stitch contract: after receiving the SnapshotFooter the
  /// peer MUST call `Subscribe(from_seq_per_origin = {origin: seq+1 for
  /// each (origin, seq) in cutoff_seq_per_origin}, from_local_seq =
  /// cutoff_local_seq+1)` against the same responder to pick up the live tail.
  /// Without that the snapshot and live stream cannot be glued
  /// together without gap or overlap.
  ///
  /// No HTTP gateway annotation (parity with Subscribe).
  $async.Future<SnapshotResponse> snapshot(
          $pb.ClientContext? ctx, SnapshotRequest request) =>
      _client.invoke<SnapshotResponse>(ctx, 'LanternReplicationService',
          'Snapshot', request, SnapshotResponse());

  /// PeerStatus returns the responder's per-origin (last_applied_seq,
  /// last_applied_hlc) map. Used by anti-entropy (#186) as the
  /// convergence safety net for the Subscribe pump: a periodic
  /// PeerStatus poll lets each node detect that the peer's view of
  /// some origin is ahead of its own and request the missing tail
  /// (via Subscribe(from_seq = local+1)) or — when that returns
  /// FailedPrecondition — fall back to Snapshot.
  ///
  /// The reply set always includes the responder's OWN origin (taken
  /// from its mutation log's last appended seq + hlc) plus every
  /// remote origin whose mutation has ever been applied via
  /// ApplyMutation since process start. Origins the responder has
  /// never seen are simply absent from the map.
  ///
  /// The RPC is intentionally unary and stateless — callers can
  /// multiplex it across many peers without holding any server-side
  /// resources. Returns Unavailable when the mutation log is unset
  /// (single-instance test path).
  $async.Future<PeerStatusResponse> peerStatus(
          $pb.ClientContext? ctx, PeerStatusRequest request) =>
      _client.invoke<PeerStatusResponse>(ctx, 'LanternReplicationService',
          'PeerStatus', request, PeerStatusResponse());
}

/// Native-only portable replication over the signed private HTTP/2 listener.
class LanternNativeResumeServiceApi {
  final $pb.RpcClient _client;

  LanternNativeResumeServiceApi(this._client);

  $async.Future<SubscribeWithResumeResponse> subscribeWithResume(
          $pb.ClientContext? ctx, SubscribeWithResumeRequest request) =>
      _client.invoke<SubscribeWithResumeResponse>(
          ctx,
          'LanternNativeResumeService',
          'SubscribeWithResume',
          request,
          SubscribeWithResumeResponse());
}

const $core.bool _omitFieldNames =
    $core.bool.fromEnvironment('protobuf.omit_field_names');
const $core.bool _omitMessageNames =
    $core.bool.fromEnvironment('protobuf.omit_message_names');
