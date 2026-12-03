// Package commandenv captures process configuration at Server command entry points.
package commandenv

import "os"

// Capture returns a snapshot of the environment for one command invocation.
func Capture() []string { return os.Environ() }
