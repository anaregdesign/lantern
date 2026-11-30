// Package server registers generation of the environment variable reference.
// Run go generate . from the server module to regenerate docs/env.md.
package server

//go:generate go run ./internal/envdoc/cmd -out ../docs/env.md
