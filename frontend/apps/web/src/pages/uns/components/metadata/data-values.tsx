import { Tag } from 'antd';
import dayjs from 'dayjs';
import ProTable from '@/components/pro-table';
import { useTranslate } from '@/hooks';
import type { MetaDocument, MetaSchema, UnsRecord } from '@/apis/core-api/uns-metadata';
import { shortModbusReading } from './modbus-reading';
import styles from './index.module.scss';

export const displayValue = (value: unknown) =>
  value === undefined ? '—' : typeof value === 'string' ? value : JSON.stringify(value);
export const displayTime = (value?: number) => (value ? dayjs(value).format('YYYY-MM-DD HH:mm:ss.SSS') : '—');
export const recordName = (record: Pick<UnsRecord, 'id' | 'data'>) =>
  [record.data.name, record.data.displayName, record.data.title].find(
    (value): value is string => typeof value === 'string' && !!value.trim()
  ) || record.id;

export function isNonGoodQuality(quality?: unknown): boolean {
  if (typeof quality !== 'string') return false;
  const trimmed = quality.trim();
  if (!trimmed) return false;
  return !trimmed.toLowerCase().startsWith('good');
}

export function QualityTag({ quality }: { quality?: unknown }) {
  if (typeof quality !== 'string' || !quality.trim()) return <Tag>—</Tag>;
  const text = quality.trim();
  const lower = text.toLowerCase();
  const color = lower.startsWith('good') ? 'success' : lower.startsWith('uncertain') ? 'warning' : 'error';
  return <Tag color={color}>{text}</Tag>;
}

export function sampleSchemaForRecord(
  collection?: MetaDocument,
  record?: Pick<UnsRecord, 'data'>
): MetaSchema | undefined {
  if (collection?.sampleSchemaMode !== 'record') return collection?.sampleSchema;
  const declared = record?.data.sampleSchema;
  return declared && typeof declared === 'object' && 'type' in declared && declared.type === 'object'
    ? (declared as MetaSchema)
    : collection.sampleSchema;
}

export function visibleRecordData(collection: MetaDocument, record: UnsRecord) {
  if (collection.sampleSchemaMode !== 'record') return record.data;
  return Object.fromEntries(Object.entries(record.data).filter(([name]) => name !== 'sampleSchema'));
}

export function DataValue({
  value,
  unit,
  badQuality = false,
  sampleResource,
}: {
  value: unknown;
  unit?: string;
  badQuality?: boolean;
  sampleResource?: unknown;
}) {
  const t = useTranslate();
  if (value === undefined && badQuality) {
    return <span className={styles['bad-value']}>NaN</span>;
  }
  if (value !== null && typeof value === 'object') {
    return (
      <details className={styles['nested-value']}>
        <summary>
          {t(Array.isArray(value) ? 'UnsMeta.arrayValue' : 'UnsMeta.objectValue', { count: Object.keys(value).length })}
        </summary>
        <pre className={styles.code}>{JSON.stringify(value, null, 2)}</pre>
      </details>
    );
  }
  const reading = shortModbusReading(value, sampleResource);
  return (
    <span className={styles['data-value']} title={reading === undefined ? undefined : String(value)}>
      {typeof value === 'boolean' ? (
        <Tag>{t(value ? 'UnsMeta.trueValue' : 'UnsMeta.falseValue')}</Tag>
      ) : (
        (reading ?? displayValue(value))
      )}
      {value != null && unit && <small className={styles['value-unit']}>{unit}</small>}
    </span>
  );
}

export function FieldsTable({
  data,
  schema,
  origin,
  time,
  quality,
  sampleResource,
}: {
  data: Record<string, unknown>;
  schema?: MetaSchema;
  origin: 'Record' | 'Sample';
  time?: number;
  quality?: string;
  sampleResource?: unknown;
}) {
  const t = useTranslate();
  const badQuality = isNonGoodQuality(quality);
  const fields = [...new Set([...Object.keys(schema?.properties || {}), ...Object.keys(data)])];
  return (
    <ProTable
      rowKey="name"
      size="small"
      pagination={false}
      columnFit={false}
      resizeable={false}
      scroll={{ x: 640 }}
      dataSource={fields.map((name) => ({ name }))}
      columns={[
        {
          title: t('UnsMeta.field'),
          dataIndex: 'name',
          width: 180,
          render: (name: string) => (
            <div>
              <strong>{schema?.properties?.[name]?.title || name}</strong>
              {schema?.properties?.[name]?.title && <small className={styles['record-id']}>{name}</small>}
            </div>
          ),
        },
        {
          title: t('UnsMeta.currentValue'),
          width: 240,
          render: (_, row) => (
            <DataValue
              value={data[row.name]}
              unit={schema?.properties?.[row.name]?.unit}
              badQuality={badQuality}
              sampleResource={row.name === 'value' ? sampleResource : undefined}
            />
          ),
        },
        {
          title: t('UnsMeta.valueOrigin'),
          width: 90,
          render: () => <Tag>{t(origin === 'Record' ? 'UnsUi.recordData' : 'UnsUi.sampleData')}</Tag>,
        },
        {
          title: t('UnsMeta.dataTime'),
          width: 220,
          render: () => <span className={styles['data-time']}>{displayTime(time)}</span>,
        },
      ]}
    />
  );
}
