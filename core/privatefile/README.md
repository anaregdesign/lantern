# Private files

`file.go` exposes private-file creation, access checks, and directory
synchronization. The platform-specific files implement those operations;
Windows uses `golang.org/x/sys/windows` for native access checks.

[MutationLog](../mutationlog/) uses this package for WAL files. Server
backup, provisioning, and security packages use it for restricted material.
