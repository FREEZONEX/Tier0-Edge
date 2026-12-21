import { Button, Popover } from 'antd';
import { ArrowDown, ArrowUp, SettingsAdjust } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import styles from './collection-detail.module.scss';

export default function SampleColumnOrder({
  columns,
  onChange,
}: {
  columns: { key: string; title: string }[];
  onChange: (keys: string[]) => void;
}) {
  const t = useTranslate();
  const move = (index: number, offset: number) => {
    const keys = columns.map((column) => column.key);
    const target = index + offset;
    [keys[index], keys[target]] = [keys[target], keys[index]];
    onChange(keys);
  };
  return (
    <Popover
      trigger="click"
      placement="bottomRight"
      title={t('UnsMeta.columnOrder')}
      content={
        <>
          <div className={styles['sample-column-list']}>
            {columns.map((column, index) => (
              <div key={column.key}>
                <span>{column.title}</span>
                <Button
                  type="text"
                  size="small"
                  icon={<ArrowUp />}
                  aria-label={t('UnsMeta.columnEarlier', { name: column.title })}
                  disabled={index === 0}
                  onClick={() => move(index, -1)}
                />
                <Button
                  type="text"
                  size="small"
                  icon={<ArrowDown />}
                  aria-label={t('UnsMeta.columnLater', { name: column.title })}
                  disabled={index === columns.length - 1}
                  onClick={() => move(index, 1)}
                />
              </div>
            ))}
          </div>
          <Button type="link" onClick={() => onChange([])}>
            {t('common.reset')}
          </Button>
        </>
      }
    >
      <Button icon={<SettingsAdjust />} aria-label={t('UnsMeta.columnOrder')} title={t('UnsMeta.columnOrder')} />
    </Popover>
  );
}
