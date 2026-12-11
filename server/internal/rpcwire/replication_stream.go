package rpcwire

// The private mutation responder sends this header only after accepting the
// requested resume cut and registering the stream. An idle stream can prove
// admission without a synthetic mutation.
const (
	ReplicationStreamAdmissionHeader = "Lantern-Replication-Stream-Admission"
	ReplicationStreamAccepted        = "accepted-v1"
)
