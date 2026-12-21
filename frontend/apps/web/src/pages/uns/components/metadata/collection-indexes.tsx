import { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, Button, Empty, Modal, Space, Spin, Table, Tabs, Tag, Typography } from 'antd';
import { Renew } from '@carbon/icons-react';
import { unsIndexesApi, type AutoIndex, type AutoIndexSpec, type CollectionIndexes } from '@/apis/core-api/uns-indexes';
import { useTranslate } from '@/hooks';
import { displayTime } from './data-panel';
import styles from './collection-indexes.module.scss';

const fields = (spec: AutoIndexSpec) =>
  spec.fields.map((field) => `${field.field} ${field.direction === 'desc' ? '↓' : '↑'}`).join(', ');
export default function CollectionIndexesPanel({ collectionId, canEdit }: { collectionId: string; canEdit: boolean }) {
  const t = useTranslate();
  const [data, setData] = useState<CollectionIndexes>();
  const [failed, setFailed] = useState(false);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<string>();
  const [tab, setTab] = useState('indexes');
  const [highlight, setHighlight] = useState<string>();
  const [disabling, setDisabling] = useState<AutoIndex>();
  const root = useRef<HTMLDivElement>(null);
  const active = useRef<AbortController>();
  const read = useCallback(async () => {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    setLoading(true);
    setFailed(false);
    try {
      const result = await unsIndexesApi.read(collectionId, controller.signal);
      if (!controller.signal.aborted) setData(result);
    } catch {
      if (!controller.signal.aborted) setFailed(true);
    } finally {
      if (!controller.signal.aborted) setLoading(false);
    }
  }, [collectionId]);
  useEffect(() => {
    setData(undefined);
    setHighlight(undefined);
    void read();
    const timer = window.setInterval(() => {
      if (!document.hidden) void read();
    }, 10000);
    return () => {
      active.current?.abort();
      clearInterval(timer);
    };
  }, [read]);
  useEffect(() => {
    if (!highlight) return;
    root.current?.querySelector(`[data-row-key="${highlight}"]`)?.scrollIntoView({
      block: 'nearest',
      behavior: window.matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth',
    });
    const timer = window.setTimeout(() => setHighlight(undefined), 2500);
    return () => clearTimeout(timer);
  }, [highlight, tab]);
  const mutate = async (id: string, action: () => Promise<unknown>) => {
    if (busy) return;
    setBusy(id);
    try {
      await action();
      setDisabling(undefined);
      await read();
    } catch {
      /* The shared API client displays the failure; retain the previous rows. */
    } finally {
      setBusy(undefined);
    }
  };
  const jump = (id: string) => {
    setTab('indexes');
    setHighlight(id);
  };
  const status = (value: string) => (
    <Tag color={value === 'failed' ? 'error' : value === 'ready' ? 'success' : 'default'}>
      {t(`UnsIndex.indexStates.${value}`)}
    </Tag>
  );
  const names = new Map(data?.autoIndexes.map((index) => [index.id, index.name]));
  const link = (id: string) =>
    names.has(id) ? (
      <Button type="link" className={styles.link} onClick={() => jump(id)}>
        {names.get(id)}
      </Button>
    ) : (
      <span>{id}</span>
    );
  return (
    <div ref={root} className={styles.root}>
      <Tabs
        activeKey={tab}
        onChange={setTab}
        items={[
          { key: 'indexes', label: t('UnsIndex.tab.indexes') },
          { key: 'slow', label: t('UnsIndex.slow.title') },
        ]}
        tabBarExtraContent={
          <Button
            type="text"
            icon={<Renew size={16} />}
            aria-label={t('common.refresh')}
            onClick={() => void read()}
            loading={loading}
          />
        }
      />
      {failed && (
        <Alert
          type="error"
          showIcon
          message={t('UnsMeta.loadFailed')}
          action={<Button onClick={() => void read()}>{t('UnsMeta.retry')}</Button>}
        />
      )}
      {!data ? (
        loading ? (
          <Spin />
        ) : (
          <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} />
        )
      ) : tab === 'slow' ? (
        <Table
          size="small"
          pagination={false}
          rowKey="shapeHash"
          dataSource={data.slowShapes}
          scroll={{ x: 740 }}
          columns={[
            { title: t('UnsIndex.slow.op'), dataIndex: 'op' },
            {
              title: t('UnsIndex.indexFields'),
              render: (_, row) => (
                <div className={styles.fields}>
                  {[
                    ...row.eq,
                    ...row.in,
                    ...row.range,
                    ...row.sort.map((field) => `${field.field} ${field.direction}`),
                  ].join(', ') || '—'}
                </div>
              ),
            },
            { title: t('UnsIndex.slow.calls'), dataIndex: 'calls' },
            { title: 'p95', dataIndex: 'p95Ms', render: (value) => `${Math.round(value)} ms` },
            { title: t('UnsIndex.slow.timeouts'), dataIndex: 'timeouts' },
            {
              title: t('UnsIndex.slow.advice'),
              render: (_, row) => (
                <>
                  {t(`UnsIndex.slow.advices.${row.advice.code}`)}
                  {row.advice.indexId && <div>{link(row.advice.indexId)}</div>}
                </>
              ),
            },
          ]}
        />
      ) : (
        <>
          <h3>{t('UnsIndex.constraints')}</h3>
          <Table
            size="small"
            pagination={false}
            rowKey="name"
            dataSource={data.indexStatus.filter((index) => index.managedBy === 'app')}
            columns={[
              {
                title: t('UnsIndex.indexFields'),
                render: (_, index) => (
                  <div className={styles.fields}>{(index.spec.paths ?? [index.spec.path]).join(', ')}</div>
                ),
              },
              {
                title: t('UnsIndex.indexUnique'),
                render: (_, index) => (index.spec.unique ? t('UnsIndex.indexUnique') : index.spec.target),
              },
              { title: t('UnsIndex.indexState'), dataIndex: 'state', render: status },
            ]}
          />
          <h3>{t('UnsIndex.autoIndexes')}</h3>
          <Table
            size="small"
            rowKey="id"
            pagination={false}
            dataSource={data.autoIndexes}
            rowClassName={(index) => (index.id === highlight ? styles.highlight : '')}
            scroll={{ x: 900 }}
            columns={[
              {
                title: t('UnsIndex.name'),
                dataIndex: 'name',
                render: (name, row) => (
                  <Typography.Text className={styles.name} copyable={{ text: row.physicalNames.join('\n') }}>
                    {name}
                  </Typography.Text>
                ),
              },
              {
                title: t('UnsIndex.indexFields'),
                render: (_, row) => <div className={styles.fields}>{fields(row.spec)}</div>,
              },
              { title: t('UnsIndex.indexState'), dataIndex: 'state', render: status },
              {
                title: t('UnsIndex.autoIndex.reason'),
                render: (_, row) =>
                  row.reason ? (
                    <>
                      {row.reason.calls} · p95 {Math.round(row.reason.p95BeforeMs)} ms
                    </>
                  ) : (
                    t('UnsIndex.autoIndex.legacy')
                  ),
              },
              {
                title: t('UnsIndex.autoIndex.p95After'),
                dataIndex: 'p95AfterMs',
                render: (value) => (value == null ? '—' : `${Math.round(value)} ms`),
              },
              {
                title: t('UnsIndex.autoIndex.replaces'),
                render: (_, row) => row.replaces.map((id) => <div key={id}>{link(id)}</div>),
              },
              {
                title: t('UnsIndex.autoIndex.lastUsed'),
                dataIndex: 'lastUsedAt',
                render: (value) => (value ? displayTime(value) : t('UnsIndex.autoIndex.neverUsed')),
              },
              ...(canEdit
                ? [
                    {
                      title: t('UnsIndex.actions'),
                      render: (_: unknown, row: AutoIndex) => (
                        <Space>
                          <Button
                            size="small"
                            disabled={!!busy}
                            loading={busy === row.id}
                            onClick={() =>
                              void mutate(row.id, () => unsIndexesApi.pin(collectionId, row.id, !row.pinned))
                            }
                          >
                            {t(row.pinned ? 'UnsIndex.autoIndex.unpin' : 'UnsIndex.autoIndex.pin')}
                          </Button>
                          <Button size="small" danger disabled={!!busy} onClick={() => setDisabling(row)}>
                            {t('UnsIndex.autoIndex.disable')}
                          </Button>
                        </Space>
                      ),
                    },
                  ]
                : []),
            ]}
          />
          {!!data.disabledAutoIndexSpecs.length && (
            <>
              <h3>{t('UnsIndex.autoIndex.disabledSpecs')}</h3>
              <Table
                size="small"
                rowKey="specKey"
                pagination={false}
                dataSource={data.disabledAutoIndexSpecs}
                columns={[
                  { title: t('UnsIndex.indexFields'), render: (_, row) => fields(row.spec) },
                  { title: t('UnsIndex.autoIndex.disabledAt'), dataIndex: 'disabledAt', render: displayTime },
                  ...(canEdit
                    ? [
                        {
                          title: t('UnsIndex.actions'),
                          render: (_: unknown, row: CollectionIndexes['disabledAutoIndexSpecs'][number]) => (
                            <Button
                              disabled={!!busy}
                              loading={busy === row.specKey}
                              onClick={() =>
                                void mutate(row.specKey, () =>
                                  unsIndexesApi.disable(collectionId, row.spec.fields, false)
                                )
                              }
                            >
                              {t('UnsIndex.autoIndex.enable')}
                            </Button>
                          ),
                        },
                      ]
                    : []),
                ]}
              />
            </>
          )}
        </>
      )}
      <Modal
        open={!!disabling}
        title={t('UnsIndex.autoIndex.disableTitle')}
        confirmLoading={!!busy}
        onCancel={() => setDisabling(undefined)}
        okText={t('UnsIndex.autoIndex.disable')}
        okButtonProps={{ danger: true }}
        onOk={() =>
          disabling && mutate(disabling.id, () => unsIndexesApi.disable(collectionId, disabling.spec.fields, true))
        }
      >
        {disabling && t('UnsIndex.autoIndex.disableDesc', { fields: fields(disabling.spec) })}
      </Modal>
    </div>
  );
}
