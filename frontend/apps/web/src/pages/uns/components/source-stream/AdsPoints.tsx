import { useState, type ReactNode } from 'react';
import { Alert, Button, Input, Modal, Table, message } from 'antd';
import { useTranslate } from '@/hooks';
import type { NativeResource } from '@/apis/core-api/source-stream';
import {
  type AdsPoint,
  AdsCsvError,
  adsCandidate,
  adsPointLimit,
  mergeAdsPoints,
  parseAdsCSV,
  tpySymbols,
} from './ads-points.ts';

type BrowseAds = (query: string) => Promise<NativeResource[]>;

export type AdsPointActions = {
  browse?: () => void;
  importCsv: () => void;
  loading: boolean;
};

export default function AdsPoints({
  points,
  onChange,
  browse,
  renderActions,
}: {
  points: AdsPoint[];
  onChange: (points: AdsPoint[]) => void;
  browse?: BrowseAds;
  renderActions: (actions: AdsPointActions) => ReactNode;
}) {
  const t = useTranslate();
  const [file, setFile] = useState<HTMLInputElement | null>(null);
  const [items, setItems] = useState<NativeResource[]>();
  const [offline, setOffline] = useState<NativeResource[]>();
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
    if (offline) {
      setSelected([]);
      setItems(offline.filter((item) => item.name.toLowerCase().includes(q.trim().toLowerCase())));
      return;
    }
    if (!browse || loading) return;
    setLoading(true);
    setSelected([]);
    try {
      setItems(await browse(q.trim()));
    } catch {
      setItems(undefined);
      setOffline(undefined);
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
      setOffline(undefined);
    } catch (err) {
      invalid(err);
    }
  };
  return (
    <>
      {renderActions({
        loading: loading && !items,
        importCsv: () => file?.click(),
        browse: browse
          ? () => {
              setQuery('');
              void search('');
            }
          : undefined,
      })}
      <input
        type="file"
        ref={setFile}
        accept=".csv,.tpy"
        style={{ display: 'none' }}
        onChange={async (e) => {
          const f = e.target.files?.[0];
          e.target.value = '';
          if (!f) return;
          if (/\.tpy$/i.test(f.name)) {
            try {
              if (f.size > 16 * 1024 * 1024) throw new Error('limit');
              const symbols = tpySymbols(await f.text());
              setQuery('');
              setSelected([]);
              setOffline(symbols);
              setItems(symbols);
            } catch {
              message.error(t('Fieldbus.ads.badTpy'));
            }
            return;
          }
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
      <Modal
        open={!!items}
        title={t('Fieldbus.ads.browse')}
        onCancel={() => {
          setItems(undefined);
          setOffline(undefined);
        }}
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
    </>
  );
}
