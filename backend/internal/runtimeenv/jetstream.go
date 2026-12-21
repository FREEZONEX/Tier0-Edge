package runtimeenv

// UNSEventStreamMaxBytes is the ceiling of the only memory-backed JetStream
// stream. The bundled server must admit this reservation before Backend can start.
const UNSEventStreamMaxBytes = 128 << 20
