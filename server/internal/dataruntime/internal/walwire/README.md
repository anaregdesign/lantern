# `walwire`

Owns the Version 10 relay record format. `record.go` encodes and checks the
version, kind, length, reserved bytes and size. `graph.go` pins the generated
graph schema and encodes the original nil-slot indexes alongside the Protobuf
body. `protobuf.go` checks raw field occurrences before unmarshal and counts
messages, oneof fields, repeated elements, and string and byte payloads.
`DecodeGraphWithPreflight` exposes those facts and the checked byte lengths
before the decoder allocates. The data runtime owns allocation admission and
the decoded operation's lifetime.

The data runtime selects and interprets the typed operation associated with
each kind. It owns accepted-effect evidence, validation against the relay
sequence and HLC, and storage of the record. The graph codec invokes that
owner's mutation validation after wire scan and unmarshal and before
restoring captured nil slots. Shared Protobuf checks handle schema shape and
unknown fields. [Data runtime](../../README.md)
[Protobuf schema](../../../protoschema/README.md)
