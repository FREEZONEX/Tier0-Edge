import { useState } from 'react';
import { Alert, Modal, Space, Table, Tag } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import type { NativeResource } from '@/apis/core-api/source-stream';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import type { RuntimeInt64 } from '@/apis/core-api/runtime-int64';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { opcdaResourceItemId } from './protocol-adapters';

type PathEntry = { label: string; ref: string };

export default function OPCDAItemBrowser({
  sourceId,
  disabled,
  existingItemIds,
  onAdd,
}: {
  sourceId?: RuntimeInt64;
  disabled?: boolean;
  existingItemIds: string[];
  onAdd: (items: string[]) => void;
}) {
  const api = useSourceStreamApi();
  const t = useTranslate();
  const [open, setOpen] = useState(false);
  const [path, setPath] = useState<PathEntry[]>([]);
  const [rows, setRows] = useState<NativeResource[]>([]);
  const [selected, setSelected] = useState<string[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');

  const load = async (nextPath: PathEntry[]) => {
    if (!sourceId) return;
    setLoading(true);
    setError('');
    try {
      const source = await api.source(sourceId);
      const parent = nextPath[nextPath.length - 1]?.ref ?? 'opcda:';
      const page = await api.browseOpcdaSelection(source.id, source.revision, parent);
      setRows(page.list ?? []);
      setPath(nextPath);
      setSelected([]);
    } catch {
      setError(t('SourceStream.loadFailed'));
    } finally {
      setLoading(false);
    }
  };

  const openBrowser = () => {
    setOpen(true);
    void load([{ label: t('SourceStream.opcdaRoot'), ref: 'opcda:' }]);
  };

  const close = () => {
    setOpen(false);
    setRows([]);
    setPath([]);
    setSelected([]);
    setError('');
  };

  const columns: ColumnsType<NativeResource> = [
    {
      title: t('SourceStream.name'),
      dataIndex: 'name',
      render: (_: unknown, row: NativeResource) =>
        row.metadata?.browsable ? (
          <ComButton
            type="link"
            size="small"
            onClick={() => void load([...path, { label: row.name, ref: `opcda:${opcdaResourceItemId(row)}` }])}
          >
            {row.name}
          </ComButton>
        ) : (
          row.name
        ),
    },
    {
      title: t('SourceStream.resourceId'),
      key: 'itemId',
      render: (_: unknown, row: NativeResource) => <code>{opcdaResourceItemId(row)}</code>,
    },
    {
      title: t('SourceStream.opcdaKind'),
      key: 'kind',
      width: 140,
      render: (_: unknown, row: NativeResource) =>
        row.metadata?.browsable ? (
          <Tag>{t('SourceStream.opcdaBranch')}</Tag>
        ) : (
          <Tag color="green">{t('SourceStream.opcdaItem')}</Tag>
        ),
    },
  ];

  const current = path[path.length - 1];
  const existing = new Set(existingItemIds);
  const selectedItems = selected.filter(
    (id, index, items) => Boolean(id) && !existing.has(id) && items.indexOf(id) === index
  );

  return (
    <>
      <ComButton disabled={disabled || !sourceId} onClick={openBrowser}>
        {t('SourceStream.opcdaBrowseItems')}
      </ComButton>
      <Modal
        open={open}
        title={t('SourceStream.opcdaBrowseItems')}
        width={760}
        onCancel={close}
        okText={t('SourceStream.opcdaAddSelected')}
        cancelText={t('common.cancel')}
        okButtonProps={{ disabled: !selectedItems.length || loading }}
        onOk={() => {
          onAdd(selectedItems);
          close();
        }}
      >
        <Space direction="vertical" style={{ width: '100%' }} size="middle">
          <Space wrap>
            {path.length > 1 && (
              <ComButton size="small" onClick={() => void load(path.slice(0, -1))}>
                {t('SourceStream.opcdaUp')}
              </ComButton>
            )}
            <span>{path.map((entry) => entry.label).join(' / ')}</span>
          </Space>
          {error && <Alert type="error" showIcon message={error} />}
          {!loading && current && rows.length === 0 && !error && (
            <Alert type="info" showIcon message={t('SourceStream.opcdaNoChildren')} />
          )}
          <Table<NativeResource>
            rowKey={(row) => opcdaResourceItemId(row)}
            size="small"
            loading={loading}
            dataSource={rows}
            columns={columns}
            pagination={false}
            scroll={{ y: 360 }}
            rowSelection={{
              selectedRowKeys: selected,
              onChange: (keys) => setSelected(keys.map(String)),
              getCheckboxProps: (row) => ({
                disabled: Boolean(row.metadata?.browsable) || existing.has(opcdaResourceItemId(row)),
              }),
            }}
          />
        </Space>
      </Modal>
    </>
  );
}
