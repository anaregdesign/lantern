# `protoschema`

Owns Protobuf descriptor fingerprints and checks for unexpected message shape.
The fingerprint walks wire-relevant descriptors. Message checks visit nested
fields and detect unknown values and nil oneof payloads before serialization.
It also certifies linked request schemas, checks encoded structure before
decoding, and bounds ProtoJSON encoding size before allocation.

The package depends on Protobuf reflection and the Go standard library.
The data runtime uses these checks for request and WAL admission, receipt
Snapshot validation uses the message checks, and backup pins its wire schema.
[Data runtime](../dataruntime/README.md) [Backup](../../backup/README.md)
