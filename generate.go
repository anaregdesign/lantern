// Package lantern registers Buf generation for the protobuf sources in proto/.
// Run go generate ./... from the repository root to regenerate the pb/ module's stubs.
package lantern

//go:generate go run github.com/bufbuild/buf/cmd/buf@v1.70.0 generate
