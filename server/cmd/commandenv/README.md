# Server command environment

`environment.go` captures the process environment and owns replacement of
its Lantern settings. The Server command captures ordinary startup input,
the listener adoption path installs its accepted settings, and the
authentication fixture constructs a separate child environment. Both
replacement paths use the same rule for inherited Lantern keys.

This package uses Go's standard library.
[Server command](..) [Authentication fixture](../authfixture)
