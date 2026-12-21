import { useLayoutEffect, useRef, useState } from 'react';
import { useRequest } from 'ahooks';
import { Alert, Select } from 'antd';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { namespace, readOpcuaSample, readableRef } from './workflow-opcua-sample';
import { type WorkflowTrigger } from './program-workflow';
import styles from './workflow.module.scss';

export default function WorkflowOpcuaSample({
  trigger,
  includeSchema,
  input,
  onInput,
}: {
  trigger: WorkflowTrigger;
  includeSchema?: boolean;
  input: string;
  onInput: (input: string) => void;
}) {
  const t = useTranslate();
  const { api, readOnly } = useSourceStreamScope();
  const canFetch = !readOnly && hasPermission(ButtonPermission['uns.streamExecute']);
  const source = trigger.source!;
  const opcua = trigger.opcua!;
  const validRevision = Number.isSafeInteger(source.configRevision) && Number(source.configRevision) > 0;
  const { data, error, refresh } = useRequest(() => api.resourceCatalog(Number(source.id), source.configRevision!), {
    ready: validRevision,
    refreshDeps: [api, source.id, source.configRevision],
  });
  const available = validRevision
    ? opcua.nodeIds.filter((id) => readableRef(data, id) || (canFetch && opcua.namespaceUris?.[namespace(id)]))
    : [];
  const [chosen, setChosen] = useState('');
  const point = available.includes(chosen) ? chosen : available[0];
  const snapshot = JSON.stringify([source.id, source.configRevision, opcua.namespaceUris, input, point]);
  const [attempt, setAttempt] = useState<{ snapshot: string; state: 'loading' | 'error' }>();
  const status = attempt?.snapshot === snapshot ? attempt.state : undefined;
  const active = useRef<symbol>();
  useLayoutEffect(() => {
    active.current = Symbol();
    return () => {
      active.current = undefined;
    };
  }, [snapshot]);
  const sample = async () => {
    if (!point || !source.configRevision) return;
    const request = active.current;
    setAttempt({ snapshot, state: 'loading' });
    try {
      const value = await readOpcuaSample(
        api,
        trigger,
        point,
        readableRef(data, point),
        canFetch,
        includeSchema && hasPermission(ButtonPermission['uns.sources'])
      );
      if (request !== active.current) return;
      if (!value) {
        setAttempt({ snapshot, state: 'error' });
        return;
      }
      onInput(JSON.stringify(value, null, 2));
      setAttempt(undefined);
    } catch {
      if (request === active.current) setAttempt({ snapshot, state: 'error' });
    }
  };
  return (
    <div className={styles['form-stack']}>
      <div className={styles['inline-row']}>
        {available.length > 1 && (
          <Select
            value={point}
            aria-label={t('SourceStream.nodeIds')}
            options={available.map((value) => ({ value }))}
            onChange={setChosen}
          />
        )}
        <ComButton onClick={sample} loading={status === 'loading'} disabled={!point}>
          {t('Writeback.readCurrentValues')}
        </ComButton>
        <HelpTooltip title={t('Workflow.opcuaReadHint')} />
      </div>
      {!validRevision && <Alert type="info" message={t('Acquisition.reselect')} />}
      {validRevision && !!data && !available.length && (
        <Alert type="info" message={t('Workflow.opcuaReadUnavailable')} />
      )}
      {((error && !canFetch) || status === 'error') && (
        <Alert
          type="error"
          message={t('SourceStream.sourceReadFailed')}
          action={error && <ComButton onClick={refresh}>{t('SourceStream.refresh')}</ComButton>}
        />
      )}
    </div>
  );
}
