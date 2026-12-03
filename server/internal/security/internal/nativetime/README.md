# `nativetime`

Reads monotonic clock observations and binds each observation to one boot and
one sampler epoch. Linux verifies the current thread and process time
namespaces and zero offsets before sampling the kernel clock. Darwin checks
the boot session before reading its native monotonic counter. The
samplers retain their fail-stop state across calls.

`sample.go` owns the observation type and checked nanosecond conversion.
`sample_linux.go` and `sample_darwin.go` own their respective system calls.
`file.go` reads bounded, nonempty host files. These facilities use Go's
standard library and operating-system interfaces from `golang.org/x/sys/unix`.

Security selects the supported production profile, holds authority state,
and interprets observations in its clock and source qualification. Its
composition reads the configured source through the bounded file helper.
The adapter keeps the native refusal sentinel and raw system error identities.
[Security](../../README.md)
