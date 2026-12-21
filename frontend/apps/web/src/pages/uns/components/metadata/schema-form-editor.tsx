import { useEffect, useState } from 'react';
import { Input } from 'antd';
import { Add } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { applySchemaRows, parseEditorSchema, schemaRows } from './schema-field-model';
import SchemaFormRow, { type FormFieldRow } from './schema-form-row';
import styles from './schema-form-editor.module.scss';

const initialSchema = JSON.stringify({ type: 'object', properties: {} }, null, 2);
const readDraft = (text: string) => {
  const schema = parseEditorSchema(text);
  const rows: FormFieldRow[] = schema ? schemaRows(schema) : [];
  return { schema, rows, text };
};

export default function SchemaFormEditor({
  value = initialSchema,
  onChange,
  onValidityChange,
  disabled,
}: {
  value?: string;
  onChange?: (text: string) => void;
  onValidityChange?: (valid: boolean) => void;
  disabled?: boolean;
}) {
  const t = useTranslate();
  const [draft, setDraft] = useState(() => readDraft(value));
  const [raw, setRaw] = useState(() => !draft.schema);
  const [previousValue, setPreviousValue] = useState(value);
  if (value !== previousValue) {
    setPreviousValue(value);
    if (value !== draft.text) {
      const next = readDraft(value);
      setDraft(next);
      if (!next.schema) setRaw(true);
    }
  }
  const checked = draft.schema ? applySchemaRows(draft.schema, draft.rows) : { error: 'UnsMeta.invalidSchema' };
  const valid = !('error' in checked);
  useEffect(() => {
    onValidityChange?.(valid);
  }, [onValidityChange, valid]);

  const updateRows = (rows: FormFieldRow[]) => {
    if (!draft.schema) return;
    const result = applySchemaRows(draft.schema, rows);
    const text = 'schema' in result ? JSON.stringify(result.schema, null, 2) : draft.text;
    setDraft({ ...draft, rows, text });
    if ('schema' in result && text !== draft.text) onChange?.(text);
  };
  return (
    <div className={styles.editor}>
      {raw ? (
        <Input.TextArea
          className={styles.json}
          aria-label={t('UnsMeta.jsonSchema')}
          rows={10}
          disabled={disabled}
          value={draft.text}
          onChange={(e) => {
            const text = e.target.value;
            setDraft(readDraft(text));
            onChange?.(text);
          }}
        />
      ) : (
        <>
          {draft.rows.map((row, index) => (
            <SchemaFormRow
              key={index}
              row={row}
              disabled={disabled}
              onChange={(next) => {
                const rows = draft.rows.map((r, i) => (i === index ? next : r));
                if (next.expanded !== row.expanded) setDraft({ ...draft, rows });
                else updateRows(rows);
              }}
              onRemove={() => updateRows(draft.rows.filter((_, i) => i !== index))}
            />
          ))}
          <ComButton
            block
            className={styles.addField}
            disabled={disabled}
            icon={<Add />}
            onClick={() => updateRows([...draft.rows, { name: '', field: { type: 'string' }, required: false }])}
          >
            {t('UnsMeta.addField')}
          </ComButton>
        </>
      )}
      {'error' in checked && (
        <div className={styles.error} role="alert">
          {t(checked.error, { name: checked.name || '' })}
        </div>
      )}
      <ComButton className={styles.toggle} type="text" size="small" disabled={!valid} onClick={() => setRaw(!raw)}>
        {t(raw ? 'UnsMeta.backToFieldEditor' : 'UnsMeta.editJsonSchema')}
      </ComButton>
    </div>
  );
}
