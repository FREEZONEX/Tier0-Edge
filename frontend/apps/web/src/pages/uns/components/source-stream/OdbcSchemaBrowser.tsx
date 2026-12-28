import { useState } from 'react';
import { useRequest } from 'ahooks';
import { Alert, Select, Spin } from 'antd';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import type { Source } from '@/apis/core-api/source-stream';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import ProTable from '@/components/pro-table';
import { useTranslate } from '@/hooks';
import { sqlIdentifier } from './odbc';
import styles from './index.module.scss';

function Schema({ source }: { source: Source }) {
  const t = useTranslate();
  const api = useSourceStreamApi();
  const [tableId, setTableId] = useState<string>();
  const tables = useRequest(() => api.discover(source.id, source.revision, 'odbc:tables'));
  const table = tables.data?.list.find((item) => item.id === tableId);
  const name = String(table?.metadata?.TABLE_NAME ?? table?.name ?? '');
  const schema = table?.metadata?.TABLE_SCHEM;
  const columns = useRequest(() => api.discover(source.id, source.revision, 'odbc:columns.' + name), {
    refreshDeps: [name],
    ready: sqlIdentifier.test(name),
  });
  const failed = tables.error ? tables : columns.error ? columns : undefined;
  return (
    <div className={styles.section}>
      <Select
        showSearch
        optionFilterProp="label"
        placeholder={t('SourceStream.odbc.table')}
        aria-label={t('SourceStream.odbc.table')}
        loading={tables.loading}
        value={tableId}
        options={tables.data?.list.map((item) => {
          const tableName = String(item.metadata?.TABLE_NAME ?? item.name);
          return {
            value: item.id,
            label: [item.metadata?.TABLE_SCHEM, tableName].filter(Boolean).join('.'),
            disabled: !sqlIdentifier.test(tableName),
          };
        })}
        onChange={setTableId}
      />
      {(tables.data?.truncated || columns.data?.truncated) && (
        <Alert type="warning" message={t('SourceStream.odbc.truncated')} />
      )}
      {failed ? (
        <Alert
          type="error"
          message={t('SourceStream.sourceReadFailed')}
          action={<ComButton onClick={failed.refresh}>{t('UnsMeta.retry')}</ComButton>}
        />
      ) : columns.loading ? (
        <Spin />
      ) : (
        table && (
          <ProTable
            rowKey="id"
            pagination={false}
            scroll={{ y: 320 }}
            dataSource={(columns.data?.list ?? []).filter(
              ({ metadata }) =>
                (!metadata?.TABLE_NAME || metadata.TABLE_NAME === name) &&
                (!schema || !metadata?.TABLE_SCHEM || metadata.TABLE_SCHEM === schema)
            )}
            columns={[
              {
                title: t('SourceStream.name'),
                dataIndex: 'name',
                render: (_, item) => String(item.metadata?.COLUMN_NAME ?? item.name),
              },
              { title: t('SourceStream.nodeDataType'), dataIndex: ['metadata', 'TYPE_NAME'] },
            ]}
          />
        )
      )}
    </div>
  );
}

export default function OdbcSchemaBrowser({ source, disabled }: { source: Source; disabled?: boolean }) {
  const t = useTranslate();
  const [open, setOpen] = useState(false);
  const title = t('SourceStream.odbc.browse');
  return (
    <>
      <ComButton auth={ButtonPermission['uns.sourceManage']} disabled={disabled} onClick={() => setOpen(true)}>
        {title}
      </ComButton>
      {open && (
        <ProModal open title={title} width={560} footer={null} onCancel={() => setOpen(false)}>
          <Schema source={source} />
        </ProModal>
      )}
    </>
  );
}
