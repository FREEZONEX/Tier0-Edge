import { type FC, useEffect, useMemo, useRef, useState } from 'react';
import { ArrowRight, Email, Search } from '@carbon/icons-react';
import { Alert, Button, Empty, Input, Modal, Spin, type InputRef } from 'antd';
import type { NativeLaunchpadItem } from '@/apis/core-api/native-launchpad';
import { nativeAppAssetUrl } from '@/apis/core-api/native-app';
import { getNotificationPage, type NotificationItem } from '@/apis/core-api/notifications';
import { usePendingNotificationDeletes } from '@/components/notification-center/notification-deletions';
import { NOTIFICATIONS_CHANGED_EVENT } from '@/components/notification-center/notification-events';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import AppIcon from '../components/AppIcon';
import { matchesNativeApp } from './launchpad-utils';
import styles from './NativeLaunchpadPage.module.scss';

interface NativeCommandSearchProps {
  open: boolean;
  apps: NativeLaunchpadItem[];
  loading: boolean;
  error: boolean;
  onClose: () => void;
  onOpenApp: (app: NativeLaunchpadItem) => void;
  onOpenMessage?: (item: NotificationItem) => void;
}

const NativeCommandSearch: FC<NativeCommandSearchProps> = ({
  open,
  apps,
  loading,
  error,
  onClose,
  onOpenApp,
  onOpenMessage,
}) => {
  const t = useTranslate('NativeLaunchpad');
  const [query, setQuery] = useState('');
  const [messages, setMessages] = useState<{ query: string; userId: unknown; items: NotificationItem[] }>({
    query: '',
    userId: undefined,
    items: [],
  });
  const [messageLoading, setMessageLoading] = useState(false);
  const [messageError, setMessageError] = useState(false);
  const [retry, setRetry] = useState(0);
  const userId = useBaseStore((state) => state.currentUserInfo?.sub);
  const pendingDeletes = usePendingNotificationDeletes();
  const input = useRef<InputRef>(null);
  const rows = useRef<(HTMLButtonElement | null)[]>([]);
  const sequence = useRef(0);
  const results = useMemo(() => apps.filter((app) => matchesNativeApp(app, query)), [apps, query]);
  const keyword = query.trim();
  const matchingMessages =
    open && keyword && messages.query === keyword && messages.userId === userId
      ? messages.items.filter((item) => !pendingDeletes.includes(item.id))
      : [];

  useEffect(() => {
    const id = ++sequence.current;
    setMessageError(false);
    if (!open || !keyword || !onOpenMessage) {
      setMessageLoading(false);
      return;
    }
    setMessageLoading(true);
    const timer = window.setTimeout(async () => {
      try {
        const response = await getNotificationPage({ keyword, pageNo: 1, pageSize: 20 });
        if (sequence.current === id && useBaseStore.getState().currentUserInfo?.sub === userId)
          setMessages({ query: keyword, userId, items: response.data });
      } catch {
        if (sequence.current === id && useBaseStore.getState().currentUserInfo?.sub === userId) setMessageError(true);
      } finally {
        if (sequence.current === id) setMessageLoading(false);
      }
    }, 250);
    return () => {
      window.clearTimeout(timer);
      sequence.current++;
    };
  }, [open, keyword, onOpenMessage, retry, userId]);

  useEffect(() => {
    const changed = () => {
      if (open) setRetry((value) => value + 1);
    };
    window.addEventListener(NOTIFICATIONS_CHANGED_EVENT, changed);
    return () => window.removeEventListener(NOTIFICATIONS_CHANGED_EVENT, changed);
  }, [open]);

  const chooseApp = (app: NativeLaunchpadItem) => {
    onOpenApp(app);
    onClose();
  };
  const chooseMessage = (item: NotificationItem) => {
    onOpenMessage?.(item);
    onClose();
  };
  const count = results.length + matchingMessages.length;
  const move = (event: React.KeyboardEvent, index: number) => {
    if (!['ArrowDown', 'ArrowUp'].includes(event.key)) return;
    event.preventDefault();
    const next = index + (event.key === 'ArrowDown' ? 1 : -1);
    if (next < 0) input.current?.focus();
    else rows.current[Math.min(next, count - 1)]?.focus();
  };
  return (
    <Modal
      open={open}
      title={t('searchAllTitle')}
      footer={null}
      onCancel={onClose}
      width={560}
      afterOpenChange={(visible) => {
        if (visible) input.current?.focus();
        else setQuery('');
      }}
    >
      <Input
        ref={input}
        prefix={<Search size={18} />}
        allowClear
        maxLength={100}
        placeholder={t('searchAllPlaceholder')}
        aria-label={t('searchAllPlaceholder')}
        value={query}
        onChange={(event) => setQuery(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === 'ArrowDown') {
            event.preventDefault();
            rows.current[0]?.focus();
          }
          if (event.key === 'Enter' && !event.nativeEvent.isComposing) {
            if (results[0]) chooseApp(results[0]);
            else if (matchingMessages[0]) chooseMessage(matchingMessages[0]);
          }
        }}
      />
      <div className={styles['search-results']}>
        {loading && (
          <div className={styles['empty-state']}>
            <Spin />
          </div>
        )}
        {error && <Alert type="error" showIcon message={t('loadFailed')} />}
        {results.length > 0 && <h3 className={styles['search-group']}>{t('appsGroup')}</h3>}
        {results.map((app, index) => (
          <button
            key={app.appId}
            type="button"
            ref={(element) => {
              rows.current[index] = element;
            }}
            className={styles['search-result']}
            onClick={() => chooseApp(app)}
            onKeyDown={(event) => move(event, index)}
          >
            <span className={styles['result-icon']}>
              <AppIcon iconUrl={app.iconUrl || nativeAppAssetUrl(app.iconAssetId)} size={20} />
            </span>
            <span className={styles['result-text']}>
              <span>{app.name}</span>
              {app.description && <small>{app.description}</small>}
            </span>
            <ArrowRight size={16} />
          </button>
        ))}
        {onOpenMessage && keyword && (
          <>
            <h3 className={styles['search-group']}>{t('messagesGroup')}</h3>
            {messageLoading && <Spin size="small" />}
            {messageError && (
              <Alert
                type="error"
                showIcon
                message={t('messageSearchFailed')}
                action={
                  <Button size="small" onClick={() => setRetry((value) => value + 1)}>
                    {t('retry')}
                  </Button>
                }
              />
            )}
            {matchingMessages.map((item, index) => (
              <button
                key={item.id}
                type="button"
                ref={(element) => {
                  rows.current[results.length + index] = element;
                }}
                className={styles['search-result']}
                onClick={() => chooseMessage(item)}
                onKeyDown={(event) => move(event, results.length + index)}
              >
                <span className={styles['result-icon']}>
                  <Email size={20} />
                </span>
                <span className={styles['result-text']}>
                  <span>{item.title}</span>
                  <small>
                    {item.sourceName} · {item.content}
                  </small>
                </span>
                <ArrowRight size={16} />
              </button>
            ))}
          </>
        )}
        {!loading && !messageLoading && !error && !messageError && count === 0 && (
          <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('noSearchResults')} />
        )}
      </div>
      <div className={styles['search-hint']}>{t('searchHint')}</div>
    </Modal>
  );
};
export default NativeCommandSearch;
