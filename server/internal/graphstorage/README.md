# `graphstorage`

Binds Core's native graph rows to Lantern's Protobuf Vertex values. Storage
identity codecs and Vertex value encoding are provided to the generic Core
row store. Timestamp conversion is delegated to Protobuf time validation.

The data runtime opens serving graph rows through this binding, and backup
uses the same encoding and rows for private archive work.
[Graph store](../../../core/graphstore/README.md) [Protobuf time](../prototime/README.md)
[Data runtime](../dataruntime/README.md) [Backup](../../backup/README.md)
