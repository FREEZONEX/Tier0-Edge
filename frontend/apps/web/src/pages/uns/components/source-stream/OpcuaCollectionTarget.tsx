import { useEffect, useRef, useState } from 'react';
import { Alert, Form, Input, Segmented, Select, Space, TreeSelect } from 'antd';
import { v4 as uuid } from 'uuid';
import ComButton from '@/components/com-button';
import { ButtonPermission } from '@/common-types/button-permission';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { MetadataWriteRejected, type MetaSchema, type UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import { hasPermission } from '@/utils/auth';
import { MAX_LENGTHS } from '@/utils/limits';
import CollectionSelect from '../metadata/collection-select';
import { metadataPath } from '../metadata/collection-usage';
import { schemaFieldType } from '../metadata/schema-field-model';
import {
  compatible,
  isPointTable,
  writableFields,
  isRecordTable,
  matchesPointType,
  recordTableSchemas,
  type AcquisitionForm,
} from './opcua-collection';

function defaultField(fields: ReturnType<typeof writableFields>, preferred = 'value') {
  return fields.find(([name]) => name === preferred) ?? (fields.length === 1 ? fields[0] : undefined);
}

export function withAcquisitionTable(form: AcquisitionForm, selected?: UnsMetadata): AcquisitionForm {
  const storage =
    selected && isRecordTable(selected.data)
      ? 'recordTable'
      : selected && isPointTable(selected.data)
        ? 'pointTable'
        : undefined;
  const ruleType = form.type === 'declared' && selected && storage !== 'recordTable' ? '' : form.type;
  const accepts = ([, field]: [string, MetaSchema]) =>
    form.mode === 'rule'
      ? compatible(ruleType, field.type)
      : form.points.every((point) => compatible(point.type, field.type));
  const record = defaultField(writableFields(selected?.data.recordSchema).filter(accepts));
  const sample = defaultField(writableFields(selected?.data.sampleSchema).filter(accepts), record?.[0]);
  const type = form.mode === 'rule' ? ruleType : (sample?.[1].type ?? record?.[1].type ?? '');
  return {
    ...form,
    target: selected?.id || '',
    storage,
    field: storage ? '' : (record?.[0] ?? ''),
    type: storage && form.mode === 'manual' ? '' : type,
    sample: storage ? '' : (sample?.[0] ?? ''),
  };
}

export function TableFolderSelect({
  items,
  value,
  disabled,
  label,
  onChange,
}: {
  items: UnsMetadata[];
  value: string;
  disabled: boolean;
  label?: string;
  onChange: (parentId: string) => void;
}) {
  const t = useTranslate();
  const folders = items.filter((item) => item.kind === 'folder' && !item.deletedAt && !item.mountId);
  return (
    <TreeSelect
      value={value}
      disabled={disabled}
      aria-label={label || t('Acquisition.tableFolder')}
      showSearch
      treeNodeFilterProp="title"
      treeDataSimpleMode
      treeDefaultExpandedKeys={['']}
      treeData={[
        { id: '', pId: null, value: '', title: t('UnsMeta.root') },
        ...folders.map(({ id, data }) => ({ id, pId: data.parentId || '', value: id, title: data.name })),
      ]}
      popupMatchSelectWidth={false}
      onChange={onChange}
    />
  );
}

export function AcquisitionValueFields({
  form,
  table,
  onChange,
  disabled,
}: {
  form: AcquisitionForm;
  table: UnsMetadata;
  onChange: (value: AcquisitionForm) => void;
  disabled: boolean;
}) {
  const t = useTranslate();
  const accepts = ([, field]: [string, MetaSchema]) =>
    form.mode === 'rule'
      ? compatible(form.type, field.type)
      : form.points.every((point) => compatible(point.type, field.type));
  const records = writableFields(table.data.recordSchema).filter(accepts);
  const samples = writableFields(table.data.sampleSchema).filter(accepts);
  return (
    <>
      {samples.length > 0 && (
        <Form.Item label={t('Acquisition.history')}>
          <Select
            allowClear
            disabled={disabled}
            value={form.sample || undefined}
            options={samples.map(([value, field]) => ({ value, label: value + ' · ' + schemaFieldType(field) }))}
            onChange={(value) => {
              const type =
                samples.find(([key]) => key === value)?.[1].type ??
                records.find(([key]) => key === form.field)?.[1].type;
              onChange({ ...form, sample: value || '', type: form.mode === 'rule' ? form.type : type || '' });
            }}
          />
        </Form.Item>
      )}
      {!!form.sample && !!table.data.recordSchema?.required?.length && (
        <Alert
          type="warning"
          message={t('Acquisition.precreateRecord', { fields: table.data.recordSchema.required.join(', ') })}
        />
      )}
      {!form.sample && (
        <Form.Item label={t('Acquisition.field')}>
          <Select
            disabled={disabled}
            value={form.field || undefined}
            options={records.map(([value, field]) => ({ value, label: value + ' · ' + schemaFieldType(field) }))}
            onChange={(field) =>
              onChange({
                ...form,
                field,
                type: form.mode === 'rule' ? form.type : records.find(([key]) => key === field)![1].type,
              })
            }
          />
        </Form.Item>
      )}
      {((!samples.length && !records.length) ||
        (form.type &&
          (form.mode === 'manual' || form.policy === 'confirm') &&
          form.points.some((point) => !matchesPointType(form, point)))) && (
        <Alert type="warning" message={t('Acquisition.mismatch')} />
      )}
    </>
  );
}

export default function OpcuaCollectionTarget({
  form,
  name,
  items,
  table,
  disabled,
  onChange,
  onCreated,
  onBusy,
  onDraftTarget,
  recordTablesOnly = false,
}: {
  form: AcquisitionForm;
  name: string;
  items: UnsMetadata[];
  table?: UnsMetadata;
  disabled: boolean;
  onChange: (value: AcquisitionForm) => void;
  onCreated: (item: UnsMetadata) => void;
  onBusy: (busy: boolean) => void;
  onDraftTarget?: (draft?: { name: string; parent: string }) => void;
  recordTablesOnly?: boolean;
}) {
  const t = useTranslate();
  const { saveMetadata } = useSourceStreamScope();
  const canCreate = useBaseStore(() => hasPermission(ButtonPermission['uns.metadataWrite']));
  const [mode, setMode] = useState<'create' | 'existing'>(
    form.target || !canCreate || form.mode === 'rule' || recordTablesOnly ? 'existing' : 'create'
  );
  const [parent, setParent] = useState('');
  const [tableName, setTableName] = useState(name.trim());
  useEffect(() => {
    const label = tableName.trim();
    onDraftTarget?.(mode === 'create' && label ? { name: label, parent } : undefined);
  }, [mode, tableName, parent, onDraftTarget]);
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);
  const [pending, setPending] = useState<Parameters<typeof saveMetadata>[0]>();
  const creating = useRef(false);
  const selectTable = (selected?: UnsMetadata) => onChange(withAcquisitionTable(form, selected));
  const create = async () => {
    if (disabled || !canCreate || creating.current) return;
    const trimmed = tableName.trim();
    if (!pending && !trimmed) return;
    const sibling = items.find(
      (item) =>
        !item.deletedAt &&
        (item.data.parentId || '') === parent &&
        item.data.name.trim().toLowerCase() === trimmed.toLowerCase()
    );
    if (!pending && sibling) {
      setError('UnsMeta.nameTaken');
      return;
    }
    const request = pending ?? {
      id: uuid(),
      idempotencyKey: uuid(),
      expectedRevision: 0,
      kind: 'collection' as const,
      document: { name: trimmed, parentId: parent || undefined, ...recordTableSchemas },
    };
    creating.current = true;
    onBusy(true);
    setSaving(true);
    setError('');
    try {
      const saved = await saveMetadata(request);
      onCreated(saved);
      selectTable(saved);
      setMode('existing');
      setPending(undefined);
    } catch (failure) {
      if (failure instanceof MetadataWriteRejected) {
        setPending(undefined);
        setError(failure.fault.code === 'DUPLICATE' ? 'UnsMeta.nameTaken' : 'Acquisition.saveTableFailed');
      } else {
        setPending(request);
        setError('UnsMeta.createUncertain');
      }
    } finally {
      creating.current = false;
      onBusy(false);
      setSaving(false);
    }
  };
  const frozen = disabled || saving || !!pending;
  return (
    <Space direction="vertical" size="middle" style={{ width: '100%' }}>
      {canCreate && (
        <Segmented<'create' | 'existing'>
          value={mode}
          disabled={frozen}
          options={[
            { value: 'existing', label: t('Acquisition.useTable') },
            { value: 'create', label: t('Acquisition.newTable') },
          ]}
          onChange={(next) => {
            setMode(next);
            setError('');
            selectTable();
          }}
        />
      )}
      {mode === 'create' && canCreate ? (
        <>
          <Form.Item label={t('Acquisition.tableFolder')}>
            <TableFolderSelect
              items={items}
              value={parent}
              disabled={frozen}
              onChange={(id) => {
                setParent(id);
                setError('');
              }}
            />
          </Form.Item>
          <Form.Item label={t('Acquisition.tableName')}>
            <Input
              value={tableName}
              disabled={frozen}
              onChange={(event) => {
                if (Array.from(event.target.value).length <= MAX_LENGTHS.name) {
                  setTableName(event.target.value);
                  setError('');
                }
              }}
            />
          </Form.Item>
          <p>{t('Acquisition.recordPointHistory')}</p>
          <ComButton
            auth={ButtonPermission['uns.metadataWrite']}
            disabled={disabled || !tableName.trim()}
            loading={saving}
            onClick={create}
          >
            {t(pending ? 'UnsMeta.retry' : 'Acquisition.createTable')}
          </ComButton>
        </>
      ) : (
        <>
          <Form.Item label={t('Output.collection')}>
            <CollectionSelect
              items={items}
              canSelect={(item) =>
                !item.mountId &&
                (recordTablesOnly
                  ? isRecordTable(item.data)
                  : item.data.sampleSchemaMode !== 'record' || isRecordTable(item.data))
              }
              optionPath={(item) => metadataPath(item, items)}
              optionTag={(item) =>
                t(isRecordTable(item.data) ? 'Acquisition.recordTableBadge' : 'Acquisition.standardTableBadge')
              }
              disabled={frozen}
              value={form.target || undefined}
              onChange={(id) => selectTable(items.find((item) => item.id === id))}
            />
          </Form.Item>
          {table &&
            (form.storage ? (
              <>
                {form.mode !== 'rule' && (
                  <p>
                    {t(form.storage === 'recordTable' ? 'Acquisition.recordPointHistory' : 'Acquisition.pointHistory')}
                  </p>
                )}
                {form.mode === 'rule' &&
                  form.policy === 'confirm' &&
                  form.points.some((p) => !matchesPointType(form, p)) && (
                    <Alert type="warning" message={t('Acquisition.mismatch')} />
                  )}
              </>
            ) : (
              <AcquisitionValueFields form={form} table={table} onChange={onChange} disabled={frozen} />
            ))}
        </>
      )}
      {error && <Alert type="error" message={t(error)} />}
    </Space>
  );
}
