import { useState } from 'react';
import { v4 as uuidv4 } from 'uuid';
import { App, Form, Input, InputNumber, Modal, Select } from 'antd';
import { useTranslate } from '@/hooks';
import { metadataApi, type UnsMetadata, type UnsRecord } from '@/apis/core-api/uns-metadata';
import { MAX_LENGTHS } from '@/utils/limits';
import styles from '../index.module.scss';
export default function RecordEditor({
  collection,
  record,
  onClose,
  onSaved,
}: {
  collection: UnsMetadata;
  record?: UnsRecord;
  onClose: () => void;
  onSaved: () => void;
}) {
  const t = useTranslate();
  const { message } = App.useApp();
  const [form] = Form.useForm();
  const [saving, setSaving] = useState(false);
  const schema = collection.data.recordSchema!;
  const save = async (values: { id?: string; data?: Record<string, unknown> }) => {
    setSaving(true);
    try {
      const data = { ...record?.data, ...values.data };
      for (const [name, field] of Object.entries(schema.properties || {})) {
        if (field.type === 'null') data[name] = null;
        if ((field.type === 'object' || field.type === 'array') && typeof data[name] === 'string') {
          const raw = data[name].trim();
          if (!raw && !schema.required?.includes(name)) {
            delete data[name];
            continue;
          }
          try {
            const parsed = JSON.parse(raw);
            if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed) !== (field.type === 'array'))
              throw new Error();
            data[name] = parsed;
          } catch {
            form.setFields([{ name: ['data', name], errors: [t('SourceStream.invalidJson')] }]);
            return;
          }
        }
        if ((field.type === 'integer' || field.type === 'number') && data[name] === null) delete data[name];
        if (data[name] === undefined) delete data[name];
      }
      const saved = await metadataApi.saveRecord(collection.id, {
        id: record?.id || values.id?.trim() || uuidv4(),
        expectedRevision: record?.revision || 0,
        data,
      });
      if ('deliveryState' in saved) message.info(t('collectionStorage.accepted'));
      else message.success(t('UnsMeta.saved'));
      onSaved();
    } catch (error) {
      // Request errors have already been displayed. Keep the input available for correction.
      if (!(error && typeof error === 'object' && 'config' in error)) throw error;
    } finally {
      setSaving(false);
    }
  };
  const initial = Object.fromEntries(
    Object.entries(record?.data || {}).map(([name, value]) => [
      name,
      value !== null && typeof value === 'object' ? JSON.stringify(value, null, 2) : value,
    ])
  );
  return (
    <Modal
      open
      width={700}
      title={t(record ? 'Collections.editRecord' : 'Collections.addRecord')}
      onCancel={onClose}
      onOk={() => form.submit()}
      confirmLoading={saving}
      maskClosable={!saving}
    >
      <Form
        form={form}
        onFinish={save}
        layout="vertical"
        initialValues={{ id: record?.id, data: initial }}
        disabled={saving}
      >
        <Form.Item
          name="id"
          label={t('UnsMeta.recordId')}
          rules={[
            { pattern: /^(?!tier0\.system\.stream\.)[A-Za-z0-9][A-Za-z0-9_.:-]*$/, message: t('UnsMeta.invalidId') },
          ]}
        >
          <Input disabled={!!record} maxLength={128} placeholder={t('Collections.autoId')} />
        </Form.Item>
        {Object.entries(schema.properties || {}).map(([name, field]) => (
          <Form.Item
            key={name}
            name={['data', name]}
            label={field.unit ? (field.title || name) + ' (' + field.unit + ')' : field.title || name}
            rules={
              schema.required?.includes(name) && field.type !== 'null'
                ? [{ required: true, message: t('UnsMeta.requiredValue') }]
                : []
            }
          >
            {field.enum ? (
              <Select options={field.enum.map((value) => ({ value: value as string, label: String(value) }))} />
            ) : field.type === 'boolean' ? (
              <Select
                options={[
                  { value: true, label: t('UnsMeta.trueValue') },
                  { value: false, label: t('UnsMeta.falseValue') },
                ]}
              />
            ) : field.type === 'number' || field.type === 'integer' ? (
              <InputNumber
                className={styles.full}
                precision={field.type === 'integer' ? 0 : undefined}
                min={field.minimum}
                max={field.maximum}
              />
            ) : field.type === 'object' || field.type === 'array' ? (
              <Input.TextArea rows={4} />
            ) : (
              <Input disabled={field.type === 'null'} maxLength={MAX_LENGTHS.description} />
            )}
          </Form.Item>
        ))}
      </Form>
    </Modal>
  );
}
