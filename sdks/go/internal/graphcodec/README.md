# graphcodec

This internal SDK package owns the JSON representations of protobuf Vertex
and Edge values and the framing of protobuf-delimited and NDJSON backups.
`vertex.go` and `edge.go` encode and decode individual records, using a shared parser for JSON expiration.
`snapshot.go` uses those codecs for NDJSON and reads or writes
length-delimited protobuf records for the binary format.

The [client package](../../) uses the codec through its public JSON helpers
and through Backup and Restore. The codec imports the Go standard library,
the generated Lantern protobuf messages, and the protobuf runtime.
The client owns Connect streaming, restore batching, and mutation outcomes.
