import type { ReactNode } from 'react';
import { Checkbox, Popover } from 'antd';
import { Columns3, Filter } from 'lucide-react';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import styles from './graph.module.scss';

interface Props<K extends string> {
  filterContent: ReactNode;
  activeFilterCount: number;
  columns: { key: K; visible: boolean; label: string }[];
  toggleCol: (key: K, checked: boolean) => void;
  isNonDefaultCols: boolean;
  canResetColumns: boolean;
  resetColumns: () => void;
}
export default function TagTableControls<K extends string>({
  filterContent,
  activeFilterCount,
  columns,
  toggleCol,
  isNonDefaultCols,
  canResetColumns,
  resetColumns,
}: Props<K>) {
  const t = useTranslate();
  const columnsContent = (
    <div className={styles.columnsPopover}>
      {columns.map(({ key, label, visible }) => (
        <Checkbox key={key} checked={visible} onChange={(e) => toggleCol(key, e.target.checked)}>
          {label}
        </Checkbox>
      ))}
      {canResetColumns && (
        <div className={styles.filterPopoverFooter}>
          <ComButton size="small" type="link" onClick={resetColumns}>
            {t('common.reset')}
          </ComButton>
        </div>
      )}
    </div>
  );

  return (
    <>
      <Popover trigger="click" placement="bottomLeft" content={filterContent}>
        <ComButton className={styles.filterTriggerBtn} data-active={activeFilterCount > 0} icon={<Filter size={16} />}>
          <span>{t('FlowTagTable.filter')}</span>
          {activeFilterCount > 0 && <span className={styles.filterBadge}>{activeFilterCount}</span>}
        </ComButton>
      </Popover>
      <Popover trigger="click" placement="bottomLeft" content={columnsContent}>
        <ComButton className={styles.filterTriggerBtn} data-active={isNonDefaultCols} icon={<Columns3 size={14} />}>
          <span>{t('FlowTagTable.columns')}</span>
        </ComButton>
      </Popover>
    </>
  );
}
