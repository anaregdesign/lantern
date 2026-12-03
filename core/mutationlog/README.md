# MutationLog

`Log` owns the ordered committed mutation stream, retained replay, and
live subscription delivery. Commit code coordinates sequence allocation
and publication with the caller-supplied `WAL`; file WAL code owns
framing, retained cuts, and recovery. Subscribers track dropped delivery
through their own stream lifecycle.

[HLC](../hlc/) supplies timestamps and [PrivateFile](../privatefile/)
handles restricted files. Native WAL leasing uses platform
`golang.org/x/sys` APIs. Server data execution commits through this package;
replication and security workflows consume retained entries and subscriptions.
