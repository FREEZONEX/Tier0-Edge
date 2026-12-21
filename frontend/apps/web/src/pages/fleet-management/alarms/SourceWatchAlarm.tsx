import { useCallback, useState } from 'react';
import {
  getAlarmRules,
  getLocalAlarmRules,
  putAlarmRule,
  putLocalAlarmRule,
  type AlarmRule,
} from '@/apis/core-api/fleet-alarms';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { defaultRule, useAlarmRead } from './alarm-targets';
import FleetAlarmRule from './FleetAlarmRule';
import styles from './FleetAlarms.module.scss';

export function SourceName({ sourceId, alias }: { sourceId: string; alias?: string }) {
  const api = useSourceStreamApi();
  const loadSource = useCallback(
    (signal: AbortSignal) => api.source(sourceId, { signal, _noMessage: true }),
    [api, sourceId]
  );
  const sourceName = useAlarmRead(loadSource).data?.name || alias || '#' + sourceId;
  return <span title={sourceName}>{sourceName}</span>;
}
export default function SourceWatchAlarm({
  sourceId,
  nodeId,
  canWrite,
}: {
  sourceId: string;
  nodeId?: string;
  canWrite: boolean;
}) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const [applied, setApplied] = useState<AlarmRule>();
  const loadRules = useCallback(
    (signal: AbortSignal) =>
      nodeId ? getAlarmRules(nodeId, signal, { sourceId }) : getLocalAlarmRules({ sourceId }, signal),
    [nodeId, sourceId]
  );
  const load = useAlarmRead(loadRules);
  const persisted = load.data?.items.find((rule) => rule.kind === 'sourceWatch' && rule.binding.sourceId === sourceId);
  const rule =
    applied && applied.binding.sourceId === sourceId && applied.revision >= (persisted?.revision ?? 0)
      ? applied
      : (persisted ?? defaultRule('sourceWatch', { sourceId }));
  const readOnly = !canWrite || !hasPermission(ButtonPermission['uns.sourceManage']) || !load.data || load.loading;
  const apply = async (next: AlarmRule) => {
    const saved = nodeId ? await putAlarmRule(nodeId, next, { sourceId }) : await putLocalAlarmRule({ sourceId }, next);
    setApplied(saved);
  };

  if (load.failed)
    return (
      <div role="alert" className={styles.alarmNotice}>
        {t('rulesLoadFailed')}{' '}
        <button type="button" onClick={load.refresh}>
          {t('refresh')}
        </button>
      </div>
    );
  if (load.loading)
    return (
      <span role="status" className={styles.muted}>
        {common('loading')}
      </span>
    );
  return (
    <FleetAlarmRule
      key={`${sourceId}/${rule.revision}`}
      rule={{ ...rule, kind: 'sourceWatch' }}
      note={t('sourceShared')}
      readOnly={readOnly}
      onApply={apply}
    />
  );
}
