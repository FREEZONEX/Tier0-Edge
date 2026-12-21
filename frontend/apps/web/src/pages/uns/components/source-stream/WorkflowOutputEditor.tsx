import { useEffect, useMemo, useState } from 'react';
import { Alert, AutoComplete, Collapse, Segmented, Select } from 'antd';
import { Add, Close } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import HelpTooltip from '@/components/help-tooltip';
import { ButtonPermission } from '@/common-types/button-permission';
import { metadataApi, type UnsMetadata, type UnsRecord } from '@/apis/core-api/uns-metadata';
import { useTranslate } from '@/hooks';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { sampleSchemaForRecord } from '../metadata/data-values';
import CollectionPreview from '../metadata/collection-preview';
import MetadataEditor from '../metadata/metadata-editor';
import { fieldPaths } from '../metadata/schema-editor';
import { schemaFieldType } from '../metadata/schema-field-model';
import WorkflowValueEditor, { type WorkflowFieldTest } from './WorkflowValueEditor';
import WorkflowDataView from './WorkflowDataView';
import { outputAt } from './workflow-data';
import {
  literalFieldTypeMismatch,
  usesGeneratedRecordId,
  recordIdIssue,
  type WorkflowAction,
  type WorkflowTrace,
  type WorkflowValue,
} from './program-workflow';
import styles from './workflow.module.scss';
import WorkflowBatchOutput, { WorkflowBatchIdentity } from './WorkflowBatchOutput';
import { recordLists } from './workflow-records';

type WriteAction = Extract<WorkflowAction, { kind: 'write' }>;
const EMPTY_TEXT: WorkflowValue = { kind: 'text', value: '' };

function previewValue(value: WorkflowValue, results: WorkflowTrace[]): unknown {
  if (value.kind === 'text') return value.value;
  if (value.kind === 'field') return outputAt(results.find((item) => item.id === value.step)?.output, value.path);
  try {
    return JSON.parse(value.value);
  } catch {
    return undefined;
  }
}

function isEmptyText(value: WorkflowValue): boolean {
  return value.kind === 'text' && value.value === '';
}

export default function WorkflowOutputEditor({
  tagOutput,
  action,
  collection,
  items,
  onSaved,
  onChange,
  steps,
  results,
  fieldTest,
}: {
  tagOutput?: boolean;
  action: WriteAction;
  collection?: UnsMetadata;
  items: UnsMetadata[];
  onSaved: (meta: UnsMetadata) => void;
  onChange: (patch: Partial<WriteAction>) => void;
  steps: { value: string; label: string }[];
  results: WorkflowTrace[];
  fieldTest: WorkflowFieldTest;
}) {
  const t = useTranslate();
  const { nodeId } = useSourceStreamScope();
  const [namespace, setNamespace] = useState(false);
  const [existingRecords, setExistingRecords] = useState<UnsRecord[]>([]);
  const mode = action.mode || 'replace';
  const generatedId = usesGeneratedRecordId(action);
  const collectionId = mode !== 'create' && !action.each && !nodeId ? collection?.id : undefined;

  useEffect(() => {
    if (!collectionId) {
      setExistingRecords([]);
      return;
    }
    const controller = new AbortController();
    metadataApi
      .records(collectionId, { page: 1, size: 50 }, controller.signal)
      .then((page) => {
        if (!controller.signal.aborted) setExistingRecords(page.list ?? []);
      })
      .catch(() => {
        if (!controller.signal.aborted) setExistingRecords([]);
      });
    return () => controller.abort();
  }, [collectionId]);

  const recordSuggestions = useMemo(
    () =>
      existingRecords.map((rec) => {
        const previewPairs = Object.entries(rec.data || {})
          .filter(([, v]) => v !== null && v !== undefined && typeof v !== 'object')
          .slice(0, 2)
          .map(([k, v]) => `${k}=${String(v).slice(0, 24)}`);
        return {
          value: rec.id,
          label: previewPairs.length ? `${rec.id} · ${previewPairs.join(', ')}` : rec.id,
        };
      }),
    [existingRecords]
  );

  const sampleOnly = mode === 'sample';
  const recordId = previewValue(action.recordId, results);
  const schema = sampleOnly
    ? sampleSchemaForRecord(
        collection?.data,
        existingRecords.find((row) => row.id === String(recordId))
      )
    : collection?.data.recordSchema;
  const optionalBindings = sampleOnly ? (['time', 'quality'] as const) : (['sample', 'time', 'quality'] as const);
  const properties = schema?.properties || {};
  const schemaKeys = Object.keys(properties);
  const schemaKeySet = new Set(schemaKeys);
  const requiredSet = new Set(schema?.required || []);
  const fields = action.fields;
  const modeHelp = mode === 'create' && !generatedId ? 'Output.customRecordIdHelp' : `Output.modeHelp.${mode}`;
  const partial = mode === 'upsert' || mode === 'update';
  const missing =
    fields && mode !== 'update'
      ? (schema?.required || []).filter((key) => !fields.some((field) => field.key === key))
      : [];
  const idIssue = generatedId ? undefined : recordIdIssue(action.recordId);
  const values = fields?.map((field) => [field.key, previewValue(field.value, results)] as const);
  const preview = values
    ? values.length > 0 && values.every(([, value]) => value !== undefined)
      ? Object.fromEntries(values)
      : undefined
    : previewValue(action.record, results);

  const setSchemaFieldValue = (key: string, nextValue: WorkflowValue) => {
    const current = fields ?? [];
    if (isEmptyText(nextValue)) {
      onChange({ fields: current.filter((item) => item.key !== key) });
      return;
    }
    const exists = current.some((item) => item.key === key);
    onChange({
      fields: exists
        ? current.map((item) => (item.key === key ? { key, value: nextValue } : item))
        : [...current, { key, value: nextValue }],
    });
  };

  const extraFields = (fields ?? [])
    .map((field, idx) => ({ field, idx }))
    .filter(({ field }) => !schemaKeySet.has(field.key));

  const bind = (label: string, value: WorkflowValue, change: (value: WorkflowValue) => void) => (
    <div className={styles.field}>
      <span>{label}</span>
      <WorkflowValueEditor
        label={label}
        value={value}
        onChange={change}
        steps={steps}
        results={results}
        fieldTest={fieldTest}
      />
    </div>
  );

  const advancedCount = (action.unset?.length ? 1 : 0) + optionalBindings.filter((key) => Boolean(action[key])).length;

  const advancedLabel = advancedCount
    ? `${t('Output.advanced', {}, 'Advanced')} (${advancedCount})`
    : t('Output.advanced', {}, 'Advanced');

  return (
    <div className={styles['form-stack']}>
      <label className={styles.field}>
        <span>
          {t('Output.writeMode')} <HelpTooltip title={t(modeHelp)} />
        </span>
        <Select
          aria-label={t('Output.writeMode')}
          value={mode}
          options={(['create', 'update', 'upsert', 'replace', 'sample'] as const).map((value) => ({
            value,
            label:
              tagOutput && ['create', 'upsert', 'sample'].includes(value)
                ? t(`TagTable.mode.${value}`)
                : t(`Output.mode.${value}`),
            disabled:
              value === 'sample' &&
              !!collection &&
              !collection.data.sampleSchema &&
              collection.data.sampleSchemaMode !== 'record',
          }))}
          onChange={(nextMode) =>
            onChange({
              mode: nextMode,
              ...(nextMode === 'sample' &&
                action.sample && { record: action.sample, fields: undefined, sample: undefined }),
              unset: ['upsert', 'update'].includes(nextMode) ? action.unset : undefined,
              ...(nextMode === 'create' && {
                recordId: EMPTY_TEXT,
                ...(action.each && { each: { ...action.each, identityPath: '' } }),
              }),
            })
          }
        />
      </label>

      {action.each ? (
        <WorkflowBatchOutput
          action={action}
          onChange={onChange}
          steps={steps}
          results={results}
          fieldTest={fieldTest}
        />
      ) : (
        <div className={styles.field}>
          <div className={styles['field-heading']}>
            <span>
              {t(fields !== undefined ? 'Output.mapFields' : sampleOnly ? 'Workflow.sample' : 'Output.wholeRecord')}{' '}
              <HelpTooltip title={t('Output.mapFieldsHelp')} />
            </span>
            <ComButton
              type="link"
              size="small"
              onClick={() =>
                onChange({
                  fields: fields !== undefined ? undefined : schemaKeys.length ? [] : [{ key: '', value: EMPTY_TEXT }],
                })
              }
            >
              {fields !== undefined
                ? t('Output.useWholeObject', {}, 'Pass whole object')
                : t('Output.useFieldList', {}, 'Map by column')}
            </ComButton>
          </div>

          {fields !== undefined ? (
            <div className={styles['column-field-list']}>
              {schemaKeys.map((colKey) => {
                const currentField = fields.find((item) => item.key === colKey);
                const fieldSchema = properties[colKey];
                const typeMismatch = currentField && literalFieldTypeMismatch(currentField.value, fieldSchema);
                const isRequired = requiredSet.has(colKey) && !partial;
                return (
                  <div className={styles['column-field-row']} key={colKey}>
                    <div className={styles['column-field-head']}>
                      <span className={styles['column-field-name']}>
                        {colKey}
                        {isRequired && <span className={styles['required-mark']}> *</span>}
                      </span>
                      <span className={styles['column-type-meta']}>
                        {schemaFieldType(fieldSchema)}
                        {fieldSchema.unit ? ` · ${fieldSchema.unit}` : ''}
                      </span>
                    </div>
                    <WorkflowValueEditor
                      label={colKey}
                      invalid={typeMismatch}
                      value={currentField?.value ?? EMPTY_TEXT}
                      placeholder={
                        partial ? t('Output.leaveBlankToKeep', {}, 'Leave blank to keep existing') : undefined
                      }
                      steps={steps}
                      results={results}
                      fieldTest={fieldTest}
                      onChange={(nextVal) => setSchemaFieldValue(colKey, nextVal)}
                    />
                    {typeMismatch && (
                      <span className={styles['field-error']} role="alert">
                        {t('Output.mappedTypeError', { type: schemaFieldType(fieldSchema) })}
                      </span>
                    )}
                  </div>
                );
              })}

              {extraFields.map(({ field, idx }) => (
                <div className={styles['mapping-field']} key={idx}>
                  <div className={styles['inline-row']}>
                    <AutoComplete
                      aria-label={`${t('Workflow.outputField')} ${idx + 1}`}
                      style={{ flex: 1 }}
                      value={field.key}
                      placeholder={t('Workflow.outputField')}
                      options={schemaKeys.map((key) => ({ value: key }))}
                      onChange={(key) =>
                        onChange({ fields: fields.map((item, i) => (i === idx ? { ...item, key } : item)) })
                      }
                    />
                    <ComButton
                      type="text"
                      size="small"
                      aria-label={`${t('Workflow.removeField')} ${field.key}`}
                      icon={<Close />}
                      onClick={() => onChange({ fields: fields.filter((_, i) => i !== idx) })}
                    />
                  </div>
                  <WorkflowValueEditor
                    label={field.key || t('Workflow.outputField')}
                    value={field.value}
                    steps={steps}
                    results={results}
                    fieldTest={fieldTest}
                    onChange={(value) =>
                      onChange({ fields: fields.map((item, i) => (i === idx ? { ...item, value } : item)) })
                    }
                  />
                </div>
              ))}

              {(schema?.additionalProperties !== false || !schemaKeys.length) && (
                <ComButton
                  type="text"
                  size="small"
                  className={styles['add-custom-field']}
                  icon={<Add size={14} />}
                  onClick={() => onChange({ fields: [...fields, { key: '', value: EMPTY_TEXT }] })}
                >
                  {t('Output.addCustomField', {}, 'Add custom field')}
                </ComButton>
              )}

              {!!missing.length && (
                <Alert
                  type="warning"
                  message={t(mode === 'upsert' ? 'Output.requiredOnInsert' : 'Output.missingRequired', {
                    fields: missing.join(', '),
                  })}
                />
              )}
            </div>
          ) : (
            <WorkflowValueEditor
              label={t(sampleOnly ? 'Workflow.sample' : 'Workflow.record')}
              value={action.record}
              onChange={(record) => onChange({ record })}
              steps={steps}
              results={results}
              fieldTest={fieldTest}
            />
          )}
        </div>
      )}

      {mode === 'replace' && <Alert type="warning" showIcon message={t('Output.replaceWarning')} />}
      {!generatedId &&
        (action.each ? (
          <WorkflowBatchIdentity action={action} onChange={onChange} results={results} />
        ) : (
          <div className={styles.field}>
            <div className={styles['field-heading']}>
              <span>
                {t(mode === 'create' ? 'Output.customRecordId' : 'Output.matchRecord')}
                {mode !== 'create' && <span className={styles['required-mark']}> *</span>}{' '}
                <HelpTooltip title={t(mode === 'create' ? 'Output.customRecordIdHelp' : 'Output.recordIdentityHelp')} />
              </span>
            </div>
            <WorkflowValueEditor
              label={t(mode === 'create' ? 'Output.customRecordId' : 'Output.matchRecord')}
              value={action.recordId}
              onChange={(nextRecordId) => onChange({ recordId: nextRecordId })}
              steps={steps}
              results={results}
              fieldTest={fieldTest}
              suggestions={recordSuggestions}
              placeholder={t('Output.identityPlaceholder')}
              invalid={!!idIssue}
            />
            {idIssue && (
              <span className={styles['field-error']} role="alert">
                {t(`Workflow.issue.${idIssue}`)}
              </span>
            )}
          </div>
        ))}

      <div className={styles['request-options']}>
        <Collapse
          ghost
          size="small"
          items={[
            {
              key: 'advanced',
              label: advancedLabel,
              children: (
                <div className={styles['form-stack']}>
                  <div className={styles.field}>
                    <span>{t('Output.granularity', {}, 'Records')}</span>
                    <Segmented
                      value={action.each ? 'list' : 'single'}
                      options={[
                        { value: 'single', label: t('Ingest.singleMode') },
                        { value: 'list', label: t('Ingest.listMode') },
                      ]}
                      onChange={(nextGranularity) => {
                        const previous = steps[steps.length - 1]?.value || 'trigger';
                        const list = recordLists(results.find((trace) => trace.id === previous)?.output)[0];
                        onChange({
                          each:
                            nextGranularity === 'list'
                              ? { records: { kind: 'field', step: previous, path: list?.path || '' }, identityPath: '' }
                              : undefined,
                        });
                      }}
                    />
                  </div>

                  {partial && (
                    <label className={styles.field}>
                      <span>
                        {t('Output.removeFields')} <HelpTooltip title={t('Output.removeFieldsHelp')} />
                      </span>
                      <Select
                        mode="multiple"
                        aria-label={t('Output.removeFields')}
                        value={action.unset || []}
                        options={schemaKeys.filter((key) => !requiredSet.has(key)).map((value) => ({ value }))}
                        onChange={(unset) => onChange({ unset })}
                      />
                    </label>
                  )}

                  {!action.each && (
                    <>
                      <div className={styles.field}>
                        <span>{t(sampleOnly ? 'Output.sampleOptions' : 'Output.appendSamples')}</span>
                        <div className={styles['inline-row']} style={{ flexWrap: 'wrap' }}>
                          {optionalBindings.map((key) =>
                            action[key] ? null : (
                              <ComButton
                                key={key}
                                size="small"
                                icon={<Add size={14} />}
                                onClick={() =>
                                  onChange({
                                    [key]: {
                                      kind: 'json',
                                      value: key === 'sample' ? '{}' : key === 'time' ? '0' : '"good"',
                                    },
                                  })
                                }
                              >
                                {t(`Workflow.${key}`)}
                              </ComButton>
                            )
                          )}
                        </div>
                        {optionalBindings.map((key) =>
                          action[key] ? (
                            <div key={key} className={styles['form-stack']}>
                              {bind(t(`Workflow.${key}`), action[key]!, (value) => onChange({ [key]: value }))}
                              <ComButton type="text" size="small" onClick={() => onChange({ [key]: undefined })}>
                                {t('Workflow.removeField')}
                              </ComButton>
                            </div>
                          ) : null
                        )}
                      </div>

                      <div className={styles.field}>
                        <span>{t('Output.preview')}</span>
                        {preview === undefined ? (
                          <span className={styles['muted-text']}>{t('Output.testForPreview')}</span>
                        ) : (
                          <WorkflowDataView
                            value={
                              generatedId
                                ? { record: preview }
                                : { recordId: recordId ?? null, [sampleOnly ? 'sample' : 'record']: preview }
                            }
                          />
                        )}
                      </div>
                    </>
                  )}

                  {!sampleOnly && !nodeId && collection && (
                    <>
                      <CollectionPreview collection={collection} />
                      <ComButton
                        size="small"
                        auth={ButtonPermission['uns.metadataWrite']}
                        onClick={() => setNamespace(true)}
                      >
                        {t('Output.addNamespace')}
                      </ComButton>
                    </>
                  )}
                </div>
              ),
            },
          ]}
        />
      </div>

      {namespace && collection && (
        <MetadataEditor
          kind="topic"
          items={items}
          initialData={{
            name: collection.data.name,
            ...(typeof recordId === 'string' && recordId.trim() && fieldPaths(collection.data.recordSchema).length
              ? {
                  fields: fieldPaths(collection.data.recordSchema)
                    .filter((path) => !path.includes('.'))
                    .map((path) => ({
                      name: path,
                      kind: 'record' as const,
                      collectionId: collection.id,
                      recordId,
                      fieldPath: path,
                    })),
                }
              : { collectionId: collection.id }),
          }}
          onClose={() => setNamespace(false)}
          onSaved={(meta) => {
            onSaved(meta);
            setNamespace(false);
          }}
        />
      )}
    </div>
  );
}
