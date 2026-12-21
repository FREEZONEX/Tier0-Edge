package sourcestream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"time"

	"backend/internal/repo"
)

const (
	traceDuration    = 5 * time.Minute
	traceSampleLimit = 200
	traceCursorLimit = 32 * 1024
)

type traceCursor struct {
	StreamID  int64    `json:"stream"`
	VersionID int64    `json:"version"`
	Start     int64    `json:"start"`
	Seen      []string `json:"seen,omitempty"`
}

type tracePage struct {
	Samples    []repo.StreamTraceSample `json:"samples"`
	Version    string                   `json:"version"`
	ExpiresAt  int64                    `json:"expiresAt"`
	ServerTime int64                    `json:"serverTime"`
	Cursor     string                   `json:"cursor,omitempty"`
	StopReason string                   `json:"stopReason,omitempty"`
}

// All state is scoped to the reader's bounded cursor. Starting or closing a
// trace does not install a worker, register a database session, or touch ingress.
func (s *Service) ReadTrace(ctx context.Context, streamID int64, cursor string) (tracePage, error) {
	if repo.StreamHidden(ctx, streamID) {
		return tracePage{}, ErrForbidden
	}
	now := time.Now().UnixMilli()
	page := tracePage{Samples: []repo.StreamTraceSample{}, ServerTime: now}
	r := repo.NewSourceStreamRepo(ctx)
	state := traceCursor{StreamID: streamID, Start: now}
	if cursor == "" {
		stream, err := r.Stream(ctx, streamID)
		if err != nil {
			return page, err
		}
		if stream.ActiveVersion <= 0 {
			page.StopReason = "notDeployed"
			return page, nil
		}
		state.VersionID = stream.ActiveVersion
	} else {
		if len(cursor) > traceCursorLimit {
			return page, repo.ErrInvalidArgument
		}
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || json.Unmarshal(raw, &state) != nil || state.StreamID != streamID || state.VersionID <= 0 ||
			state.Start <= 0 || state.Start > now || len(state.Seen) >= traceSampleLimit {
			return page, repo.ErrInvalidArgument
		}
		for _, id := range state.Seen {
			if id == "" || len(id) > 96 {
				return page, repo.ErrInvalidArgument
			}
		}
	}
	page.Version = strconv.FormatInt(state.VersionID, 10)
	page.ExpiresAt = state.Start + traceDuration.Milliseconds()
	if now >= page.ExpiresAt+int64(30*time.Second/time.Millisecond) {
		page.StopReason = "expired"
		return page, nil
	}
	if cursor != "" {
		limit := min(repo.StreamTracePageSize, traceSampleLimit-len(state.Seen))
		rows, err := r.TraceSamples(ctx, streamID, state.VersionID, state.Start, min(page.ExpiresAt, now+1), state.Seen, limit)
		if err != nil {
			return page, err
		}
		page.Samples = rows
		for _, item := range rows {
			state.Seen = append(state.Seen, item.ID)
		}
		if len(state.Seen) >= traceSampleLimit {
			page.StopReason = "limit"
			return page, nil
		}
		if now >= page.ExpiresAt && len(rows) < limit {
			page.StopReason = "expired"
			return page, nil
		}
	}
	raw, err := json.Marshal(state)
	page.Cursor = base64.RawURLEncoding.EncodeToString(raw)
	return page, err
}
