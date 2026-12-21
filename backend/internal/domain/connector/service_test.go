package connector

// 真实 PG 验证加密、并发幂等、失效目标和重试。测试只替换最终的网络发送。
import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"backend/internal/domain/common"
	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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
	in := SendInput{ID: target.ID, Revision: target.Revision, Message: Message{Title: "title", Content: "private-content"}, IdempotencyKey: "first", Source: "api", Actor: "3"}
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
	s.transport = func(_ context.Context, kind string, cfg Config, msg Message) error {
		calls++
		require.Equal(t, "teams", kind)
		require.Contains(t, cfg.URL, "test-token")
		require.Equal(t, in.Content, msg.Content)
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

func TestRobotMessageTemplates(t *testing.T) {
	input := Message{Title: "A {{content}}", Content: "line 1\r\nline 2", Severity: "critical", Timestamp: 1234}
	out, err := renderRobotMessage(Config{TitleTemplate: "[{{severity}}] {{title}} · {{content}}", MessageTemplate: "{{content}}\n{{timestamp}} {{title}}"}, input)
	require.NoError(t, err)
	require.Equal(t, "[critical] A {{content}} · line 1 line 2", out.Title)
	require.Equal(t, "line 1\r\nline 2\n1970-01-01T00:00:01.234Z A {{content}}", out.Content)
	require.Equal(t, input.Severity, out.Severity)
	normal := Message{Title: "Log", Content: "nominal"}
	out, err = renderRobotMessage(Config{TitleTemplate: "{{severity}}", MessageTemplate: " "}, normal)
	require.NoError(t, err)
	require.Equal(t, normal, out)
	require.NoError(t, validateRobotTemplates(Config{TitleTemplate: strings.Repeat("泵", 200)}))
	for _, cfg := range []Config{
		{TitleTemplate: "{{token}}"}, {TitleTemplate: "abc\r\n"},
		{MessageTemplate: "}}"}, {MessageTemplate: "{{timestamp"},
		{TitleTemplate: strings.Repeat("泵", 201)}, {MessageTemplate: strings.Repeat("a", 4097)},
	} {
		require.ErrorIs(t, validateRobotTemplates(cfg), errMessageTemplate)
	}
	_, err = renderRobotMessage(Config{MessageTemplate: strings.Repeat("{{content}}", 110)}, Message{Content: strings.Repeat("a", 10000)})
	require.ErrorIs(t, err, errMessageTemplate)
}

func TestRobotDraftAndOptions(t *testing.T) {
	ctx := t.Context()
	store, _ := testkit.NewTestDB(t)
	s := New(store, strings.Repeat("ab", 32))
	const endpoint = "https://example.invalid/hooks?key=test-robot-signature"
	for kind, settings := range map[string]Config{
		"teams":   {DetailURL: "https://factory.example.invalid/line-2"},
		"feishu":  {MessageFormat: "card", SigningSecret: "secret-signing-key"},
		"wecom":   {MessageFormat: "text", MentionUsers: []string{"operator1"}, MentionMobiles: []string{"12345678"}},
		"slack":   {},
		"discord": {SenderName: "Maintenance"},
	} {
		settings.URL = endpoint
		settings.TitleTemplate = "[Alarm] {{title}}"
		settings.MessageTemplate = "{{severity}} / {{content}}"
		in := SaveInput{Option: Option{Name: kind, Kind: kind}, Enabled: true, Config: settings}
		saved, err := s.Save(ctx, in)
		require.NoError(t, err)
		list, err := s.List(ctx)
		require.NoError(t, err)
		var draft SaveInput
		for _, item := range list {
			if item.ID == saved.ID {
				require.Empty(t, item.Config.URL)
				require.Empty(t, item.Config.SigningSecret)
				draft = SaveInput{Option: saved, Config: item.Config}
			}
		}
		require.NotEmpty(t, draft.ID)
		actual, err := s.resolveConfig(ctx, draft)
		require.NoError(t, err)
		require.Equal(t, settings, actual, "nonsecret fields should survive editing %s", kind)
		draft.Config.TitleTemplate = "draft {{title}}"
		sent := 0
		s.transport = func(_ context.Context, channel string, cfg Config, msg Message) error {
			sent++
			require.Equal(t, kind, channel)
			require.Equal(t, endpoint, cfg.URL)
			require.Equal(t, settings.SigningSecret, cfg.SigningSecret)
			got, err := renderRobotMessage(cfg, msg)
			require.NoError(t, err)
			require.Equal(t, "draft Tier0", got.Title)
			require.Equal(t, "warning / Connector test", got.Content)
			return nil
		}
		require.NoError(t, s.TestWebhook(ctx, draft, "1"))
		draft.Config.TitleTemplate = "{{secret}}"
		require.ErrorIs(t, s.TestWebhook(ctx, draft, "1"), repo.ErrInvalidArgument)
		require.Equal(t, 1, sent)
	}
	options, err := s.Options(ctx)
	require.NoError(t, err)
	require.Len(t, options, 5)
	b, err := json.Marshal(options)
	require.NoError(t, err)
	for _, private := range []string{"secret-signing-key", "test-robot-signature", "operator1", "12345678", "factory.example", "Maintenance", "{{severity}}"} {
		require.NotContains(t, string(b), private)
	}
	history, err := s.History(ctx)
	require.NoError(t, err)
	require.Empty(t, history)
}

func TestWebhookDraftAndEncryptedDelivery(t *testing.T) {
	ctx := t.Context()
	store, _ := testkit.NewTestDB(t)
	s := New(store, strings.Repeat("ab", 32))
	in := SaveInput{Option: Option{Name: "MES", Kind: "webhook"}, Enabled: true, Config: Config{
		URL: "http://mes.example.invalid/hooks?key=secret-url", Method: "PUT", AuthType: "bearer", Token: "secret-token",
		Headers:      []Header{{Name: "X-API-Key", Value: "secret-header"}},
		BodyTemplate: `{"text":"{{content}}","level":"{{severity}}","at":"{{timestamp}}"}`,
	}}
	var err error
	in.Option, err = s.Save(ctx, in)
	require.NoError(t, err)
	rows, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].InsecureHTTP)
	masked := rows[0].Config
	require.Equal(t, []Header{{Name: "X-API-Key"}}, masked.Headers)
	data, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NotContains(t, string(data), "secret-")
	row, err := s.store.Get(ctx, in.ID)
	require.NoError(t, err)
	require.NotContains(t, string(row.SealedConfig), "secret-")

	// Test only against this process. The production URL guard remains in
	// resolveConfig and the transport substitution is local to this service.
	type request struct {
		Method, Auth, Key string
		Body              map[string]string
	}
	requests := make(chan request, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		item := request{Method: r.Method, Auth: r.Header.Get("Authorization"), Key: r.Header.Get("X-API-Key")}
		if json.NewDecoder(r.Body).Decode(&item.Body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- item
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	s.transport = func(ctx context.Context, kind string, cfg Config, msg Message) error {
		require.Equal(t, in.Config.URL, cfg.URL)
		cfg.URL = server.URL
		return postWebhook(ctx, server.Client(), kind, cfg, msg)
	}
	draft := SaveInput{Option: in.Option, Config: masked}
	draft.Config.Method = "POST"
	require.NoError(t, s.TestWebhook(ctx, draft, "1"))
	require.Len(t, requests, 1)
	sample := <-requests
	require.Equal(t, "POST", sample.Method)
	require.Equal(t, "Bearer secret-token", sample.Auth)
	require.Equal(t, "secret-header", sample.Key)
	require.Equal(t, "Connector test", sample.Body["text"])
	require.Equal(t, "warning", sample.Body["level"])
	require.NotEmpty(t, sample.Body["at"])
	require.Empty(t, draft.Config.Headers[0].Value)
	receipts, err := s.History(ctx)
	require.NoError(t, err)
	require.Empty(t, receipts)
	rows, err = s.List(ctx)
	require.NoError(t, err)
	require.Equal(t, "PUT", rows[0].Config.Method)
	require.Equal(t, in.Revision, rows[0].Revision)

	draft.Config.URL = "https://new.invalid/hook"
	require.ErrorIs(t, s.TestWebhook(ctx, draft, "1"), repo.ErrInvalidArgument)
	_, err = s.Save(ctx, draft)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	draft.Config.URL = ""
	draft.Config.Headers = []Header{{Name: "X-Other-Key"}}
	_, err = s.Save(ctx, draft)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	draft.Config = masked
	draft.Enabled = true
	updated, err := s.Save(ctx, draft)
	require.NoError(t, err)
	require.ErrorIs(t, s.TestWebhook(ctx, draft, "1"), repo.ErrConflict)
	require.NoError(t, s.store.Transaction(ctx, func(tx *gorm.DB) error {
		return s.QueueAlarm(ctx, tx, "node", "event", []string{updated.ID}, func() (Message, error) {
			return Message{Title: "High", Content: "line 1", Severity: "critical", Timestamp: 1234}, nil
		})
	}))
	receipts, err = s.History(ctx)
	require.NoError(t, err)
	require.Len(t, receipts, 1)
	require.NoError(t, s.HandleDelivery(ctx, repo.OutboxEvent{EventID: receipts[0].ID}))
	require.Len(t, requests, 1)
	alarm := <-requests
	require.Equal(t, "PUT", alarm.Method)
	require.Equal(t, sample.Auth, alarm.Auth)
	require.Equal(t, sample.Key, alarm.Key)
	require.Equal(t, map[string]string{"text": "line 1", "level": "critical", "at": "1970-01-01T00:00:01.234Z"}, alarm.Body)

	edit := SaveInput{Option: updated, Config: Config{AuthType: "basic", Username: "mes", Password: "secret-pass"}}
	edit.Option, err = s.Save(ctx, edit)
	require.NoError(t, err)
	edit.Config.Password = ""
	cfg, err := s.resolveConfig(ctx, edit)
	require.NoError(t, err)
	require.Equal(t, "secret-pass", cfg.Password)
	require.Empty(t, cfg.Headers)
	require.Empty(t, cfg.Token)
	edit.Config.Username = "changed"
	_, err = s.Save(ctx, edit)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	edit.Config = Config{AuthType: "none"}
	cfg, err = s.resolveConfig(ctx, edit)
	require.NoError(t, err)
	require.Empty(t, cfg.Password)
}
