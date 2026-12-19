# The Go library API uses the generated Protobuf types

The embeddable library and the daemon expose the same Session API. That API uses the Go types generated from Sorana's versioned Protobuf contract directly; there is no separate hand-written Go model. The daemon's gRPC server is a thin adapter over the library. We chose one vocabulary over idiomatic hand-written Go types so that the stable library surface and the wire contract cannot drift apart, and so that no mapping layer has to be maintained. We accept generated-code ergonomics in the Go API as the cost.
