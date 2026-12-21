import { Checkbox, Input, InputNumber, Select } from 'antd';
import { ChevronDown, ChevronRight, TrashCan } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import type { MetaSchema } from '@/apis/core-api/uns-metadata';
import {
  changeFieldType,
  enumText,
  schemaFieldType,
  schemaTypeOptions,
  type SchemaFieldRow,
} from './schema-field-model';
import styles from './schema-form-editor.module.scss';

export type FormFieldRow = SchemaFieldRow & { expanded?: boolean };

export default function SchemaFormRow({
  row,
  disabled,
  onChange,
  onRemove,
}: {
  row: FormFieldRow;
  disabled?: boolean;
  onChange: (row: FormFieldRow) => void;
  onRemove: () => void;
}) {
  const t = useTranslate();
  const { field } = row;
  const type = schemaFieldType(field);
  const numeric = field.type === 'integer' || field.type === 'number';
  const update = (patch: Partial<FormFieldRow>) => onChange({ ...row, ...patch });
  const updateField = (patch: Partial<MetaSchema>) => update({ field: { ...field, ...patch } });
  return (
    <div>
      <div className={styles.row}>
        <Input
          aria-label={t('UnsMeta.field')}
          placeholder={t('common.name')}
          value={row.name}
          disabled={disabled}
          onChange={(e) => update({ name: e.target.value })}
        />
        <Select
          aria-label={t('UnsMeta.type')}
          value={type}
          disabled={disabled}
          options={schemaTypeOptions(type).map((key) => ({ value: key, label: t(`UnsMeta.schemaType.${key}`) }))}
          onChange={(choice) => update({ field: changeFieldType(field, choice) })}
        />
        <Input
          aria-label={t('UnsMeta.unit')}
          placeholder={t('UnsMeta.unit')}
          value={field.unit}
          disabled={disabled}
          onChange={(e) => updateField({ unit: e.target.value || undefined })}
        />
        <ComButton
          type="text"
          aria-label={t('UnsMeta.moreOptions')}
          aria-expanded={Boolean(row.expanded)}
          icon={row.expanded ? <ChevronDown /> : <ChevronRight />}
          onClick={() => update({ expanded: !row.expanded })}
        />
        <ComButton aria-label={t('common.delete')} icon={<TrashCan />} disabled={disabled} onClick={onRemove} />
      </div>
      {row.expanded && (
        <div className={styles.details}>
          <Checkbox
            className={styles.required}
            checked={row.required}
            disabled={disabled}
            onChange={(event) => update({ required: event.target.checked })}
          >
            {t('UnsMeta.required')}
          </Checkbox>
          <Input
            aria-label={t('uns.displayName')}
            placeholder={t('uns.displayName')}
            value={field.title}
            disabled={disabled}
            onChange={(e) => updateField({ title: e.target.value || undefined })}
          />
          <Input
            aria-label={t('UnsMeta.description')}
            placeholder={t('UnsMeta.description')}
            value={field.description}
            disabled={disabled}
            onChange={(e) => updateField({ description: e.target.value || undefined })}
          />
          <Input
            aria-label={t('UnsMeta.fieldEnum')}
            placeholder={t('UnsMeta.fieldEnum')}
            value={row.enumText ?? enumText(field.enum)}
            disabled={disabled}
            onChange={(e) => update({ enumText: e.target.value })}
          />
          <div className={styles.range}>
            <InputNumber
              aria-label={t('UnsMeta.fieldMin')}
              placeholder={t('UnsMeta.fieldMin')}
              value={field.minimum}
              disabled={disabled || !numeric}
              onChange={(minimum) => updateField({ minimum: minimum ?? undefined })}
            />
            <InputNumber
              aria-label={t('UnsMeta.fieldMax')}
              placeholder={t('UnsMeta.fieldMax')}
              value={field.maximum}
              disabled={disabled || !numeric}
              onChange={(maximum) => updateField({ maximum: maximum ?? undefined })}
            />
          </div>
        </div>
      )}
    </div>
  );
}
