import { useEffect, useRef, useState } from 'react';
import { Alert, Modal, Space, Table, Tag } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import type { NativeResource } from '@/apis/core-api/source-stream';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import type { RuntimeInt64 } from '@/apis/core-api/runtime-int64';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { opcdaResourceIsItem, opcdaResourceItemId } from './protocol-adapters';
import styles from './index.module.scss';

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
  const pathRef = useRef<HTMLDivElement>(null);
  const [rows, setRows] = useState<NativeResource[]>([]);
  const [selected, setSelected] = useState<string[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');

  useEffect(() => {
    // 切换目录会卸载原来的按钮，仅在焦点丢失时将它移回弹窗。
    if (open && path.length && document.activeElement === document.body) pathRef.current?.focus();
  }, [open, path]);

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
      ellipsis: true,
      render: (_: unknown, row: NativeResource) =>
        row.metadata?.browsable ? (
          <ComButton
            type="link"
            size="small"
            title={row.name}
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
      ellipsis: true,
      render: (_: unknown, row: NativeResource) => {
        const id = opcdaResourceItemId(row);
        return <code title={id}>{id}</code>;
      },
    },
    {
      title: t('SourceStream.opcdaKind'),
      key: 'kind',
      width: 140,
      render: (_: unknown, row: NativeResource) => (
        <>
          {row.metadata?.browsable === true && <Tag>{t('SourceStream.opcdaBranch')}</Tag>}
          {opcdaResourceIsItem(row) && <Tag color="green">{t('SourceStream.opcdaItem')}</Tag>}
        </>
      ),
    },
  ];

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
        className={styles.opcdaBrowser}
        open={open}
        title={t('SourceStream.opcdaBrowseItems')}
        width={760}
        onCancel={close}
        okText={t('SourceStream.opcdaAddSelected')}
        cancelText={t('common.cancel')}
        okButtonProps={{ disabled: disabled || !sourceId || !selectedItems.length || loading }}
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
            <div ref={pathRef} tabIndex={-1}>
              {path.map((entry) => entry.label).join(' / ')}
            </div>
          </Space>
          {error && <Alert type="error" showIcon message={error} />}
          <Table<NativeResource>
            rowKey={(row) => opcdaResourceItemId(row)}
            size="small"
            loading={loading}
            dataSource={rows}
            columns={columns}
            pagination={false}
            locale={{ emptyText: error || loading ? null : t('SourceStream.opcdaNoChildren') }}
            scroll={{ x: 560, y: 360 }}
            rowSelection={{
              preserveSelectedRowKeys: true,
              selectedRowKeys: selected,
              onChange: (keys) => setSelected(keys.map(String)),
              getCheckboxProps: (row) => ({
                disabled: !opcdaResourceIsItem(row) || existing.has(opcdaResourceItemId(row)),
              }),
            }}
          />
        </Space>
      </Modal>
    </>
  );
}
