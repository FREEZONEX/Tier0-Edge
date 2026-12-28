import { type FC, type KeyboardEvent, useEffect, useMemo, useRef, useState } from 'react';
import { ArrowRight, Close, Search } from '@carbon/icons-react';
import { Alert, Button, Input, Modal, Spin, type InputRef } from 'antd';
import type { NativeLaunchpadFolder, NativeLaunchpadItem } from '@/apis/core-api/native-launchpad';
import { nativeAppAssetUrl } from '@/apis/core-api/native-app';
import { getNotificationPage, type NotificationItem } from '@/apis/core-api/notifications';
import { usePendingNotificationDeletes } from '@/components/notification-center/notification-deletions';
import { NOTIFICATIONS_CHANGED_EVENT } from '@/components/notification-center/notification-events';
import { renderNotificationSourceIcon } from '@/components/notification-center/notification-source-icon';
import { formatNotificationSourceName } from '@/components/notification-center/notification-source-name';
import { formatNotificationPopoverTime } from '@/components/notification-center/notification-time';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import AppIcon from '../components/AppIcon';
import { matchesNativeApp } from './launchpad-utils';
import styles from './NativeCommandSearch.module.scss';

interface NativeCommandSearchProps {
  open: boolean;
  apps: NativeLaunchpadItem[];
  folders?: NativeLaunchpadFolder[];
  loading: boolean;
  error: boolean;
  onClose: () => void;
  onOpenApp: (app: NativeLaunchpadItem) => void;
  onOpenMessage?: (item: NotificationItem) => void;
}

const NativeCommandSearch: FC<NativeCommandSearchProps> = ({
  open,
  apps,
  folders,
  loading,
  error,
  onClose,
  onOpenApp,
  onOpenMessage,
}) => {
  const t = useTranslate('NativeLaunchpad');
  const translate = useTranslate();
  const userId = useBaseStore((state) => state.currentUserInfo?.sub);
  const [search, setSearch] = useState({ userId, value: '' });
  const [messages, setMessages] = useState<{
    keyword: string;
    userId: typeof userId;
    items: NotificationItem[];
    error?: boolean;
  }>();
  const [retry, setRetry] = useState(0);
  const pendingDeletes = usePendingNotificationDeletes();
  const input = useRef<InputRef>(null);
  const list = useRef<HTMLDivElement>(null);
  const sameUser = search.userId === userId;
  const query = sameUser ? search.value : '';
  const keyword = query.trim();
  const results = useMemo(
    () => (sameUser ? apps.filter((app) => matchesNativeApp(app, keyword)) : []),
    [apps, keyword, sameUser]
  );
  const folderNames = useMemo(() => {
    const names = new Map<string, string>();
    for (const folder of folders ?? []) {
      for (const appId of folder.appIds) names.set(appId, folder.name);
    }
    return names;
  }, [folders]);
  const searchMessages = Boolean(open && onOpenMessage && keyword);
  const current = searchMessages && messages?.keyword === keyword && messages.userId === userId ? messages : undefined;
  const matchingMessages = current?.items.filter((item) => !pendingDeletes.includes(item.id)) ?? [];
  const messageLoading = searchMessages && !current;
  const count = results.length + matchingMessages.length;
  const empty = !loading && !messageLoading && !error && !current?.error && count === 0;

  useEffect(() => {
    if (!searchMessages) return;
    let active = true;
    const timer = window.setTimeout(async () => {
      try {
        const response = await getNotificationPage({ keyword, pageNo: 1, pageSize: 20 });
        if (active && useBaseStore.getState().currentUserInfo?.sub === userId)
          setMessages({ keyword, userId, items: response.data });
      } catch {
        if (active && useBaseStore.getState().currentUserInfo?.sub === userId)
          setMessages({ keyword, userId, items: [], error: true });
      }
    }, 250);
    return () => {
      active = false;
      window.clearTimeout(timer);
    };
  }, [searchMessages, keyword, retry, userId]);

  useEffect(() => {
    if (!searchMessages) return;
    const changed = () => {
      setMessages(undefined);
      setRetry((value) => value + 1);
    };
    window.addEventListener(NOTIFICATIONS_CHANGED_EVENT, changed);
    return () => window.removeEventListener(NOTIFICATIONS_CHANGED_EVENT, changed);
  }, [searchMessages]);

  const chooseApp = (app: NativeLaunchpadItem) => {
    setSearch({ userId, value: '' });
    onOpenApp(app);
    onClose();
  };
  const chooseMessage = (item: NotificationItem) => {
    onOpenMessage?.(item);
    onClose();
  };
  const move = (event: KeyboardEvent) => {
    if (event.nativeEvent.isComposing || !count || !['ArrowDown', 'ArrowUp'].includes(event.key)) return;
    const rows = list.current?.querySelectorAll<HTMLButtonElement>('[data-result]');
    if (!rows?.length) return;
    event.preventDefault();
    const index = Array.from(rows).findIndex((row) => row === event.target);
    const step = event.key === 'ArrowDown' ? 1 : -1;
    const nextIndex = index < 0 ? (step > 0 ? 0 : rows.length - 1) : (index + step + rows.length) % rows.length;
    const next = rows[nextIndex];
    next.focus();
    next.scrollIntoView({ block: 'nearest' });
  };

  const pattern = useMemo(
    () => (keyword ? new RegExp('(' + keyword.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + ')', 'gi') : null),
    [keyword]
  );
  const highlight = (text: string) =>
    pattern ? text.split(pattern).map((part, index) => (index % 2 ? <mark key={index}>{part}</mark> : part)) : text;
  const excerpt = (text: string) => {
    const start = Math.max(0, text.toLowerCase().indexOf(keyword.toLowerCase()) - 24);
    const end = start + 100;
    return (
      <>
        {start > 0 && '…'}
        {highlight(text.slice(start, end))}
        {text.length > end && '…'}
      </>
    );
  };

  return (
    <Modal
      open={open}
      title={t('searchAllTitle')}
      footer={null}
      onCancel={onClose}
      closable={false}
      width={560}
      rootClassName={styles.layer}
      className={styles.dialog}
      afterOpenChange={(visible) => {
        if (!sameUser) setSearch({ userId, value: '' });
        if (visible) input.current?.focus();
        else setMessages(undefined);
      }}
    >
      <div className={styles.panel} data-empty={empty} onKeyDown={move}>
        <Input
          ref={input}
          prefix={<Search size={16} />}
          allowClear={{ clearIcon: <Close size={18} aria-label={translate('common.clearSearchInput')} /> }}
          className={styles.input}
          maxLength={100}
          autoComplete="off"
          placeholder={t('searchAllPlaceholder')}
          aria-label={t('searchAllPlaceholder')}
          value={query}
          onChange={(event) => {
            const value = event.target.value;
            if (keyword !== value.trim()) setMessages(undefined);
            setSearch({ userId, value });
          }}
          onKeyDown={(event) => {
            if (event.key !== 'Enter' || event.nativeEvent.isComposing) return;
            if (results[0]) chooseApp(results[0]);
            else if (matchingMessages[0]) chooseMessage(matchingMessages[0]);
          }}
        />
        <div ref={list} className={styles.results} aria-busy={loading || messageLoading}>
          {loading && <Spin />}
          {error && <Alert type="error" showIcon message={t('loadFailed')} />}
          {results.length > 0 && <h3>{t('appsGroup')}</h3>}
          {results.map((app) => (
            <button key={app.appId} type="button" data-result className={styles.result} onClick={() => chooseApp(app)}>
              <span className={styles.icon}>
                <AppIcon iconUrl={app.iconUrl || nativeAppAssetUrl(app.iconAssetId)} size={18} />
              </span>
              <span className={styles.text}>
                <span>{highlight(app.name)}</span>
                {keyword && <small>{folderNames.get(app.appId) || t('standaloneApp')}</small>}
              </span>
              <ArrowRight size={16} />
            </button>
          ))}
          {messageLoading && <Spin size="small" />}
          {current?.error && (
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
          {matchingMessages.length > 0 && <h3>{t('messagesGroup')}</h3>}
          {matchingMessages.map((item) => (
            <button
              key={item.id}
              type="button"
              data-result
              className={styles.message}
              onClick={() => chooseMessage(item)}
            >
              <span className={styles.icon}>{renderNotificationSourceIcon(item, 18)}</span>
              <span className={styles.text}>
                <small>
                  {[
                    formatNotificationSourceName(item, translate('notificationManage.sourcePlatform')),
                    formatNotificationPopoverTime(item.createdAt),
                  ]
                    .filter(Boolean)
                    .join(' · ')}
                </small>
                <span>{highlight(item.title)}</span>
                {item.content && <small className={styles.excerpt}>{excerpt(item.content)}</small>}
              </span>
              {!item.readAt && <span className={styles.unread} aria-hidden />}
            </button>
          ))}
          {empty && (
            <div className={styles.empty} role="status">
              <strong>{t(keyword ? 'noSearchResults' : 'noApps')}</strong>
              {keyword && <span>{translate('Launchpad.searchEmptyDescription')}</span>}
              {!keyword && onOpenMessage && <span>{t('searchAllPlaceholder')}</span>}
            </div>
          )}
        </div>
        <footer className={styles.hint}>{t('searchHint')}</footer>
      </div>
    </Modal>
  );
};
export default NativeCommandSearch;
