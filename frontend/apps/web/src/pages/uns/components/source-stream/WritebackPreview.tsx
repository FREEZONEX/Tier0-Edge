import { useState, type ReactNode } from 'react';
import { Checkmark, Lightning, Send } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import AuthoringSteps, { type AuthoringStep } from './AuthoringSteps';
import { protocolSupportsLiveReadback } from './protocol-adapters';
import type { WritebackSpec } from './writeback-program';
import styles from './stream-readme.module.scss';

export default function WritebackPreview({
  spec,
  name,
  showSource,
  timeoutMs,
}: {
  spec: WritebackSpec;
  name: string;
  showSource: (id: string, label: string) => ReactNode;
  timeoutMs: number;
}) {
  const t = useTranslate();
  const [current, setCurrent] = useState(0);
  const count = t('Writeback.targetCountTag', { count: spec.targets.length });
  const verify = spec.verifyReadback && protocolSupportsLiveReadback(spec.protocol);
  const items: AuthoringStep[] = [
    {
      key: 'trigger',
      group: 'input',
      groupLabel: t('Workflow.trigger'),
      icon: <Lightning />,
      title: t('Workflow.runMode.request'),
      summary: spec.entryId,
    },
    {
      key: 'writeback',
      group: 'output',
      groupLabel: t('SourceStream.output'),
      icon: <Send />,
      title: t(spec.transport === 'mqtt-publish' ? 'Workflow.deviceOp.publish' : 'Writeback.intent.writeback'),
      summary: name,
      detail: count,
    },
  ];
  if (verify)
    items.push({
      key: 'verify',
      group: 'input',
      groupLabel: t('SourceStream.input'),
      icon: <Checkmark />,
      title: t('Writeback.verifyReadback'),
      summary: name,
      detail: count,
    });
  const yesNo = (value: boolean) => t(value ? 'common.yes' : 'common.no');
  return (
    <AuthoringSteps items={items} current={current} onChange={setCurrent}>
      <div className={styles.properties}>
        {current === 0 ? (
          <>
            <div className={styles.property}>
              <span>{t('SourceStream.entryId')}</span>
              {spec.entryId}
            </div>
            <div className={styles.line}>
              {t('Writeback.requireConfirm')}
              <strong>{yesNo(spec.requireConfirm)}</strong>
            </div>
            <div className={styles.line}>
              {t('Writeback.requireReason')}
              <strong>{yesNo(spec.requireReason)}</strong>
            </div>
            <div className={styles.line}>
              {t('StreamReadme.timeout')}
              <strong>{t('StreamReadme.seconds', { seconds: timeoutMs / 1000 })}</strong>
            </div>
          </>
        ) : (
          <>
            <div className={styles.line}>
              {t('SourceStream.source')}
              {showSource(String(spec.sourceId), name)}
            </div>
            {spec.targets.map((target) => (
              <div className={styles.target} key={target.id}>
                <strong>{target.label}</strong>
                <code>{target.httpPath ? [target.httpMethod, target.httpPath].join(' ') : target.resourceRef}</code>
                {current === 1 && (
                  <>
                    <div className={styles.line}>
                      {t('Writeback.presetValue')}
                      <code>
                        {JSON.stringify(target.defaultValue)} {target.unit}
                      </code>
                    </div>
                    <div className={styles.line}>
                      {t('Writeback.allowOverride')}
                      <strong>{yesNo(target.allowOverride)}</strong>
                    </div>
                    {target.min != null && (
                      <div className={styles.line}>
                        {t('Writeback.minBound')}
                        <strong>{target.min}</strong>
                      </div>
                    )}
                    {target.max != null && (
                      <div className={styles.line}>
                        {t('Writeback.maxBound')}
                        <strong>{target.max}</strong>
                      </div>
                    )}
                  </>
                )}
              </div>
            ))}
          </>
        )}
      </div>
    </AuthoringSteps>
  );
}
