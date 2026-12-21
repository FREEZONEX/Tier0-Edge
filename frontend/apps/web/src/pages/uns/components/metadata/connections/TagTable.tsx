import type { PointerEventHandler, ReactNode } from 'react';
import { Spin, Tooltip } from 'antd';
import { ChevronRight } from 'lucide-react';
import { useTranslate } from '@/hooks';
import {
  formatCompactTime,
  formatMqttContainer,
  formatTagPrimaryLabel,
  formatTagValue,
  type TagLiveValue,
} from './flow-tag-values';
import styles from './graph.module.scss';

export interface TagColumn<Row> {
  key: string;
  label: string;
  header?: ReactNode;
  alignEnd?: boolean;
  width?: number;
  onResize?: PointerEventHandler<HTMLSpanElement>;
  resizing?: boolean;
  render: (row: Row) => ReactNode;
}

export default function TagTable<Row>({
  rows,
  rowKey,
  columns,
  selected,
  onSelect,
  className,
  width,
  onResetWidths,
}: {
  rows: Row[];
  rowKey: (row: Row) => string;
  columns: TagColumn<Row>[];
  selected?: Row;
  onSelect?: (row: Row) => void;
  className?: string;
  width?: number;
  onResetWidths?: () => void;
}) {
  return (
    <table
      className={[styles.tagTable, className].filter(Boolean).join(' ')}
      style={width ? { width, minWidth: '100%' } : undefined}
    >
      <colgroup>
        {columns.map((col) => (
          <col key={col.key} style={col.width ? { width: col.width } : undefined} />
        ))}
      </colgroup>
      <thead>
        <tr>
          {columns.map((col) => (
            <th
              key={col.key}
              scope="col"
              data-col-key={col.key}
              className={col.alignEnd ? styles.actionCol : col.header ? undefined : styles.resizableTh}
            >
              {col.header ?? <span className={styles.thLabel}>{col.label}</span>}
              {col.onResize && (
                <span
                  role="separator"
                  aria-orientation="vertical"
                  aria-label={col.label}
                  className={styles.colResizer}
                  data-resizing={col.resizing}
                  onPointerDown={col.onResize}
                  onDoubleClick={onResetWidths}
                />
              )}
            </th>
          ))}
        </tr>
      </thead>
      <tbody>
        {rows.map((row) => {
          const key = rowKey(row);
          return (
            <tr
              key={key}
              data-row-key={key}
              data-selected={onSelect ? selected === row : undefined}
              onClick={onSelect ? () => onSelect(row) : undefined}
            >
              {columns.map((col) => (
                <td key={col.key} className={col.alignEnd ? styles.actionCol : undefined}>
                  {col.render(row)}
                </td>
              ))}
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

export function TagIdentity({
  name,
  tagCode,
  protocol,
  details,
  id,
  onSelect,
  selected,
}: {
  name: string;
  tagCode: string;
  protocol?: string;
  details: (string | undefined)[];
  id?: string;
  onSelect?: () => void;
  selected?: boolean;
}) {
  const { primary, secondaryCode } = formatTagPrimaryLabel({ name, tagCode });
  const title =
    id && id !== primary ? `${primary} (${id})` : secondaryCode ? `${primary} (${secondaryCode})` : tagCode || primary;
  const address = details.filter(Boolean).join(' · ');
  return (
    <div className={styles.tagIdentityCell}>
      <div className={styles.tagPrimaryLine}>
        {onSelect ? (
          <button
            type="button"
            className={styles.tagPrimaryName}
            title={title}
            aria-pressed={selected}
            onClick={(event) => {
              event.stopPropagation();
              onSelect();
            }}
          >
            {primary}
          </button>
        ) : (
          <span className={styles.tagPrimaryName} title={title}>
            {primary}
          </span>
        )}
        {secondaryCode && (
          <code className={styles.tagInlineCode} title={secondaryCode}>
            {secondaryCode}
          </code>
        )}
      </div>
      {(protocol || address) && (
        <div className={styles.tagSubLine} title={[protocol, address].filter(Boolean).join(' · ')}>
          {protocol && <span className={styles.protoChip}>{protocol}</span>}
          {address && <span className={styles.addrText}>{address}</span>}
        </div>
      )}
    </div>
  );
}

type Reading = Pick<TagLiveValue, 'value' | 'unit' | 'updatedAt' | 'quality' | 'error'>;
export function TagReading({
  reading,
  loading,
  onInspect,
  action,
}: {
  reading?: Reading;
  loading?: boolean;
  onInspect?: () => void;
  action?: ReactNode;
}) {
  const t = useTranslate('FlowTagTable');
  const value = reading?.value;
  const inspectPayload = onInspect && value !== null && typeof value === 'object';
  const fullValue = inspectPayload
    ? undefined
    : typeof value === 'object' && value !== null
      ? JSON.stringify(value)
      : value == null
        ? undefined
        : String(value);
  const timestamp = reading?.updatedAt;
  const time = formatCompactTime(timestamp);
  const sampleDate = time && timestamp !== undefined ? new Date(timestamp) : undefined;
  const title =
    [
      fullValue === undefined ? undefined : [fullValue, reading?.unit].filter(Boolean).join(' '),
      reading?.quality,
      reading?.error,
      sampleDate?.toLocaleString(),
    ]
      .filter(Boolean)
      .join(' · ') || (value == null ? t('noValueYet') : undefined);
  return (
    <div className={styles.valueCellWrap}>
      {loading ? (
        <Spin size="small" />
      ) : (
        <Tooltip title={title} placement="topLeft">
          <div className={styles.tagValueCell}>
            {inspectPayload ? (
              <button type="button" className={styles.payloadButton} onClick={onInspect}>
                <code>{formatMqttContainer(value)}</code>
                <ChevronRight size={14} aria-hidden />
              </button>
            ) : value != null ? (
              <div className={styles.tagValuePrimary}>
                <span className={styles.tagValueNum}>{formatTagValue(value)}</span>
                {reading?.unit && <span className={styles.tagValueUnit}>{reading.unit}</span>}
              </div>
            ) : (
              <span className={styles.emptyDash}>—</span>
            )}
            {sampleDate && (
              <time className={styles.tagValueMeta} dateTime={sampleDate.toISOString()}>
                {time}
              </time>
            )}
          </div>
        </Tooltip>
      )}
      {action}
    </div>
  );
}
