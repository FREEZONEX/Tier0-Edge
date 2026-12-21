// Package opcuaruntime is the OPC UA adapter of source-runtime.
//
// It serves the private HTTP contract that Backend's
// sourceprotocol.OPCUADriver speaks. A request carries a single Source's
// configuration and credential; the adapter never holds a database, script,
// credential store or Docker client.
//
// The adapter has two roles. As a client it connects to devices and servers,
// discovers their address space, reads and writes values, calls methods and
// streams value changes. As a managed server it exposes leased Sources to
// remote OPC UA clients.
package opcuaruntime
