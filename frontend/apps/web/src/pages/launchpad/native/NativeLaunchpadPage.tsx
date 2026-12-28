import { type FC, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import classNames from 'classnames';
import { useSearchParams } from 'react-router';
import { Undo2 } from 'lucide-react';
import { Checkmark, ChevronDown, Grid, Pin, Renew, Search, Time } from '@carbon/icons-react';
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
import { Alert, App, Button, Dropdown, Input, Spin } from 'antd';
import type { NotificationItem } from '@/apis/core-api/notifications';
import { nativeAppOpenUrl } from '@/apis/core-api/native-app';
import { recordNativeLaunchpadView, type NativeLaunchpadItem } from '@/apis/core-api/native-launchpad';
import ComButton from '@/components/com-button';
import { usePageIsShow, useUnActivate } from '@/contexts/tabs-lifecycle-context';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import AppIcon from '../components/AppIcon';
import NativeAppTile from './NativeAppTile';
import NativeFolderActions from './NativeFolderActions';
import { NativeFolderMenu } from './NativeFolderDialogs';
import { type LaunchpadEntry, entryKey, moveApps, rootEntries } from './launchpad-folders';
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
  const { apps, preferences, loading, saving, error, reload, togglePin, saveLayout } = useNativeLaunchpad();
  const isShow = usePageIsShow();
  const mounted = useRef(false);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  const [searchOpen, setSearchOpen] = useState(false);
  const [query, setQuery] = useState('');
  const [filter, setFilter] = useState<AppFilter>('all');
  const [params, setParams] = useSearchParams();
  const folderId = params.get('folderId');
  const [animate, setAnimate] = useState(false);
  const [selection, setSelection] = useState<{ scope: string | null; ids: string[] }>();
  const organizing = selection?.scope === folderId;
  const setOrganizing = (value: boolean) => setSelection(value ? { scope: folderId, ids: [] } : undefined);
  const changeFolder = (id?: string) => {
    const next = new URLSearchParams(params);
    if (id) next.set('folderId', id);
    else next.delete('folderId');
    setSelection(undefined);
    setAnimate(true);
    setFilter('all');
    setQuery('');
    setParams(next, { replace: !id });
  };
  const busy = loading || saving;
  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 8 } }),
    useSensor(KeyboardSensor, {
      coordinateGetter: sortableKeyboardCoordinates,
      keyboardCodes: { start: ['Space'], cancel: ['Escape'], end: ['Space', 'Enter'] },
    })
  );
  const pinnedIds = useMemo(() => new Set(preferences?.pinnedAppIds ?? []), [preferences]);
  const folders = preferences?.folders ?? [];
  const folder = folders.find((item) => item.id === folderId);
  const appsById = new Map(apps.map((app) => [app.appId, app]));
  const root = rootEntries(apps, folders);
  const members = folder?.appIds.flatMap((id) => appsById.get(id) ?? []) ?? [];
  const filtered = filter !== 'all' || !!query.trim();
  let entries: LaunchpadEntry[] = folderId ? members : root;
  if (filtered) {
    const matches = apps.filter(
      (app) =>
        matchesNativeApp(app, query) &&
        (filter === 'all' || (filter === 'pinned' ? pinnedIds.has(app.appId) : (app.lastOpenedAt ?? 0) > 0))
    );
    entries = filter === 'recent' ? matches.sort((a, b) => (b.lastOpenedAt ?? 0) - (a.lastOpenedAt ?? 0)) : matches;
  }
  const selectedIds = new Set(organizing ? selection.ids : []);
  const selected = entries.filter(
    (entry): entry is NativeLaunchpadItem => 'appId' in entry && selectedIds.has(entry.appId)
  );
  const toggleSelection = (id: string) => {
    if (!selectedIds.delete(id)) selectedIds.add(id);
    setSelection({ scope: folderId, ids: [...selectedIds] });
  };

  useEffect(() => {
    const open = () => {
      if (isShow?.current === false) return;
      setSelection(undefined);
      setSearchOpen(true);
    };
    const keydown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.isComposing || isShow?.current === false) return;
      if (event.target instanceof Element && event.target.closest('[role="dialog"]')) return;
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault();
        open();
      }
      if (event.key === 'Escape') setSelection(undefined);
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
      setSelection(undefined);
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
    if (!over || active.id === over.id || busy || !organizing || !preferences) return;
    const from = entries.findIndex((item) => entryKey(item) === active.id);
    const to = entries.findIndex((item) => entryKey(item) === over.id);
    if (from < 0 || to < 0) return;
    const next = folder
      ? root.map((item) => (item === folder ? { ...folder, appIds: arrayMove(folder.appIds, from, to) } : item))
      : arrayMove(root, from, to);
    void saveLayout(next, preferences.revision, true);
  };
  const dragLabel = (id: string | number) => entries.find((item) => entryKey(item) === id)?.name ?? '';
  const canOrganize = !error && entries.length > 0 && !filtered;
  const returnHome = () => changeFolder();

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
        <h2 key={folderId ?? 'root'} className={classNames(styles['section-title'], animate && styles.enter)}>
          {folderId ? (
            <>
              <Button
                type="text"
                size="small"
                aria-label={t('backToApps')}
                title={t('backToApps')}
                icon={<Undo2 size={16} strokeWidth={1.5} />}
                onClick={returnHome}
              />
              <span title={folder?.name}>{folder?.name}</span>
            </>
          ) : (
            <Dropdown
              trigger={['click']}
              disabled={organizing}
              menu={{
                selectable: true,
                selectedKeys: [filter],
                items: [
                  { key: 'all', label: t('all'), icon: <Grid size={16} /> },
                  { key: 'pinned', label: t('pinned'), icon: <Pin size={16} /> },
                  { key: 'recent', label: t('recent'), icon: <Time size={16} /> },
                  { type: 'divider' },
                  { key: 'refresh', label: t('refresh'), icon: <Renew size={16} />, disabled: busy },
                ],
                onClick: ({ key }) => {
                  if (key === 'refresh') void reload();
                  else if (key === 'all' || key === 'pinned' || key === 'recent') setFilter(key);
                },
              }}
            >
              <button type="button" className={styles['filter-trigger']} disabled={organizing}>
                {t(filter === 'all' ? 'myApps' : filter)}
                {!organizing && <ChevronDown size={16} />}
              </button>
            </Dropdown>
          )}
        </h2>
        <div className={styles['header-actions']}>
          {saving && (
            <span role="status" className={styles['save-state']}>
              {t('saving')}
            </span>
          )}
          {canOrganize && (
            <Button
              size="small"
              type="text"
              className={styles.organize}
              disabled={busy}
              aria-pressed={organizing}
              icon={organizing ? <Checkmark size={16} /> : <Grid size={16} />}
              onClick={() => setOrganizing(!organizing)}
            >
              {t(organizing ? 'done' : 'organize')}
            </Button>
          )}
          {folder && preferences && !organizing && (
            <NativeFolderMenu
              folders={folders}
              folder={folder}
              onRename={async (name) => {
                const renamed = root.map((item) => (item === folder ? { ...folder, name } : item));
                if (!(await saveLayout(renamed, preferences.revision))) return false;
                void message.success(t('folderRenamed'));
                return true;
              }}
              onDelete={async () => {
                if (!(await saveLayout(moveApps(root, members), preferences.revision))) return false;
                returnHome();
                void message.success(t('folderDeleted'));
                return true;
              }}
            />
          )}
        </div>
      </div>
      {organizing && canOrganize && preferences && (
        <NativeFolderActions
          root={root}
          folder={folder}
          folders={folders}
          selected={selected}
          busy={busy}
          revision={preferences.revision}
          saveLayout={saveLayout}
          clearSelection={() => setOrganizing(true)}
          returnHome={returnHome}
        />
      )}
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
      ) : !entries.length ? (
        <div className={styles['empty-state']}>
          <span className={styles['empty-icon']}>
            <AppIcon size={28} />
          </span>
          {t(
            folderId && !folder
              ? 'folderNotFound'
              : query.trim()
                ? 'noResults'
                : filter === 'pinned'
                  ? 'noPinned'
                  : filter === 'recent'
                    ? 'noRecent'
                    : 'noApps'
          )}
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
          <SortableContext items={entries.map(entryKey)} strategy={rectSortingStrategy}>
            <div key={folderId ?? 'root'} className={classNames(styles['app-grid'], animate && styles.enter)}>
              {entries.map((entry) => (
                <NativeAppTile
                  key={entryKey(entry)}
                  entry={entry}
                  appsById={appsById}
                  selected={'appId' in entry && selectedIds.has(entry.appId)}
                  pinned={'appId' in entry && pinnedIds.has(entry.appId)}
                  organizing={organizing && canOrganize}
                  busy={busy}
                  onOrganize={canOrganize ? () => setOrganizing(true) : undefined}
                  onOpen={() => ('appId' in entry ? openApp(entry) : changeFolder(entry.id))}
                  onSelect={() => 'appId' in entry && toggleSelection(entry.appId)}
                  onPin={(id) => void togglePin(id)}
                />
              ))}
            </div>
          </SortableContext>
        </DndContext>
      )}
      <NativeCommandSearch
        open={searchOpen}
        apps={error || busy ? [] : apps}
        folders={folders}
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
