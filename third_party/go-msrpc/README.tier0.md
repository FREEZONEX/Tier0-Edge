# go-msrpc for OPC DA

This directory contains the packages required by the Edge OPC DA client
from `github.com/oiweiwei/go-msrpc` v1.6.3 (MIT; see `LICENSE`). The backend
module replaces that dependency with this copy so the fix is included in offline
and container builds. It contains only the transitive packages used by
`backend/internal/infra/sourceprotocol/opcdaruntime` on Linux and Windows;
upstream tests, examples and unrelated generated protocol packages are omitted.

The sole source change is in `ssp/ntlm/ntlm.go`: decode the optional version
field of an NTLM challenge only when `NegotiateVersion` is set. Without this,
servers that omit the field fail authentication with an invalid payload offset.
Do not enable debug dumps of RPC packets; they can contain credentials or data.

When updating upstream, regenerate the package closure for every supported
platform using `go list -deps` on `./internal/infra/sourceprotocol/opcdaruntime`,
compare and reapply the fix if still necessary, retain the upstream license,
and run the simulator integration tests and Linux/Windows builds. Recheck this
copy when the OPC DA client's imports change; a missing package should fail the
build rather than silently falling back to a network dependency.
