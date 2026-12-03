# Server command

`main` dispatches serving, provisioning, initialization, renewal, and the
offline Graph storage commands. `composition.go` builds the serving graph of
dependencies and rolls back partially constructed resources in reverse order.
`App` owns the running process and its drain lifecycle.

- [commandenv](commandenv) supplies the process snapshot. Serving passes it to
  [provider](../provider), which loads typed settings and constructs the
  certified runtime. Security operator commands provide the same explicit input
  to their own validation paths.
- [listenerlaunch](../internal/listenerlaunch) defines the private adoption
  protocol. Adoption installs the supplied environment before entering the
  same serving composition used by ordinary startup.
- [service](../service) provides the public Connect adapter and HTTP lifecycle.
  Its network consumers receive the certified runtime assembled here.
