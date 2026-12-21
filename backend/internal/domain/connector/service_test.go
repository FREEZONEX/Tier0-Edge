package connector

// 真实 PG 验证加密、并发幂等、失效目标和重试。测试只替换最终的网络发送。
import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"backend/internal/domain/common"
	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestCredentialsAndRevisions(t *testing.T) {
	ctx := t.Context()
	store, _ := testkit.NewTestDB(t)
	in := SaveInput{Option: Option{Name: strings.Repeat("水", common.NameMaxLen), Kind: "feishu"}, Enabled: true, Config: Config{URL: "https://example.invalid/hook?sig=test-token", SigningSecret: "signing-value"}}
	_, err := New(store, "").Save(ctx, in)
	require.ErrorIs(t, err, sourcestream.ErrCredentialKey)
	s := New(store, strings.Repeat("ab", 32))
	in.Name += "水"
	_, err = s.Save(ctx, in)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	in.Name = "运营"
	saved, err := s.Save(ctx, in)
	require.NoError(t, err)
	row, err := s.store.Get(ctx, saved.ID)
	require.NoError(t, err)
	require.NotContains(t, string(row.SealedConfig), "test-token")
	list, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.True(t, list[0].HasSigningSecret)
	view, err := json.Marshal(list)
	require.NoError(t, err)
	require.NotContains(t, string(view), "test-token")
	require.NotContains(t, string(view), "signing-value")
	edit := SaveInput{Option: saved}
	updated, err := s.Save(ctx, edit)
	require.NoError(t, err)
	require.EqualValues(t, 2, updated.Revision)
	rows, err := s.Options(ctx)
	require.NoError(t, err)
	require.Empty(t, rows)
	_, err = s.Save(ctx, edit)
	require.ErrorIs(t, err, repo.ErrConflict)
	edit.Option = updated
	edit.Config.URL = "https://other.invalid/"
	_, err = s.Save(ctx, edit)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	edit.ClearSigningSecret = true
	updated, err = s.Save(ctx, edit)
	require.NoError(t, err)
	require.ErrorIs(t, s.Delete(ctx, saved.ID, 1), repo.ErrConflict)
	require.NoError(t, s.Delete(ctx, saved.ID, updated.Revision))

	smtp := SaveInput{Option: Option{Name: "mail", Kind: "smtp"}, Config: Config{Host: "smtp.example.invalid", Port: 465, From: "a@example.invalid", To: "b@example.invalid", Username: "a", Password: "private-value"}}
	smtp.Option, err = s.Save(ctx, smtp)
	require.NoError(t, err)
	smtp.Config.Host = "other.invalid"
	smtp.Config.Password = ""
	_, err = s.Save(ctx, smtp)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
}

func TestOutboxRetryAndDestinationChange(t *testing.T) {
	ctx := t.Context()
	store, _ := testkit.NewTestDB(t)
	s := New(store, strings.Repeat("11", 32))
	target, err := s.Save(ctx, SaveInput{Option: Option{Name: "team", Kind: "teams"}, Config: Config{URL: "https://example.invalid/hook?sig=test-token"}, Enabled: true})
	require.NoError(t, err)
	in := SendInput{ID: target.ID, Revision: target.Revision, Message: Message{"title", "private-content"}, IdempotencyKey: "first", Source: "api", Actor: "3"}
	var wg sync.WaitGroup
	var ids [4]string
	var errs [4]error
	for i := range ids {
		wg.Go(func() { ids[i], errs[i] = s.Send(ctx, in) })
	}
	wg.Wait()
	for i := range ids {
		require.NoError(t, errs[i])
		require.Equal(t, ids[0], ids[i])
	}
	conflict := in
	conflict.Content = "different"
	_, err = s.Send(ctx, conflict)
	require.ErrorIs(t, err, repo.ErrConflict)
	event, err := repo.NewOutboxRepo(store.CommonDB()).GetOutboxEvent(ctx, ids[0])
	require.NoError(t, err)
	require.JSONEq(t, "{}", string(event.Payload))
	row, err := s.store.Delivery(ctx, ids[0])
	require.NoError(t, err)
	require.NotContains(t, string(row.SealedMessage), "private-content")
	calls := 0
	s.transport = func(_ context.Context, kind string, cfg Config, title, body string) error {
		calls++
		require.Equal(t, "teams", kind)
		require.Contains(t, cfg.URL, "test-token")
		require.Equal(t, in.Content, body)
		if calls != 2 {
			return errors.New("connection failed")
		}
		return nil
	}
	require.Error(t, s.HandleDelivery(ctx, event))
	row, err = s.store.Delivery(ctx, event.EventID)
	require.NoError(t, err)
	require.Equal(t, "retrying", row.Status)
	require.NotEmpty(t, row.SealedMessage)
	event.Attempts = 1
	require.NoError(t, s.HandleDelivery(ctx, event))
	require.NoError(t, s.HandleDelivery(ctx, event))
	require.Equal(t, 2, calls)
	row, err = s.store.Delivery(ctx, event.EventID)
	require.NoError(t, err)
	require.Equal(t, "sent", row.Status)
	require.Empty(t, row.SealedMessage)

	in.IdempotencyKey = "last retry"
	event.EventID, err = s.Send(ctx, in)
	require.NoError(t, err)
	event.Attempts = 4
	require.Error(t, s.HandleDelivery(ctx, event))
	row, err = s.store.Delivery(ctx, event.EventID)
	require.NoError(t, err)
	require.Equal(t, "failed", row.Status)
	require.Empty(t, row.SealedMessage)

	in.IdempotencyKey = "queued"
	event.EventID, err = s.Send(ctx, in)
	require.NoError(t, err)
	_, err = s.Save(ctx, SaveInput{Option: target, Enabled: true, Config: Config{URL: "https://other.invalid/"}})
	require.NoError(t, err)
	require.NoError(t, s.HandleDelivery(ctx, event))
	require.Equal(t, 3, calls)
	row, err = s.store.Delivery(ctx, event.EventID)
	require.NoError(t, err)
	require.Equal(t, "canceled", row.Status)
	require.Empty(t, row.SealedMessage)
	_, err = s.Send(ctx, in)
	require.ErrorIs(t, err, repo.ErrConflict)
}
