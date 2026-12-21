import { Link, useSearchParams } from 'react-router';
import { formatTimestamp } from '@/utils/format';
import { Button, Dropdown, Empty, Flex, Input, Space, Spin, Select, Tooltip } from 'antd';
import {
  CheckCircle2,
  Circle,
  CircleAlert,
  CirclePause,
  ExternalLink,
  LoaderCircle,
  MoreHorizontal,
  Pencil,
  RotateCcw,
  Search,
  Play,
  Square,
  ScrollText,
  Shield,
  Trash2,
  Upload,
} from 'lucide-react';
import { nativeAppAssetUrl, nativeAppOpenUrl, type NativeAppInstallation } from '@/apis/core-api/native-app';
import ViewModeSegmented from '@/components/lucide-icon/ViewModeSegmented';
import ProTable from '@/components/pro-table';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import AppIcon from '@/pages/launchpad/components/AppIcon';
import empty from '@/assets/common/empty.svg';
import searchEmpty from '@/assets/common/search.svg';
import grid from '@/pages/launchpad/components/AppGrid.module.scss';
import card from '@/pages/launchpad/components/AppCard.module.scss';
import list from '@/pages/project/components/tabs-content/apps/index.module.scss';
import styles from './NativeAppPanel.module.scss';

const statuses = {
  running: [CheckCircle2, list.statusActive],
  starting: [LoaderCircle, list.statusDeploying],
  stopped: [CirclePause, list.statusInactive],
  failed: [CircleAlert, list.statusFailed],
} as const;

export function NativeAppStatus({
  status,
  importTruncated,
  compact = false,
}: {
  status: string;
  importTruncated?: boolean;
  compact?: boolean;
}) {
  const t = useTranslate();
  const [Icon, color] = statuses[status as keyof typeof statuses] || [Circle, styles.neutralStatus];
  return (
    <span className={`${list.tag} ${color} ${compact ? styles['compact-status'] : ''}`}>
      {compact ? <i aria-hidden /> : <Icon size={14} />}
      {t(`nativeApp.status.${status}`)}
      {importTruncated && (
        <Tooltip title={t('nativeApp.snapshotPartial')}>
          <CircleAlert size={14} aria-label={t('nativeApp.snapshotPartial')} />
        </Tooltip>
      )}
    </span>
  );
}

interface CatalogProps {
  apps: NativeAppInstallation[];
  view: string;
  onViewChange: (view: string) => void;
  search: string;
  onSearchChange: (search: string) => void;
  canManage: boolean;
  archived: boolean;
  launchpad: boolean;
  loading: boolean;
  busy: boolean;
  onEdit: (app: NativeAppInstallation) => void;
  onAccess: (app: NativeAppInstallation) => void;
  onRun: (app: NativeAppInstallation, action: 'start' | 'stop' | 'restart') => void;
  onLogs: (app: NativeAppInstallation) => void;
  onImport: (app: NativeAppInstallation) => void;
  onTrash: (app: NativeAppInstallation) => void;
  onPurge: (app: NativeAppInstallation) => void;
  onRestore: (app: NativeAppInstallation) => void;
  sort: 'updated' | 'name';
  onSortChange: (value: 'updated' | 'name') => void;
  onRefresh: () => void;
}

export default function NativeAppCatalog({
  apps,
  view,
  onViewChange,
  search,
  onSearchChange,
  canManage,
  archived,
  launchpad,
  loading,
  busy,
  onEdit,
  onAccess,
  onRun,
  onLogs,
  onImport,
  onTrash,
  onRestore,
  onPurge,
  onRefresh,
  sort,
  onSortChange,
}: CatalogProps) {
  const t = useTranslate();
  const [params, setParams] = useSearchParams();
  const keyword = search.trim().toLowerCase();
  const visible = apps.filter((app) => (app.name + ' ' + (app.description || '')).toLowerCase().includes(keyword));
  if (!launchpad && !archived) {
    visible.sort(
      (a, b) => (sort === 'updated' ? (b.updatedAt || 0) - (a.updatedAt || 0) : 0) || a.name.localeCompare(b.name)
    );
  }
  const emptyState = (
    <Empty
      image={<img src={keyword ? searchEmpty : empty} alt="" />}
      description={t(keyword ? 'Launchpad.searchEmptyTitle' : 'common.noData')}
    />
  );

  const detailParams = (app: NativeAppInstallation) => {
    const next = new URLSearchParams(params);
    next.set('appId', app.appId);
    next.delete('tab');
    return next;
  };
  const appName = (app: NativeAppInstallation, className: string) => {
    if (archived || (launchpad && !app.canOpen)) return <span className={className}>{app.name}</span>;
    if (launchpad)
      return (
        <a className={className} href={nativeAppOpenUrl(app)} target="_blank" rel="noopener noreferrer">
          {app.name}
        </a>
      );
    return (
      <Link className={className} to={{ search: detailParams(app).toString() }} title={app.name}>
        {app.name}
      </Link>
    );
  };

  const runtimeItems = (app: NativeAppInstallation) => {
    if (app.status === 'notInstalled')
      return [
        { key: 'import', icon: <Upload size={16} />, label: t('project.importApp'), onClick: () => onImport(app) },
      ];
    if (!hasPermission(ButtonPermission['uns.appManage'])) return [];
    const running = app.status === 'running';
    return [
      {
        key: 'toggle',
        icon: running ? <Square size={16} /> : <Play size={16} />,
        label: t(running ? 'nativeApp.stop' : 'nativeApp.start'),
        disabled: app.status === 'starting',
        onClick: () => onRun(app, running ? 'stop' : 'start'),
      },
      {
        key: 'restart',
        icon: <RotateCcw size={16} />,
        label: t('nativeApp.restart'),
        disabled: !running,
        onClick: () => onRun(app, 'restart'),
      },
      { key: 'update', icon: <Upload size={16} />, label: t('nativeApp.update'), onClick: () => onImport(app) },
      { key: 'logs', icon: <ScrollText size={16} />, label: t('nativeApp.logs'), onClick: () => onLogs(app) },
    ];
  };

  const actions = (app: NativeAppInstallation) => {
    if (archived) {
      return (
        <Space size={4}>
          {!app.purgePending && (
            <Button size="small" type="text" disabled={busy} onClick={() => onRestore(app)}>
              {t('nativeApp.restore')}
            </Button>
          )}
          <Button size="small" type="text" danger disabled={busy} onClick={() => onPurge(app)}>
            {t('nativeApp.purge')}
          </Button>
        </Space>
      );
    }
    if (!canManage)
      return (
        app.canOpen && (
          <a href={nativeAppOpenUrl(app)} target="_blank" rel="noopener noreferrer" aria-label={t('nativeApp.open')}>
            <ExternalLink size={16} />
          </a>
        )
      );
    return (
      <Dropdown
        trigger={['click']}
        placement="bottomRight"
        menu={{
          items: [
            ...(app.canOpen
              ? [
                  {
                    key: 'open',
                    icon: <ExternalLink size={16} />,
                    label: (
                      <a href={nativeAppOpenUrl(app)} target="_blank" rel="noopener noreferrer">
                        {t('nativeApp.open')}
                      </a>
                    ),
                  },
                ]
              : []),
            ...runtimeItems(app),
            { key: 'edit', icon: <Pencil size={16} />, label: t('common.edit'), onClick: () => onEdit(app) },
            { key: 'access', icon: <Shield size={16} />, label: t('nativeApp.access'), onClick: () => onAccess(app) },
            { type: 'divider' },
            {
              key: 'trash',
              icon: <Trash2 size={16} />,
              label: t('nativeApp.moveToTrash'),
              danger: true,
              onClick: () => onTrash(app),
            },
          ],
        }}
      >
        <Button
          type="text"
          size="small"
          disabled={busy}
          className={styles['more-trigger']}
          icon={<MoreHorizontal size={18} />}
          aria-label={t('common.more')}
        />
      </Dropdown>
    );
  };

  return (
    <div className={launchpad ? undefined : styles.catalog}>
      <div className={styles.toolbar}>
        <Input
          allowClear
          aria-label={t('common.search')}
          placeholder={t('common.searchPlaceholder')}
          prefix={<Search size={16} strokeWidth={1.75} />}
          value={search}
          onChange={(e) => onSearchChange(e.target.value)}
        />
        <Flex align="center" gap={8}>
          {!launchpad && !archived && (
            <Select
              aria-label={t('UnsIndex.slow.sort')}
              value={sort}
              onChange={onSortChange}
              options={[
                { value: 'updated', label: t('project.lastUpdated') },
                { value: 'name', label: t('common.name') },
              ]}
            />
          )}
          <ViewModeSegmented
            value={view}
            onChange={onViewChange}
            listTitle={t('nativeApp.listView')}
            cardTitle={t('nativeApp.gridView')}
          />
          <Tooltip title={t('common.refresh')}>
            <Button
              type="text"
              aria-label={t('common.refresh')}
              icon={<RotateCcw size={16} />}
              loading={loading}
              onClick={onRefresh}
            />
          </Tooltip>
        </Flex>
      </div>
      {view === 'card' ? (
        <Spin spinning={loading && visible.length === 0}>
          {visible.length ? (
            <div className={grid.appGrid}>
              {visible.map((app) => (
                <article key={app.appId} className={`${grid.appCard} ${card.appCard} ${styles.catalogCard}`}>
                  <div className={card.thumbnail}>
                    {canManage && !archived && <div className={styles.coverMenu}>{actions(app)}</div>}
                    {(app.coverUrl || nativeAppAssetUrl(app.coverAssetId)) && (
                      <img
                        className={styles['catalog-cover']}
                        src={app.coverUrl || nativeAppAssetUrl(app.coverAssetId)}
                        alt=""
                      />
                    )}
                    <span className={card.appIcon}>
                      <AppIcon
                        size={28}
                        iconUrl={app.iconUrl || nativeAppAssetUrl(app.iconAssetId)}
                        imgClassName={styles['catalog-icon']}
                      />
                    </span>
                  </div>
                  <div className={card.info}>
                    <div className={card.appName} title={app.name}>
                      {appName(app, styles.cardLink)}
                    </div>
                    {app.description && (
                      <span className={list.descriptionCell} title={app.description}>
                        {app.description}
                      </span>
                    )}
                    <div className={card.footer}>
                      <NativeAppStatus
                        status={app.status}
                        importTruncated={app.importTruncated}
                        compact={!launchpad && !archived}
                      />
                      {!launchpad && !archived && <span>{formatTimestamp(app.updatedAt, 'YYYY-MM-DD', true)}</span>}
                      {launchpad && app.version}
                      {archived && <div className={styles.cardActions}>{actions(app)}</div>}
                    </div>
                  </div>
                </article>
              ))}
            </div>
          ) : (
            emptyState
          )}
        </Spin>
      ) : (
        <ProTable
          rowKey="appId"
          rowNavigationIndicator={false}
          onRow={
            archived || launchpad
              ? undefined
              : (app) => ({
                  onClick: () => setParams(detailParams(app)),
                })
          }
          loading={loading}
          dataSource={visible}
          pagination={{ pageSize: 10, hideOnSinglePage: true }}
          scroll={{ x: 760 }}
          locale={{ emptyText: emptyState }}
          columns={[
            {
              title: t('common.name'),
              dataIndex: 'name',
              width: 220,
              sorter:
                archived || launchpad
                  ? (a: NativeAppInstallation, b: NativeAppInstallation) => a.name.localeCompare(b.name)
                  : undefined,
              render: (_, app: NativeAppInstallation) => (
                <div className={list.nameCell}>
                  <span className={list.nameIcon}>
                    <AppIcon
                      size={14}
                      iconUrl={app.iconUrl || nativeAppAssetUrl(app.iconAssetId)}
                      imgClassName={styles['catalog-icon']}
                    />
                  </span>
                  {appName(app, list.nameText)}
                </div>
              ),
            },
            {
              title: t('common.status'),
              dataIndex: 'status',
              width: 132,
              render: (status, app) => (
                <NativeAppStatus
                  status={status}
                  importTruncated={app.importTruncated}
                  compact={!launchpad && !archived}
                />
              ),
            },
            {
              title: t('project.lastUpdated'),
              dataIndex: 'updatedAt',
              width: 190,
              sorter: archived || launchpad ? (a, b) => (a.updatedAt || 0) - (b.updatedAt || 0) : undefined,
              render: (value) => formatTimestamp(value) || '—',
            },
            { title: t('nativeApp.version'), dataIndex: 'version', width: 100, render: (value) => value || '—' },
            {
              title: (
                <span className={archived || launchpad ? undefined : styles['visually-hidden']}>
                  {t('common.operation')}
                </span>
              ),
              align: 'right',
              key: 'action',
              width: archived ? 230 : 60,
              render: (_, app: NativeAppInstallation) => actions(app),
            },
          ]}
        />
      )}
    </div>
  );
}
