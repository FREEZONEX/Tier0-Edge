import { useRef, useState } from 'react';
import { Alert, Button, Input, Modal, Space, Table, message } from 'antd';
import { useTranslate } from '@/hooks';
import type { NativeResource } from '@/apis/core-api/source-stream';
import {
  type AdsPoint,
  AdsCsvError,
  adsCandidate,
  adsPointLimit,
  adsTemplate,
  mergeAdsPoints,
  parseAdsCSV,
} from './ads-points.ts';

type BrowseAds = (query: string) => Promise<NativeResource[]>;

export default function AdsPoints({
  points,
  onChange,
  browse,
}: {
  points: AdsPoint[];
  onChange: (points: AdsPoint[]) => void;
  browse?: BrowseAds;
}) {
  const t = useTranslate();
  const file = useRef<HTMLInputElement>(null);
  const [items, setItems] = useState<NativeResource[]>();
  const [loading, setLoading] = useState(false);
  const [selected, setSelected] = useState<NativeResource[]>([]);
  const [query, setQuery] = useState('');
  const invalid = (err?: unknown) =>
    message.error(
      err instanceof AdsCsvError
        ? t(err.message === 'duplicate' ? 'TagTable.duplicate' : 'TagTable.csv', {
            row: err.row,
            field: err.field,
          })
        : err instanceof Error && err.message === 'limit'
          ? t('Fieldbus.ads.max')
          : t('Fieldbus.ads.invalid')
    );
  const search = async (q: string) => {
    if (!browse || loading) return;
    setLoading(true);
    setSelected([]);
    try {
      setItems(await browse(q.trim()));
    } catch {
      setItems(undefined);
    } finally {
      setLoading(false);
    }
  };
  const existing = new Set(points.map((p) => p.address));
  const available = (items ?? [])
    .slice(0, adsPointLimit)
    .filter((i) => adsCandidate(i) && !existing.has('symbol:' + i.name));
  const overLimit = points.length + selected.length > adsPointLimit;
  const append = (rows: AdsPoint[]) => {
    try {
      mergeAdsPoints(points, rows);
      onChange(rows);
      setItems(undefined);
    } catch (err) {
      invalid(err);
    }
  };
  return (
    <Space wrap size={6}>
      {browse && (
        <Button
          size="small"
          loading={loading && !items}
          onClick={() => {
            setQuery('');
            void search('');
          }}
        >
          {t('Fieldbus.ads.browse')}
        </Button>
      )}
      <input
        type="file"
        ref={file}
        accept=".csv"
        style={{ display: 'none' }}
        onChange={async (e) => {
          const f = e.target.files?.[0];
          e.target.value = '';
          if (!f) return;
          if (f.size > 512 * 1024) {
            invalid();
            return;
          }
          try {
            append(parseAdsCSV(await f.text()));
          } catch (err) {
            invalid(err);
          }
        }}
      />
      <Button size="small" onClick={() => file.current?.click()}>
        {t('common.import')} CSV
      </Button>
      <Button
        size="small"
        type="link"
        href={'data:text/csv;charset=utf-8,' + encodeURIComponent(adsTemplate)}
        download="ads.csv"
      >
        {t('common.template')}
      </Button>
      <Modal
        open={!!items && !!browse}
        title={t('Fieldbus.ads.browse')}
        onCancel={() => setItems(undefined)}
        okText={t('common.add') + ' (' + selected.length + ')'}
        okButtonProps={{ disabled: loading || !selected.length || overLimit }}
        onOk={() => append(selected.map((i) => adsCandidate(i)!))}
        width={680}
      >
        <Input.Search
          value={query}
          placeholder={t('SourceStream.search')}
          onChange={(e) => setQuery(e.target.value)}
          onSearch={search}
          loading={loading}
          maxLength={249}
          allowClear
        />
        {items && items.length > adsPointLimit && <Alert type="warning" message={t('Fieldbus.ads.limit')} />}
        {overLimit && <Alert type="warning" message={t('Fieldbus.ads.max')} />}
        <Button type="link" size="small" disabled={loading || !available.length} onClick={() => setSelected(available)}>
          {t('common.selectAll')} ({available.length})
        </Button>
        <Button type="link" size="small" disabled={!selected.length} onClick={() => setSelected([])}>
          {t('common.clear')}
        </Button>
        <Table<NativeResource>
          size="small"
          loading={loading}
          rowKey="id"
          dataSource={items?.slice(0, adsPointLimit)}
          pagination={{ pageSize: 10, showSizeChanger: false }}
          rowSelection={{
            selectedRowKeys: selected.map((i) => i.id),
            onChange: (_, rows) => setSelected(rows),
            getCheckboxProps: (i) => ({ disabled: !adsCandidate(i) || existing.has('symbol:' + i.name) }),
          }}
          columns={[
            { title: t('Fieldbus.pointAddress'), dataIndex: 'name', ellipsis: true },
            {
              title: t('Acquisition.pointType'),
              render: (_, item) => (
                <span title={adsCandidate(item) ? undefined : t('Fieldbus.ads.unsupported')}>
                  {String(item.metadata?.plcType)}
                  {adsCandidate(item) ? '' : ' —'}
                </span>
              ),
            },
            { title: t('Fieldbus.pointCount') + ' (B)', width: 100, render: (_, item) => String(item.metadata?.count) },
          ]}
        />
      </Modal>
    </Space>
  );
}
