# Go SDK example

This command demonstrates the public Lantern Go SDK. `main.go` constructs the
client and exercises graph operations. `search.go` receives that client to
demonstrate capability detection, paging, and incremental search.

The command imports the [SDK client package](../) and the Go standard library.
The command connects to a running Lantern server through the SDK.
