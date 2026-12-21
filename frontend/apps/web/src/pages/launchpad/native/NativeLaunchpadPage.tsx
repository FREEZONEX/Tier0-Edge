import { type FC, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Checkmark, Grid, Renew, Search } from '@carbon/icons-react';
import {
  closestCenter,
  DndContext,
  KeyboardSensor,
  PointerSensor,
  useSensor,
  useSensors,
  type DragEndEvent,
} from '@dnd-kit/core';
import { arrayMove, rectSortingStrategy, SortableContext, sortableKeyboardCoordinates } from '@dnd-kit/sortable';
import { Alert, App, Empty, Input, Segmented, Spin } from 'antd';
import type { NotificationItem } from '@/apis/core-api/notifications';
import { nativeAppOpenUrl } from '@/apis/core-api/native-app';
import { recordNativeLaunchpadView, type NativeLaunchpadItem } from '@/apis/core-api/native-launchpad';
import ComButton from '@/components/com-button';
import { usePageIsShow, useUnActivate } from '@/contexts/tabs-lifecycle-context';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import NativeAppTile from './NativeAppTile';
import NativeCommandSearch from './NativeCommandSearch';
import {
  matchesNativeApp,
  NATIVE_LAUNCHPAD_SEARCH_EVENT,
  openNativeAppWindow,
  safeNativeAppUrl,
} from './launchpad-utils';
import { useNativeLaunchpad } from './useNativeLaunchpad';
import styles from './NativeLaunchpadPage.module.scss';

export interface NativeLaunchpadPageProps {
  /** 覆盖打开行为时，访问记录由调用方负责。 */
  onOpenApp?: (app: NativeLaunchpadItem) => void;
  /** 父级有搜索入口时隐藏本地搜索栏；桌面筛选、整理仍保留。 */
  hideToolbar?: boolean;
  onOpenMessage?: (item: NotificationItem) => void;
}

type AppFilter = 'all' | 'pinned' | 'recent';

export const NativeLaunchpadPage: FC<NativeLaunchpadPageProps> = ({
  onOpenApp,
  onOpenMessage,
  hideToolbar = false,
}) => {
  const t = useTranslate('NativeLaunchpad');
  const { message } = App.useApp();
  const { apps, preferences, loading, saving, error, reload, togglePin, reorder } = useNativeLaunchpad();
  const isShow = usePageIsShow();
  const mounted = useRef(false);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  const [query, setQuery] = useState('');
  const [filter, setFilter] = useState<AppFilter>('all');
  const [organizing, setOrganizing] = useState(false);
  const [searchOpen, setSearchOpen] = useState(false);
  const busy = loading || saving;
  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 8 } }),
    useSensor(KeyboardSensor, { coordinateGetter: sortableKeyboardCoordinates })
  );
  const pinnedIds = useMemo(() => new Set(preferences?.pinnedAppIds ?? []), [preferences]);
  const visibleApps = useMemo(() => {
    const selected = apps.filter(
      (app) =>
        matchesNativeApp(app, query) &&
        (filter === 'all' || (filter === 'pinned' ? pinnedIds.has(app.appId) : (app.lastOpenedAt ?? 0) > 0))
    );
    return filter === 'recent' ? selected.sort((a, b) => (b.lastOpenedAt ?? 0) - (a.lastOpenedAt ?? 0)) : selected;
  }, [apps, query, filter, pinnedIds]);

  useEffect(() => {
    const open = () => {
      if (isShow?.current === false) return;
      setSearchOpen(true);
    };
    const keydown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.isComposing || isShow?.current === false) return;
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault();
        open();
      }
      if (event.key === 'Escape') setOrganizing(false);
    };
    window.addEventListener(NATIVE_LAUNCHPAD_SEARCH_EVENT, open);
    window.addEventListener('keydown', keydown);
    return () => {
      window.removeEventListener(NATIVE_LAUNCHPAD_SEARCH_EVENT, open);
      window.removeEventListener('keydown', keydown);
    };
  }, [isShow]);
  useUnActivate(
    useCallback(() => {
      setSearchOpen(false);
      setOrganizing(false);
    }, [])
  );

  const openApp = (app: NativeLaunchpadItem) => {
    if (busy || error) return;
    if (onOpenApp) {
      onOpenApp(app);
      return;
    }
    const url = safeNativeAppUrl(nativeAppOpenUrl(app), window.location.origin);
    if (!url) {
      void message.error(t('openFailed'));
      return;
    }
    if (!openNativeAppWindow(url)) {
      void message.error(t('popupBlocked'));
      return;
    }
    const openedBy = useBaseStore.getState().currentUserInfo?.sub;
    const isCurrentSession = () => mounted.current && useBaseStore.getState().currentUserInfo?.sub === openedBy;
    void recordNativeLaunchpadView(app.appId)
      .then(() => {
        if (isCurrentSession()) void reload();
      })
      .catch(() => {
        if (!isCurrentSession()) return;
        void message.error(t('viewFailed'));
        void reload();
      });
  };

  const onDragEnd = ({ active, over }: DragEndEvent) => {
    if (!over || active.id === over.id || busy || !organizing) return;
    const from = apps.findIndex((app) => app.appId === active.id);
    const to = apps.findIndex((app) => app.appId === over.id);
    if (from >= 0 && to >= 0) void reorder(arrayMove(apps, from, to).map((app) => app.appId));
  };
  const dragLabel = (id: string | number) => apps.find((app) => app.appId === id)?.name ?? '';
  const canOrganize = !busy && !error && apps.length > 0 && filter === 'all' && !query.trim();

  return (
    <section className={styles.page} aria-label={t('myApps')} aria-busy={busy}>
      {!hideToolbar && (
        <div className={styles.toolbar}>
          <Input
            value={query}
            onChange={(event) => {
              setQuery(event.target.value);
              setOrganizing(false);
            }}
            prefix={<Search size={18} />}
            allowClear
            placeholder={t('searchPlaceholder')}
            aria-label={t('searchPlaceholder')}
            className={styles['search-input']}
          />
          <ComButton icon={<Search size={16} />} onClick={() => setSearchOpen(true)}>
            {t('quickSearch')}
          </ComButton>
        </div>
      )}
      <div className={styles['section-header']}>
        <h2 className={styles['section-title']}>{t('myApps')}</h2>
        <div className={styles['header-actions']}>
          {saving && (
            <span role="status" className={styles['save-state']}>
              {t('saving')}
            </span>
          )}
          <ComButton
            size="small"
            type={organizing ? 'primary' : 'text'}
            icon={organizing ? <Checkmark size={16} /> : <Grid size={16} />}
            disabled={!organizing && !canOrganize}
            onClick={() => setOrganizing(!organizing)}
          >
            {t(organizing ? 'done' : 'organize')}
          </ComButton>
        </div>
      </div>
      <div className={styles['filter-bar']}>
        <Segmented<AppFilter>
          size="small"
          value={filter}
          onChange={(value) => {
            setFilter(value);
            setOrganizing(false);
          }}
          options={[
            { value: 'all', label: t('all') },
            { value: 'pinned', label: t('pinned') },
            { value: 'recent', label: t('recent') },
          ]}
        />
        <ComButton
          type="text"
          size="small"
          icon={<Renew size={16} />}
          aria-label={t('refresh')}
          title={t('refresh')}
          disabled={busy}
          onClick={reload}
        />
      </div>
      {error ? (
        <Alert
          type="error"
          showIcon
          message={t('loadFailed')}
          action={
            <ComButton size="small" onClick={reload}>
              {t('retry')}
            </ComButton>
          }
        />
      ) : loading && !preferences ? (
        <div className={styles['empty-state']}>
          <Spin size="large" />
        </div>
      ) : !visibleApps.length ? (
        <div className={styles['empty-state']}>
          <Empty
            image={Empty.PRESENTED_IMAGE_SIMPLE}
            description={t(
              query.trim()
                ? 'noResults'
                : filter === 'pinned'
                  ? 'noPinned'
                  : filter === 'recent'
                    ? 'noRecent'
                    : 'noApps'
            )}
          />
        </div>
      ) : (
        <DndContext
          sensors={sensors}
          collisionDetection={closestCenter}
          onDragEnd={onDragEnd}
          accessibility={{
            screenReaderInstructions: { draggable: t('dragInstructions') },
            announcements: {
              onDragStart: ({ active }) => t('dragStart', { name: dragLabel(active.id) }),
              onDragOver: ({ over }) => (over ? t('dragOver', { name: dragLabel(over.id) }) : undefined),
              onDragEnd: () => t('dragEnd'),
              onDragCancel: () => t('dragCancel'),
            },
          }}
        >
          <SortableContext items={visibleApps.map((app) => app.appId)} strategy={rectSortingStrategy}>
            <div className={styles['app-grid']}>
              {visibleApps.map((app) => (
                <NativeAppTile
                  key={app.appId}
                  app={app}
                  pinned={pinnedIds.has(app.appId)}
                  organizing={organizing && canOrganize}
                  busy={busy}
                  onOpen={openApp}
                  onPin={(id) => void togglePin(id)}
                />
              ))}
            </div>
          </SortableContext>
        </DndContext>
      )}
      {organizing && <p className={styles['organize-hint']}>{t('organizeHint')}</p>}
      <NativeCommandSearch
        open={searchOpen}
        apps={error || busy ? [] : apps}
        loading={busy}
        error={error}
        onClose={() => setSearchOpen(false)}
        onOpenApp={openApp}
        onOpenMessage={onOpenMessage}
      />
    </section>
  );
};

export default NativeLaunchpadPage;
