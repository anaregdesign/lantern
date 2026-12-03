# `readinessdiag`

Records passive startup and readiness evidence for the native fixture. An
observation tracks bounded startup milestones and returns a detached snapshot
that can be written as JSON.

The package uses the Go standard library. Provider startup reports facts and
the fixture presents them to its test driver.
[Provider](../../provider/README.md) [Native fixture](../../cmd/authfixture/README.md)
