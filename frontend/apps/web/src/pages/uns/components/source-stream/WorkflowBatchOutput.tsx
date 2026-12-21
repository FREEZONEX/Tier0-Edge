import { Alert, AutoComplete, Checkbox, Collapse } from 'antd';
import { useTranslate } from '@/hooks';
import HelpTooltip from '@/components/help-tooltip';
import { outputPaths, recordIdIssue, type WorkflowAction, type WorkflowTrace } from './program-workflow';
import { outputAt } from './workflow-data';
import { bindingValue, isRecord, recordFields } from './workflow-records';
import WorkflowValueEditor, { type WorkflowFieldTest } from './WorkflowValueEditor';
import WorkflowRecordList from './WorkflowRecordList';
import styles from './workflow.module.scss';

type Write = Extract<WorkflowAction, { kind: 'write' }>;
type BatchProps = {
  action: Write;
  onChange: (patch: Partial<Write>) => void;
  results: WorkflowTrace[];
};

function previewRecords(each: NonNullable<Write['each']>, results: WorkflowTrace[]) {
  const value = bindingValue(each.records, results);
  return Array.isArray(value) && value.every(isRecord) ? value : undefined;
}

function validIdentityPath(records: Record<string, unknown>[], path: string) {
  const seen = new Set<string>();
  for (const row of records) {
    const value = outputAt(row, path);
    if (typeof value !== 'string' && !Number.isSafeInteger(value)) return false;
    const id = String(value);
    if (recordIdIssue({ kind: 'text', value: id }) || seen.has(id)) return false;
    seen.add(id);
  }
  return true;
}

export function WorkflowBatchIdentity({ action, onChange, results }: BatchProps) {
  const t = useTranslate();
  const each = action.each;
  const custom = action.mode === 'create';
  if (!each || (custom && !each.identityPath)) return null;
  const records = previewRecords(each, results);
  const paths = records?.length ? outputPaths(records[0]).filter((path) => validIdentityPath(records, path)) : [];
  const error = !each.identityPath
    ? 'Workflow.issue.recordId'
    : records?.length && !validIdentityPath(records, each.identityPath)
      ? 'Ingest.invalidIdentity'
      : undefined;
  const label = t(custom ? 'Output.customRecordId' : 'Output.matchRecord');
  return (
    <div className={styles.field}>
      <span>
        {label}
        {!custom && <span className={styles['required-mark']}> *</span>}{' '}
        <HelpTooltip title={t(custom ? 'Output.customRecordIdHelp' : 'Ingest.identityHelp')} />
      </span>
      <AutoComplete
        allowClear={custom}
        aria-label={label}
        aria-invalid={Boolean(error)}
        status={error ? 'error' : undefined}
        value={each.identityPath}
        placeholder={t('Workflow.fieldPath')}
        options={paths.map((value) => ({ value }))}
        filterOption={(input, option) => String(option?.value).toLowerCase().includes(input.toLowerCase())}
        onChange={(identityPath) => onChange({ each: { ...each, identityPath: identityPath ?? '' } })}
      />
      {error && (
        <span className={styles['field-error']} role="alert">
          {t(error)}
        </span>
      )}
    </div>
  );
}

export default function WorkflowBatchOutput({
  action,
  onChange,
  steps,
  results,
  fieldTest,
}: BatchProps & {
  steps: { value: string; label: string }[];
  fieldTest: WorkflowFieldTest;
}) {
  const t = useTranslate();
  const each = action.each!;
  const records = previewRecords(each, results);
  const keys = records ? recordFields(records) : [];
  const change = (patch: Partial<typeof each>) => onChange({ each: { ...each, ...patch } });
  const preview = records?.map((row) =>
    each.fields
      ? Object.fromEntries(each.fields.filter((key) => Object.hasOwn(row, key)).map((key) => [key, row[key]]))
      : row
  );
  return (
    <div className={styles['form-stack']}>
      <label className={styles.field}>
        <span>
          {t('Ingest.recordList')} <span className={styles['required-mark']}>*</span>
        </span>
        <WorkflowValueEditor
          label={t('Ingest.recordList')}
          value={each.records}
          onChange={(records) => change({ records, identityPath: '', fields: undefined })}
          steps={steps}
          results={results}
          fieldTest={fieldTest}
        />
      </label>
      {!records && <Alert type="info" message={t('Ingest.fetchFirst')} />}
      <Collapse
        ghost
        items={[
          {
            key: 'fields',
            label: t('Ingest.selectFields'),
            children: (
              <Checkbox.Group
                value={each.fields ?? keys}
                options={keys}
                onChange={(fields) => change({ fields: fields as string[] })}
              />
            ),
          },
        ]}
      />
      {preview && <WorkflowRecordList records={preview} />}
    </div>
  );
}
