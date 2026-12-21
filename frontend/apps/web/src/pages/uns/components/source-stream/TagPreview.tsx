import { useLayoutEffect, useRef, useState } from 'react';
import { Alert, Button, Checkbox, Modal, Select, Space, Table } from 'antd';
import { sourceRequestErrorMessage } from './configuration-error';
import { ButtonPermission } from '@/common-types/button-permission';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import {
  compileTagTableAcquisition,
  uniqueTagResources,
  tagPointOutput,
  type TagTableSpec,
  type TagTableRow,
} from './tag-table-acquisition';

type Sample = {
  raw: unknown;
  data: { recordId: string; value: unknown; sampleTime: number; statusCode: string; quality: string };
};
function tagPreviewDocument(spec: TagTableSpec, tags: TagTableRow[]) {
  const selection = {
    ...spec,
    tags: tags.map((tag) => ({ ...tag, targetCollectionId: undefined })),
    pointOutput: { policy: { mode: 'every' as const } },
  };
  const resources = uniqueTagResources(selection);
  return {
    name: spec.protocol,
    description: '',
    timeoutMs: 5000,
    script: `module.exports = api => {const source=api.sources.use("tags"); api.stream.onMessage({ id:"preview",source,resourceRefs:${JSON.stringify(resources)} },async ctx=>ctx.input);};`,
    sources: [
      {
        alias: 'tags',
        sourceId: String(spec.sourceId),
        configRevision: spec.revision,
        resources,
        acquisition: compileTagTableAcquisition(selection),
      },
    ],
    extensions: { pointOutput: tagPointOutput(selection) },
  };
}
export default function TagPreview({
  spec,
  rows,
  data,
  onSample,
}: {
  spec: TagTableSpec;
  rows?: TagTableRow[];
  data?: unknown;
  onSample?: (text: string) => void;
}) {
  const t = useTranslate();
  const { api, readOnly, nodeId, engineerSite } = useSourceStreamScope();
  const [chosen, setChosen] = useState(() =>
    data && typeof data === 'object' && 'recordId' in data && typeof data.recordId === 'string' ? data.recordId : ''
  );
  const [busy, setBusy] = useState('');
  const [bad, setBad] = useState(false);
  const [error, setError] = useState('');
  const [samples, setSamples] = useState<Sample[]>([]);
  const active = useRef<AbortController>();
  const options = (rows ?? spec.tags).filter((tag) => tag.enabled);
  const point = options.find((tag) => tag.tagCode === chosen) ?? options[0];
  const tags = rows ? options : point ? [point] : [];
  const snapshot = JSON.stringify([
    spec.protocol,
    spec.sourceId,
    spec.revision,
    spec.adsMethod,
    spec.pollIntervalMs,
    tags,
  ]);
  useLayoutEffect(() => {
    setSamples([]);
    setError('');
    setBusy('');
    return () => {
      active.current?.abort();
      active.current = undefined;
    };
  }, [snapshot]);
  if (
    readOnly ||
    nodeId ||
    engineerSite ||
    !tags.length ||
    !hasPermission(ButtonPermission['uns.sourceManage']) ||
    !hasPermission(ButtonPermission['uns.streamExecute'])
  )
    return null;
  const read = async (method: 'poll' | 'subscribe') => {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller;
    setBusy(method);
    setError('');
    setSamples([]);
    setBad(false);
    try {
      const result = await api.test(
        tagPreviewDocument(spec, tags),
        { tagPreview: method },
        spec.revision,
        'fetch',
        'preview',
        controller.signal
      );
      if (controller.signal.aborted) return;
      const byTag = result.result.data as Record<string, Sample>;
      const list = tags.filter((tag) => Object.hasOwn(byTag, tag.tagCode)).map((tag) => byTag[tag.tagCode]);
      if (!list.length) throw new Error();
      setSamples(list);
      if (!rows && list.length === 1) onSample?.(JSON.stringify(list[0].data, null, 2));
    } catch (cause) {
      if (!controller.signal.aborted)
        setError(sourceRequestErrorMessage(cause, t, 'SourceStream.runError.SOURCE_READ_FAILED'));
    } finally {
      if (active.current === controller) {
        active.current = undefined;
        setBusy('');
      }
    }
  };
  const missing = tags.filter((tag) => samples.every((sample) => sample.data.recordId !== tag.tagCode));
  const value = (v: unknown) => (v == null ? '—' : String(v));
  return (
    <Space wrap size={6}>
      {!rows && (
        <Select
          showSearch
          optionFilterProp="label"
          style={{ minWidth: 160 }}
          value={point?.tagCode}
          onChange={(next) => {
            setChosen(next);
            onSample?.('');
          }}
          options={options.map((tag) => ({
            value: tag.tagCode,
            label: tag.name === tag.tagCode ? tag.name : tag.name + ' · ' + tag.tagCode,
          }))}
        />
      )}
      {busy ? (
        <Button size="small" onClick={() => active.current?.abort()}>
          {t('common.cancel')}
        </Button>
      ) : (
        <>
          <Button size="small" disabled={tags.length > 64} onClick={() => read('poll')}>
            {t('TagTable.read')}
          </Button>
          {spec.protocol === 'ads' && spec.adsMethod === 'subscribe' && (
            <Button size="small" disabled={tags.length > 64} onClick={() => read('subscribe')}>
              {t('Fieldbus.ads.listen')}
            </Button>
          )}
        </>
      )}
      {tags.length > 64 && t('TagTable.maxPreview')}
      {error && <Alert type="warning" message={error} />}
      {!rows && samples[0] && (
        <span>
          {value(samples[0].raw)} → {value(samples[0].data.value)} · {samples[0].data.statusCode} ·{' '}
          {new Date(samples[0].data.sampleTime).toLocaleTimeString()}
        </span>
      )}
      {rows && (
        <Modal
          title={t('TagTable.results') + ' (' + samples.length + '/' + tags.length + ')'}
          width={760}
          open={!!samples.length}
          onCancel={() => setSamples([])}
          footer={null}
        >
          {!!missing.length && (
            <Alert
              type="warning"
              message={t('TagTable.noValue') + ' · ' + missing.map((tag) => tag.tagCode).join(', ')}
            />
          )}
          <Checkbox checked={bad} onChange={(e) => setBad(e.target.checked)}>
            {t('TagTable.badOnly')}
          </Checkbox>
          <Table<Sample>
            rowKey={(s) => s.data.recordId}
            size="small"
            dataSource={bad ? samples.filter((s) => s.data.quality !== 'good') : samples}
            columns={[
              { title: t('FlowTagTable.colTag'), render: (_, s) => s.data.recordId, ellipsis: true },
              { title: t('TagTable.raw'), render: (_, s) => value(s.raw), ellipsis: true },
              { title: t('UnsMeta.currentValue'), render: (_, s) => value(s.data.value), ellipsis: true },
              { title: t('UnsMeta.quality'), render: (_, s) => s.data.statusCode },
              {
                title: t('SourceStream.diag.minute'),
                render: (_, s) => new Date(s.data.sampleTime).toLocaleTimeString(),
              },
              ...(onSample
                ? [
                    {
                      title: '',
                      render: (_: unknown, s: Sample) => (
                        <Button
                          type="link"
                          onClick={() => {
                            onSample(JSON.stringify(s.data, null, 2));
                            setSamples([]);
                          }}
                        >
                          {t('TagTable.use')}
                        </Button>
                      ),
                    },
                  ]
                : []),
            ]}
          />
        </Modal>
      )}
    </Space>
  );
}
