package localipc

import (
	"errors"
)

// ErrOccupied reports a socket path held by something that is not a socket.
var ErrOccupied = errors.New("socket path occupied")

// ErrRunning reports a live instance already serving the address.
var ErrRunning = errors.New("runtime already running")

// ErrProbe reports an address that could not be probed for a live peer.
var ErrProbe = errors.New("cannot probe runtime socket")
