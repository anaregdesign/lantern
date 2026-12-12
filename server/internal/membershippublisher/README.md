# `membershippublisher`

Runs the finite, file-backed operator that advances signed membership
material. The publisher loads its configuration and persisted streams, checks
admission and capacity, and publishes current output and status.

A publisher renews the short lease for the exact cohort configured in its
initial signed data manifest. The durable journal and resumed publisher
verify that identity on every candidate. Cohort transitions use the operator's
separate topology authorization and a higher signed cohort revision.

It uses peer authentication for signed membership and trusted time, and
Core's durable private-file and origin types for persisted state. The
membership publisher command owns flags and process lifetime.
[Peer authentication](../peerauth/README.md)
[Private file](../../../core/privatefile/README.md)
[Membership publisher command](../../cmd/membershippublisher/README.md)
