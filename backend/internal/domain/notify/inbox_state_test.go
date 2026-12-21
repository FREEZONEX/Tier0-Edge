package notify

// 验证批量已读/未读/删除的严格输入、本人归属、重复操作和筛选状态；使用独立 PG。
import (
	"context"
	"strconv"
	"testing"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestInboxReadUnreadIsolationAndStrictIDs(t *testing.T) {
	s, store, _, _ := newTestService(t)
	ctx := context.Background()
	message := &repo.NotifyMessage{Type: TypeInbox, GroupCode: DefaultGroupCode, Title: "共享消息", Content: "searchable content"}
	require.NoError(t, repo.NewNotifyMessageRepo(store).InsertTxWithUserMessages(nil, message, []int64{1001, 1002}))
	items, total, err := s.ListUserMessages(ctx, 1001, UserMessageQuery{}, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	own := strconv.FormatInt(items[0].Link.ID, 10)
	others, _, err := s.ListUserMessages(ctx, 1002, UserMessageQuery{}, 1, 20)
	require.NoError(t, err)
	other := strconv.FormatInt(others[0].Link.ID, 10)
	for _, ids := range [][]string{nil, {}, {own, "invalid"}, {"0"}, {"-1"}, {"01"}, {"+1"}, {" 1"}, {"9223372036854775808"}, make([]string, MaxNotificationBatchIDs+1)} {
		_, err = s.MarkNotificationsRead(ctx, 1001, ids)
		require.ErrorIs(t, err, ErrInvalidRequest)
		_, err = s.MarkNotificationsUnread(ctx, 1001, ids)
		require.ErrorIs(t, err, ErrInvalidRequest)
		require.ErrorIs(t, s.DeleteNotifications(ctx, 1001, ids), ErrInvalidRequest)
	}
	unread, err := s.UnreadCount(ctx, 1001)
	require.NoError(t, err)
	require.EqualValues(t, 1, unread)
	count, err := s.MarkNotificationsRead(ctx, 1001, []string{own, own, other, "999999999"})
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	count, err = s.MarkNotificationsRead(ctx, 1001, []string{own})
	require.NoError(t, err)
	require.Zero(t, count)
	unread, err = s.UnreadCount(ctx, 1002)
	require.NoError(t, err)
	require.EqualValues(t, 1, unread)
	read, _, err := s.ListUserMessages(ctx, 1001, UserMessageQuery{ReadOnly: true}, 1, 20)
	require.NoError(t, err)
	require.Len(t, read, 1)
	require.NotEmpty(t, ToNotificationEntry(read[0]).ReadAt)
	count, err = s.MarkNotificationsUnread(ctx, 1001, []string{own, other})
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	count, err = s.MarkNotificationsUnread(ctx, 1001, []string{own})
	require.NoError(t, err)
	require.Zero(t, count)
	read, _, err = s.ListUserMessages(ctx, 1001, UserMessageQuery{ReadOnly: true}, 1, 20)
	require.NoError(t, err)
	require.Empty(t, read)
	pending, _, err := s.ListUserMessages(ctx, 1001, UserMessageQuery{UnreadOnly: true, Keyword: "SEARCHABLE"}, 1, 20)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Empty(t, ToNotificationEntry(pending[0]).ReadAt)
	count, err = s.ReadAllByFilter(ctx, 1001, UserMessageQuery{Keyword: "no-match"})
	require.NoError(t, err)
	require.Zero(t, count)
	count, err = s.ReadAllByFilter(ctx, 1001, UserMessageQuery{UnreadOnly: true, Keyword: "searchable"})
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.NoError(t, s.DeleteNotifications(ctx, 1001, []string{own, other}))
	_, total, err = s.ListUserMessages(ctx, 1001, UserMessageQuery{}, 1, 20)
	require.NoError(t, err)
	require.Zero(t, total)
	_, total, err = s.ListUserMessages(ctx, 1002, UserMessageQuery{}, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	_, err = s.GetUserMessageDetail(ctx, 1001, others[0].Link.ID)
	require.Error(t, err)
	count, err = s.MarkNotificationsUnread(ctx, 1001, []string{own})
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = s.MarkNotificationsRead(ctx, 0, []string{other})
	require.ErrorIs(t, err, ErrInvalidRequest)
}

func TestNativeNotificationPathCannotEscapeApp(t *testing.T) {
	const id = "65d47e81-4d32-49ac-8de5-a42d649a9471"
	for _, value := range []string{"/", "/orders/42?tab=quality", "/apps/" + id + "/orders"} {
		require.True(t, safeNativeNotificationPath(id, value), value)
	}
	for _, value := range []string{"https://other.test", "//other.test", "/../admin", "/%2e%2e/admin", "/%252e%252e/admin", "/%25252525252e%25252525252e/admin", "/a\\b", "/a%5cb", "/a%00b", "/a%20b", "/apps/another-app/orders", "/#fragment"} {
		require.False(t, safeNativeNotificationPath(id, value), value)
	}
}
