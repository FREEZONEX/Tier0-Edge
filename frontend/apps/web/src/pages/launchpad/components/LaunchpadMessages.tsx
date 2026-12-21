import { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, App, Button, Pagination, Segmented, Select, Space, Tooltip } from 'antd';
import { Checkmark, Renew } from '@carbon/icons-react';
import { useNavigate } from 'react-router';
import {
  getNotificationDetail,
  getNotificationPage,
  isNotificationTargetPath,
  markAllNotificationsRead,
  markNotificationsRead,
  markNotificationsUnread,
  type NotificationItem,
  type NotificationSourceType,
} from '@/apis/core-api/notifications';
import NotificationList from '@/components/notification-center/NotificationList';
import NotificationDetail from '@/components/notification-center/NotificationDetail';
import { notificationDeletions } from '@/components/notification-center/notification-deletions';
import {
  NOTIFICATIONS_CHANGED_EVENT,
  notifyNotificationChanged,
} from '@/components/notification-center/notification-events';
import { useActivate, usePageIsShow } from '@/contexts/tabs-lifecycle-context';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import {
  isLaunchpadStandaloneAllowedPath,
  isLaunchpadStandaloneSite,
  withLaunchpadStandaloneQuery,
} from '@/utils/launchpad-site';
import styles from './LaunchpadMessages.module.scss';

const PAGE_SIZE = 20;
interface Props {
  selection?: { item: NotificationItem; sequence: number };
  onSelectionConsumed?: (sequence: number) => void;
}

/** 当前 Launchpad 内的个人消息栏，复用消息中心组件与授权 API。 */
export default function LaunchpadMessages({ selection, onSelectionConsumed }: Props) {
  const t = useTranslate();
  const { message } = App.useApp();
  const navigate = useNavigate();
  const pageVisible = usePageIsShow();
  const userId = useBaseStore((state) => state.currentUserInfo?.sub);
  const [source, setSource] = useState<'all' | NotificationSourceType>('all');
  const [unread, setUnread] = useState(false);
  const [page, setPage] = useState(1);
  const [items, setItems] = useState<NotificationItem[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState(false);
  const [reading, setReading] = useState(false);
  const actionLock = useRef(false);
  const [selected, setSelected] = useState<NotificationItem>();
  const selectedRef = useRef<NotificationItem>();
  selectedRef.current = selected;
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailError, setDetailError] = useState(false);
  const request = useRef(0);
  const detailRequest = useRef(0);
  const handledSelection = useRef<number>();
  const mounted = useRef(false);
  const currentActor = useCallback(
    () => mounted.current && useBaseStore.getState().currentUserInfo?.sub === userId,
    [userId]
  );
  const filters = { sourceType: source === 'all' ? undefined : source, readStatus: unread ? 'unread' : 'all' } as const;

  const refresh = useCallback(async () => {
    const id = ++request.current;
    setLoading(true);
    try {
      const result = await getNotificationPage({
        pageNo: page,
        pageSize: PAGE_SIZE,
        sourceType: source === 'all' ? undefined : source,
        readStatus: unread ? 'unread' : 'all',
      });
      if (!currentActor() || id !== request.current) return;
      const lastPage = Math.max(1, Math.ceil(result.total / PAGE_SIZE));
      if (page > lastPage) {
        setPage(lastPage);
        return;
      }
      setItems(result.data);
      setTotal(result.total);
      setError(false);
    } catch {
      if (currentActor() && id === request.current) setError(true);
    } finally {
      if (currentActor() && id === request.current) setLoading(false);
    }
  }, [page, source, unread, currentActor]);
  useActivate(refresh);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      request.current++;
      detailRequest.current++;
    };
  }, []);

  const loadDetail = useCallback(
    async (item: NotificationItem, markRead: boolean) => {
      const id = ++detailRequest.current;
      setSelected(item);
      setDetailLoading(true);
      setDetailError(false);
      try {
        if (markRead && !item.readAt) {
          await markNotificationsRead([item.id]);
          if (!currentActor() || id !== detailRequest.current) return;
          notifyNotificationChanged();
        }
        const detail = await getNotificationDetail(item.id);
        if (currentActor() && id === detailRequest.current) setSelected(detail);
      } catch {
        if (currentActor() && id === detailRequest.current) setDetailError(true);
      } finally {
        if (currentActor() && id === detailRequest.current) setDetailLoading(false);
      }
    },
    [currentActor]
  );

  useEffect(() => {
    if (!selection || handledSelection.current === selection.sequence) return;
    handledSelection.current = selection.sequence;
    // 搜索选择是一次性导航指令；由父级消费，收起再展开不能重新标已读。
    onSelectionConsumed?.(selection.sequence);
    void loadDetail(selection.item, true);
  }, [selection, loadDetail, onSelectionConsumed]);

  useEffect(() => {
    let active = true;
    queueMicrotask(() => {
      if (active) void refresh();
    });
    const handleRefresh = () => {
      if (document.visibilityState === 'visible' && pageVisible?.current !== false) void refresh();
    };
    const handleChanged = () => {
      handleRefresh();
      // 操作完成后读取当前详情，不自动重新标已读，否则“标未读”会被立即覆盖。
      if (selectedRef.current && !actionLock.current && !detailLoading) void loadDetail(selectedRef.current, false);
    };
    const timer = window.setInterval(handleRefresh, 30_000);
    window.addEventListener('focus', handleRefresh);
    window.addEventListener(NOTIFICATIONS_CHANGED_EVENT, handleChanged);
    document.addEventListener('visibilitychange', handleRefresh);
    return () => {
      active = false;
      request.current++;
      window.clearInterval(timer);
      window.removeEventListener('focus', handleRefresh);
      window.removeEventListener(NOTIFICATIONS_CHANGED_EVENT, handleChanged);
      document.removeEventListener('visibilitychange', handleRefresh);
    };
  }, [refresh, pageVisible, loadDetail, detailLoading]);

  const mutateRead = async (item?: NotificationItem) => {
    if (actionLock.current) return;
    actionLock.current = true;
    setReading(true);
    try {
      if (!item) await markAllNotificationsRead(filters);
      else if (item.readAt) await markNotificationsUnread([item.id]);
      else await markNotificationsRead([item.id]);
      if (!currentActor()) return;
      if (item && selectedRef.current?.id === item.id) {
        detailRequest.current++;
        setSelected({ ...item, readAt: item.readAt ? undefined : new Date().toISOString() });
      }
      notifyNotificationChanged();
    } catch {
      if (currentActor()) message.error(t('messageCenter.readFailed'));
    } finally {
      actionLock.current = false;
      if (currentActor()) setReading(false);
    }
  };

  const stageDelete = (item: NotificationItem) => {
    if (actionLock.current) return;
    const key = `notification-delete-${userId}-${item.id}`;
    const staged = notificationDeletions.stage(
      item.id,
      () => {
        message.error(t('messageCenter.deleteFailed'));
      },
      () => {
        message.destroy(key);
      }
    );
    if (!staged) return;
    detailRequest.current++;
    if (selectedRef.current?.id === item.id) {
      selectedRef.current = undefined;
      setSelected(undefined);
      setDetailLoading(false);
    }
    message.open({
      key,
      duration: 5,
      content: (
        <Space>
          {t('messageCenter.deletePending')}
          <Button type="link" size="small" onClick={() => notificationDeletions.undo(item.id)}>
            {t('messageCenter.undo')}
          </Button>
        </Space>
      ),
    });
  };
  const canShowSource =
    selected?.targetKind === 'nativeApp' ||
    !isLaunchpadStandaloneSite() ||
    Boolean(selected?.targetPath && isLaunchpadStandaloneAllowedPath(selected.targetPath));

  return (
    <section className={styles.panel} aria-label={t('messageCenter.title')}>
      <header className={styles.header}>
        <h2>{t('messageCenter.title')}</h2>
        {!selected && (
          <Space size={4}>
            <Tooltip title={t('messageCenter.markAllRead')}>
              <Button
                type="text"
                icon={<Checkmark size={16} />}
                aria-label={t('messageCenter.markAllRead')}
                disabled={loading || error || total === 0}
                loading={reading}
                onClick={() => void mutateRead()}
              />
            </Tooltip>
            <Tooltip title={t('common.refresh')}>
              <Button
                type="text"
                icon={<Renew size={16} />}
                aria-label={t('common.refresh')}
                loading={loading}
                onClick={() => void refresh()}
              />
            </Tooltip>
          </Space>
        )}
      </header>
      {selected ? (
        <div className={styles.content}>
          {detailError && (
            <Alert
              type="error"
              showIcon
              message={t('messageCenter.detailFailed')}
              action={<Button onClick={() => void loadDetail(selected, false)}>{t('messageCenter.retry')}</Button>}
            />
          )}
          <NotificationDetail
            item={selected}
            loading={detailLoading}
            actionBusy={reading || detailError}
            emptyText={t('messageCenter.detailEmpty')}
            backLabel={t('messageCenter.backToList')}
            sourceLabel={t('messageCenter.source')}
            sourceTypeLabel={t('messageCenter.source')}
            receivedAtLabel={t('messageCenter.receivedAt')}
            contentLabel={t('messageCenter.messageContent')}
            previewLabel={t('messageCenter.preview')}
            openSourceLabel={t('messageCenter.viewSource')}
            sourceUnavailableLabel={t('messageCenter.sourceUnavailable')}
            showSourceAction={canShowSource && !detailError}
            deleteLabel={t('messageCenter.delete')}
            onDelete={stageDelete}
            onToggleRead={(item) => void mutateRead(item)}
            onBack={() => {
              detailRequest.current++;
              selectedRef.current = undefined;
              setSelected(undefined);
              setDetailLoading(false);
              void refresh();
            }}
            onOpenSource={(item) => {
              if (
                item.targetAvailable !== false &&
                isNotificationTargetPath(item.targetPath) &&
                (!isLaunchpadStandaloneSite() || isLaunchpadStandaloneAllowedPath(item.targetPath))
              )
                navigate(withLaunchpadStandaloneQuery(item.targetPath));
            }}
          />
        </div>
      ) : (
        <>
          <div className={styles.filters}>
            <Segmented
              aria-label={t('messageCenter.filters')}
              value={unread ? 'unread' : 'all'}
              options={[
                { value: 'all', label: t('messageCenter.all') },
                { value: 'unread', label: t('messageCenter.pending') },
              ]}
              onChange={(value) => {
                setUnread(value === 'unread');
                setPage(1);
              }}
            />
            <Select
              aria-label={t('messageCenter.source')}
              value={source}
              options={[
                { value: 'all', label: t('messageCenter.allSources') },
                { value: 'app', label: t('messageCenter.filterApp') },
                { value: 'platform', label: t('messageCenter.filterSystem') },
              ]}
              onChange={(value) => {
                setSource(value);
                setPage(1);
              }}
            />
          </div>
          <div className={styles.content}>
            {error ? (
              <Alert
                type="error"
                showIcon
                message={t('messageCenter.loadFailed')}
                action={<Button onClick={() => void refresh()}>{t('messageCenter.retry')}</Button>}
              />
            ) : (
              <NotificationList
                items={items}
                loading={loading}
                variant="popover"
                emptyText={t(unread ? 'messageCenter.emptyUnread' : 'messageCenter.emptyAll')}
                unreadLabel={t('messageCenter.unread')}
                deleteLabel={t('messageCenter.delete')}
                onDelete={stageDelete}
                onToggleRead={(item) => void mutateRead(item)}
                actionBusy={reading}
                onOpen={(item) => void loadDetail(item, true)}
              />
            )}
          </div>
          {!error && total > PAGE_SIZE && (
            <Pagination
              className={styles.pagination}
              size="small"
              simple
              current={page}
              pageSize={PAGE_SIZE}
              total={total}
              showSizeChanger={false}
              onChange={setPage}
            />
          )}
        </>
      )}
    </section>
  );
}
