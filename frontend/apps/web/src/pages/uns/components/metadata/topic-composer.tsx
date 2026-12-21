import { useEffect, useMemo, useState } from 'react';
import { Alert, App, Checkbox, Empty, Form, Input, Segmented, Steps, TreeSelect } from 'antd';
import { TrashCan } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import HelpTooltip from '@/components/help-tooltip';
import { openConfirmModal } from '@/components/confirm-modal';
import { useTranslate } from '@/hooks';
import { metadataApi, type TopicColumn, type UnsMetadata, type MetaDocument } from '@/apis/core-api/uns-metadata';
import { MAX_LENGTHS } from '@/utils/limits';
import { useIntegrationDirty } from '../source-stream/IntegrationTabs';
import { schemaFieldType } from './schema-field-model';
import {
  availableColumns,
  columnReader,
  projectCollection,
  bindingKey,
  bindingSchema,
  fieldsValid,
  topicDocument,
  topicNameTooLong,
  TOPIC_FIELD_LIMIT,
} from './topic-composer-model';
import CollectionSelect from './collection-select';
import CollectionPreview from './collection-preview';
import styles from './topic-composer.module.scss';

export default function TopicComposer({
  items,
  current,
  initialData,
  saveMetadata = metadataApi.save,
  readRecords = metadataApi.records,
  readLatest = metadataApi.latestSamples,
  parentId,
  onClose,
  onSaved,
}: {
  items: UnsMetadata[];
  current?: UnsMetadata;
  initialData?: Partial<MetaDocument>;
  saveMetadata?: typeof metadataApi.save;
  readRecords?: typeof metadataApi.records;
  readLatest?: typeof metadataApi.latestSamples;
  parentId?: string;
  onClose: () => void;
  onSaved: (meta: UnsMetadata) => void;
}) {
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const [form] = Form.useForm();
  const [step, setStep] = useState(0);
  const initial = current?.data ?? initialData;
  const [mode, setMode] = useState<'records' | 'fields'>(initial?.columns?.length ? 'fields' : 'records');
  const [collectionId, setCollectionId] = useState(initial?.collectionId);
  const [search, setSearch] = useState('');
  const [fields, setFields] = useState<TopicColumn[]>(initial?.columns ?? []);
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  useIntegrationDirty('topic-composer', dirty);
  useEffect(() => {
    const guard = (event: BeforeUnloadEvent) => {
      if (dirty) event.preventDefault();
    };
    window.addEventListener('beforeunload', guard);
    return () => window.removeEventListener('beforeunload', guard);
  }, [dirty]);
  const collections = items.filter((item) => item.kind === 'collection' && !item.deletedAt);
  const collection = collections.find((item) => item.id === collectionId);
  const valid = !!collection && (mode === 'records' || fieldsValid(fields));
  const steps = [mode === 'records' ? 'collection' : 'fields', 'preview'];
  const fieldType = (field: TopicColumn) => {
    const schema = collection && bindingSchema(field, collection.data);
    return schema && schemaFieldType(schema);
  };
  const previewRecords = useMemo(
    () =>
      mode === 'records' ? readRecords : columnReader({ records: readRecords, latestSamples: readLatest }, fields),
    [mode, fields, readRecords, readLatest]
  );
  const update = (next: TopicColumn[]) => {
    setFields(next);
    setDirty(true);
  };
  const close = () => {
    if (saving) return;
    if (!dirty) return onClose();
    openConfirmModal(modal, {
      title: t('UnsMeta.unsaved'),
      content: t('UnsMeta.discardHint'),
      okText: t('UnsMeta.discard'),
      cancelText: t('common.cancel'),
      onOk: onClose,
    });
  };
  const save = async () => {
    if (!valid || !collection || saving) return;
    const values = await form.validateFields().catch(() => undefined);
    if (!values) return;
    setSaving(true);
    try {
      const saved = await saveMetadata({
        id: current?.id,
        kind: 'topic',
        expectedRevision: current?.revision ?? 0,
        document: topicDocument({
          mode,
          name: values.name,
          parentId: values.parentId,
          collectionId: collection.id,
          fields,
          description: values.description,
        }),
      });
      setDirty(false);
      message.success(t('UnsMeta.saved'));
      onSaved(saved);
    } catch {
      /* API interceptor reports validation and permission errors; retain the draft. */
    } finally {
      setSaving(false);
    }
  };
  const matches = collection
    ? availableColumns(collection.data).filter((field) =>
        field.fieldPath.toLowerCase().includes(search.trim().toLowerCase())
      )
    : [];
  const preview = collection && (mode === 'records' ? collection : projectCollection(collection, fields));
  return (
    <ProModal
      open
      width={1060}
      title={t(current ? 'UnsMeta.nodeSettings' : 'UnsUi.createTopic')}
      className={styles.composer}
      maskClosable={false}
      onCancel={close}
      closable={!saving}
      keyboard={!saving}
      footer={
        <div className={styles.footer}>
          <ComButton disabled={saving} onClick={step ? () => setStep(step - 1) : close}>
            {t(step ? 'TopicCompose.back' : 'common.cancel')}
          </ComButton>
          {step === 0 ? (
            <ComButton type="primary" disabled={!valid} onClick={() => setStep(step + 1)}>
              {t('TopicCompose.next')}
            </ComButton>
          ) : (
            <ComButton type="primary" loading={saving} disabled={!valid} onClick={save}>
              {t(current ? 'common.save' : 'UnsUi.createTopic')}
            </ComButton>
          )}
        </div>
      }
    >
      {step === 0 && (
        <div className={styles['mode-picker']}>
          <Segmented
            aria-label={t('TopicCompose.content')}
            value={mode}
            options={[
              { value: 'records', label: t('TopicCompose.wholeCollection') },
              { value: 'fields', label: t('TopicCompose.fields') },
            ]}
            onChange={(value) => {
              setMode(value as 'records' | 'fields');
              setDirty(true);
            }}
          />
          <HelpTooltip title={t('TopicCompose.contentHint')} />
        </div>
      )}
      <Steps
        className={styles.steps}
        size="small"
        current={step}
        items={steps.map((key) => ({ title: t(`TopicCompose.${key}`) }))}
      />
      {step === 0 && (
        <section className={styles.panel}>
          <CollectionSelect
            items={collections}
            value={collectionId}
            onChange={(id) => {
              if (id !== collectionId) {
                setCollectionId(id);
                setSearch('');
                update([]);
              }
            }}
          />
          {!collections.length && (
            <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('TopicCompose.noCollections')} />
          )}
          {mode === 'records' && collection && <CollectionPreview collection={collection} readRecords={readRecords} />}
          {mode === 'fields' && collection && (
            <div className={styles.columns}>
              <section className={styles.panel}>
                <Input.Search
                  allowClear
                  value={search}
                  onChange={(e) => setSearch(e.target.value)}
                  placeholder={t('TopicCompose.searchFields')}
                  aria-label={t('TopicCompose.searchFields')}
                />
                <div className={styles.catalog}>
                  {!matches.length && (
                    <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('TopicCompose.noFields')} />
                  )}
                  <div className={styles['field-list']}>
                    {matches.map((field) => {
                      const key = bindingKey(field);
                      const selected = fields.some((item) => bindingKey(item) === key);
                      return (
                        <Checkbox
                          key={key}
                          checked={selected}
                          disabled={!selected && fields.length >= TOPIC_FIELD_LIMIT}
                          onChange={(e) =>
                            update(
                              e.target.checked ? [...fields, field] : fields.filter((item) => bindingKey(item) !== key)
                            )
                          }
                        >
                          {field.fieldPath} · {fieldType(field)} ·{' '}
                          {t(field.kind === 'sample' ? 'UnsUi.sampleData' : 'UnsUi.recordData')}
                        </Checkbox>
                      );
                    })}
                  </div>
                </div>
              </section>
              <section className={styles.panel}>
                <strong>
                  {t('TopicCompose.outputFields')} · {fields.length}
                </strong>
                {!fields.length && (
                  <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('TopicCompose.chooseFields')} />
                )}
                {!!fields.length && !valid && <Alert type="warning" message={t('TopicCompose.invalidNames')} />}
                {fields.map((field, index) => (
                  <div className={styles['field-row']} key={bindingKey(field)}>
                    <div className={styles['field-info']}>
                      <Input
                        aria-label={t('TopicCompose.outputName')}
                        value={field.name}
                        onChange={(event) =>
                          update(fields.map((item, i) => (i === index ? { ...item, name: event.target.value } : item)))
                        }
                      />
                      <small>
                        {t(field.kind === 'sample' ? 'UnsUi.sampleData' : 'UnsUi.recordData')} · {field.fieldPath} ·{' '}
                        {fieldType(field)}
                      </small>
                    </div>
                    <ComButton
                      type="text"
                      aria-label={t('common.delete')}
                      icon={<TrashCan />}
                      onClick={() => update(fields.filter((_, i) => i !== index))}
                    />
                  </div>
                ))}
              </section>
            </div>
          )}
        </section>
      )}
      {step === 1 && (
        <div className={styles.columns}>
          <Form
            form={form}
            layout="vertical"
            disabled={saving}
            initialValues={{
              parentId: initial?.parentId ?? parentId,
              name: current?.data.name,
              description: initial?.description,
            }}
            onValuesChange={() => setDirty(true)}
          >
            <Form.Item
              name="name"
              label={t('UnsMeta.name')}
              dependencies={['parentId']}
              rules={[
                { required: true, whitespace: true, message: t('UnsMeta.requiredValue') },
                {
                  validator: async (_, value: string) => {
                    const parent = form.getFieldValue('parentId') || undefined;
                    if (
                      value &&
                      items.some(
                        (item) =>
                          !item.deletedAt &&
                          !item.mountId &&
                          !item.originNodeId &&
                          item.id !== current?.id &&
                          (item.data.parentId || undefined) === parent &&
                          item.data.name.toLowerCase() === value.trim().toLowerCase()
                      )
                    )
                      throw new Error(t('TopicCompose.nameTaken'));
                    if (value?.includes('/') || value?.includes(String.fromCharCode(0)))
                      throw new Error(t('TopicCompose.invalidName'));
                    if (value && topicNameTooLong(value))
                      throw new Error(t('uns.namespaceSegmentTooLong', { length: MAX_LENGTHS.name }));
                  },
                },
              ]}
            >
              <Input />
            </Form.Item>
            <Form.Item name="parentId" label={t('UnsMeta.parent')}>
              <TreeSelect
                allowClear
                showSearch
                treeDataSimpleMode
                treeNodeFilterProp="title"
                placeholder={t('UnsMeta.root')}
                treeData={items
                  .filter((item) => item.kind === 'folder')
                  .map((item) => ({ id: item.id, pId: item.data.parentId, value: item.id, title: item.data.name }))}
              />
            </Form.Item>
            <Form.Item name="description" label={t('UnsMeta.description')}>
              <Input.TextArea rows={2} maxLength={MAX_LENGTHS.description} showCount />
            </Form.Item>
          </Form>
          <section className={styles.panel}>
            <strong>{collection?.data.name}</strong>
            {preview && <CollectionPreview collection={preview} readRecords={previewRecords} />}
            {mode === 'fields' && fields.some((f) => f.kind === 'sample') && (
              <Alert type="info" message={t('TopicCompose.latestSample')} />
            )}
          </section>
        </div>
      )}
    </ProModal>
  );
}
