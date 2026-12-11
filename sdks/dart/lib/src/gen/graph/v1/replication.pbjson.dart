// This is a generated file - do not edit.
//
// Generated from graph/v1/replication.proto.

// @dart = 3.3

// ignore_for_file: annotate_overrides, camel_case_types, comment_references
// ignore_for_file: constant_identifier_names
// ignore_for_file: curly_braces_in_flow_control_structures
// ignore_for_file: deprecated_member_use_from_same_package, library_prefixes
// ignore_for_file: non_constant_identifier_names, unused_import

import 'dart:convert' as $convert;
import 'dart:core' as $core;
import 'dart:typed_data' as $typed_data;

import '../../google/protobuf/duration.pbjson.dart' as $2;
import '../../google/protobuf/timestamp.pbjson.dart' as $1;
import 'graph.pbjson.dart' as $0;

@$core.Deprecated('Use subscribeProjectionDescriptor instead')
const SubscribeProjection$json = {
  '1': 'SubscribeProjection',
  '2': [
    {'1': 'SUBSCRIBE_PROJECTION_UNSPECIFIED', '2': 0},
    {'1': 'SUBSCRIBE_PROJECTION_FULL_MUTATION', '2': 1},
    {'1': 'SUBSCRIBE_PROJECTION_IDENTITY_ONLY', '2': 2},
  ],
};

/// Descriptor for `SubscribeProjection`. Decode as a `google.protobuf.EnumDescriptorProto`.
final $typed_data.Uint8List subscribeProjectionDescriptor = $convert.base64Decode(
    'ChNTdWJzY3JpYmVQcm9qZWN0aW9uEiQKIFNVQlNDUklCRV9QUk9KRUNUSU9OX1VOU1BFQ0lGSU'
    'VEEAASJgoiU1VCU0NSSUJFX1BST0pFQ1RJT05fRlVMTF9NVVRBVElPThABEiYKIlNVQlNDUklC'
    'RV9QUk9KRUNUSU9OX0lERU5USVRZX09OTFkQAg==');

@$core.Deprecated('Use identityOperationDescriptor instead')
const IdentityOperation$json = {
  '1': 'IdentityOperation',
  '2': [
    {'1': 'IDENTITY_OPERATION_UNSPECIFIED', '2': 0},
    {'1': 'IDENTITY_OPERATION_PUT_VERTEX', '2': 1},
    {'1': 'IDENTITY_OPERATION_DELETE_VERTEX', '2': 2},
    {'1': 'IDENTITY_OPERATION_ADD_EDGE', '2': 3},
    {'1': 'IDENTITY_OPERATION_PUT_EDGE', '2': 4},
    {'1': 'IDENTITY_OPERATION_DELETE_EDGE', '2': 5},
    {'1': 'IDENTITY_OPERATION_RECEIPT_ONLY', '2': 6},
    {'1': 'IDENTITY_OPERATION_DELETE_EDGE_CONTRIBUTION', '2': 7},
  ],
};

/// Descriptor for `IdentityOperation`. Decode as a `google.protobuf.EnumDescriptorProto`.
final $typed_data.Uint8List identityOperationDescriptor = $convert.base64Decode(
    'ChFJZGVudGl0eU9wZXJhdGlvbhIiCh5JREVOVElUWV9PUEVSQVRJT05fVU5TUEVDSUZJRUQQAB'
    'IhCh1JREVOVElUWV9PUEVSQVRJT05fUFVUX1ZFUlRFWBABEiQKIElERU5USVRZX09QRVJBVElP'
    'Tl9ERUxFVEVfVkVSVEVYEAISHwobSURFTlRJVFlfT1BFUkFUSU9OX0FERF9FREdFEAMSHwobSU'
    'RFTlRJVFlfT1BFUkFUSU9OX1BVVF9FREdFEAQSIgoeSURFTlRJVFlfT1BFUkFUSU9OX0RFTEVU'
    'RV9FREdFEAUSIwofSURFTlRJVFlfT1BFUkFUSU9OX1JFQ0VJUFRfT05MWRAGEi8KK0lERU5USV'
    'RZX09QRVJBVElPTl9ERUxFVEVfRURHRV9DT05UUklCVVRJT04QBw==');

@$core.Deprecated('Use snapshotFormatDescriptor instead')
const SnapshotFormat$json = {
  '1': 'SnapshotFormat',
  '2': [
    {'1': 'SNAPSHOT_FORMAT_UNSPECIFIED', '2': 0},
    {'1': 'SNAPSHOT_FORMAT_GRAPH_ONLY_V1', '2': 1},
    {'1': 'SNAPSHOT_FORMAT_RECEIPT', '2': 3},
  ],
};

/// Descriptor for `SnapshotFormat`. Decode as a `google.protobuf.EnumDescriptorProto`.
final $typed_data.Uint8List snapshotFormatDescriptor = $convert.base64Decode(
    'Cg5TbmFwc2hvdEZvcm1hdBIfChtTTkFQU0hPVF9GT1JNQVRfVU5TUEVDSUZJRUQQABIhCh1TTk'
    'FQU0hPVF9GT1JNQVRfR1JBUEhfT05MWV9WMRABEhsKF1NOQVBTSE9UX0ZPUk1BVF9SRUNFSVBU'
    'EAM=');

@$core.Deprecated('Use snapshotReceiptKindDescriptor instead')
const SnapshotReceiptKind$json = {
  '1': 'SnapshotReceiptKind',
  '2': [
    {'1': 'SNAPSHOT_RECEIPT_KIND_UNSPECIFIED', '2': 0},
    {'1': 'SNAPSHOT_RECEIPT_KIND_PUT_VERTEX', '2': 1},
    {'1': 'SNAPSHOT_RECEIPT_KIND_PUT_EDGE', '2': 2},
    {'1': 'SNAPSHOT_RECEIPT_KIND_ADD_EDGE', '2': 3},
    {'1': 'SNAPSHOT_RECEIPT_KIND_DELETE_VERTEX', '2': 4},
    {'1': 'SNAPSHOT_RECEIPT_KIND_DELETE_EDGE', '2': 5},
    {'1': 'SNAPSHOT_RECEIPT_KIND_DELETE_EDGE_CONTRIBUTION', '2': 6},
    {'1': 'SNAPSHOT_RECEIPT_KIND_CREATE_EDGE', '2': 7},
  ],
};

/// Descriptor for `SnapshotReceiptKind`. Decode as a `google.protobuf.EnumDescriptorProto`.
final $typed_data.Uint8List snapshotReceiptKindDescriptor = $convert.base64Decode(
    'ChNTbmFwc2hvdFJlY2VpcHRLaW5kEiUKIVNOQVBTSE9UX1JFQ0VJUFRfS0lORF9VTlNQRUNJRk'
    'lFRBAAEiQKIFNOQVBTSE9UX1JFQ0VJUFRfS0lORF9QVVRfVkVSVEVYEAESIgoeU05BUFNIT1Rf'
    'UkVDRUlQVF9LSU5EX1BVVF9FREdFEAISIgoeU05BUFNIT1RfUkVDRUlQVF9LSU5EX0FERF9FRE'
    'dFEAMSJwojU05BUFNIT1RfUkVDRUlQVF9LSU5EX0RFTEVURV9WRVJURVgQBBIlCiFTTkFQU0hP'
    'VF9SRUNFSVBUX0tJTkRfREVMRVRFX0VER0UQBRIyCi5TTkFQU0hPVF9SRUNFSVBUX0tJTkRfRE'
    'VMRVRFX0VER0VfQ09OVFJJQlVUSU9OEAYSJQohU05BUFNIT1RfUkVDRUlQVF9LSU5EX0NSRUFU'
    'RV9FREdFEAc=');

@$core.Deprecated('Use hLCTimestampDescriptor instead')
const HLCTimestamp$json = {
  '1': 'HLCTimestamp',
  '2': [
    {'1': 'wall_ns', '3': 1, '4': 1, '5': 3, '10': 'wallNs'},
    {'1': 'logical', '3': 2, '4': 1, '5': 13, '10': 'logical'},
    {'1': 'node_id', '3': 3, '4': 1, '5': 12, '10': 'nodeId'},
  ],
};

/// Descriptor for `HLCTimestamp`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List hLCTimestampDescriptor = $convert.base64Decode(
    'CgxITENUaW1lc3RhbXASFwoHd2FsbF9ucxgBIAEoA1IGd2FsbE5zEhgKB2xvZ2ljYWwYAiABKA'
    '1SB2xvZ2ljYWwSFwoHbm9kZV9pZBgDIAEoDFIGbm9kZUlk');

@$core.Deprecated('Use mutationOpDescriptor instead')
const MutationOp$json = {
  '1': 'MutationOp',
  '2': [
    {
      '1': 'no_endpoint_creation',
      '3': 23,
      '4': 1,
      '5': 8,
      '10': 'noEndpointCreation'
    },
    {
      '1': 'put_vertex',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.PutVertexRequest',
      '9': 0,
      '10': 'putVertex'
    },
    {
      '1': 'put_vertices',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.PutVerticesRequest',
      '9': 0,
      '10': 'putVertices'
    },
    {
      '1': 'delete_vertex',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.DeleteVertexRequest',
      '9': 0,
      '10': 'deleteVertex'
    },
    {
      '1': 'delete_vertices',
      '3': 4,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.DeleteVerticesRequest',
      '9': 0,
      '10': 'deleteVertices'
    },
    {
      '1': 'delete_vertices_by_prefix',
      '3': 5,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.DeleteVerticesByPrefixRequest',
      '9': 0,
      '10': 'deleteVerticesByPrefix'
    },
    {
      '1': 'add_edge',
      '3': 6,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.AddEdgeRequest',
      '9': 0,
      '10': 'addEdge'
    },
    {
      '1': 'add_edges',
      '3': 7,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.AddEdgesRequest',
      '9': 0,
      '10': 'addEdges'
    },
    {
      '1': 'put_edge',
      '3': 8,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.PutEdgeRequest',
      '9': 0,
      '10': 'putEdge'
    },
    {
      '1': 'put_edges',
      '3': 9,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.PutEdgesRequest',
      '9': 0,
      '10': 'putEdges'
    },
    {
      '1': 'delete_edge',
      '3': 10,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.DeleteEdgeRequest',
      '9': 0,
      '10': 'deleteEdge'
    },
    {
      '1': 'delete_edges',
      '3': 11,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.DeleteEdgesRequest',
      '9': 0,
      '10': 'deleteEdges'
    },
    {
      '1': 'delete_edges_by_prefix',
      '3': 12,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.DeleteEdgesByPrefixRequest',
      '9': 0,
      '10': 'deleteEdgesByPrefix'
    },
    {
      '1': 'replicated_put_vertices',
      '3': 13,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedPutVertices',
      '9': 0,
      '10': 'replicatedPutVertices'
    },
    {
      '1': 'replicated_put_edges',
      '3': 14,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedPutEdges',
      '9': 0,
      '10': 'replicatedPutEdges'
    },
    {
      '1': 'replicated_receipt_edge_delete',
      '3': 15,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptEdgeDelete',
      '9': 0,
      '10': 'replicatedReceiptEdgeDelete'
    },
    {
      '1': 'replicated_receipt_vertex_put',
      '3': 16,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptVertexPut',
      '9': 0,
      '10': 'replicatedReceiptVertexPut'
    },
    {
      '1': 'replicated_receipt_vertex_delete',
      '3': 17,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptVertexDelete',
      '9': 0,
      '10': 'replicatedReceiptVertexDelete'
    },
    {
      '1': 'replicated_receipt_edge_add',
      '3': 18,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptEdgeAdd',
      '9': 0,
      '10': 'replicatedReceiptEdgeAdd'
    },
    {
      '1': 'delete_edge_contribution',
      '3': 19,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.DeleteEdgeContributionRequest',
      '9': 0,
      '10': 'deleteEdgeContribution'
    },
    {
      '1': 'delete_edge_contributions',
      '3': 20,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.DeleteEdgeContributionsRequest',
      '9': 0,
      '10': 'deleteEdgeContributions'
    },
    {
      '1': 'replicated_receipt_edge_contribution_delete',
      '3': 21,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptEdgeContributionDelete',
      '9': 0,
      '10': 'replicatedReceiptEdgeContributionDelete'
    },
    {
      '1': 'edge_create_effect',
      '3': 22,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.EdgeCreateEffect',
      '9': 0,
      '10': 'edgeCreateEffect'
    },
    {
      '1': 'graph_mutation',
      '3': 24,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedGraphMutation',
      '9': 0,
      '10': 'graphMutation'
    },
  ],
  '8': [
    {'1': 'op'},
  ],
};

/// Descriptor for `MutationOp`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List mutationOpDescriptor = $convert.base64Decode(
    'CgpNdXRhdGlvbk9wEjAKFG5vX2VuZHBvaW50X2NyZWF0aW9uGBcgASgIUhJub0VuZHBvaW50Q3'
    'JlYXRpb24SOwoKcHV0X3ZlcnRleBgBIAEoCzIaLmdyYXBoLnYxLlB1dFZlcnRleFJlcXVlc3RI'
    'AFIJcHV0VmVydGV4EkEKDHB1dF92ZXJ0aWNlcxgCIAEoCzIcLmdyYXBoLnYxLlB1dFZlcnRpY2'
    'VzUmVxdWVzdEgAUgtwdXRWZXJ0aWNlcxJECg1kZWxldGVfdmVydGV4GAMgASgLMh0uZ3JhcGgu'
    'djEuRGVsZXRlVmVydGV4UmVxdWVzdEgAUgxkZWxldGVWZXJ0ZXgSSgoPZGVsZXRlX3ZlcnRpY2'
    'VzGAQgASgLMh8uZ3JhcGgudjEuRGVsZXRlVmVydGljZXNSZXF1ZXN0SABSDmRlbGV0ZVZlcnRp'
    'Y2VzEmQKGWRlbGV0ZV92ZXJ0aWNlc19ieV9wcmVmaXgYBSABKAsyJy5ncmFwaC52MS5EZWxldG'
    'VWZXJ0aWNlc0J5UHJlZml4UmVxdWVzdEgAUhZkZWxldGVWZXJ0aWNlc0J5UHJlZml4EjUKCGFk'
    'ZF9lZGdlGAYgASgLMhguZ3JhcGgudjEuQWRkRWRnZVJlcXVlc3RIAFIHYWRkRWRnZRI4CglhZG'
    'RfZWRnZXMYByABKAsyGS5ncmFwaC52MS5BZGRFZGdlc1JlcXVlc3RIAFIIYWRkRWRnZXMSNQoI'
    'cHV0X2VkZ2UYCCABKAsyGC5ncmFwaC52MS5QdXRFZGdlUmVxdWVzdEgAUgdwdXRFZGdlEjgKCX'
    'B1dF9lZGdlcxgJIAEoCzIZLmdyYXBoLnYxLlB1dEVkZ2VzUmVxdWVzdEgAUghwdXRFZGdlcxI+'
    'CgtkZWxldGVfZWRnZRgKIAEoCzIbLmdyYXBoLnYxLkRlbGV0ZUVkZ2VSZXF1ZXN0SABSCmRlbG'
    'V0ZUVkZ2USQQoMZGVsZXRlX2VkZ2VzGAsgASgLMhwuZ3JhcGgudjEuRGVsZXRlRWRnZXNSZXF1'
    'ZXN0SABSC2RlbGV0ZUVkZ2VzElsKFmRlbGV0ZV9lZGdlc19ieV9wcmVmaXgYDCABKAsyJC5ncm'
    'FwaC52MS5EZWxldGVFZGdlc0J5UHJlZml4UmVxdWVzdEgAUhNkZWxldGVFZGdlc0J5UHJlZml4'
    'ElkKF3JlcGxpY2F0ZWRfcHV0X3ZlcnRpY2VzGA0gASgLMh8uZ3JhcGgudjEuUmVwbGljYXRlZF'
    'B1dFZlcnRpY2VzSABSFXJlcGxpY2F0ZWRQdXRWZXJ0aWNlcxJQChRyZXBsaWNhdGVkX3B1dF9l'
    'ZGdlcxgOIAEoCzIcLmdyYXBoLnYxLlJlcGxpY2F0ZWRQdXRFZGdlc0gAUhJyZXBsaWNhdGVkUH'
    'V0RWRnZXMSbAoecmVwbGljYXRlZF9yZWNlaXB0X2VkZ2VfZGVsZXRlGA8gASgLMiUuZ3JhcGgu'
    'djEuUmVwbGljYXRlZFJlY2VpcHRFZGdlRGVsZXRlSABSG3JlcGxpY2F0ZWRSZWNlaXB0RWRnZU'
    'RlbGV0ZRJpCh1yZXBsaWNhdGVkX3JlY2VpcHRfdmVydGV4X3B1dBgQIAEoCzIkLmdyYXBoLnYx'
    'LlJlcGxpY2F0ZWRSZWNlaXB0VmVydGV4UHV0SABSGnJlcGxpY2F0ZWRSZWNlaXB0VmVydGV4UH'
    'V0EnIKIHJlcGxpY2F0ZWRfcmVjZWlwdF92ZXJ0ZXhfZGVsZXRlGBEgASgLMicuZ3JhcGgudjEu'
    'UmVwbGljYXRlZFJlY2VpcHRWZXJ0ZXhEZWxldGVIAFIdcmVwbGljYXRlZFJlY2VpcHRWZXJ0ZX'
    'hEZWxldGUSYwobcmVwbGljYXRlZF9yZWNlaXB0X2VkZ2VfYWRkGBIgASgLMiIuZ3JhcGgudjEu'
    'UmVwbGljYXRlZFJlY2VpcHRFZGdlQWRkSABSGHJlcGxpY2F0ZWRSZWNlaXB0RWRnZUFkZBJjCh'
    'hkZWxldGVfZWRnZV9jb250cmlidXRpb24YEyABKAsyJy5ncmFwaC52MS5EZWxldGVFZGdlQ29u'
    'dHJpYnV0aW9uUmVxdWVzdEgAUhZkZWxldGVFZGdlQ29udHJpYnV0aW9uEmYKGWRlbGV0ZV9lZG'
    'dlX2NvbnRyaWJ1dGlvbnMYFCABKAsyKC5ncmFwaC52MS5EZWxldGVFZGdlQ29udHJpYnV0aW9u'
    'c1JlcXVlc3RIAFIXZGVsZXRlRWRnZUNvbnRyaWJ1dGlvbnMSkQEKK3JlcGxpY2F0ZWRfcmVjZW'
    'lwdF9lZGdlX2NvbnRyaWJ1dGlvbl9kZWxldGUYFSABKAsyMS5ncmFwaC52MS5SZXBsaWNhdGVk'
    'UmVjZWlwdEVkZ2VDb250cmlidXRpb25EZWxldGVIAFIncmVwbGljYXRlZFJlY2VpcHRFZGdlQ2'
    '9udHJpYnV0aW9uRGVsZXRlEkoKEmVkZ2VfY3JlYXRlX2VmZmVjdBgWIAEoCzIaLmdyYXBoLnYx'
    'LkVkZ2VDcmVhdGVFZmZlY3RIAFIQZWRnZUNyZWF0ZUVmZmVjdBJKCg5ncmFwaF9tdXRhdGlvbh'
    'gYIAEoCzIhLmdyYXBoLnYxLlJlcGxpY2F0ZWRHcmFwaE11dGF0aW9uSABSDWdyYXBoTXV0YXRp'
    'b25CBAoCb3A=');

@$core.Deprecated('Use replicatedGraphMutationItemDescriptor instead')
const ReplicatedGraphMutationItem$json = {
  '1': 'ReplicatedGraphMutationItem',
  '2': [
    {
      '1': 'original',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.GraphMutationItem',
      '10': 'original'
    },
    {
      '1': 'receipt',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.MutationReceipt',
      '10': 'receipt'
    },
    {
      '1': 'lifecycle_reduced',
      '3': 3,
      '4': 1,
      '5': 8,
      '10': 'lifecycleReduced'
    },
    {'1': 'edge_accepted', '3': 4, '4': 1, '5': 8, '10': 'edgeAccepted'},
  ],
};

/// Descriptor for `ReplicatedGraphMutationItem`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedGraphMutationItemDescriptor = $convert.base64Decode(
    'ChtSZXBsaWNhdGVkR3JhcGhNdXRhdGlvbkl0ZW0SNwoIb3JpZ2luYWwYASABKAsyGy5ncmFwaC'
    '52MS5HcmFwaE11dGF0aW9uSXRlbVIIb3JpZ2luYWwSMwoHcmVjZWlwdBgCIAEoCzIZLmdyYXBo'
    'LnYxLk11dGF0aW9uUmVjZWlwdFIHcmVjZWlwdBIrChFsaWZlY3ljbGVfcmVkdWNlZBgDIAEoCF'
    'IQbGlmZWN5Y2xlUmVkdWNlZBIjCg1lZGdlX2FjY2VwdGVkGAQgASgIUgxlZGdlQWNjZXB0ZWQ=');

@$core.Deprecated('Use graphMutationProjectionDescriptor instead')
const GraphMutationProjection$json = {
  '1': 'GraphMutationProjection',
  '2': [
    {'1': 'item_index', '3': 1, '4': 1, '5': 13, '10': 'itemIndex'},
    {
      '1': 'put_vertex',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedPutVertex',
      '9': 0,
      '10': 'putVertex'
    },
    {'1': 'add_edge', '3': 3, '4': 1, '5': 8, '9': 0, '10': 'addEdge'},
  ],
  '8': [
    {'1': 'effect'},
  ],
};

/// Descriptor for `GraphMutationProjection`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List graphMutationProjectionDescriptor = $convert.base64Decode(
    'ChdHcmFwaE11dGF0aW9uUHJvamVjdGlvbhIdCgppdGVtX2luZGV4GAEgASgNUglpdGVtSW5kZX'
    'gSPgoKcHV0X3ZlcnRleBgCIAEoCzIdLmdyYXBoLnYxLlJlcGxpY2F0ZWRQdXRWZXJ0ZXhIAFIJ'
    'cHV0VmVydGV4EhsKCGFkZF9lZGdlGAMgASgISABSB2FkZEVkZ2VCCAoGZWZmZWN0');

@$core.Deprecated('Use replicatedGraphMutationDescriptor instead')
const ReplicatedGraphMutation$json = {
  '1': 'ReplicatedGraphMutation',
  '2': [
    {'1': 'version', '3': 1, '4': 1, '5': 13, '10': 'version'},
    {'1': 'deployment_epoch', '3': 2, '4': 1, '5': 12, '10': 'deploymentEpoch'},
    {
      '1': 'policy_fingerprint',
      '3': 3,
      '4': 1,
      '5': 12,
      '10': 'policyFingerprint'
    },
    {
      '1': 'items',
      '3': 4,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReplicatedGraphMutationItem',
      '10': 'items'
    },
    {
      '1': 'projection',
      '3': 5,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.GraphMutationProjection',
      '10': 'projection'
    },
  ],
};

/// Descriptor for `ReplicatedGraphMutation`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedGraphMutationDescriptor = $convert.base64Decode(
    'ChdSZXBsaWNhdGVkR3JhcGhNdXRhdGlvbhIYCgd2ZXJzaW9uGAEgASgNUgd2ZXJzaW9uEikKEG'
    'RlcGxveW1lbnRfZXBvY2gYAiABKAxSD2RlcGxveW1lbnRFcG9jaBItChJwb2xpY3lfZmluZ2Vy'
    'cHJpbnQYAyABKAxSEXBvbGljeUZpbmdlcnByaW50EjsKBWl0ZW1zGAQgAygLMiUuZ3JhcGgudj'
    'EuUmVwbGljYXRlZEdyYXBoTXV0YXRpb25JdGVtUgVpdGVtcxJBCgpwcm9qZWN0aW9uGAUgAygL'
    'MiEuZ3JhcGgudjEuR3JhcGhNdXRhdGlvblByb2plY3Rpb25SCnByb2plY3Rpb24=');

@$core.Deprecated('Use edgeCreateEffectItemDescriptor instead')
const EdgeCreateEffectItem$json = {
  '1': 'EdgeCreateEffectItem',
  '2': [
    {
      '1': 'original',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.Edge',
      '10': 'original'
    },
    {
      '1': 'outcome',
      '3': 2,
      '4': 1,
      '5': 14,
      '6': '.graph.v1.CreateEdgeOutcome',
      '10': 'outcome'
    },
    {
      '1': 'receipt',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.MutationReceipt',
      '10': 'receipt'
    },
  ],
};

/// Descriptor for `EdgeCreateEffectItem`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List edgeCreateEffectItemDescriptor = $convert.base64Decode(
    'ChRFZGdlQ3JlYXRlRWZmZWN0SXRlbRIqCghvcmlnaW5hbBgBIAEoCzIOLmdyYXBoLnYxLkVkZ2'
    'VSCG9yaWdpbmFsEjUKB291dGNvbWUYAiABKA4yGy5ncmFwaC52MS5DcmVhdGVFZGdlT3V0Y29t'
    'ZVIHb3V0Y29tZRIzCgdyZWNlaXB0GAMgASgLMhkuZ3JhcGgudjEuTXV0YXRpb25SZWNlaXB0Ug'
    'dyZWNlaXB0');

@$core.Deprecated('Use edgeCreateEffectDescriptor instead')
const EdgeCreateEffect$json = {
  '1': 'EdgeCreateEffect',
  '2': [
    {
      '1': 'items',
      '3': 1,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.EdgeCreateEffectItem',
      '10': 'items'
    },
    {'1': 'deployment_epoch', '3': 2, '4': 1, '5': 12, '10': 'deploymentEpoch'},
    {
      '1': 'policy_fingerprint',
      '3': 3,
      '4': 1,
      '5': 12,
      '10': 'policyFingerprint'
    },
  ],
};

/// Descriptor for `EdgeCreateEffect`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List edgeCreateEffectDescriptor = $convert.base64Decode(
    'ChBFZGdlQ3JlYXRlRWZmZWN0EjQKBWl0ZW1zGAEgAygLMh4uZ3JhcGgudjEuRWRnZUNyZWF0ZU'
    'VmZmVjdEl0ZW1SBWl0ZW1zEikKEGRlcGxveW1lbnRfZXBvY2gYAiABKAxSD2RlcGxveW1lbnRF'
    'cG9jaBItChJwb2xpY3lfZmluZ2VycHJpbnQYAyABKAxSEXBvbGljeUZpbmdlcnByaW50');

@$core.Deprecated('Use replicatedReceiptEdgeDeleteItemDescriptor instead')
const ReplicatedReceiptEdgeDeleteItem$json = {
  '1': 'ReplicatedReceiptEdgeDeleteItem',
  '2': [
    {
      '1': 'key',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.EdgeKey',
      '10': 'key'
    },
    {
      '1': 'receipt',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.MutationReceipt',
      '10': 'receipt'
    },
    {
      '1': 'causally_accepted',
      '3': 3,
      '4': 1,
      '5': 8,
      '10': 'causallyAccepted'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptEdgeDeleteItem`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptEdgeDeleteItemDescriptor =
    $convert.base64Decode(
        'Ch9SZXBsaWNhdGVkUmVjZWlwdEVkZ2VEZWxldGVJdGVtEiMKA2tleRgBIAEoCzIRLmdyYXBoLn'
        'YxLkVkZ2VLZXlSA2tleRIzCgdyZWNlaXB0GAIgASgLMhkuZ3JhcGgudjEuTXV0YXRpb25SZWNl'
        'aXB0UgdyZWNlaXB0EisKEWNhdXNhbGx5X2FjY2VwdGVkGAMgASgIUhBjYXVzYWxseUFjY2VwdG'
        'Vk');

@$core.Deprecated('Use replicatedReceiptEdgeDeleteDescriptor instead')
const ReplicatedReceiptEdgeDelete$json = {
  '1': 'ReplicatedReceiptEdgeDelete',
  '2': [
    {'1': 'deployment_epoch', '3': 1, '4': 1, '5': 12, '10': 'deploymentEpoch'},
    {
      '1': 'policy_fingerprint',
      '3': 2,
      '4': 1,
      '5': 12,
      '10': 'policyFingerprint'
    },
    {
      '1': 'tombstone_expiration',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'tombstoneExpiration'
    },
    {
      '1': 'items',
      '3': 4,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptEdgeDeleteItem',
      '10': 'items'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptEdgeDelete`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptEdgeDeleteDescriptor = $convert.base64Decode(
    'ChtSZXBsaWNhdGVkUmVjZWlwdEVkZ2VEZWxldGUSKQoQZGVwbG95bWVudF9lcG9jaBgBIAEoDF'
    'IPZGVwbG95bWVudEVwb2NoEi0KEnBvbGljeV9maW5nZXJwcmludBgCIAEoDFIRcG9saWN5Rmlu'
    'Z2VycHJpbnQSTQoUdG9tYnN0b25lX2V4cGlyYXRpb24YAyABKAsyGi5nb29nbGUucHJvdG9idW'
    'YuVGltZXN0YW1wUhN0b21ic3RvbmVFeHBpcmF0aW9uEj8KBWl0ZW1zGAQgAygLMikuZ3JhcGgu'
    'djEuUmVwbGljYXRlZFJlY2VpcHRFZGdlRGVsZXRlSXRlbVIFaXRlbXM=');

@$core.Deprecated(
    'Use replicatedReceiptEdgeContributionDeleteItemDescriptor instead')
const ReplicatedReceiptEdgeContributionDeleteItem$json = {
  '1': 'ReplicatedReceiptEdgeContributionDeleteItem',
  '2': [
    {
      '1': 'key',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.EdgeContributionKey',
      '10': 'key'
    },
    {
      '1': 'receipt',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.MutationReceipt',
      '10': 'receipt'
    },
    {
      '1': 'causally_accepted',
      '3': 3,
      '4': 1,
      '5': 8,
      '10': 'causallyAccepted'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptEdgeContributionDeleteItem`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List
    replicatedReceiptEdgeContributionDeleteItemDescriptor =
    $convert.base64Decode(
        'CitSZXBsaWNhdGVkUmVjZWlwdEVkZ2VDb250cmlidXRpb25EZWxldGVJdGVtEi8KA2tleRgBIA'
        'EoCzIdLmdyYXBoLnYxLkVkZ2VDb250cmlidXRpb25LZXlSA2tleRIzCgdyZWNlaXB0GAIgASgL'
        'MhkuZ3JhcGgudjEuTXV0YXRpb25SZWNlaXB0UgdyZWNlaXB0EisKEWNhdXNhbGx5X2FjY2VwdG'
        'VkGAMgASgIUhBjYXVzYWxseUFjY2VwdGVk');

@$core
    .Deprecated('Use replicatedReceiptEdgeContributionDeleteDescriptor instead')
const ReplicatedReceiptEdgeContributionDelete$json = {
  '1': 'ReplicatedReceiptEdgeContributionDelete',
  '2': [
    {'1': 'deployment_epoch', '3': 1, '4': 1, '5': 12, '10': 'deploymentEpoch'},
    {
      '1': 'policy_fingerprint',
      '3': 2,
      '4': 1,
      '5': 12,
      '10': 'policyFingerprint'
    },
    {
      '1': 'tombstone_expiration',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'tombstoneExpiration'
    },
    {
      '1': 'items',
      '3': 4,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptEdgeContributionDeleteItem',
      '10': 'items'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptEdgeContributionDelete`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptEdgeContributionDeleteDescriptor =
    $convert.base64Decode(
        'CidSZXBsaWNhdGVkUmVjZWlwdEVkZ2VDb250cmlidXRpb25EZWxldGUSKQoQZGVwbG95bWVudF'
        '9lcG9jaBgBIAEoDFIPZGVwbG95bWVudEVwb2NoEi0KEnBvbGljeV9maW5nZXJwcmludBgCIAEo'
        'DFIRcG9saWN5RmluZ2VycHJpbnQSTQoUdG9tYnN0b25lX2V4cGlyYXRpb24YAyABKAsyGi5nb2'
        '9nbGUucHJvdG9idWYuVGltZXN0YW1wUhN0b21ic3RvbmVFeHBpcmF0aW9uEksKBWl0ZW1zGAQg'
        'AygLMjUuZ3JhcGgudjEuUmVwbGljYXRlZFJlY2VpcHRFZGdlQ29udHJpYnV0aW9uRGVsZXRlSX'
        'RlbVIFaXRlbXM=');

@$core.Deprecated('Use replicatedReceiptVertexPutItemDescriptor instead')
const ReplicatedReceiptVertexPutItem$json = {
  '1': 'ReplicatedReceiptVertexPutItem',
  '2': [
    {
      '1': 'original',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.Vertex',
      '10': 'original'
    },
    {
      '1': 'receipt',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.MutationReceipt',
      '10': 'receipt'
    },
    {
      '1': 'accepted',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReplicatedPutVertex',
      '10': 'accepted'
    },
    {
      '1': 'lifecycle_reduced',
      '3': 4,
      '4': 1,
      '5': 8,
      '10': 'lifecycleReduced'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptVertexPutItem`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptVertexPutItemDescriptor = $convert.base64Decode(
    'Ch5SZXBsaWNhdGVkUmVjZWlwdFZlcnRleFB1dEl0ZW0SLAoIb3JpZ2luYWwYASABKAsyEC5ncm'
    'FwaC52MS5WZXJ0ZXhSCG9yaWdpbmFsEjMKB3JlY2VpcHQYAiABKAsyGS5ncmFwaC52MS5NdXRh'
    'dGlvblJlY2VpcHRSB3JlY2VpcHQSOQoIYWNjZXB0ZWQYAyABKAsyHS5ncmFwaC52MS5SZXBsaW'
    'NhdGVkUHV0VmVydGV4UghhY2NlcHRlZBIrChFsaWZlY3ljbGVfcmVkdWNlZBgEIAEoCFIQbGlm'
    'ZWN5Y2xlUmVkdWNlZA==');

@$core.Deprecated('Use replicatedReceiptVertexPutDescriptor instead')
const ReplicatedReceiptVertexPut$json = {
  '1': 'ReplicatedReceiptVertexPut',
  '2': [
    {'1': 'deployment_epoch', '3': 1, '4': 1, '5': 12, '10': 'deploymentEpoch'},
    {
      '1': 'policy_fingerprint',
      '3': 2,
      '4': 1,
      '5': 12,
      '10': 'policyFingerprint'
    },
    {'1': 'if_absent', '3': 3, '4': 1, '5': 8, '10': 'ifAbsent'},
    {
      '1': 'items',
      '3': 4,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptVertexPutItem',
      '10': 'items'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptVertexPut`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptVertexPutDescriptor = $convert.base64Decode(
    'ChpSZXBsaWNhdGVkUmVjZWlwdFZlcnRleFB1dBIpChBkZXBsb3ltZW50X2Vwb2NoGAEgASgMUg'
    '9kZXBsb3ltZW50RXBvY2gSLQoScG9saWN5X2ZpbmdlcnByaW50GAIgASgMUhFwb2xpY3lGaW5n'
    'ZXJwcmludBIbCglpZl9hYnNlbnQYAyABKAhSCGlmQWJzZW50Ej4KBWl0ZW1zGAQgAygLMiguZ3'
    'JhcGgudjEuUmVwbGljYXRlZFJlY2VpcHRWZXJ0ZXhQdXRJdGVtUgVpdGVtcw==');

@$core.Deprecated('Use replicatedReceiptVertexDeleteItemDescriptor instead')
const ReplicatedReceiptVertexDeleteItem$json = {
  '1': 'ReplicatedReceiptVertexDeleteItem',
  '2': [
    {'1': 'key', '3': 1, '4': 1, '5': 9, '10': 'key'},
    {
      '1': 'receipt',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.MutationReceipt',
      '10': 'receipt'
    },
    {
      '1': 'causally_accepted',
      '3': 3,
      '4': 1,
      '5': 8,
      '10': 'causallyAccepted'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptVertexDeleteItem`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptVertexDeleteItemDescriptor =
    $convert.base64Decode(
        'CiFSZXBsaWNhdGVkUmVjZWlwdFZlcnRleERlbGV0ZUl0ZW0SEAoDa2V5GAEgASgJUgNrZXkSMw'
        'oHcmVjZWlwdBgCIAEoCzIZLmdyYXBoLnYxLk11dGF0aW9uUmVjZWlwdFIHcmVjZWlwdBIrChFj'
        'YXVzYWxseV9hY2NlcHRlZBgDIAEoCFIQY2F1c2FsbHlBY2NlcHRlZA==');

@$core.Deprecated('Use replicatedReceiptVertexDeleteDescriptor instead')
const ReplicatedReceiptVertexDelete$json = {
  '1': 'ReplicatedReceiptVertexDelete',
  '2': [
    {'1': 'deployment_epoch', '3': 1, '4': 1, '5': 12, '10': 'deploymentEpoch'},
    {
      '1': 'policy_fingerprint',
      '3': 2,
      '4': 1,
      '5': 12,
      '10': 'policyFingerprint'
    },
    {
      '1': 'tombstone_expiration',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'tombstoneExpiration'
    },
    {
      '1': 'items',
      '3': 4,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptVertexDeleteItem',
      '10': 'items'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptVertexDelete`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptVertexDeleteDescriptor = $convert.base64Decode(
    'Ch1SZXBsaWNhdGVkUmVjZWlwdFZlcnRleERlbGV0ZRIpChBkZXBsb3ltZW50X2Vwb2NoGAEgAS'
    'gMUg9kZXBsb3ltZW50RXBvY2gSLQoScG9saWN5X2ZpbmdlcnByaW50GAIgASgMUhFwb2xpY3lG'
    'aW5nZXJwcmludBJNChR0b21ic3RvbmVfZXhwaXJhdGlvbhgDIAEoCzIaLmdvb2dsZS5wcm90b2'
    'J1Zi5UaW1lc3RhbXBSE3RvbWJzdG9uZUV4cGlyYXRpb24SQQoFaXRlbXMYBCADKAsyKy5ncmFw'
    'aC52MS5SZXBsaWNhdGVkUmVjZWlwdFZlcnRleERlbGV0ZUl0ZW1SBWl0ZW1z');

@$core.Deprecated('Use replicatedReceiptEdgeAddItemDescriptor instead')
const ReplicatedReceiptEdgeAddItem$json = {
  '1': 'ReplicatedReceiptEdgeAddItem',
  '2': [
    {
      '1': 'original',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.Edge',
      '10': 'original'
    },
    {'1': 'contrib_id', '3': 2, '4': 1, '5': 12, '10': 'contribId'},
    {
      '1': 'receipt',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.MutationReceipt',
      '10': 'receipt'
    },
    {
      '1': 'causally_accepted',
      '3': 4,
      '4': 1,
      '5': 8,
      '10': 'causallyAccepted'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptEdgeAddItem`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptEdgeAddItemDescriptor = $convert.base64Decode(
    'ChxSZXBsaWNhdGVkUmVjZWlwdEVkZ2VBZGRJdGVtEioKCG9yaWdpbmFsGAEgASgLMg4uZ3JhcG'
    'gudjEuRWRnZVIIb3JpZ2luYWwSHQoKY29udHJpYl9pZBgCIAEoDFIJY29udHJpYklkEjMKB3Jl'
    'Y2VpcHQYAyABKAsyGS5ncmFwaC52MS5NdXRhdGlvblJlY2VpcHRSB3JlY2VpcHQSKwoRY2F1c2'
    'FsbHlfYWNjZXB0ZWQYBCABKAhSEGNhdXNhbGx5QWNjZXB0ZWQ=');

@$core.Deprecated('Use replicatedReceiptEdgeAddDescriptor instead')
const ReplicatedReceiptEdgeAdd$json = {
  '1': 'ReplicatedReceiptEdgeAdd',
  '2': [
    {'1': 'deployment_epoch', '3': 1, '4': 1, '5': 12, '10': 'deploymentEpoch'},
    {
      '1': 'policy_fingerprint',
      '3': 2,
      '4': 1,
      '5': 12,
      '10': 'policyFingerprint'
    },
    {
      '1': 'items',
      '3': 3,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReplicatedReceiptEdgeAddItem',
      '10': 'items'
    },
  ],
};

/// Descriptor for `ReplicatedReceiptEdgeAdd`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedReceiptEdgeAddDescriptor = $convert.base64Decode(
    'ChhSZXBsaWNhdGVkUmVjZWlwdEVkZ2VBZGQSKQoQZGVwbG95bWVudF9lcG9jaBgBIAEoDFIPZG'
    'VwbG95bWVudEVwb2NoEi0KEnBvbGljeV9maW5nZXJwcmludBgCIAEoDFIRcG9saWN5RmluZ2Vy'
    'cHJpbnQSPAoFaXRlbXMYAyADKAsyJi5ncmFwaC52MS5SZXBsaWNhdGVkUmVjZWlwdEVkZ2VBZG'
    'RJdGVtUgVpdGVtcw==');

@$core.Deprecated('Use vertexCausalBarrierDescriptor instead')
const VertexCausalBarrier$json = {
  '1': 'VertexCausalBarrier',
  '2': [
    {'1': 'key', '3': 1, '4': 1, '5': 9, '10': 'key'},
  ],
};

/// Descriptor for `VertexCausalBarrier`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List vertexCausalBarrierDescriptor = $convert
    .base64Decode('ChNWZXJ0ZXhDYXVzYWxCYXJyaWVyEhAKA2tleRgBIAEoCVIDa2V5');

@$core.Deprecated('Use replicatedPutVertexDescriptor instead')
const ReplicatedPutVertex$json = {
  '1': 'ReplicatedPutVertex',
  '2': [
    {
      '1': 'live',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.Vertex',
      '9': 0,
      '10': 'live'
    },
    {
      '1': 'causal_barrier',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.VertexCausalBarrier',
      '9': 0,
      '10': 'causalBarrier'
    },
  ],
  '8': [
    {'1': 'outcome'},
  ],
};

/// Descriptor for `ReplicatedPutVertex`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedPutVertexDescriptor = $convert.base64Decode(
    'ChNSZXBsaWNhdGVkUHV0VmVydGV4EiYKBGxpdmUYASABKAsyEC5ncmFwaC52MS5WZXJ0ZXhIAF'
    'IEbGl2ZRJGCg5jYXVzYWxfYmFycmllchgCIAEoCzIdLmdyYXBoLnYxLlZlcnRleENhdXNhbEJh'
    'cnJpZXJIAFINY2F1c2FsQmFycmllckIJCgdvdXRjb21l');

@$core.Deprecated('Use replicatedPutVerticesDescriptor instead')
const ReplicatedPutVertices$json = {
  '1': 'ReplicatedPutVertices',
  '2': [
    {
      '1': 'entries',
      '3': 1,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReplicatedPutVertex',
      '10': 'entries'
    },
  ],
};

/// Descriptor for `ReplicatedPutVertices`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedPutVerticesDescriptor = $convert.base64Decode(
    'ChVSZXBsaWNhdGVkUHV0VmVydGljZXMSNwoHZW50cmllcxgBIAMoCzIdLmdyYXBoLnYxLlJlcG'
    'xpY2F0ZWRQdXRWZXJ0ZXhSB2VudHJpZXM=');

@$core.Deprecated('Use edgeCausalBarrierDescriptor instead')
const EdgeCausalBarrier$json = {
  '1': 'EdgeCausalBarrier',
  '2': [
    {'1': 'tail', '3': 1, '4': 1, '5': 9, '10': 'tail'},
    {'1': 'head', '3': 2, '4': 1, '5': 9, '10': 'head'},
  ],
};

/// Descriptor for `EdgeCausalBarrier`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List edgeCausalBarrierDescriptor = $convert.base64Decode(
    'ChFFZGdlQ2F1c2FsQmFycmllchISCgR0YWlsGAEgASgJUgR0YWlsEhIKBGhlYWQYAiABKAlSBG'
    'hlYWQ=');

@$core.Deprecated('Use replicatedPutEdgeDescriptor instead')
const ReplicatedPutEdge$json = {
  '1': 'ReplicatedPutEdge',
  '2': [
    {
      '1': 'live',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.Edge',
      '9': 0,
      '10': 'live'
    },
    {
      '1': 'causal_barrier',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.EdgeCausalBarrier',
      '9': 0,
      '10': 'causalBarrier'
    },
  ],
  '8': [
    {'1': 'outcome'},
  ],
};

/// Descriptor for `ReplicatedPutEdge`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedPutEdgeDescriptor = $convert.base64Decode(
    'ChFSZXBsaWNhdGVkUHV0RWRnZRIkCgRsaXZlGAEgASgLMg4uZ3JhcGgudjEuRWRnZUgAUgRsaX'
    'ZlEkQKDmNhdXNhbF9iYXJyaWVyGAIgASgLMhsuZ3JhcGgudjEuRWRnZUNhdXNhbEJhcnJpZXJI'
    'AFINY2F1c2FsQmFycmllckIJCgdvdXRjb21l');

@$core.Deprecated('Use replicatedPutEdgesDescriptor instead')
const ReplicatedPutEdges$json = {
  '1': 'ReplicatedPutEdges',
  '2': [
    {
      '1': 'entries',
      '3': 1,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReplicatedPutEdge',
      '10': 'entries'
    },
  ],
};

/// Descriptor for `ReplicatedPutEdges`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List replicatedPutEdgesDescriptor = $convert.base64Decode(
    'ChJSZXBsaWNhdGVkUHV0RWRnZXMSNQoHZW50cmllcxgBIAMoCzIbLmdyYXBoLnYxLlJlcGxpY2'
    'F0ZWRQdXRFZGdlUgdlbnRyaWVz');

@$core.Deprecated('Use mutationDescriptor instead')
const Mutation$json = {
  '1': 'Mutation',
  '2': [
    {'1': 'seq', '3': 1, '4': 1, '5': 4, '10': 'seq'},
    {
      '1': 'hlc',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
    {'1': 'origin', '3': 3, '4': 1, '5': 12, '10': 'origin'},
    {
      '1': 'op',
      '3': 4,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.MutationOp',
      '10': 'op'
    },
    {
      '1': 'tombstone_expiration',
      '3': 5,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'tombstoneExpiration'
    },
    {'1': 'namespace_format', '3': 6, '4': 1, '5': 9, '10': 'namespaceFormat'},
    {
      '1': 'd4_original_proof',
      '3': 7,
      '4': 1,
      '5': 12,
      '10': 'd4OriginalProof'
    },
  ],
};

/// Descriptor for `Mutation`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List mutationDescriptor = $convert.base64Decode(
    'CghNdXRhdGlvbhIQCgNzZXEYASABKARSA3NlcRIoCgNobGMYAiABKAsyFi5ncmFwaC52MS5ITE'
    'NUaW1lc3RhbXBSA2hsYxIWCgZvcmlnaW4YAyABKAxSBm9yaWdpbhIkCgJvcBgEIAEoCzIULmdy'
    'YXBoLnYxLk11dGF0aW9uT3BSAm9wEk0KFHRvbWJzdG9uZV9leHBpcmF0aW9uGAUgASgLMhouZ2'
    '9vZ2xlLnByb3RvYnVmLlRpbWVzdGFtcFITdG9tYnN0b25lRXhwaXJhdGlvbhIpChBuYW1lc3Bh'
    'Y2VfZm9ybWF0GAYgASgJUg9uYW1lc3BhY2VGb3JtYXQSKgoRZDRfb3JpZ2luYWxfcHJvb2YYBy'
    'ABKAxSD2Q0T3JpZ2luYWxQcm9vZg==');

@$core.Deprecated('Use subscribeRequestDescriptor instead')
const SubscribeRequest$json = {
  '1': 'SubscribeRequest',
  '2': [
    {
      '1': 'from_seq_per_origin',
      '3': 1,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.SubscribeRequest.FromSeqPerOriginEntry',
      '10': 'fromSeqPerOrigin'
    },
    {'1': 'from_local_seq', '3': 2, '4': 1, '5': 4, '10': 'fromLocalSeq'},
    {
      '1': 'projection',
      '3': 3,
      '4': 1,
      '5': 14,
      '6': '.graph.v1.SubscribeProjection',
      '10': 'projection'
    },
    {'1': 'bootstrap', '3': 4, '4': 1, '5': 8, '10': 'bootstrap'},
    {
      '1': 'accept_receipt_envelopes',
      '3': 5,
      '4': 1,
      '5': 8,
      '10': 'acceptReceiptEnvelopes'
    },
    {
      '1': 'accept_graph_mutations',
      '3': 7,
      '4': 1,
      '5': 8,
      '10': 'acceptGraphMutations'
    },
    {'1': 'namespace_format', '3': 6, '4': 1, '5': 9, '10': 'namespaceFormat'},
  ],
  '3': [SubscribeRequest_FromSeqPerOriginEntry$json],
};

@$core.Deprecated('Use subscribeRequestDescriptor instead')
const SubscribeRequest_FromSeqPerOriginEntry$json = {
  '1': 'FromSeqPerOriginEntry',
  '2': [
    {'1': 'key', '3': 1, '4': 1, '5': 9, '10': 'key'},
    {'1': 'value', '3': 2, '4': 1, '5': 4, '10': 'value'},
  ],
  '7': {'7': true},
};

/// Descriptor for `SubscribeRequest`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List subscribeRequestDescriptor = $convert.base64Decode(
    'ChBTdWJzY3JpYmVSZXF1ZXN0El8KE2Zyb21fc2VxX3Blcl9vcmlnaW4YASADKAsyMC5ncmFwaC'
    '52MS5TdWJzY3JpYmVSZXF1ZXN0LkZyb21TZXFQZXJPcmlnaW5FbnRyeVIQZnJvbVNlcVBlck9y'
    'aWdpbhIkCg5mcm9tX2xvY2FsX3NlcRgCIAEoBFIMZnJvbUxvY2FsU2VxEj0KCnByb2plY3Rpb2'
    '4YAyABKA4yHS5ncmFwaC52MS5TdWJzY3JpYmVQcm9qZWN0aW9uUgpwcm9qZWN0aW9uEhwKCWJv'
    'b3RzdHJhcBgEIAEoCFIJYm9vdHN0cmFwEjgKGGFjY2VwdF9yZWNlaXB0X2VudmVsb3BlcxgFIA'
    'EoCFIWYWNjZXB0UmVjZWlwdEVudmVsb3BlcxI0ChZhY2NlcHRfZ3JhcGhfbXV0YXRpb25zGAcg'
    'ASgIUhRhY2NlcHRHcmFwaE11dGF0aW9ucxIpChBuYW1lc3BhY2VfZm9ybWF0GAYgASgJUg9uYW'
    '1lc3BhY2VGb3JtYXQaQwoVRnJvbVNlcVBlck9yaWdpbkVudHJ5EhAKA2tleRgBIAEoCVIDa2V5'
    'EhQKBXZhbHVlGAIgASgEUgV2YWx1ZToCOAE=');

@$core.Deprecated('Use identityCheckpointDescriptor instead')
const IdentityCheckpoint$json = {
  '1': 'IdentityCheckpoint',
  '2': [
    {
      '1': 'last_seq_per_origin',
      '3': 1,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.IdentityCheckpoint.LastSeqPerOriginEntry',
      '10': 'lastSeqPerOrigin'
    },
  ],
  '3': [IdentityCheckpoint_LastSeqPerOriginEntry$json],
};

@$core.Deprecated('Use identityCheckpointDescriptor instead')
const IdentityCheckpoint_LastSeqPerOriginEntry$json = {
  '1': 'LastSeqPerOriginEntry',
  '2': [
    {'1': 'key', '3': 1, '4': 1, '5': 9, '10': 'key'},
    {'1': 'value', '3': 2, '4': 1, '5': 4, '10': 'value'},
  ],
  '7': {'7': true},
};

/// Descriptor for `IdentityCheckpoint`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List identityCheckpointDescriptor = $convert.base64Decode(
    'ChJJZGVudGl0eUNoZWNrcG9pbnQSYQoTbGFzdF9zZXFfcGVyX29yaWdpbhgBIAMoCzIyLmdyYX'
    'BoLnYxLklkZW50aXR5Q2hlY2twb2ludC5MYXN0U2VxUGVyT3JpZ2luRW50cnlSEGxhc3RTZXFQ'
    'ZXJPcmlnaW4aQwoVTGFzdFNlcVBlck9yaWdpbkVudHJ5EhAKA2tleRgBIAEoCVIDa2V5EhQKBX'
    'ZhbHVlGAIgASgEUgV2YWx1ZToCOAE=');

@$core.Deprecated('Use identityChunkDescriptor instead')
const IdentityChunk$json = {
  '1': 'IdentityChunk',
  '2': [
    {'1': 'origin', '3': 1, '4': 1, '5': 12, '10': 'origin'},
    {'1': 'seq', '3': 2, '4': 1, '5': 4, '10': 'seq'},
    {
      '1': 'hlc',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
    {
      '1': 'operation',
      '3': 4,
      '4': 1,
      '5': 14,
      '6': '.graph.v1.IdentityOperation',
      '10': 'operation'
    },
    {'1': 'chunk_index', '3': 5, '4': 1, '5': 13, '10': 'chunkIndex'},
    {'1': 'is_last', '3': 6, '4': 1, '5': 8, '10': 'isLast'},
    {'1': 'vertex_keys', '3': 7, '4': 3, '5': 9, '10': 'vertexKeys'},
    {
      '1': 'edge_keys',
      '3': 8,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.EdgeKey',
      '10': 'edgeKeys'
    },
    {'1': 'first_item_index', '3': 9, '4': 1, '5': 13, '10': 'firstItemIndex'},
  ],
};

/// Descriptor for `IdentityChunk`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List identityChunkDescriptor = $convert.base64Decode(
    'Cg1JZGVudGl0eUNodW5rEhYKBm9yaWdpbhgBIAEoDFIGb3JpZ2luEhAKA3NlcRgCIAEoBFIDc2'
    'VxEigKA2hsYxgDIAEoCzIWLmdyYXBoLnYxLkhMQ1RpbWVzdGFtcFIDaGxjEjkKCW9wZXJhdGlv'
    'bhgEIAEoDjIbLmdyYXBoLnYxLklkZW50aXR5T3BlcmF0aW9uUglvcGVyYXRpb24SHwoLY2h1bm'
    'tfaW5kZXgYBSABKA1SCmNodW5rSW5kZXgSFwoHaXNfbGFzdBgGIAEoCFIGaXNMYXN0Eh8KC3Zl'
    'cnRleF9rZXlzGAcgAygJUgp2ZXJ0ZXhLZXlzEi4KCWVkZ2Vfa2V5cxgIIAMoCzIRLmdyYXBoLn'
    'YxLkVkZ2VLZXlSCGVkZ2VLZXlzEigKEGZpcnN0X2l0ZW1faW5kZXgYCSABKA1SDmZpcnN0SXRl'
    'bUluZGV4');

@$core.Deprecated('Use subscribeResponseDescriptor instead')
const SubscribeResponse$json = {
  '1': 'SubscribeResponse',
  '2': [
    {
      '1': 'mutation',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.Mutation',
      '9': 0,
      '10': 'mutation'
    },
    {
      '1': 'checkpoint',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.IdentityCheckpoint',
      '9': 0,
      '10': 'checkpoint'
    },
    {
      '1': 'identity_chunk',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.IdentityChunk',
      '9': 0,
      '10': 'identityChunk'
    },
  ],
  '8': [
    {'1': 'event'},
  ],
};

/// Descriptor for `SubscribeResponse`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List subscribeResponseDescriptor = $convert.base64Decode(
    'ChFTdWJzY3JpYmVSZXNwb25zZRIwCghtdXRhdGlvbhgBIAEoCzISLmdyYXBoLnYxLk11dGF0aW'
    '9uSABSCG11dGF0aW9uEj4KCmNoZWNrcG9pbnQYAiABKAsyHC5ncmFwaC52MS5JZGVudGl0eUNo'
    'ZWNrcG9pbnRIAFIKY2hlY2twb2ludBJACg5pZGVudGl0eV9jaHVuaxgDIAEoCzIXLmdyYXBoLn'
    'YxLklkZW50aXR5Q2h1bmtIAFINaWRlbnRpdHlDaHVua0IHCgVldmVudA==');

@$core.Deprecated('Use snapshotRequestDescriptor instead')
const SnapshotRequest$json = {
  '1': 'SnapshotRequest',
  '2': [
    {
      '1': 'required_format',
      '3': 1,
      '4': 1,
      '5': 14,
      '6': '.graph.v1.SnapshotFormat',
      '10': 'requiredFormat'
    },
    {'1': 'namespace_format', '3': 2, '4': 1, '5': 9, '10': 'namespaceFormat'},
    {'1': 'max_frame_bytes', '3': 3, '4': 1, '5': 13, '10': 'maxFrameBytes'},
    {
      '1': 'receipt_origin_section',
      '3': 4,
      '4': 1,
      '5': 8,
      '10': 'receiptOriginSection'
    },
    {
      '1': 'graph_origin_section',
      '3': 5,
      '4': 1,
      '5': 8,
      '10': 'graphOriginSection'
    },
  ],
};

/// Descriptor for `SnapshotRequest`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotRequestDescriptor = $convert.base64Decode(
    'Cg9TbmFwc2hvdFJlcXVlc3QSQQoPcmVxdWlyZWRfZm9ybWF0GAEgASgOMhguZ3JhcGgudjEuU2'
    '5hcHNob3RGb3JtYXRSDnJlcXVpcmVkRm9ybWF0EikKEG5hbWVzcGFjZV9mb3JtYXQYAiABKAlS'
    'D25hbWVzcGFjZUZvcm1hdBImCg9tYXhfZnJhbWVfYnl0ZXMYAyABKA1SDW1heEZyYW1lQnl0ZX'
    'MSNAoWcmVjZWlwdF9vcmlnaW5fc2VjdGlvbhgEIAEoCFIUcmVjZWlwdE9yaWdpblNlY3Rpb24S'
    'MAoUZ3JhcGhfb3JpZ2luX3NlY3Rpb24YBSABKAhSEmdyYXBoT3JpZ2luU2VjdGlvbg==');

@$core.Deprecated('Use snapshotReceiptMetadataDescriptor instead')
const SnapshotReceiptMetadata$json = {
  '1': 'SnapshotReceiptMetadata',
  '2': [
    {
      '1': 'active_policy',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ReceiptPolicy',
      '10': 'activePolicy'
    },
    {
      '1': 'clock_high_water_unix_ms',
      '3': 2,
      '4': 1,
      '5': 4,
      '10': 'clockHighWaterUnixMs'
    },
    {
      '1': 'origin_cutoffs',
      '3': 3,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.OriginState',
      '10': 'originCutoffs'
    },
    {
      '1': 'retired_policies',
      '3': 4,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.ReceiptPolicy',
      '10': 'retiredPolicies'
    },
    {
      '1': 'origin_section',
      '3': 5,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotOriginSection',
      '10': 'originSection'
    },
  ],
};

/// Descriptor for `SnapshotReceiptMetadata`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotReceiptMetadataDescriptor = $convert.base64Decode(
    'ChdTbmFwc2hvdFJlY2VpcHRNZXRhZGF0YRI8Cg1hY3RpdmVfcG9saWN5GAEgASgLMhcuZ3JhcG'
    'gudjEuUmVjZWlwdFBvbGljeVIMYWN0aXZlUG9saWN5EjYKGGNsb2NrX2hpZ2hfd2F0ZXJfdW5p'
    'eF9tcxgCIAEoBFIUY2xvY2tIaWdoV2F0ZXJVbml4TXMSPAoOb3JpZ2luX2N1dG9mZnMYAyADKA'
    'syFS5ncmFwaC52MS5PcmlnaW5TdGF0ZVINb3JpZ2luQ3V0b2ZmcxJCChByZXRpcmVkX3BvbGlj'
    'aWVzGAQgAygLMhcuZ3JhcGgudjEuUmVjZWlwdFBvbGljeVIPcmV0aXJlZFBvbGljaWVzEkYKDm'
    '9yaWdpbl9zZWN0aW9uGAUgASgLMh8uZ3JhcGgudjEuU25hcHNob3RPcmlnaW5TZWN0aW9uUg1v'
    'cmlnaW5TZWN0aW9u');

@$core.Deprecated('Use snapshotOriginSectionDescriptor instead')
const SnapshotOriginSection$json = {
  '1': 'SnapshotOriginSection',
  '2': [
    {'1': 'count', '3': 1, '4': 1, '5': 4, '10': 'count'},
    {'1': 'sha256', '3': 2, '4': 1, '5': 12, '10': 'sha256'},
  ],
};

/// Descriptor for `SnapshotOriginSection`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotOriginSectionDescriptor = $convert.base64Decode(
    'ChVTbmFwc2hvdE9yaWdpblNlY3Rpb24SFAoFY291bnQYASABKARSBWNvdW50EhYKBnNoYTI1Nh'
    'gCIAEoDFIGc2hhMjU2');

@$core.Deprecated('Use snapshotOriginChunkDescriptor instead')
const SnapshotOriginChunk$json = {
  '1': 'SnapshotOriginChunk',
  '2': [
    {'1': 'start', '3': 1, '4': 1, '5': 4, '10': 'start'},
    {'1': 'rows', '3': 2, '4': 1, '5': 12, '10': 'rows'},
  ],
};

/// Descriptor for `SnapshotOriginChunk`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotOriginChunkDescriptor = $convert.base64Decode(
    'ChNTbmFwc2hvdE9yaWdpbkNodW5rEhQKBXN0YXJ0GAEgASgEUgVzdGFydBISCgRyb3dzGAIgAS'
    'gMUgRyb3dz');

@$core.Deprecated('Use snapshotRetiredD4SectionDescriptor instead')
const SnapshotRetiredD4Section$json = {
  '1': 'SnapshotRetiredD4Section',
  '2': [
    {'1': 'count', '3': 1, '4': 1, '5': 4, '10': 'count'},
    {'1': 'sha256', '3': 2, '4': 1, '5': 12, '10': 'sha256'},
  ],
};

/// Descriptor for `SnapshotRetiredD4Section`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotRetiredD4SectionDescriptor =
    $convert.base64Decode(
        'ChhTbmFwc2hvdFJldGlyZWRENFNlY3Rpb24SFAoFY291bnQYASABKARSBWNvdW50EhYKBnNoYT'
        'I1NhgCIAEoDFIGc2hhMjU2');

@$core.Deprecated('Use snapshotRetiredD4ChunkDescriptor instead')
const SnapshotRetiredD4Chunk$json = {
  '1': 'SnapshotRetiredD4Chunk',
  '2': [
    {'1': 'start', '3': 1, '4': 1, '5': 4, '10': 'start'},
    {'1': 'rows', '3': 2, '4': 1, '5': 12, '10': 'rows'},
  ],
};

/// Descriptor for `SnapshotRetiredD4Chunk`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotRetiredD4ChunkDescriptor =
    $convert.base64Decode(
        'ChZTbmFwc2hvdFJldGlyZWRENENodW5rEhQKBXN0YXJ0GAEgASgEUgVzdGFydBISCgRyb3dzGA'
        'IgASgMUgRyb3dz');

@$core.Deprecated('Use snapshotHeaderDescriptor instead')
const SnapshotHeader$json = {
  '1': 'SnapshotHeader',
  '2': [
    {'1': 'namespace_format', '3': 20, '4': 1, '5': 9, '10': 'namespaceFormat'},
    {
      '1': 'cutoff_seq_per_origin',
      '3': 1,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.SnapshotHeader.CutoffSeqPerOriginEntry',
      '10': 'cutoffSeqPerOrigin'
    },
    {
      '1': 'cutoff_hlc',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'cutoffHlc'
    },
    {'1': 'cutoff_local_seq', '3': 3, '4': 1, '5': 4, '10': 'cutoffLocalSeq'},
    {
      '1': 'format',
      '3': 4,
      '4': 1,
      '5': 14,
      '6': '.graph.v1.SnapshotFormat',
      '10': 'format'
    },
    {
      '1': 'receipt_metadata',
      '3': 5,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotReceiptMetadata',
      '10': 'receiptMetadata'
    },
    {
      '1': 'graph_origin_section',
      '3': 6,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotOriginSection',
      '10': 'graphOriginSection'
    },
    {
      '1': 'retired_d4_section',
      '3': 7,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotRetiredD4Section',
      '10': 'retiredD4Section'
    },
  ],
  '3': [SnapshotHeader_CutoffSeqPerOriginEntry$json],
};

@$core.Deprecated('Use snapshotHeaderDescriptor instead')
const SnapshotHeader_CutoffSeqPerOriginEntry$json = {
  '1': 'CutoffSeqPerOriginEntry',
  '2': [
    {'1': 'key', '3': 1, '4': 1, '5': 9, '10': 'key'},
    {'1': 'value', '3': 2, '4': 1, '5': 4, '10': 'value'},
  ],
  '7': {'7': true},
};

/// Descriptor for `SnapshotHeader`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotHeaderDescriptor = $convert.base64Decode(
    'Cg5TbmFwc2hvdEhlYWRlchIpChBuYW1lc3BhY2VfZm9ybWF0GBQgASgJUg9uYW1lc3BhY2VGb3'
    'JtYXQSYwoVY3V0b2ZmX3NlcV9wZXJfb3JpZ2luGAEgAygLMjAuZ3JhcGgudjEuU25hcHNob3RI'
    'ZWFkZXIuQ3V0b2ZmU2VxUGVyT3JpZ2luRW50cnlSEmN1dG9mZlNlcVBlck9yaWdpbhI1CgpjdX'
    'RvZmZfaGxjGAIgASgLMhYuZ3JhcGgudjEuSExDVGltZXN0YW1wUgljdXRvZmZIbGMSKAoQY3V0'
    'b2ZmX2xvY2FsX3NlcRgDIAEoBFIOY3V0b2ZmTG9jYWxTZXESMAoGZm9ybWF0GAQgASgOMhguZ3'
    'JhcGgudjEuU25hcHNob3RGb3JtYXRSBmZvcm1hdBJMChByZWNlaXB0X21ldGFkYXRhGAUgASgL'
    'MiEuZ3JhcGgudjEuU25hcHNob3RSZWNlaXB0TWV0YWRhdGFSD3JlY2VpcHRNZXRhZGF0YRJRCh'
    'RncmFwaF9vcmlnaW5fc2VjdGlvbhgGIAEoCzIfLmdyYXBoLnYxLlNuYXBzaG90T3JpZ2luU2Vj'
    'dGlvblISZ3JhcGhPcmlnaW5TZWN0aW9uElAKEnJldGlyZWRfZDRfc2VjdGlvbhgHIAEoCzIiLm'
    'dyYXBoLnYxLlNuYXBzaG90UmV0aXJlZEQ0U2VjdGlvblIQcmV0aXJlZEQ0U2VjdGlvbhpFChdD'
    'dXRvZmZTZXFQZXJPcmlnaW5FbnRyeRIQCgNrZXkYASABKAlSA2tleRIUCgV2YWx1ZRgCIAEoBF'
    'IFdmFsdWU6AjgB');

@$core.Deprecated('Use snapshotFooterDescriptor instead')
const SnapshotFooter$json = {
  '1': 'SnapshotFooter',
  '2': [
    {'1': 'vertex_count', '3': 1, '4': 1, '5': 4, '10': 'vertexCount'},
    {'1': 'edge_count', '3': 2, '4': 1, '5': 4, '10': 'edgeCount'},
    {
      '1': 'vertex_causal_barrier_count',
      '3': 3,
      '4': 1,
      '5': 4,
      '10': 'vertexCausalBarrierCount'
    },
    {
      '1': 'edge_causal_barrier_count',
      '3': 4,
      '4': 1,
      '5': 4,
      '10': 'edgeCausalBarrierCount'
    },
    {
      '1': 'vertex_tombstone_count',
      '3': 5,
      '4': 1,
      '5': 4,
      '10': 'vertexTombstoneCount'
    },
    {
      '1': 'edge_tombstone_count',
      '3': 6,
      '4': 1,
      '5': 4,
      '10': 'edgeTombstoneCount'
    },
    {
      '1': 'active_receipt_count',
      '3': 7,
      '4': 1,
      '5': 4,
      '10': 'activeReceiptCount'
    },
    {'1': 'origin_count', '3': 8, '4': 1, '5': 4, '10': 'originCount'},
    {
      '1': 'retired_epoch_count',
      '3': 9,
      '4': 1,
      '5': 4,
      '10': 'retiredEpochCount'
    },
    {
      '1': 'retired_receipt_count',
      '3': 10,
      '4': 1,
      '5': 4,
      '10': 'retiredReceiptCount'
    },
    {
      '1': 'edge_contribution_tombstone_count',
      '3': 11,
      '4': 1,
      '5': 4,
      '10': 'edgeContributionTombstoneCount'
    },
  ],
};

/// Descriptor for `SnapshotFooter`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotFooterDescriptor = $convert.base64Decode(
    'Cg5TbmFwc2hvdEZvb3RlchIhCgx2ZXJ0ZXhfY291bnQYASABKARSC3ZlcnRleENvdW50Eh0KCm'
    'VkZ2VfY291bnQYAiABKARSCWVkZ2VDb3VudBI9Cht2ZXJ0ZXhfY2F1c2FsX2JhcnJpZXJfY291'
    'bnQYAyABKARSGHZlcnRleENhdXNhbEJhcnJpZXJDb3VudBI5ChllZGdlX2NhdXNhbF9iYXJyaW'
    'VyX2NvdW50GAQgASgEUhZlZGdlQ2F1c2FsQmFycmllckNvdW50EjQKFnZlcnRleF90b21ic3Rv'
    'bmVfY291bnQYBSABKARSFHZlcnRleFRvbWJzdG9uZUNvdW50EjAKFGVkZ2VfdG9tYnN0b25lX2'
    'NvdW50GAYgASgEUhJlZGdlVG9tYnN0b25lQ291bnQSMAoUYWN0aXZlX3JlY2VpcHRfY291bnQY'
    'ByABKARSEmFjdGl2ZVJlY2VpcHRDb3VudBIhCgxvcmlnaW5fY291bnQYCCABKARSC29yaWdpbk'
    'NvdW50Ei4KE3JldGlyZWRfZXBvY2hfY291bnQYCSABKARSEXJldGlyZWRFcG9jaENvdW50EjIK'
    'FXJldGlyZWRfcmVjZWlwdF9jb3VudBgKIAEoBFITcmV0aXJlZFJlY2VpcHRDb3VudBJJCiFlZG'
    'dlX2NvbnRyaWJ1dGlvbl90b21ic3RvbmVfY291bnQYCyABKARSHmVkZ2VDb250cmlidXRpb25U'
    'b21ic3RvbmVDb3VudA==');

@$core.Deprecated('Use snapshotReceiptContributionDescriptor instead')
const SnapshotReceiptContribution$json = {
  '1': 'SnapshotReceiptContribution',
  '2': [
    {'1': 'contribution_id', '3': 1, '4': 1, '5': 12, '10': 'contributionId'},
  ],
};

/// Descriptor for `SnapshotReceiptContribution`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotReceiptContributionDescriptor =
    $convert.base64Decode(
        'ChtTbmFwc2hvdFJlY2VpcHRDb250cmlidXRpb24SJwoPY29udHJpYnV0aW9uX2lkGAEgASgMUg'
        '5jb250cmlidXRpb25JZA==');

@$core.Deprecated('Use snapshotReceiptResourceDescriptor instead')
const SnapshotReceiptResource$json = {
  '1': 'SnapshotReceiptResource',
  '2': [
    {'1': 'logical_key', '3': 1, '4': 1, '5': 9, '10': 'logicalKey'},
    {'1': 'logical_head', '3': 2, '4': 1, '5': 9, '10': 'logicalHead'},
  ],
};

/// Descriptor for `SnapshotReceiptResource`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotReceiptResourceDescriptor =
    $convert.base64Decode(
        'ChdTbmFwc2hvdFJlY2VpcHRSZXNvdXJjZRIfCgtsb2dpY2FsX2tleRgBIAEoCVIKbG9naWNhbE'
        'tleRIhCgxsb2dpY2FsX2hlYWQYAiABKAlSC2xvZ2ljYWxIZWFk');

@$core.Deprecated('Use snapshotReceiptDescriptor instead')
const SnapshotReceipt$json = {
  '1': 'SnapshotReceipt',
  '2': [
    {'1': 'operation_id', '3': 1, '4': 1, '5': 12, '10': 'operationId'},
    {'1': 'logical_call_id', '3': 2, '4': 1, '5': 12, '10': 'logicalCallId'},
    {'1': 'item_index', '3': 3, '4': 1, '5': 13, '10': 'itemIndex'},
    {'1': 'item_count', '3': 4, '4': 1, '5': 13, '10': 'itemCount'},
    {
      '1': 'kind',
      '3': 5,
      '4': 1,
      '5': 14,
      '6': '.graph.v1.SnapshotReceiptKind',
      '10': 'kind'
    },
    {'1': 'intent_sha256', '3': 6, '4': 1, '5': 12, '10': 'intentSha256'},
    {'1': 'deadline_unix_ms', '3': 7, '4': 1, '5': 4, '10': 'deadlineUnixMs'},
    {'1': 'original_result', '3': 8, '4': 1, '5': 12, '10': 'originalResult'},
    {
      '1': 'contribution',
      '3': 9,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotReceiptContribution',
      '10': 'contribution'
    },
    {
      '1': 'resource',
      '3': 10,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotReceiptResource',
      '10': 'resource'
    },
    {
      '1': 'lifecycle_reduced',
      '3': 11,
      '4': 1,
      '5': 8,
      '10': 'lifecycleReduced'
    },
  ],
};

/// Descriptor for `SnapshotReceipt`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotReceiptDescriptor = $convert.base64Decode(
    'Cg9TbmFwc2hvdFJlY2VpcHQSIQoMb3BlcmF0aW9uX2lkGAEgASgMUgtvcGVyYXRpb25JZBImCg'
    '9sb2dpY2FsX2NhbGxfaWQYAiABKAxSDWxvZ2ljYWxDYWxsSWQSHQoKaXRlbV9pbmRleBgDIAEo'
    'DVIJaXRlbUluZGV4Eh0KCml0ZW1fY291bnQYBCABKA1SCWl0ZW1Db3VudBIxCgRraW5kGAUgAS'
    'gOMh0uZ3JhcGgudjEuU25hcHNob3RSZWNlaXB0S2luZFIEa2luZBIjCg1pbnRlbnRfc2hhMjU2'
    'GAYgASgMUgxpbnRlbnRTaGEyNTYSKAoQZGVhZGxpbmVfdW5peF9tcxgHIAEoBFIOZGVhZGxpbm'
    'VVbml4TXMSJwoPb3JpZ2luYWxfcmVzdWx0GAggASgMUg5vcmlnaW5hbFJlc3VsdBJJCgxjb250'
    'cmlidXRpb24YCSABKAsyJS5ncmFwaC52MS5TbmFwc2hvdFJlY2VpcHRDb250cmlidXRpb25SDG'
    'NvbnRyaWJ1dGlvbhI9CghyZXNvdXJjZRgKIAEoCzIhLmdyYXBoLnYxLlNuYXBzaG90UmVjZWlw'
    'dFJlc291cmNlUghyZXNvdXJjZRIrChFsaWZlY3ljbGVfcmVkdWNlZBgLIAEoCFIQbGlmZWN5Y2'
    'xlUmVkdWNlZA==');

@$core.Deprecated('Use snapshotVertexDescriptor instead')
const SnapshotVertex$json = {
  '1': 'SnapshotVertex',
  '2': [
    {
      '1': 'vertex',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.Vertex',
      '10': 'vertex'
    },
    {
      '1': 'hlc',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
  ],
};

/// Descriptor for `SnapshotVertex`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotVertexDescriptor = $convert.base64Decode(
    'Cg5TbmFwc2hvdFZlcnRleBIoCgZ2ZXJ0ZXgYASABKAsyEC5ncmFwaC52MS5WZXJ0ZXhSBnZlcn'
    'RleBIoCgNobGMYAiABKAsyFi5ncmFwaC52MS5ITENUaW1lc3RhbXBSA2hsYw==');

@$core.Deprecated('Use snapshotVertexCausalBarrierDescriptor instead')
const SnapshotVertexCausalBarrier$json = {
  '1': 'SnapshotVertexCausalBarrier',
  '2': [
    {'1': 'key', '3': 1, '4': 1, '5': 9, '10': 'key'},
    {
      '1': 'hlc',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
  ],
};

/// Descriptor for `SnapshotVertexCausalBarrier`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotVertexCausalBarrierDescriptor =
    $convert.base64Decode(
        'ChtTbmFwc2hvdFZlcnRleENhdXNhbEJhcnJpZXISEAoDa2V5GAEgASgJUgNrZXkSKAoDaGxjGA'
        'IgASgLMhYuZ3JhcGgudjEuSExDVGltZXN0YW1wUgNobGM=');

@$core.Deprecated('Use snapshotEdgeContributionDescriptor instead')
const SnapshotEdgeContribution$json = {
  '1': 'SnapshotEdgeContribution',
  '2': [
    {'1': 'weight', '3': 1, '4': 1, '5': 2, '10': 'weight'},
    {
      '1': 'expiration',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'expiration'
    },
    {'1': 'contrib_id', '3': 3, '4': 1, '5': 12, '10': 'contribId'},
    {
      '1': 'hlc',
      '3': 4,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
  ],
};

/// Descriptor for `SnapshotEdgeContribution`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotEdgeContributionDescriptor = $convert.base64Decode(
    'ChhTbmFwc2hvdEVkZ2VDb250cmlidXRpb24SFgoGd2VpZ2h0GAEgASgCUgZ3ZWlnaHQSOgoKZX'
    'hwaXJhdGlvbhgCIAEoCzIaLmdvb2dsZS5wcm90b2J1Zi5UaW1lc3RhbXBSCmV4cGlyYXRpb24S'
    'HQoKY29udHJpYl9pZBgDIAEoDFIJY29udHJpYklkEigKA2hsYxgEIAEoCzIWLmdyYXBoLnYxLk'
    'hMQ1RpbWVzdGFtcFIDaGxj');

@$core.Deprecated('Use snapshotEdgeDerivedAggregateDescriptor instead')
const SnapshotEdgeDerivedAggregate$json = {
  '1': 'SnapshotEdgeDerivedAggregate',
  '2': [
    {'1': 'weight', '3': 1, '4': 1, '5': 2, '10': 'weight'},
    {
      '1': 'expiration',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'expiration'
    },
    {
      '1': 'adds',
      '3': 3,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.SnapshotEdgeContribution',
      '10': 'adds'
    },
  ],
};

/// Descriptor for `SnapshotEdgeDerivedAggregate`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotEdgeDerivedAggregateDescriptor = $convert.base64Decode(
    'ChxTbmFwc2hvdEVkZ2VEZXJpdmVkQWdncmVnYXRlEhYKBndlaWdodBgBIAEoAlIGd2VpZ2h0Ej'
    'oKCmV4cGlyYXRpb24YAiABKAsyGi5nb29nbGUucHJvdG9idWYuVGltZXN0YW1wUgpleHBpcmF0'
    'aW9uEjYKBGFkZHMYAyADKAsyIi5ncmFwaC52MS5TbmFwc2hvdEVkZ2VDb250cmlidXRpb25SBG'
    'FkZHM=');

@$core.Deprecated('Use snapshotEdgeDescriptor instead')
const SnapshotEdge$json = {
  '1': 'SnapshotEdge',
  '2': [
    {'1': 'tail', '3': 1, '4': 1, '5': 9, '10': 'tail'},
    {'1': 'head', '3': 2, '4': 1, '5': 9, '10': 'head'},
    {
      '1': 'hlc',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
    {
      '1': 'contributions',
      '3': 4,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.SnapshotEdgeContribution',
      '10': 'contributions'
    },
    {
      '1': 'derived_aggregate',
      '3': 5,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotEdgeDerivedAggregate',
      '10': 'derivedAggregate'
    },
    {
      '1': 'no_endpoint_creation',
      '3': 6,
      '4': 1,
      '5': 8,
      '10': 'noEndpointCreation'
    },
    {'1': 'source_part', '3': 7, '4': 1, '5': 13, '10': 'sourcePart'},
    {'1': 'last_source_part', '3': 8, '4': 1, '5': 8, '10': 'lastSourcePart'},
  ],
};

/// Descriptor for `SnapshotEdge`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotEdgeDescriptor = $convert.base64Decode(
    'CgxTbmFwc2hvdEVkZ2USEgoEdGFpbBgBIAEoCVIEdGFpbBISCgRoZWFkGAIgASgJUgRoZWFkEi'
    'gKA2hsYxgDIAEoCzIWLmdyYXBoLnYxLkhMQ1RpbWVzdGFtcFIDaGxjEkgKDWNvbnRyaWJ1dGlv'
    'bnMYBCADKAsyIi5ncmFwaC52MS5TbmFwc2hvdEVkZ2VDb250cmlidXRpb25SDWNvbnRyaWJ1dG'
    'lvbnMSUwoRZGVyaXZlZF9hZ2dyZWdhdGUYBSABKAsyJi5ncmFwaC52MS5TbmFwc2hvdEVkZ2VE'
    'ZXJpdmVkQWdncmVnYXRlUhBkZXJpdmVkQWdncmVnYXRlEjAKFG5vX2VuZHBvaW50X2NyZWF0aW'
    '9uGAYgASgIUhJub0VuZHBvaW50Q3JlYXRpb24SHwoLc291cmNlX3BhcnQYByABKA1SCnNvdXJj'
    'ZVBhcnQSKAoQbGFzdF9zb3VyY2VfcGFydBgIIAEoCFIObGFzdFNvdXJjZVBhcnQ=');

@$core.Deprecated('Use snapshotEdgeCausalBarrierDescriptor instead')
const SnapshotEdgeCausalBarrier$json = {
  '1': 'SnapshotEdgeCausalBarrier',
  '2': [
    {'1': 'tail', '3': 1, '4': 1, '5': 9, '10': 'tail'},
    {'1': 'head', '3': 2, '4': 1, '5': 9, '10': 'head'},
    {
      '1': 'hlc',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
  ],
};

/// Descriptor for `SnapshotEdgeCausalBarrier`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotEdgeCausalBarrierDescriptor = $convert.base64Decode(
    'ChlTbmFwc2hvdEVkZ2VDYXVzYWxCYXJyaWVyEhIKBHRhaWwYASABKAlSBHRhaWwSEgoEaGVhZB'
    'gCIAEoCVIEaGVhZBIoCgNobGMYAyABKAsyFi5ncmFwaC52MS5ITENUaW1lc3RhbXBSA2hsYw==');

@$core.Deprecated('Use snapshotVertexTombstoneDescriptor instead')
const SnapshotVertexTombstone$json = {
  '1': 'SnapshotVertexTombstone',
  '2': [
    {'1': 'key', '3': 1, '4': 1, '5': 9, '10': 'key'},
    {
      '1': 'hlc',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
    {
      '1': 'expiration',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'expiration'
    },
  ],
};

/// Descriptor for `SnapshotVertexTombstone`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotVertexTombstoneDescriptor = $convert.base64Decode(
    'ChdTbmFwc2hvdFZlcnRleFRvbWJzdG9uZRIQCgNrZXkYASABKAlSA2tleRIoCgNobGMYAiABKA'
    'syFi5ncmFwaC52MS5ITENUaW1lc3RhbXBSA2hsYxI6CgpleHBpcmF0aW9uGAMgASgLMhouZ29v'
    'Z2xlLnByb3RvYnVmLlRpbWVzdGFtcFIKZXhwaXJhdGlvbg==');

@$core.Deprecated('Use snapshotEdgeTombstoneDescriptor instead')
const SnapshotEdgeTombstone$json = {
  '1': 'SnapshotEdgeTombstone',
  '2': [
    {'1': 'tail', '3': 1, '4': 1, '5': 9, '10': 'tail'},
    {'1': 'head', '3': 2, '4': 1, '5': 9, '10': 'head'},
    {
      '1': 'hlc',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
    {
      '1': 'expiration',
      '3': 4,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'expiration'
    },
  ],
};

/// Descriptor for `SnapshotEdgeTombstone`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotEdgeTombstoneDescriptor = $convert.base64Decode(
    'ChVTbmFwc2hvdEVkZ2VUb21ic3RvbmUSEgoEdGFpbBgBIAEoCVIEdGFpbBISCgRoZWFkGAIgAS'
    'gJUgRoZWFkEigKA2hsYxgDIAEoCzIWLmdyYXBoLnYxLkhMQ1RpbWVzdGFtcFIDaGxjEjoKCmV4'
    'cGlyYXRpb24YBCABKAsyGi5nb29nbGUucHJvdG9idWYuVGltZXN0YW1wUgpleHBpcmF0aW9u');

@$core.Deprecated('Use snapshotEdgeContributionTombstoneDescriptor instead')
const SnapshotEdgeContributionTombstone$json = {
  '1': 'SnapshotEdgeContributionTombstone',
  '2': [
    {'1': 'tail', '3': 1, '4': 1, '5': 9, '10': 'tail'},
    {'1': 'head', '3': 2, '4': 1, '5': 9, '10': 'head'},
    {'1': 'contrib_id', '3': 3, '4': 1, '5': 12, '10': 'contribId'},
    {
      '1': 'hlc',
      '3': 4,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'hlc'
    },
    {
      '1': 'expiration',
      '3': 5,
      '4': 1,
      '5': 11,
      '6': '.google.protobuf.Timestamp',
      '10': 'expiration'
    },
  ],
};

/// Descriptor for `SnapshotEdgeContributionTombstone`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotEdgeContributionTombstoneDescriptor =
    $convert.base64Decode(
        'CiFTbmFwc2hvdEVkZ2VDb250cmlidXRpb25Ub21ic3RvbmUSEgoEdGFpbBgBIAEoCVIEdGFpbB'
        'ISCgRoZWFkGAIgASgJUgRoZWFkEh0KCmNvbnRyaWJfaWQYAyABKAxSCWNvbnRyaWJJZBIoCgNo'
        'bGMYBCABKAsyFi5ncmFwaC52MS5ITENUaW1lc3RhbXBSA2hsYxI6CgpleHBpcmF0aW9uGAUgAS'
        'gLMhouZ29vZ2xlLnByb3RvYnVmLlRpbWVzdGFtcFIKZXhwaXJhdGlvbg==');

@$core.Deprecated('Use snapshotResponseDescriptor instead')
const SnapshotResponse$json = {
  '1': 'SnapshotResponse',
  '2': [
    {
      '1': 'header',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotHeader',
      '9': 0,
      '10': 'header'
    },
    {
      '1': 'vertex',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotVertex',
      '9': 0,
      '10': 'vertex'
    },
    {
      '1': 'edge',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotEdge',
      '9': 0,
      '10': 'edge'
    },
    {
      '1': 'footer',
      '3': 4,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotFooter',
      '9': 0,
      '10': 'footer'
    },
    {
      '1': 'vertex_causal_barrier',
      '3': 5,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotVertexCausalBarrier',
      '9': 0,
      '10': 'vertexCausalBarrier'
    },
    {
      '1': 'edge_causal_barrier',
      '3': 6,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotEdgeCausalBarrier',
      '9': 0,
      '10': 'edgeCausalBarrier'
    },
    {
      '1': 'vertex_tombstone',
      '3': 7,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotVertexTombstone',
      '9': 0,
      '10': 'vertexTombstone'
    },
    {
      '1': 'edge_tombstone',
      '3': 8,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotEdgeTombstone',
      '9': 0,
      '10': 'edgeTombstone'
    },
    {
      '1': 'receipt',
      '3': 9,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotReceipt',
      '9': 0,
      '10': 'receipt'
    },
    {
      '1': 'edge_contribution_tombstone',
      '3': 10,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotEdgeContributionTombstone',
      '9': 0,
      '10': 'edgeContributionTombstone'
    },
    {
      '1': 'origin_chunk',
      '3': 11,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotOriginChunk',
      '9': 0,
      '10': 'originChunk'
    },
    {
      '1': 'retired_d4_chunk',
      '3': 12,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.SnapshotRetiredD4Chunk',
      '9': 0,
      '10': 'retiredD4Chunk'
    },
  ],
  '8': [
    {'1': 'entry'},
  ],
};

/// Descriptor for `SnapshotResponse`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List snapshotResponseDescriptor = $convert.base64Decode(
    'ChBTbmFwc2hvdFJlc3BvbnNlEjIKBmhlYWRlchgBIAEoCzIYLmdyYXBoLnYxLlNuYXBzaG90SG'
    'VhZGVySABSBmhlYWRlchIyCgZ2ZXJ0ZXgYAiABKAsyGC5ncmFwaC52MS5TbmFwc2hvdFZlcnRl'
    'eEgAUgZ2ZXJ0ZXgSLAoEZWRnZRgDIAEoCzIWLmdyYXBoLnYxLlNuYXBzaG90RWRnZUgAUgRlZG'
    'dlEjIKBmZvb3RlchgEIAEoCzIYLmdyYXBoLnYxLlNuYXBzaG90Rm9vdGVySABSBmZvb3RlchJb'
    'ChV2ZXJ0ZXhfY2F1c2FsX2JhcnJpZXIYBSABKAsyJS5ncmFwaC52MS5TbmFwc2hvdFZlcnRleE'
    'NhdXNhbEJhcnJpZXJIAFITdmVydGV4Q2F1c2FsQmFycmllchJVChNlZGdlX2NhdXNhbF9iYXJy'
    'aWVyGAYgASgLMiMuZ3JhcGgudjEuU25hcHNob3RFZGdlQ2F1c2FsQmFycmllckgAUhFlZGdlQ2'
    'F1c2FsQmFycmllchJOChB2ZXJ0ZXhfdG9tYnN0b25lGAcgASgLMiEuZ3JhcGgudjEuU25hcHNo'
    'b3RWZXJ0ZXhUb21ic3RvbmVIAFIPdmVydGV4VG9tYnN0b25lEkgKDmVkZ2VfdG9tYnN0b25lGA'
    'ggASgLMh8uZ3JhcGgudjEuU25hcHNob3RFZGdlVG9tYnN0b25lSABSDWVkZ2VUb21ic3RvbmUS'
    'NQoHcmVjZWlwdBgJIAEoCzIZLmdyYXBoLnYxLlNuYXBzaG90UmVjZWlwdEgAUgdyZWNlaXB0Em'
    '0KG2VkZ2VfY29udHJpYnV0aW9uX3RvbWJzdG9uZRgKIAEoCzIrLmdyYXBoLnYxLlNuYXBzaG90'
    'RWRnZUNvbnRyaWJ1dGlvblRvbWJzdG9uZUgAUhllZGdlQ29udHJpYnV0aW9uVG9tYnN0b25lEk'
    'IKDG9yaWdpbl9jaHVuaxgLIAEoCzIdLmdyYXBoLnYxLlNuYXBzaG90T3JpZ2luQ2h1bmtIAFIL'
    'b3JpZ2luQ2h1bmsSTAoQcmV0aXJlZF9kNF9jaHVuaxgMIAEoCzIgLmdyYXBoLnYxLlNuYXBzaG'
    '90UmV0aXJlZEQ0Q2h1bmtIAFIOcmV0aXJlZEQ0Q2h1bmtCBwoFZW50cnk=');

@$core.Deprecated('Use peerStatusRequestDescriptor instead')
const PeerStatusRequest$json = {
  '1': 'PeerStatusRequest',
  '2': [
    {'1': 'namespace_format', '3': 1, '4': 1, '5': 9, '10': 'namespaceFormat'},
    {
      '1': 'responder_origin_only',
      '3': 2,
      '4': 1,
      '5': 8,
      '9': 0,
      '10': 'responderOriginOnly'
    },
    {'1': 'origin', '3': 3, '4': 1, '5': 12, '9': 0, '10': 'origin'},
  ],
  '8': [
    {'1': 'origin_scope'},
  ],
};

/// Descriptor for `PeerStatusRequest`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List peerStatusRequestDescriptor = $convert.base64Decode(
    'ChFQZWVyU3RhdHVzUmVxdWVzdBIpChBuYW1lc3BhY2VfZm9ybWF0GAEgASgJUg9uYW1lc3BhY2'
    'VGb3JtYXQSNAoVcmVzcG9uZGVyX29yaWdpbl9vbmx5GAIgASgISABSE3Jlc3BvbmRlck9yaWdp'
    'bk9ubHkSGAoGb3JpZ2luGAMgASgMSABSBm9yaWdpbkIOCgxvcmlnaW5fc2NvcGU=');

@$core.Deprecated('Use originStateDescriptor instead')
const OriginState$json = {
  '1': 'OriginState',
  '2': [
    {'1': 'origin', '3': 1, '4': 1, '5': 12, '10': 'origin'},
    {'1': 'last_seq', '3': 2, '4': 1, '5': 4, '10': 'lastSeq'},
    {
      '1': 'last_hlc',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.HLCTimestamp',
      '10': 'lastHlc'
    },
  ],
};

/// Descriptor for `OriginState`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List originStateDescriptor = $convert.base64Decode(
    'CgtPcmlnaW5TdGF0ZRIWCgZvcmlnaW4YASABKAxSBm9yaWdpbhIZCghsYXN0X3NlcRgCIAEoBF'
    'IHbGFzdFNlcRIxCghsYXN0X2hsYxgDIAEoCzIWLmdyYXBoLnYxLkhMQ1RpbWVzdGFtcFIHbGFz'
    'dEhsYw==');

@$core.Deprecated('Use peerStatusResponseDescriptor instead')
const PeerStatusResponse$json = {
  '1': 'PeerStatusResponse',
  '2': [
    {'1': 'namespace_format', '3': 20, '4': 1, '5': 9, '10': 'namespaceFormat'},
    {'1': 'self_origin', '3': 1, '4': 1, '5': 12, '10': 'selfOrigin'},
    {
      '1': 'origins',
      '3': 2,
      '4': 3,
      '5': 11,
      '6': '.graph.v1.OriginState',
      '10': 'origins'
    },
    {
      '1': 'search_config_fingerprint',
      '3': 3,
      '4': 1,
      '5': 9,
      '10': 'searchConfigFingerprint'
    },
    {
      '1': 'required_snapshot_format',
      '3': 4,
      '4': 1,
      '5': 14,
      '6': '.graph.v1.SnapshotFormat',
      '10': 'requiredSnapshotFormat'
    },
    {
      '1': 'native_resume',
      '3': 5,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.NativeResumeLimits',
      '10': 'nativeResume'
    },
  ],
};

/// Descriptor for `PeerStatusResponse`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List peerStatusResponseDescriptor = $convert.base64Decode(
    'ChJQZWVyU3RhdHVzUmVzcG9uc2USKQoQbmFtZXNwYWNlX2Zvcm1hdBgUIAEoCVIPbmFtZXNwYW'
    'NlRm9ybWF0Eh8KC3NlbGZfb3JpZ2luGAEgASgMUgpzZWxmT3JpZ2luEi8KB29yaWdpbnMYAiAD'
    'KAsyFS5ncmFwaC52MS5PcmlnaW5TdGF0ZVIHb3JpZ2lucxI6ChlzZWFyY2hfY29uZmlnX2Zpbm'
    'dlcnByaW50GAMgASgJUhdzZWFyY2hDb25maWdGaW5nZXJwcmludBJSChhyZXF1aXJlZF9zbmFw'
    'c2hvdF9mb3JtYXQYBCABKA4yGC5ncmFwaC52MS5TbmFwc2hvdEZvcm1hdFIWcmVxdWlyZWRTbm'
    'Fwc2hvdEZvcm1hdBJBCg1uYXRpdmVfcmVzdW1lGAUgASgLMhwuZ3JhcGgudjEuTmF0aXZlUmVz'
    'dW1lTGltaXRzUgxuYXRpdmVSZXN1bWU=');

@$core.Deprecated('Use nativeResumeLimitsDescriptor instead')
const NativeResumeLimits$json = {
  '1': 'NativeResumeLimits',
  '2': [
    {'1': 'max_frame_bytes', '3': 1, '4': 1, '5': 13, '10': 'maxFrameBytes'},
    {'1': 'max_origins', '3': 2, '4': 1, '5': 4, '10': 'maxOrigins'},
  ],
};

/// Descriptor for `NativeResumeLimits`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List nativeResumeLimitsDescriptor = $convert.base64Decode(
    'ChJOYXRpdmVSZXN1bWVMaW1pdHMSJgoPbWF4X2ZyYW1lX2J5dGVzGAEgASgNUg1tYXhGcmFtZU'
    'J5dGVzEh8KC21heF9vcmlnaW5zGAIgASgEUgptYXhPcmlnaW5z');

@$core.Deprecated('Use subscribeWithResumeRequestDescriptor instead')
const SubscribeWithResumeRequest$json = {
  '1': 'SubscribeWithResumeRequest',
  '2': [
    {
      '1': 'header',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ResumeUploadHeader',
      '9': 0,
      '10': 'header'
    },
    {
      '1': 'chunk',
      '3': 2,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ResumeUploadChunk',
      '9': 0,
      '10': 'chunk'
    },
    {
      '1': 'seal',
      '3': 3,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.ResumeUploadSeal',
      '9': 0,
      '10': 'seal'
    },
  ],
  '8': [
    {'1': 'frame'},
  ],
};

/// Descriptor for `SubscribeWithResumeRequest`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List subscribeWithResumeRequestDescriptor = $convert.base64Decode(
    'ChpTdWJzY3JpYmVXaXRoUmVzdW1lUmVxdWVzdBI2CgZoZWFkZXIYASABKAsyHC5ncmFwaC52MS'
    '5SZXN1bWVVcGxvYWRIZWFkZXJIAFIGaGVhZGVyEjMKBWNodW5rGAIgASgLMhsuZ3JhcGgudjEu'
    'UmVzdW1lVXBsb2FkQ2h1bmtIAFIFY2h1bmsSMAoEc2VhbBgDIAEoCzIaLmdyYXBoLnYxLlJlc3'
    'VtZVVwbG9hZFNlYWxIAFIEc2VhbEIHCgVmcmFtZQ==');

@$core.Deprecated('Use resumeUploadHeaderDescriptor instead')
const ResumeUploadHeader$json = {
  '1': 'ResumeUploadHeader',
  '2': [
    {'1': 'namespace_format', '3': 1, '4': 1, '5': 9, '10': 'namespaceFormat'},
    {
      '1': 'accept_graph_mutations',
      '3': 2,
      '4': 1,
      '5': 8,
      '10': 'acceptGraphMutations'
    },
    {
      '1': 'accept_receipt_envelopes',
      '3': 3,
      '4': 1,
      '5': 8,
      '10': 'acceptReceiptEnvelopes'
    },
    {
      '1': 'excluded_graph_origin',
      '3': 4,
      '4': 1,
      '5': 12,
      '10': 'excludedGraphOrigin'
    },
    {'1': 'origin_count', '3': 5, '4': 1, '5': 4, '10': 'originCount'},
    {'1': 'origin_sha256', '3': 6, '4': 1, '5': 12, '10': 'originSha256'},
  ],
};

/// Descriptor for `ResumeUploadHeader`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List resumeUploadHeaderDescriptor = $convert.base64Decode(
    'ChJSZXN1bWVVcGxvYWRIZWFkZXISKQoQbmFtZXNwYWNlX2Zvcm1hdBgBIAEoCVIPbmFtZXNwYW'
    'NlRm9ybWF0EjQKFmFjY2VwdF9ncmFwaF9tdXRhdGlvbnMYAiABKAhSFGFjY2VwdEdyYXBoTXV0'
    'YXRpb25zEjgKGGFjY2VwdF9yZWNlaXB0X2VudmVsb3BlcxgDIAEoCFIWYWNjZXB0UmVjZWlwdE'
    'VudmVsb3BlcxIyChVleGNsdWRlZF9ncmFwaF9vcmlnaW4YBCABKAxSE2V4Y2x1ZGVkR3JhcGhP'
    'cmlnaW4SIQoMb3JpZ2luX2NvdW50GAUgASgEUgtvcmlnaW5Db3VudBIjCg1vcmlnaW5fc2hhMj'
    'U2GAYgASgMUgxvcmlnaW5TaGEyNTY=');

@$core.Deprecated('Use resumeUploadChunkDescriptor instead')
const ResumeUploadChunk$json = {
  '1': 'ResumeUploadChunk',
  '2': [
    {'1': 'start', '3': 1, '4': 1, '5': 4, '10': 'start'},
    {'1': 'rows', '3': 2, '4': 1, '5': 12, '10': 'rows'},
  ],
};

/// Descriptor for `ResumeUploadChunk`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List resumeUploadChunkDescriptor = $convert.base64Decode(
    'ChFSZXN1bWVVcGxvYWRDaHVuaxIUCgVzdGFydBgBIAEoBFIFc3RhcnQSEgoEcm93cxgCIAEoDF'
    'IEcm93cw==');

@$core.Deprecated('Use resumeUploadSealDescriptor instead')
const ResumeUploadSeal$json = {
  '1': 'ResumeUploadSeal',
};

/// Descriptor for `ResumeUploadSeal`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List resumeUploadSealDescriptor =
    $convert.base64Decode('ChBSZXN1bWVVcGxvYWRTZWFs');

@$core.Deprecated('Use subscribeWithResumeResponseDescriptor instead')
const SubscribeWithResumeResponse$json = {
  '1': 'SubscribeWithResumeResponse',
  '2': [
    {
      '1': 'mutation',
      '3': 1,
      '4': 1,
      '5': 11,
      '6': '.graph.v1.Mutation',
      '10': 'mutation'
    },
  ],
};

/// Descriptor for `SubscribeWithResumeResponse`. Decode as a `google.protobuf.DescriptorProto`.
final $typed_data.Uint8List subscribeWithResumeResponseDescriptor =
    $convert.base64Decode(
        'ChtTdWJzY3JpYmVXaXRoUmVzdW1lUmVzcG9uc2USLgoIbXV0YXRpb24YASABKAsyEi5ncmFwaC'
        '52MS5NdXRhdGlvblIIbXV0YXRpb24=');

const $core.Map<$core.String, $core.dynamic>
    LanternReplicationServiceBase$json = {
  '1': 'LanternReplicationService',
  '2': [
    {
      '1': 'Subscribe',
      '2': '.graph.v1.SubscribeRequest',
      '3': '.graph.v1.SubscribeResponse',
      '6': true
    },
    {
      '1': 'Snapshot',
      '2': '.graph.v1.SnapshotRequest',
      '3': '.graph.v1.SnapshotResponse',
      '6': true
    },
    {
      '1': 'PeerStatus',
      '2': '.graph.v1.PeerStatusRequest',
      '3': '.graph.v1.PeerStatusResponse'
    },
  ],
};

@$core.Deprecated('Use lanternReplicationServiceDescriptor instead')
const $core.Map<$core.String, $core.Map<$core.String, $core.dynamic>>
    LanternReplicationServiceBase$messageJson = {
  '.graph.v1.SubscribeRequest': SubscribeRequest$json,
  '.graph.v1.SubscribeRequest.FromSeqPerOriginEntry':
      SubscribeRequest_FromSeqPerOriginEntry$json,
  '.graph.v1.SubscribeResponse': SubscribeResponse$json,
  '.graph.v1.Mutation': Mutation$json,
  '.graph.v1.HLCTimestamp': HLCTimestamp$json,
  '.graph.v1.MutationOp': MutationOp$json,
  '.graph.v1.PutVertexRequest': $0.PutVertexRequest$json,
  '.graph.v1.Vertex': $0.Vertex$json,
  '.google.protobuf.Timestamp': $1.Timestamp$json,
  '.google.protobuf.Duration': $2.Duration$json,
  '.graph.v1.MutationReceiptContext': $0.MutationReceiptContext$json,
  '.graph.v1.ReceiptEndpoint': $0.ReceiptEndpoint$json,
  '.graph.v1.PutVerticesRequest': $0.PutVerticesRequest$json,
  '.graph.v1.DeleteVertexRequest': $0.DeleteVertexRequest$json,
  '.graph.v1.DeleteVerticesRequest': $0.DeleteVerticesRequest$json,
  '.graph.v1.DeleteVerticesByPrefixRequest':
      $0.DeleteVerticesByPrefixRequest$json,
  '.graph.v1.AddEdgeRequest': $0.AddEdgeRequest$json,
  '.graph.v1.Edge': $0.Edge$json,
  '.graph.v1.AddEdgesRequest': $0.AddEdgesRequest$json,
  '.graph.v1.PutEdgeRequest': $0.PutEdgeRequest$json,
  '.graph.v1.PutEdgesRequest': $0.PutEdgesRequest$json,
  '.graph.v1.DeleteEdgeRequest': $0.DeleteEdgeRequest$json,
  '.graph.v1.DeleteEdgesRequest': $0.DeleteEdgesRequest$json,
  '.graph.v1.EdgeKey': $0.EdgeKey$json,
  '.graph.v1.DeleteEdgesByPrefixRequest': $0.DeleteEdgesByPrefixRequest$json,
  '.graph.v1.ReplicatedPutVertices': ReplicatedPutVertices$json,
  '.graph.v1.ReplicatedPutVertex': ReplicatedPutVertex$json,
  '.graph.v1.VertexCausalBarrier': VertexCausalBarrier$json,
  '.graph.v1.ReplicatedPutEdges': ReplicatedPutEdges$json,
  '.graph.v1.ReplicatedPutEdge': ReplicatedPutEdge$json,
  '.graph.v1.EdgeCausalBarrier': EdgeCausalBarrier$json,
  '.graph.v1.ReplicatedReceiptEdgeDelete': ReplicatedReceiptEdgeDelete$json,
  '.graph.v1.ReplicatedReceiptEdgeDeleteItem':
      ReplicatedReceiptEdgeDeleteItem$json,
  '.graph.v1.MutationReceipt': $0.MutationReceipt$json,
  '.graph.v1.ReceiptResult': $0.ReceiptResult$json,
  '.graph.v1.ReplicatedReceiptVertexPut': ReplicatedReceiptVertexPut$json,
  '.graph.v1.ReplicatedReceiptVertexPutItem':
      ReplicatedReceiptVertexPutItem$json,
  '.graph.v1.ReplicatedReceiptVertexDelete': ReplicatedReceiptVertexDelete$json,
  '.graph.v1.ReplicatedReceiptVertexDeleteItem':
      ReplicatedReceiptVertexDeleteItem$json,
  '.graph.v1.ReplicatedReceiptEdgeAdd': ReplicatedReceiptEdgeAdd$json,
  '.graph.v1.ReplicatedReceiptEdgeAddItem': ReplicatedReceiptEdgeAddItem$json,
  '.graph.v1.DeleteEdgeContributionRequest':
      $0.DeleteEdgeContributionRequest$json,
  '.graph.v1.DeleteEdgeContributionsRequest':
      $0.DeleteEdgeContributionsRequest$json,
  '.graph.v1.EdgeContributionKey': $0.EdgeContributionKey$json,
  '.graph.v1.ReplicatedReceiptEdgeContributionDelete':
      ReplicatedReceiptEdgeContributionDelete$json,
  '.graph.v1.ReplicatedReceiptEdgeContributionDeleteItem':
      ReplicatedReceiptEdgeContributionDeleteItem$json,
  '.graph.v1.EdgeCreateEffect': EdgeCreateEffect$json,
  '.graph.v1.EdgeCreateEffectItem': EdgeCreateEffectItem$json,
  '.graph.v1.ReplicatedGraphMutation': ReplicatedGraphMutation$json,
  '.graph.v1.ReplicatedGraphMutationItem': ReplicatedGraphMutationItem$json,
  '.graph.v1.GraphMutationItem': $0.GraphMutationItem$json,
  '.graph.v1.GraphMutationEdgeAdd': $0.GraphMutationEdgeAdd$json,
  '.graph.v1.GraphMutationProjection': GraphMutationProjection$json,
  '.graph.v1.IdentityCheckpoint': IdentityCheckpoint$json,
  '.graph.v1.IdentityCheckpoint.LastSeqPerOriginEntry':
      IdentityCheckpoint_LastSeqPerOriginEntry$json,
  '.graph.v1.IdentityChunk': IdentityChunk$json,
  '.graph.v1.SnapshotRequest': SnapshotRequest$json,
  '.graph.v1.SnapshotResponse': SnapshotResponse$json,
  '.graph.v1.SnapshotHeader': SnapshotHeader$json,
  '.graph.v1.SnapshotHeader.CutoffSeqPerOriginEntry':
      SnapshotHeader_CutoffSeqPerOriginEntry$json,
  '.graph.v1.SnapshotReceiptMetadata': SnapshotReceiptMetadata$json,
  '.graph.v1.ReceiptPolicy': $0.ReceiptPolicy$json,
  '.graph.v1.OriginState': OriginState$json,
  '.graph.v1.SnapshotOriginSection': SnapshotOriginSection$json,
  '.graph.v1.SnapshotRetiredD4Section': SnapshotRetiredD4Section$json,
  '.graph.v1.SnapshotVertex': SnapshotVertex$json,
  '.graph.v1.SnapshotEdge': SnapshotEdge$json,
  '.graph.v1.SnapshotEdgeContribution': SnapshotEdgeContribution$json,
  '.graph.v1.SnapshotEdgeDerivedAggregate': SnapshotEdgeDerivedAggregate$json,
  '.graph.v1.SnapshotFooter': SnapshotFooter$json,
  '.graph.v1.SnapshotVertexCausalBarrier': SnapshotVertexCausalBarrier$json,
  '.graph.v1.SnapshotEdgeCausalBarrier': SnapshotEdgeCausalBarrier$json,
  '.graph.v1.SnapshotVertexTombstone': SnapshotVertexTombstone$json,
  '.graph.v1.SnapshotEdgeTombstone': SnapshotEdgeTombstone$json,
  '.graph.v1.SnapshotReceipt': SnapshotReceipt$json,
  '.graph.v1.SnapshotReceiptContribution': SnapshotReceiptContribution$json,
  '.graph.v1.SnapshotReceiptResource': SnapshotReceiptResource$json,
  '.graph.v1.SnapshotEdgeContributionTombstone':
      SnapshotEdgeContributionTombstone$json,
  '.graph.v1.SnapshotOriginChunk': SnapshotOriginChunk$json,
  '.graph.v1.SnapshotRetiredD4Chunk': SnapshotRetiredD4Chunk$json,
  '.graph.v1.PeerStatusRequest': PeerStatusRequest$json,
  '.graph.v1.PeerStatusResponse': PeerStatusResponse$json,
  '.graph.v1.NativeResumeLimits': NativeResumeLimits$json,
};

/// Descriptor for `LanternReplicationService`. Decode as a `google.protobuf.ServiceDescriptorProto`.
final $typed_data.Uint8List lanternReplicationServiceDescriptor = $convert.base64Decode(
    'ChlMYW50ZXJuUmVwbGljYXRpb25TZXJ2aWNlEkYKCVN1YnNjcmliZRIaLmdyYXBoLnYxLlN1Yn'
    'NjcmliZVJlcXVlc3QaGy5ncmFwaC52MS5TdWJzY3JpYmVSZXNwb25zZTABEkMKCFNuYXBzaG90'
    'EhkuZ3JhcGgudjEuU25hcHNob3RSZXF1ZXN0GhouZ3JhcGgudjEuU25hcHNob3RSZXNwb25zZT'
    'ABEkcKClBlZXJTdGF0dXMSGy5ncmFwaC52MS5QZWVyU3RhdHVzUmVxdWVzdBocLmdyYXBoLnYx'
    'LlBlZXJTdGF0dXNSZXNwb25zZQ==');

const $core.Map<$core.String, $core.dynamic>
    LanternNativeResumeServiceBase$json = {
  '1': 'LanternNativeResumeService',
  '2': [
    {
      '1': 'SubscribeWithResume',
      '2': '.graph.v1.SubscribeWithResumeRequest',
      '3': '.graph.v1.SubscribeWithResumeResponse',
      '5': true,
      '6': true
    },
  ],
};

@$core.Deprecated('Use lanternNativeResumeServiceDescriptor instead')
const $core.Map<$core.String, $core.Map<$core.String, $core.dynamic>>
    LanternNativeResumeServiceBase$messageJson = {
  '.graph.v1.SubscribeWithResumeRequest': SubscribeWithResumeRequest$json,
  '.graph.v1.ResumeUploadHeader': ResumeUploadHeader$json,
  '.graph.v1.ResumeUploadChunk': ResumeUploadChunk$json,
  '.graph.v1.ResumeUploadSeal': ResumeUploadSeal$json,
  '.graph.v1.SubscribeWithResumeResponse': SubscribeWithResumeResponse$json,
  '.graph.v1.Mutation': Mutation$json,
  '.graph.v1.HLCTimestamp': HLCTimestamp$json,
  '.graph.v1.MutationOp': MutationOp$json,
  '.graph.v1.PutVertexRequest': $0.PutVertexRequest$json,
  '.graph.v1.Vertex': $0.Vertex$json,
  '.google.protobuf.Timestamp': $1.Timestamp$json,
  '.google.protobuf.Duration': $2.Duration$json,
  '.graph.v1.MutationReceiptContext': $0.MutationReceiptContext$json,
  '.graph.v1.ReceiptEndpoint': $0.ReceiptEndpoint$json,
  '.graph.v1.PutVerticesRequest': $0.PutVerticesRequest$json,
  '.graph.v1.DeleteVertexRequest': $0.DeleteVertexRequest$json,
  '.graph.v1.DeleteVerticesRequest': $0.DeleteVerticesRequest$json,
  '.graph.v1.DeleteVerticesByPrefixRequest':
      $0.DeleteVerticesByPrefixRequest$json,
  '.graph.v1.AddEdgeRequest': $0.AddEdgeRequest$json,
  '.graph.v1.Edge': $0.Edge$json,
  '.graph.v1.AddEdgesRequest': $0.AddEdgesRequest$json,
  '.graph.v1.PutEdgeRequest': $0.PutEdgeRequest$json,
  '.graph.v1.PutEdgesRequest': $0.PutEdgesRequest$json,
  '.graph.v1.DeleteEdgeRequest': $0.DeleteEdgeRequest$json,
  '.graph.v1.DeleteEdgesRequest': $0.DeleteEdgesRequest$json,
  '.graph.v1.EdgeKey': $0.EdgeKey$json,
  '.graph.v1.DeleteEdgesByPrefixRequest': $0.DeleteEdgesByPrefixRequest$json,
  '.graph.v1.ReplicatedPutVertices': ReplicatedPutVertices$json,
  '.graph.v1.ReplicatedPutVertex': ReplicatedPutVertex$json,
  '.graph.v1.VertexCausalBarrier': VertexCausalBarrier$json,
  '.graph.v1.ReplicatedPutEdges': ReplicatedPutEdges$json,
  '.graph.v1.ReplicatedPutEdge': ReplicatedPutEdge$json,
  '.graph.v1.EdgeCausalBarrier': EdgeCausalBarrier$json,
  '.graph.v1.ReplicatedReceiptEdgeDelete': ReplicatedReceiptEdgeDelete$json,
  '.graph.v1.ReplicatedReceiptEdgeDeleteItem':
      ReplicatedReceiptEdgeDeleteItem$json,
  '.graph.v1.MutationReceipt': $0.MutationReceipt$json,
  '.graph.v1.ReceiptResult': $0.ReceiptResult$json,
  '.graph.v1.ReplicatedReceiptVertexPut': ReplicatedReceiptVertexPut$json,
  '.graph.v1.ReplicatedReceiptVertexPutItem':
      ReplicatedReceiptVertexPutItem$json,
  '.graph.v1.ReplicatedReceiptVertexDelete': ReplicatedReceiptVertexDelete$json,
  '.graph.v1.ReplicatedReceiptVertexDeleteItem':
      ReplicatedReceiptVertexDeleteItem$json,
  '.graph.v1.ReplicatedReceiptEdgeAdd': ReplicatedReceiptEdgeAdd$json,
  '.graph.v1.ReplicatedReceiptEdgeAddItem': ReplicatedReceiptEdgeAddItem$json,
  '.graph.v1.DeleteEdgeContributionRequest':
      $0.DeleteEdgeContributionRequest$json,
  '.graph.v1.DeleteEdgeContributionsRequest':
      $0.DeleteEdgeContributionsRequest$json,
  '.graph.v1.EdgeContributionKey': $0.EdgeContributionKey$json,
  '.graph.v1.ReplicatedReceiptEdgeContributionDelete':
      ReplicatedReceiptEdgeContributionDelete$json,
  '.graph.v1.ReplicatedReceiptEdgeContributionDeleteItem':
      ReplicatedReceiptEdgeContributionDeleteItem$json,
  '.graph.v1.EdgeCreateEffect': EdgeCreateEffect$json,
  '.graph.v1.EdgeCreateEffectItem': EdgeCreateEffectItem$json,
  '.graph.v1.ReplicatedGraphMutation': ReplicatedGraphMutation$json,
  '.graph.v1.ReplicatedGraphMutationItem': ReplicatedGraphMutationItem$json,
  '.graph.v1.GraphMutationItem': $0.GraphMutationItem$json,
  '.graph.v1.GraphMutationEdgeAdd': $0.GraphMutationEdgeAdd$json,
  '.graph.v1.GraphMutationProjection': GraphMutationProjection$json,
};

/// Descriptor for `LanternNativeResumeService`. Decode as a `google.protobuf.ServiceDescriptorProto`.
final $typed_data.Uint8List lanternNativeResumeServiceDescriptor =
    $convert.base64Decode(
        'ChpMYW50ZXJuTmF0aXZlUmVzdW1lU2VydmljZRJmChNTdWJzY3JpYmVXaXRoUmVzdW1lEiQuZ3'
        'JhcGgudjEuU3Vic2NyaWJlV2l0aFJlc3VtZVJlcXVlc3QaJS5ncmFwaC52MS5TdWJzY3JpYmVX'
        'aXRoUmVzdW1lUmVzcG9uc2UoATAB');
