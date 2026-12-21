import { useState, type ReactNode } from 'react';
import { Alert, App, Button, Input, Modal, Pagination, Select, Table, type TableColumnsType } from 'antd';
import { Add, Copy, RecentlyViewed, Renew, Search } from '@carbon/icons-react';
import type { fleetMetadata } from '@/apis/core-api/fleet-metadata';
import { recordPage } from '@/apis/core-api/uns-v2';
import type { UnsMetadata, UnsRecord } from '@/apis/core-api/uns-metadata';
import { usePagination, useTranslate } from '@/hooks';
import { copyToClipboard } from '@/utils/common';
import { isRecordTable, scalarNames } from '../source-stream/opcua-collection';
import RecordEditor from '@/pages/collections/components/record-editor';
import RecordSamplesDrawer from './record-samples-drawer';
import { displayTime, displayValue, isNonGoodQuality, QualityTag, visibleRecordData } from './data-values';
import styles from './collection-detail.module.scss';

type Query = NonNullable<Parameters<typeof recordPage>[1]>;
const operators = ['eq', 'ne', 'gt', 'gte', 'lt', 'lte'];

export default function CollectionRecords({
  collection,
  canAdd,
  alarmAction,
  loadRecords = recordPage,
  loadSamples,
  nodeId,
}: {
  collection: UnsMetadata;
  canAdd: boolean;
  alarmAction?: (recordId: string) => ReactNode;
  loadRecords?: ReturnType<typeof fleetMetadata>['records'];
  loadSamples?: ReturnType<typeof fleetMetadata>['samples'];
  nodeId?: string;
}) {
  const t = useTranslate();
  const { message } = App.useApp();
  const [field, setField] = useState<string>();
  const [operator, setOperator] = useState('eq');
  const [value, setValue] = useState('');
  const [invalid, setInvalid] = useState(false);
  const [failed, setFailed] = useState(false);
  const [query, setQuery] = useState<Pick<Query, 'filter' | 'sort'>>({});
  const [adding, setAdding] = useState(false);
  const [record, setRecord] = useState<UnsRecord>();
  const [history, setHistory] = useState<UnsRecord>();
  const properties = collection.data.recordSchema?.properties ?? {};
  const fields = [
    '_id',
    ...Object.keys(properties).filter(
      (key) =>
        key &&
        !/[.$\\\0]/.test(key) &&
        !['_id', '_meta', '__proto__', 'constructor', 'prototype'].includes(key) &&
        ['boolean', 'integer', 'number', 'string'].includes(properties[key].type)
    ),
  ];
  const numeric = field && ['integer', 'number'].includes(properties[field]?.type);
  const boolean = field && properties[field]?.type === 'boolean';
  const label = (key: string) => (key === '_id' ? 'ID' : properties[key]?.title || key);
  const { data, loading, pagination, setSearchParams, refreshRequest } = usePagination<UnsRecord>({
    fetchApi: async (
      { pageNo, pageSize, filter, sort }: Query & { pageNo: number; pageSize: number },
      { signal }: { signal: AbortSignal }
    ) => {
      try {
        const result = await loadRecords(collection.id, { page: pageNo, size: pageSize, filter, sort }, signal);
        if (!signal.aborted) setFailed(false);
        return { data: result.list, total: result.total, pageNo };
      } catch (error) {
        if (!signal.aborted) setFailed(true);
        throw error;
      }
    },
  });
  const apply = (next: typeof query) => {
    setQuery(next);
    setSearchParams(next);
  };
  const filter = () => {
    const parsed = numeric ? Number(value) : boolean ? value === 'true' : value;
    if (
      numeric &&
      (!value.trim() ||
        !Number.isFinite(parsed) ||
        (properties[field!].type === 'integer' && !Number.isSafeInteger(parsed)))
    ) {
      setInvalid(true);
      return;
    }
    setInvalid(false);
    apply({ ...query, filter: field ? { [field]: { ['$' + operator]: parsed } } : undefined });
  };
  const names = [...new Set([...Object.keys(properties), ...data.flatMap((item) => Object.keys(item.data))])].filter(
    (key) => collection.data.sampleSchemaMode !== 'record' || key !== 'sampleSchema'
  );
  const hasHistory = !!collection.data.sampleSchema || collection.data.sampleSchemaMode === 'record';
  const sortable = (key: string) => ({
    sorter: fields.includes(key),
    sortOrder:
      query.sort?.field === key ? (query.sort.direction === 1 ? ('ascend' as const) : ('descend' as const)) : null,
  });
  const pointRecords = isRecordTable(collection.data);
  const renderField = (key: string, row: UnsRecord) => {
    const cell = row.data[key];
    if (
      key === 'dataType' &&
      pointRecords &&
      typeof cell === 'string' &&
      typeof row.data.nodeId === 'string' &&
      /^(?:ns=\d+;)?[isgb]=/.test(row.data.nodeId)
    ) {
      const id = cell.replace(/^ns=0;/, '');
      if (Object.hasOwn(scalarNames, id)) return <span title={cell}>{scalarNames[id]}</span>;
    }
    if (key === 'quality' && typeof cell === 'string') return <QualityTag quality={cell} />;
    if (
      key === 'current' &&
      isNonGoodQuality(row.data.quality) &&
      cell &&
      typeof cell === 'object' &&
      !Array.isArray(cell) &&
      Object.keys(cell).length === 0
    ) {
      return <span className={styles.badValue}>NaN</span>;
    }
    return displayValue(cell);
  };
  const columns = [
    {
      key: '_meta.createdAt',
      title: t('UnsUi.createdAt'),
      fixed: 'left',
      width: 200,
      render: (_, row) => (
        <Button type="text" size="small" onClick={() => setRecord(row)}>
          {displayTime(row.createdAt)}
        </Button>
      ),
    },
    ...names.map((key) => ({
      key,
      width: key === 'quality' ? 180 : 160,
      title: (
        <span title={key}>
          {label(key)}
          {properties[key]?.unit && ' (' + properties[key].unit + ')'}
        </span>
      ),
      ...sortable(key),
      render: (_: unknown, row: UnsRecord) => <span className={styles.cell}>{renderField(key, row)}</span>,
    })),
    {
      key: '_id',
      title: 'ID',
      width: 126,
      ...sortable('_id'),
      render: (_, row) => (
        <div className={styles.id}>
          <Button type="link" title={row.id} aria-label={row.id} onClick={() => setRecord(row)}>
            {row.id.length > 10 ? row.id.slice(0, 8) + '…' : row.id}
          </Button>
          <Button
            size="small"
            type="text"
            aria-label={t('common.copy')}
            icon={<Copy size={13} />}
            onClick={() =>
              copyToClipboard(row.id, (ok) =>
                ok ? message.success(t('common.copySuccess')) : message.error(t('common.copyFail'))
              )
            }
          />
        </div>
      ),
    },
    ...(alarmAction
      ? [
          {
            key: 'alarm',
            title: t('fleet.alarm.title'),
            fixed: 'right' as const,
            width: 86,
            render: (_: unknown, row: UnsRecord) => alarmAction(row.id),
          },
        ]
      : []),
    ...(hasHistory
      ? [
          {
            key: 'history',
            title: t('common.history'),
            fixed: 'right' as const,
            width: 86,
            render: (_: unknown, row: UnsRecord) => (
              <Button type="text" size="small" icon={<RecentlyViewed size={14} />} onClick={() => setHistory(row)}>
                {t('common.view')}
              </Button>
            ),
          },
        ]
      : []),
  ] satisfies TableColumnsType<UnsRecord>;
  return (
    <div className={styles.records}>
      <form
        className={styles.query}
        onSubmit={(event) => {
          event.preventDefault();
          filter();
        }}
      >
        <Select
          aria-label={t('UnsMeta.field')}
          placeholder={t('NamespaceView.allRecords')}
          allowClear
          value={field}
          options={fields.map((key) => ({ value: key, label: label(key) }))}
          onChange={(key?: string) => {
            setField(key);
            setOperator('eq');
            setValue(key && properties[key]?.type === 'boolean' ? 'true' : '');
            setInvalid(false);
            if (!key) apply({ ...query, filter: undefined });
          }}
        />
        <Select
          aria-label={t('NamespaceView.operator')}
          disabled={!field}
          value={operator}
          onChange={setOperator}
          options={operators
            .filter((key) => numeric || ['eq', 'ne'].includes(key))
            .map((value) => ({ value, label: t('NamespaceView.' + value) }))}
        />
        {boolean ? (
          <Select
            aria-label={t('NamespaceView.filterValue')}
            value={value}
            options={['true', 'false'].map((value) => ({ value, label: value }))}
            onChange={setValue}
          />
        ) : (
          <Input
            disabled={!field}
            aria-label={t('NamespaceView.filterValue')}
            placeholder={t('NamespaceView.filterValue')}
            status={invalid ? 'error' : undefined}
            value={value}
            onChange={(e) => {
              setValue(e.target.value);
              setInvalid(false);
            }}
          />
        )}
        <Button htmlType="submit" icon={<Search size={15} />} loading={loading}>
          {t('NamespaceView.query')}
        </Button>
        <Button
          type="text"
          disabled={loading || (!field && !query.filter)}
          onClick={() => {
            setField(undefined);
            setOperator('eq');
            setValue('');
            setInvalid(false);
            apply({ ...query, filter: undefined });
          }}
        >
          {t('common.clear')}
        </Button>
        <div className={styles.recordActions}>
          <Button
            type="text"
            aria-label={t('common.refresh')}
            icon={<Renew size={16} />}
            onClick={() => refreshRequest()}
          />
          {canAdd && (
            <Button type="primary" icon={<Add size={16} />} onClick={() => setAdding(true)}>
              {t('Collections.addRecord')}
            </Button>
          )}
        </div>
      </form>
      {canAdd && adding && (
        <RecordEditor
          collection={collection}
          onClose={() => setAdding(false)}
          onSaved={() => {
            setAdding(false);
            refreshRequest();
          }}
        />
      )}
      {invalid && <Alert type="warning" message={t('NamespaceView.invalidValue')} />}
      {failed ? (
        <Alert
          type="error"
          message={t('UnsMeta.loadFailed')}
          action={<Button onClick={() => refreshRequest()}>{t('UnsMeta.retry')}</Button>}
        />
      ) : (
        <div className={styles.table}>
          <Table
            size="small"
            rowKey="id"
            loading={loading}
            dataSource={data}
            columns={columns}
            pagination={false}
            scroll={{ x: columns.reduce((width, column) => width + column.width, 0), y: '100%' }}
            onChange={(_, __, sorter) => {
              const sort = Array.isArray(sorter) ? sorter[0] : sorter;
              apply({
                ...query,
                sort: sort?.order
                  ? { field: String(sort.columnKey), direction: sort.order === 'ascend' ? 1 : -1 }
                  : undefined,
              });
            }}
          />
        </div>
      )}
      {!failed && (
        <Pagination
          size="small"
          align="end"
          showSizeChanger
          showQuickJumper
          pageSizeOptions={[20, 50, 100]}
          current={pagination.page}
          pageSize={pagination.pageSize}
          total={pagination.total}
          showTotal={(count) => t('UnsMeta.recordCount', { count })}
          onChange={(page, pageSize) => pagination.onChange({ page, pageSize })}
        />
      )}
      <Modal open={!!record} footer={null} width={680} title={record?.id} onCancel={() => setRecord(undefined)}>
        {record && (
          <>
            <dl className={styles.values}>
              {Object.keys(visibleRecordData(collection.data, record)).map((key) => (
                <div key={key}>
                  <dt>{label(key)}</dt>
                  <dd>{renderField(key, record)}</dd>
                </div>
              ))}
            </dl>
            {hasHistory && (
              <Button
                type="link"
                onClick={() => {
                  setHistory(record);
                  setRecord(undefined);
                }}
              >
                {t('common.history')}
              </Button>
            )}
            <details>
              <summary>{t('UnsMeta.rawData')}</summary>
              <pre className={styles.json}>
                {JSON.stringify({ ...record, data: visibleRecordData(collection.data, record) }, null, 2)}
              </pre>
            </details>
          </>
        )}
      </Modal>
      {history && (
        <RecordSamplesDrawer
          key={collection.id + '/' + history.id}
          collection={collection}
          record={history}
          loadSamples={loadSamples}
          nodeId={nodeId}
          onClose={() => setHistory(undefined)}
        />
      )}
    </div>
  );
}
