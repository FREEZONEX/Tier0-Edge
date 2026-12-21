package sourceprotocol

import (
	"backend/internal/domain/sourcestream"
	"context"
)

// Read the effective entry scope in a dedicated round. Shared scheduled watches
// keep their own deadlines, observers and subscribers.
func (r *Runtime) PollOnce(ctx context.Context, id int64, def sourcestream.RuntimeSource, cred sourcestream.Credential, emit func(Input) error) error {
	if !def.SupportsPollingRound() || emit == nil {
		return ErrProtocol
	}
	def.WatchOnce = true
	return r.watchWithKnownSubscriptions(ctx, id, def, cred, nil, emit)
}
