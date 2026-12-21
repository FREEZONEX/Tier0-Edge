import { type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { Fragment, useState, type ReactNode, type CSSProperties } from 'react';
import { Checkbox, Empty, Pagination, Spin } from 'antd';
import { ChevronDown, ChevronRight, ArrowDown, ArrowUp } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import ColumnResizeHandle from '@/components/pro-table/ColumnResizeHandle';
import styles from './connect-list.module.scss';

export type ConnectColumn<T> = {
  key?: string;
  dataIndex?: keyof T;
  title: ReactNode;
  width?: number;
  track?: string;
  align?: 'left' | 'right' | 'center';
  sortable?: boolean;
  render?: (value: never, row: T) => ReactNode;
};
// Port of Cloud ConnectGroupTable: one header, collapsible page-local groups, resizable columns.
export default function ConnectList<T extends { id: RuntimeInt64; name: string; updatedAt?: string | number }>({
  rows,
  columns,
  loading,
  groupBy,
  groupLabel,
  sort,
  onSort,
  cards,
  activeId,
  onOpen,
  pagination,
  empty,
  selection,
  footer,
}: {
  rows: T[];
  columns: ConnectColumn<T>[];
  loading: boolean;
  groupBy?: (row: T) => string;
  groupLabel?: (key: string) => string;
  sort?: { key: string; desc: boolean };
  onSort: (sort: { key: string; desc: boolean }) => void;
  cards?: boolean;
  activeId?: RuntimeInt64;
  onOpen: (row: T) => void;
  pagination: { page: number; pageSize: number; total: number; onChange: (page: number, size: number) => void };
  empty: ReactNode;
  selection?: { ids: RuntimeInt64[]; disabled: boolean; canSelect?: (row: T) => boolean; onChange: (ids: RuntimeInt64[]) => void };
  footer?: ReactNode;
}) {
  const t = useTranslate();
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({});
  const [widths, setWidths] = useState<Record<number, number>>({});
  const groups = new Map<string, T[]>();
  rows.forEach((row) => {
    const key = groupBy?.(row) ?? '';
    const group = groups.get(key);
    if (group) group.push(row);
    else groups.set(key, [row]);
  });
  const cell = (column: ConnectColumn<T>, row: T) =>
    column.render
      ? column.render((column.dataIndex ? row[column.dataIndex] : undefined) as never, row)
      : String(column.dataIndex ? (row[column.dataIndex] ?? '—') : '');
  const tracks = columns
    .map((column, index) =>
      widths[index]
        ? `${widths[index]}px`
        : column.track
          ? column.track
          : index === 0
            ? 'minmax(210px, 1.6fr)'
            : index === columns.length - 1
              ? '48px'
              : `minmax(110px, ${(column.width || 150) / 180}fr)`
    )
    .join(' ');
  const grid: CSSProperties = { gridTemplateColumns: selection ? `40px ${tracks}` : tracks };
  const selectableRows = selection?.canSelect ? rows.filter(selection.canSelect) : rows;
  const selectedCount = selection ? selectableRows.filter((row) => selection.ids.includes(row.id)).length : 0;
  const selectPage = selection && (
    <Checkbox
      aria-label={t('fleet.resourceBulk.selectPage')}
      checked={selectedCount > 0 && selectedCount === selectableRows.length}
      indeterminate={selectedCount > 0 && selectedCount < selectableRows.length}
      disabled={selection.disabled || !selectableRows.length}
      onChange={({ target }) => selection.onChange(target.checked ? selectableRows.map(({ id }) => id) : [])}
    >
      {cards && t('fleet.resourceBulk.selectPage')}
    </Checkbox>
  );
  const rowCheckbox = (row: T) =>
    selection && (
      <div role={cards ? undefined : 'cell'} className={styles.selectRow} onClick={(event) => event.stopPropagation()}>
        <Checkbox
          aria-label={t('fleet.resourceBulk.selectRow', { name: row.name })}
          checked={selection.ids.includes(row.id)}
          disabled={selection.disabled || selection.canSelect?.(row) === false}
          onChange={({ target }) =>
            selection.onChange(
              target.checked ? [...selection.ids, row.id] : selection.ids.filter((id) => id !== row.id)
            )
          }
        />
      </div>
    );
  const resize = (index: number, width: number, cell: HTMLElement) => {
    const adjacent = cell.nextElementSibling;
    if (!adjacent) return;
    const total = cell.getBoundingClientRect().width + adjacent.getBoundingClientRect().width;
    setWidths((previous) => ({ ...previous, [index]: width, [index + 1]: total - width }));
  };
  return (
    <Spin spinning={loading}>
      <div className={styles.viewport}>
        {!rows.length ? (
          <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={empty} />
        ) : (
          <div role={cards ? undefined : 'table'} className={cards ? styles.cards : styles.table}>
            {cards && selectPage}
            {!cards && (
              <div role="row" className={styles.heading} style={grid}>
                {selection && <div role="columnheader">{selectPage}</div>}
                {columns.map((column, index) => {
                  const key = String(column.key ?? column.dataIndex);
                  const sortable = column.sortable ?? Boolean(column.title);
                  const active = sort?.key === key;
                  const alignClass =
                    column.align === 'right'
                      ? styles.alignRight
                      : column.align === 'center'
                        ? styles.alignCenter
                        : undefined;
                  return (
                    <div
                      role="columnheader"
                      key={key}
                      className={alignClass}
                      aria-sort={active ? (sort.desc ? 'descending' : 'ascending') : undefined}
                    >
                      {sortable ? (
                        <button
                          onClick={() =>
                            onSort({
                              key,
                              desc: active ? !sort.desc : key === 'updatedAt' || key === 'failures24h',
                            })
                          }
                        >
                          {column.title}
                          {(active ? sort.desc : key === 'updatedAt' || key === 'failures24h') ? (
                            <ArrowDown size={12} />
                          ) : (
                            <ArrowUp size={12} />
                          )}
                        </button>
                      ) : (
                        column.title
                      )}
                      {index < columns.length - 1 && (
                        <ColumnResizeHandle
                          label={String(column.title)}
                          minWidth={index ? 90 : 180}
                          maxWidth={(cell) => {
                            const adjacent = cell.nextElementSibling!.getBoundingClientRect().width;
                            const min = index + 1 === columns.length - 1 ? 48 : 90;
                            return cell.getBoundingClientRect().width + Math.max(0, adjacent - min);
                          }}
                          onResize={(width, cell) => resize(index, width, cell)}
                          onReset={() =>
                            setWidths((previous) => {
                              const next = { ...previous };
                              delete next[index];
                              delete next[index + 1];
                              return next;
                            })
                          }
                        />
                      )}
                    </div>
                  );
                })}
              </div>
            )}
            {[...groups].map(([key, items]) => (
              <Fragment key={key}>
                {key && (
                  <button
                    className={styles.group}
                    aria-expanded={!collapsed[key]}
                    onClick={() => setCollapsed((previous) => ({ ...previous, [key]: !previous[key] }))}
                  >
                    {collapsed[key] ? <ChevronRight size={14} /> : <ChevronDown size={14} />}
                    <span>{groupLabel?.(key) ?? key}</span>
                    <small>{items.length}</small>
                  </button>
                )}
                {(!key || !collapsed[key]) && (
                  <div role={cards ? undefined : 'rowgroup'} className={cards ? styles['card-grid'] : undefined}>
                    {items.map((row) => (
                      <div
                        role={cards ? 'article' : 'row'}
                        key={row.id}
                        className={`${cards ? styles.card : styles.row} ${row.id === activeId ? styles.active : ''}`}
                        style={cards ? undefined : grid}
                        onClick={() => onOpen(row)}
                      >
                        {!cards && rowCheckbox(row)}
                        {columns.map((column, index) => {
                          const cellClass = [
                            index === columns.length - 1 ? styles.actions : '',
                            column.align === 'right'
                              ? styles.alignRight
                              : column.align === 'center'
                                ? styles.alignCenter
                                : '',
                          ]
                            .filter(Boolean)
                            .join(' ');
                          return (
                            <div
                              role={cards ? undefined : 'cell'}
                              className={cellClass || undefined}
                              key={index}
                              onClick={index === columns.length - 1 ? (event) => event.stopPropagation() : undefined}
                            >
                              {cell(column, row)}
                            </div>
                          );
                        })}
                        {cards && rowCheckbox(row)}
                      </div>
                    ))}
                  </div>
                )}
              </Fragment>
            ))}
          </div>
        )}
      </div>
      <div className={footer ? styles.footerBar : styles.pagination}>
        {footer && <div className={styles.footerSlot}>{footer}</div>}
        <Pagination
          size="small"
          current={pagination.page}
          pageSize={pagination.pageSize}
          total={pagination.total}
          onChange={pagination.onChange}
          showSizeChanger={false}
          hideOnSinglePage
          aria-label={t('ConnectList.pagination')}
        />
      </div>
    </Spin>
  );
}
