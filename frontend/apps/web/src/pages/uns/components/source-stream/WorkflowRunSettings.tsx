import { Input, InputNumber, Select } from 'antd';
import { useTranslate } from '@/hooks';
import InternalResourceSelect from './InternalResourceSelect';
import HelpTooltip from '@/components/help-tooltip';
import { validWorkflowInterval, WORKFLOW_LIMITS, type WorkflowTrigger } from './program-workflow';
import styles from './workflow.module.scss';

type TriggerProps = {
  value: WorkflowTrigger;
  onChange: (value: WorkflowTrigger) => void;
  readOnly: boolean;
};

export default function WorkflowRunSettings({ value, onChange, readOnly }: TriggerProps) {
  const t = useTranslate();
  const invalidInterval = value.kind === 'interval' && !validWorkflowInterval(value.intervalMs);
  return (
    <section className={styles['form-stack']} aria-label={t('Workflow.runMode')}>
      {!value.ingress && (
        <div className={styles.field}>
          <span className={styles['run-mode-label']}>
            {t('Workflow.runMode')}
            <HelpTooltip title={t(`Workflow.runHint.${value.kind}`)} />
          </span>
          <Select
            aria-label={t('Workflow.runMode')}
            value={value.kind}
            disabled={readOnly}
            options={['request', 'interval', 'source-event', 'uns-event'].map((kind) => ({
              value: kind,
              label: t(`Workflow.runMode.${kind}`),
            }))}
            onChange={(kind) => onChange({ ...value, kind: kind as WorkflowTrigger['kind'] })}
          />
        </div>
      )}
      {value.kind === 'interval' && (
        <label className={styles.field}>
          <span>{t('Workflow.intervalSeconds')}</span>
          <InputNumber
            aria-label={t('Workflow.intervalSeconds')}
            min={WORKFLOW_LIMITS.minIntervalMs / 1000}
            max={WORKFLOW_LIMITS.maxIntervalMs / 1000}
            precision={0}
            disabled={readOnly}
            value={value.intervalMs / 1000}
            status={invalidInterval ? 'error' : undefined}
            onChange={(seconds) => onChange({ ...value, intervalMs: (seconds ?? 0) * 1000 })}
          />
          {invalidInterval && <span role="alert">{t('Workflow.issue.interval')}</span>}
        </label>
      )}
      {value.kind === 'uns-event' && (
        <div className={styles.field}>
          <span>{t('UnsGraph.topic')}</span>
          <InternalResourceSelect
            topicsOnly
            disabled={readOnly}
            ariaLabel={t('UnsGraph.topic')}
            value={value.topics}
            onChange={(topics) => !readOnly && onChange({ ...value, topics })}
          />
        </div>
      )}
      {value.ingress && (
        <div className={styles['form-stack']}>
          <label className={styles.field}>
            <span>{t('SourceStream.source')}</span>
            <Input readOnly value={value.ingress.source.name} />
          </label>
          <div className={styles['request-line']}>
            <label className={styles.field}>
              <span>{t('Workflow.method')}</span>
              <Select
                aria-label={t('Workflow.method')}
                disabled={readOnly}
                value={value.ingress.method}
                options={['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].map((method) => ({ value: method }))}
                onChange={(method) => onChange({ ...value, ingress: { ...value.ingress!, method } })}
              />
            </label>
            <label className={styles.field}>
              <span>{t('Workflow.requestPath')}</span>
              <Input
                aria-label={t('Workflow.requestPath')}
                disabled={readOnly}
                value={value.ingress.path}
                onChange={(event) => onChange({ ...value, ingress: { ...value.ingress!, path: event.target.value } })}
              />
            </label>
          </div>
        </div>
      )}
    </section>
  );
}
