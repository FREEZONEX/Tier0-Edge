import { AutoComplete, Select } from 'antd';
import { useTranslate } from '@/hooks';
import { eventResources, type WorkflowTrigger } from './program-workflow';
import { sampleResource } from './workflow-test-input';
import styles from './workflow.module.scss';

export default function WorkflowEventSample({
  trigger,
  resource,
  disabled,
  onChange,
}: {
  trigger: WorkflowTrigger;
  resource?: string;
  disabled: boolean;
  onChange: (resource: string) => void;
}) {
  const t = useTranslate();
  if (trigger.kind !== 'source-event' || !trigger.source || trigger.opcua || trigger.tags || trigger.collector)
    return null;
  const refs = eventResources(trigger.source);
  const wildcard = refs.some((ref) => ref.startsWith('mqtt:') && /[+#]/.test(ref));
  if (!wildcard && refs.length < 2) return null;
  const value = resource ?? sampleResource(trigger);
  const label = t(trigger.source.resource.startsWith('mqtt:') ? 'Workflow.eventTopic' : 'Workflow.eventResource');
  return (
    <label className={styles.field}>
      <span>{label}</span>
      {wildcard ? (
        <AutoComplete
          aria-label={label}
          disabled={disabled}
          value={value?.slice(5) ?? ''}
          placeholder={trigger.source.resource.slice(5)}
          status={value && !sampleResource(trigger, value) ? 'error' : undefined}
          options={refs.filter((ref) => !/[+#]/.test(ref)).map((ref) => ({ value: ref.slice(5) }))}
          onChange={(topic: string) => onChange('mqtt:' + topic)}
        />
      ) : (
        <Select
          showSearch
          aria-label={label}
          disabled={disabled}
          value={value}
          options={refs.map((ref) => ({ value: ref, label: ref.replace(/^mqtt:/, '') }))}
          onChange={onChange}
        />
      )}
      {value && !sampleResource(trigger, value) && <span role="alert">{t('Workflow.issue.unmatchedTopic')}</span>}
    </label>
  );
}
