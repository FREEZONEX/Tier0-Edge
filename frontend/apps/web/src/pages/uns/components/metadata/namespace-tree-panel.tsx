import type { ComponentProps, ReactNode } from 'react';
import { Dropdown, Input, type MenuProps } from 'antd';
import { Add, OverflowMenuHorizontal, Renew, Search, WarningAlt } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import ProTree from '@/components/pro-tree';
import { useTranslate } from '@/hooks';
import registryStyles from '../source-stream/index.module.scss';
import styles from './index.module.scss';

export function NamespaceTreeEmpty({
  search,
  loading,
  failed,
  canWrite,
}: {
  search: string;
  loading: boolean;
  failed: boolean;
  canWrite: boolean;
}) {
  const t = useTranslate();
  if (loading || failed) return null;
  if (search.trim()) return <span>{t('NamespaceView.noMatch')}</span>;
  return (
    <div className={styles['tree-empty']}>
      <WarningAlt size={24} />
      <strong>{t('NamespaceView.treeEmptyTitle')}</strong>
      {canWrite && <span>{t('NamespaceView.treeEmpty')}</span>}
    </div>
  );
}

export default function NamespaceTreePanel({
  search,
  onSearchChange,
  loading,
  onRefresh,
  createMenu,
  createAuth,
  createDisabled,
  moreMenu,
  tree,
  beforeTree,
  footer,
  flow,
}: {
  search: string;
  onSearchChange: (value: string) => void;
  loading: boolean;
  onRefresh: () => void;
  createMenu?: MenuProps;
  createAuth?: string;
  createDisabled?: boolean;
  moreMenu?: MenuProps;
  tree?: ComponentProps<typeof ProTree>;
  beforeTree?: ReactNode;
  footer?: ReactNode;
  flow?: boolean;
}) {
  const t = useTranslate();
  return (
    <div className={registryStyles.sidebar}>
      <div className={styles['tree-toolbar']}>
        <Input
          allowClear
          prefix={<Search size={16} />}
          value={search}
          aria-label={t('SourceStream.search')}
          placeholder={t('NamespaceView.treeSearch')}
          onChange={(event) => onSearchChange(event.target.value)}
        />
        <ComButton
          type="text"
          size="small"
          icon={<Renew size={16} />}
          aria-label={t('UnsMeta.refresh')}
          loading={loading}
          onClick={onRefresh}
        />
        {createMenu && (
          <Dropdown trigger={['click']} menu={createMenu}>
            <ComButton
              type="text"
              size="small"
              auth={createAuth}
              icon={<Add size={16} />}
              aria-label={t('UnsMeta.create')}
              disabled={createDisabled}
            />
          </Dropdown>
        )}
        {moreMenu && (
          <Dropdown trigger={['click']} menu={moreMenu}>
            <ComButton
              type="text"
              size="small"
              icon={<OverflowMenuHorizontal size={16} />}
              aria-label={t('common.more')}
            />
          </Dropdown>
        )}
      </div>
      {beforeTree}
      {tree && (
        <div className={styles['namespace-tree']} data-connect-namespace={flow || undefined}>
          <ProTree height={0} wrapperStyle={{ padding: '0 16px' }} {...tree} />
        </div>
      )}
      {footer}
    </div>
  );
}
