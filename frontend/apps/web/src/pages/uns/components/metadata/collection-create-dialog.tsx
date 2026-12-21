import { useEffect, useId, useRef, useState } from 'react';
import { App, Input, Select, Switch, type InputRef } from 'antd';
import { v4 as uuidv4 } from 'uuid';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import { openConfirmModal } from '@/components/confirm-modal';
import { useTranslate } from '@/hooks';
import { ButtonPermission } from '@/common-types/button-permission';
import { useBaseStore } from '@/stores/base';
import { hasPermission } from '@/utils/auth';
import { MAX_LENGTHS } from '@/utils/limits';
import { metadataApi, MetadataWriteRejected, type MetaDocument, type UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useIntegrationDirty } from '../source-stream/IntegrationTabs';
import { json } from './schema-editor';
import SchemaFormEditor from './schema-form-editor';
import { inferSchemaFromObject, parseEditorSchema } from './schema-field-model';
import styles from './collection-create-dialog.module.scss';

const blankSchema = json({ type: 'object', properties: {} });
type CreateRequest = Parameters<typeof metadataApi.save>[0];

export default function CollectionCreateDialog({
  items,
  parentId,
  initialData,
  onClose,
  onSaved,
  saveMetadata = metadataApi.save,
}: {
  items: UnsMetadata[];
  parentId?: string;
  initialData?: Partial<MetaDocument>;
  onClose: () => void;
  onSaved: (saved: UnsMetadata) => void;
  saveMetadata?: typeof metadataApi.save;
}) {
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const inputId = useId();
  const nameInput = useRef<InputRef>(null);
  const canWrite = useBaseStore(() => hasPermission(ButtonPermission['uns.metadataWrite']));
  const [step, setStep] = useState<'basic' | 'fields'>('basic');
  const [parent, setParent] = useState(initialData?.parentId ?? parentId ?? '');
  const [name, setName] = useState(initialData?.name ?? '');
  const [description, setDescription] = useState(initialData?.description ?? '');
  const [recordSchema, setRecordSchema] = useState(
    initialData?.recordSchema ? json(initialData.recordSchema) : blankSchema
  );
  const [sampleSchema, setSampleSchema] = useState<string | undefined>(
    initialData?.sampleSchema && json(initialData.sampleSchema)
  );
  const [recordValid, setRecordValid] = useState(true);
  const [generation, setGeneration] = useState(0);
  const [sampleValid, setSampleValid] = useState(true);
  const [example, setExample] = useState<string>();
  const [error, setError] = useState('');
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [pending, setPending] = useState<CreateRequest>();
  const submitting = useRef(false);
  const markSaved = useIntegrationDirty('collection-create', dirty);
  const perRecord = initialData?.sampleSchemaMode === 'record';
  const valid = recordValid && (sampleSchema === undefined || sampleValid);
  const replacesFields =
    example !== undefined &&
    (!recordValid || Object.keys(parseEditorSchema(recordSchema)?.properties ?? {}).length > 0);
  const frozen = !canWrite || saving || !!pending;

  useEffect(() => {
    if (!dirty) return;
    const guard = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener('beforeunload', guard);
    return () => window.removeEventListener('beforeunload', guard);
  }, [dirty]);

  const close = () => {
    if (submitting.current) return;
    if (!dirty) return onClose();
    openConfirmModal(modal, {
      title: t('UnsMeta.unsaved'),
      content: t('UnsMeta.discardHint'),
      okText: t('UnsMeta.discard'),
      cancelText: t('common.cancel'),
      onOk: onClose,
    });
  };

  const generate = () => {
    let value: unknown;
    try {
      value = JSON.parse(example ?? '');
    } catch {
      setError('UnsMeta.sampleObjectError');
      return;
    }
    if (!value || typeof value !== 'object' || Array.isArray(value)) {
      setError('UnsMeta.sampleObjectError');
      return;
    }
    try {
      setRecordSchema(json(inferSchemaFromObject(value)));
    } catch {
      setError('UnsMeta.sampleArrayError');
      return;
    }
    setGeneration((previous) => previous + 1);
    setExample(undefined);
    setError('');
    setDirty(true);
  };

  const submit = async () => {
    if (!canWrite || submitting.current) return;
    const trimmed = name.trim();
    if (!pending) {
      const duplicate = items.some(
        (item) =>
          !item.deletedAt &&
          (item.data.parentId || '') === parent &&
          item.data.name.trim().toLowerCase() === trimmed.toLowerCase()
      );
      if (!trimmed || duplicate) {
        setError(trimmed ? 'UnsMeta.nameTaken' : 'UnsMeta.requiredValue');
        setStep('basic');
        return;
      }
    }
    setError('');
    if (step === 'basic') {
      setStep('fields');
      return;
    }
    if (!valid) return;
    const request =
      pending ??
      ({
        id: uuidv4(),
        idempotencyKey: uuidv4(),
        expectedRevision: 0,
        kind: 'collection',
        document: {
          name: trimmed,
          description: description.trim() || undefined,
          parentId: parent || undefined,
          recordSchema: JSON.parse(recordSchema),
          ...(perRecord && { sampleSchemaMode: 'record' as const }),
          ...(sampleSchema !== undefined && { sampleSchema: JSON.parse(sampleSchema) }),
        },
      } satisfies CreateRequest);
    submitting.current = true;
    setSaving(true);
    let saved: UnsMetadata;
    try {
      saved = await saveMetadata(request);
    } catch (failure) {
      submitting.current = false;
      setSaving(false);
      if (!pending && failure instanceof MetadataWriteRejected) {
        // The request client already reports definitive validation errors.
        if (failure.fault.code === 'DUPLICATE') setError('UnsMeta.nameTaken');
      } else {
        setPending(request);
        setError('UnsMeta.createUncertain');
      }
      return;
    }
    markSaved();
    setDirty(false);
    message.success(t('UnsMeta.saved'));
    onSaved(saved);
  };

  return (
    <ProModal
      open
      width={600}
      className={styles.dialog}
      title={t('UnsMeta.newCollection')}
      afterOpenChange={(open) => {
        if (open) nameInput.current?.focus();
      }}
      draggable={false}
      fullScreenable={false}
      closable={!saving}
      keyboard={!saving}
      maskClosable={false}
      onCancel={close}
      footer={
        <>
          <ComButton
            disabled={saving}
            onClick={
              step === 'fields' && !pending
                ? () => {
                    setError('');
                    setStep('basic');
                  }
                : close
            }
          >
            {t(step === 'fields' && !pending ? 'common.prev' : 'common.cancel')}
          </ComButton>
          <ComButton
            type="primary"
            loading={saving}
            disabled={!canWrite || (step === 'fields' && !valid)}
            onClick={submit}
          >
            {t(step === 'basic' ? 'common.next' : pending ? 'UnsMeta.retry' : 'common.create')}
          </ComButton>
        </>
      }
    >
      <ol className={styles.steps}>
        <li aria-current={step === 'basic' ? 'step' : undefined}>1. {t('UnsMeta.basicInfo')}</li>
        <li aria-current={step === 'fields' ? 'step' : undefined}>2. {t('NamespaceView.schema')}</li>
      </ol>
      {error && (
        <p role="alert" className={styles.error}>
          {t(error)}
        </p>
      )}
      <div hidden={step !== 'basic'}>
        <div className={styles.field}>
          <label htmlFor={inputId + '-parent'}>{t('NamespaceView.location')}</label>
          <Select
            id={inputId + '-parent'}
            value={parent}
            disabled={frozen}
            onChange={(value) => {
              setParent(value);
              setDirty(true);
              setError('');
            }}
            options={[
              { value: '', label: t('NamespaceView.root') },
              ...items
                .filter((item) => item.kind === 'folder' && !item.deletedAt && !item.mountId)
                .map((item) => ({ value: item.id, label: item.data.name })),
            ]}
          />
        </div>
        <div className={styles.section}>
          <div className={styles.field}>
            <label htmlFor={inputId + '-name'}>{t('common.name')}</label>
            <Input
              id={inputId + '-name'}
              ref={nameInput}
              value={name}
              disabled={frozen}
              onChange={(e) => {
                setName(Array.from(e.target.value).slice(0, MAX_LENGTHS.name).join(''));
                setDirty(true);
                setError('');
              }}
              onPressEnter={submit}
            />
          </div>
          <div className={styles.field}>
            <label htmlFor={inputId + '-description'}>{t('common.description')}</label>
            <Input.TextArea
              id={inputId + '-description'}
              rows={3}
              value={description}
              disabled={frozen}
              onChange={(e) => {
                setDescription(Array.from(e.target.value).slice(0, MAX_LENGTHS.description).join(''));
                setDirty(true);
              }}
            />
          </div>
        </div>
      </div>
      <div hidden={step !== 'fields'}>
        <section className={styles.section}>
          <div className={styles.sectionHead}>
            <h3>{t('NamespaceView.schema')}</h3>
            <ComButton
              aria-expanded={example !== undefined}
              disabled={frozen}
              onClick={() => setExample(example === undefined ? '' : undefined)}
            >
              {t('UnsMeta.fromJsonSample')}
            </ComButton>
          </div>
          {example !== undefined && (
            <div className={styles.example}>
              <Input.TextArea
                aria-label={t('UnsMeta.sampleInput')}
                placeholder={t('UnsMeta.sampleInput')}
                value={example}
                disabled={frozen}
                rows={4}
                onChange={(e) => setExample(e.target.value)}
              />
              <ComButton onClick={generate} disabled={frozen}>
                {t(replacesFields ? 'UnsMeta.replaceFields' : 'UnsMeta.generateFields')}
              </ComButton>
            </div>
          )}
          <SchemaFormEditor
            key={generation}
            value={recordSchema}
            disabled={frozen}
            onChange={(value) => {
              setRecordSchema(value);
              setDirty(true);
            }}
            onValidityChange={setRecordValid}
          />
        </section>
        <details className={styles.advanced}>
          <summary>{t('UnsUi.advanced')}</summary>
          <label className={styles.switchRow} htmlFor={inputId + '-sample'}>
            {t('UnsMeta.storeSamples')}
            <Switch
              id={inputId + '-sample'}
              checked={sampleSchema !== undefined}
              disabled={frozen || perRecord}
              onChange={(checked) => {
                setSampleSchema(checked ? blankSchema : undefined);
                setSampleValid(true);
                setDirty(true);
              }}
            />
          </label>
          {sampleSchema !== undefined && (
            <SchemaFormEditor
              value={sampleSchema}
              disabled={frozen}
              onValidityChange={setSampleValid}
              onChange={(value) => {
                setSampleSchema(value);
                setDirty(true);
              }}
            />
          )}
        </details>
      </div>
    </ProModal>
  );
}
