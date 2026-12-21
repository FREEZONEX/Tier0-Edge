import { useEffect, useState } from 'react';
import { Alert, Space } from 'antd';
import { WarningAlt } from '@carbon/icons-react';
import { discoverCapabilities, type PublicCapability } from '@/apis/core-api/capabilities';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useTranslate } from '@/hooks';
import { operationUnavailableReason, readinessReasonKey } from '@/apis/core-api/capability-operation';
import styles from './index.module.scss';

// UI explicitly refreshes platform evidence while visible. It never extends proof
// expiry or maps aggregate readiness to an individual resource execution state.
const refreshIntervalMs = 1000;

export function useCapabilityReadiness(code: 'source' | 'stream') {
  const { nodeId } = useSourceStreamScope();
  const [capability, setCapability] = useState<PublicCapability>();
  const [failed, setFailed] = useState(false);
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (nodeId) return;
    let stopped = false;
    let timer: ReturnType<typeof setTimeout>;
    let waitingClock: ReturnType<typeof setInterval> | undefined;
    const refresh = async () => {
      if (document.hidden) {
        setNow(Date.now());
        timer = setTimeout(refresh, refreshIntervalMs);
        return;
      }
      // 正常轮询同时更新快照和时间。请求迟迟未返回时仍检查旧凭证是否过期。
      waitingClock = setInterval(() => setNow(Date.now()), refreshIntervalMs);
      try {
        const result = await discoverCapabilities();
        if (!stopped) {
          setCapability(result.capabilities.find((item) => item.code === code));
          setFailed(false);
        }
      } catch {
        if (!stopped) {
          setCapability(undefined);
          setFailed(true);
        }
      } finally {
        clearInterval(waitingClock);
        if (!stopped) {
          setNow(Date.now());
          timer = setTimeout(refresh, refreshIntervalMs);
        }
      }
    };
    void refresh();
    return () => {
      stopped = true;
      clearTimeout(timer);
      clearInterval(waitingClock);
    };
  }, [code, nodeId]);
  const blocked = (name: string) => {
    if (nodeId) return false; // Fleet keeps its own resource-bound status/auth path.
    if (name === 'disable' && !capability) return false; // Safe stop still rechecks real auth and revision guards.
    return !!operationUnavailableReason(capability?.operations?.find((item) => item.operation === name));
  };
  return { capability, failed, blocked, remote: !!nodeId, now };
}
const operationLabels: Record<string, string> = {
  read: 'common.detail',
  configure: 'SourceStream.connection',
  test: 'SourceStream.testConnection',
  discover: 'SourceStream.discover',
  enable: 'SourceStream.enableSource',
  disable: 'SourceStream.disableSource',
  validate: 'SourceStream.validate',
  deploy: 'SourceStream.publish',
  execute: 'SourceStream.invoke',
};
export function CapabilityReadinessNotice({
  value,
  compact,
}: {
  value: ReturnType<typeof useCapabilityReadiness>;
  compact?: boolean;
}) {
  const t = useTranslate();
  if (value.remote) return null;
  const expired = !!value.capability?.validUntil && Date.parse(value.capability.validUntil) <= value.now;
  const reason = value.failed
    ? 'DEPENDENCIES_NOT_READY'
    : expired
      ? 'READINESS_EXPIRED'
      : value.capability?.state !== 'ready'
        ? value.capability?.reasonCode
        : undefined;
  const unavailable = (value.capability?.operations ?? []).flatMap((operation) => {
    const reasonCode = operationUnavailableReason(operation, value.now);
    return reasonCode && reasonCode !== reason ? [{ operation: operation.operation, reasonCode }] : [];
  });
  if (!reason && unavailable.length === 0) return null;
  const operationLabel = (name: string) => {
    const label =
      value.capability?.code === 'stream' && name === 'configure'
        ? 'SourceStream.editProgram'
        : value.capability?.code === 'stream' && name === 'disable'
          ? 'SourceStream.disableStream'
          : operationLabels[name];
    return label ? t(label) : name;
  };
  if (compact) {
    const reasons = new Map<string, string[]>();
    for (const { operation, reasonCode } of unavailable) {
      const key = readinessReasonKey(reasonCode);
      reasons.set(key, [...(reasons.get(key) ?? []), operationLabel(operation)]);
    }
    const message = reason ? t(readinessReasonKey(reason)) : t('SourceStream.diag.limitedOperations');
    return reasons.size ? (
      <details className={styles['runtime-notice']}>
        <summary>
          <WarningAlt size={16} /> {message}
        </summary>
        {Array.from(reasons, ([key, names]) => (
          <div key={key}>
            <strong>{names.join(' / ')}</strong> · {t(key)}
          </div>
        ))}
      </details>
    ) : (
      <Alert type="warning" showIcon message={message} />
    );
  }
  return (
    <Alert
      type="warning"
      showIcon
      message={t('SourceStream.platformReadiness')}
      description={
        <Space direction="vertical" size={0}>
          {reason && <span>{t(readinessReasonKey(reason))}</span>}
          {unavailable.map(({ operation, reasonCode }) => (
            <span key={operation}>
              {operationLabel(operation)}: {t(readinessReasonKey(reasonCode))}
            </span>
          ))}
        </Space>
      }
    />
  );
}
