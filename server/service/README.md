# `service`

Owns the public Connect adapters and the `LanternServer` HTTP lifecycle.
The Connect handlers translate generated RPCs onto the data runtime. The
HTTP server owns listener serving, dispatch, drain and shutdown through a
captured lifecycle policy.

The data runtime holds the graph and receipt semantics. Connect supplies
transport and gRPC health types, and the internal lifecycle and stream
cancellation packages supply the shutdown policy and interruption boundary.
Provider and the Server command compose the service and listeners.
[Data runtime](../internal/dataruntime/README.md)
[Lifecycle policy](../internal/lifecyclepolicy/README.md)
[Stream cancellation](../internal/streamcancel/README.md)
[Provider](../provider/README.md) [Server command](../cmd/README.md)
