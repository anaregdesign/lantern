# MutationLog

`Log` owns the ordered committed mutation stream, retained replay, and
live subscription delivery. Commit code coordinates sequence allocation
and publication with the caller-supplied `WAL`. Subscribers track dropped
delivery through their own stream lifecycle.

[HLC](../hlc/) supplies timestamps. [FileWAL](../filewal/) owns native framing,
lease, physical cuts, and recovery. Its recovery rebuilds the bounded Log
tail through `ResumeReplayed`, and its live tip observations sample the exact
installed WAL under the Log's publication lock through `ObserveWAL`.
Server data execution commits through this package.
