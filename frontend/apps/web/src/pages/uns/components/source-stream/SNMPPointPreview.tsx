import { type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useState } from 'react';
import { Alert, Select, Space } from 'antd';
import type { Source } from '@/apis/core-api/source-stream';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';

export default function SNMPPointPreview({ source, resourceRefs }: { source: Source; resourceRefs?: string[] }) {
  const api = useSourceStreamApi();
  const t = useTranslate();
  const options = (source.document.snmp?.points ?? [])
    .map((point) => ({ value: `snmp:${point.id}`, label: `${point.id} · ${point.oid}` }))
    .filter((option) => !resourceRefs || resourceRefs.includes(option.value));
  const [selected, setSelected] = useState<string>();
  const point = options.find((option) => option.value === selected)?.value ?? options[0]?.value;
  const revision = source.configRevision;
  const [attempt, setAttempt] = useState<{
    sourceId: RuntimeInt64;
    revision: RuntimeInt64;
    point: string;
    loading?: boolean;
    failed?: boolean;
    result?: string;
  }>();
  const current =
    attempt?.sourceId === source.id && attempt.revision === revision && attempt.point === point ? attempt : undefined;
  const read = async () => {
    if (!point || !revision) return;
    const pending = { sourceId: source.id, revision, point, loading: true };
    setAttempt(pending);
    try {
      const response = await api.resourcePreview(source.id, revision, point);
      const value = response.items?.[0]?.value;
      const result =
        response.configRevision === revision && response.resourceRef === point && value !== undefined
          ? JSON.stringify(value)
          : undefined;
      setAttempt((latest) =>
        latest === pending ? { ...pending, loading: false, failed: result === undefined, result } : latest
      );
    } catch {
      setAttempt((latest) => (latest === pending ? { ...pending, loading: false, failed: true } : latest));
    }
  };
  if (!point || !revision) return null;
  return (
    <Space wrap>
      <Select
        size="small"
        aria-label={t('SourceStream.snmp.selectPoint')}
        value={point}
        options={options}
        onChange={setSelected}
      />
      <ComButton size="small" loading={current?.loading} onClick={read}>
        {t('SourceStream.snmp.previewPoint')}
      </ComButton>
      {current?.failed && <Alert type="error" showIcon message={t('SourceStream.sourceReadFailed')} />}
      {current?.result !== undefined && (
        <output>
          <code>{current.result}</code>
        </output>
      )}
    </Space>
  );
}
