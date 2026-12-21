import type { FC } from 'react';
import { Button, Checkbox, Input, InputNumber, Select } from 'antd';
import { ChevronDown, Plus, Trash2 } from 'lucide-react';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { useTranslate } from '@/hooks';
import type { JsonObject, SourceTypeDefinition } from '@/apis/core-api/source-stream';
import { vendorParameterKeys, vendorParameterProperties } from './source-types';
import styles from './index.module.scss';

const VendorConfigFields: FC<{
  profile: SourceTypeDefinition;
  value: JsonObject;
  readOnly: boolean;
  onChange: (parameters: JsonObject) => void;
}> = ({ profile, value, readOnly, onChange }) => {
  const t = useTranslate();
  const keys = vendorParameterKeys(profile);
  const properties = vendorParameterProperties(profile);
  if (!keys.length) return null;
  return (
    <div className={styles['full-width']}>
      <h3 className={styles.groupTitle}>
        <ProtocolFieldHelp label={t('SourceStream.publicParameters')} hint={t('SourceStream.vendorParametersHint')} />
      </h3>
      <div className={styles.editor}>
        {keys.map((key) => {
          const schema = properties[key];
          const columns = schema?.items?.properties;
          if (schema?.type === 'array' && columns) {
            const rows = (Array.isArray(value[key]) ? value[key] : []) as JsonObject[];
            const setRows = (next: JsonObject[]) => {
              const parameters = { ...value };
              if (next.length) parameters[key] = next;
              else delete parameters[key];
              onChange(parameters);
            };
            return (
              <div key={key} className={styles.repeatFields}>
                <strong>{t(`SourceStream.vendorParam.${key}`, undefined, key)}</strong>
                <div className={styles.configGroupList}>
                  {rows.map((row, index) => {
                    const setField = (field: string, next: unknown) =>
                      setRows(rows.map((item, i) => (i === index ? { ...item, [field]: next } : item)));
                    return (
                      <div key={index} className={styles.vendorGroupRow}>
                        {Object.entries(columns).map(([field, definition]) => {
                          const label = t(`SourceStream.vendorParam.${field}`, undefined, field);
                          if (definition.type === 'boolean')
                            return (
                              <Checkbox
                                key={field}
                                disabled={readOnly}
                                checked={row?.[field] === true}
                                onChange={(e) => setField(field, e.target.checked)}
                              >
                                {label}
                              </Checkbox>
                            );
                          return (
                            <label key={field} className={styles.field}>
                              <span>{label}</span>
                              {definition.type === 'array' ? (
                                <Select
                                  mode="tags"
                                  aria-label={label}
                                  suffixIcon={<ChevronDown size={16} aria-hidden />}
                                  disabled={readOnly}
                                  value={Array.isArray(row?.[field]) ? (row[field] as string[]) : []}
                                  onChange={(next) => setField(field, next)}
                                />
                              ) : (
                                <Input
                                  readOnly={readOnly}
                                  value={String(row?.[field] ?? '')}
                                  onChange={(e) => setField(field, e.target.value)}
                                />
                              )}
                            </label>
                          );
                        })}
                        {!readOnly && (
                          <Button
                            aria-label={t('common.delete')}
                            icon={<Trash2 size={16} />}
                            onClick={() => setRows(rows.filter((_, i) => i !== index))}
                          />
                        )}
                      </div>
                    );
                  })}
                  {!readOnly && (
                    <Button
                      className={styles.formAddButton}
                      icon={<Plus size={16} />}
                      disabled={schema.maxItems !== undefined && rows.length >= schema.maxItems}
                      onClick={() => setRows([...rows, {}])}
                    >
                      {t('SourceStream.addParameterItem', {
                        parameter: t(`SourceStream.vendorParam.${key}`, undefined, key),
                      })}
                    </Button>
                  )}
                </div>
              </div>
            );
          }
          return (
            <label key={key} className={styles.field}>
              <span>{t(`SourceStream.vendorParam.${key}`, undefined, key)}</span>
              {typeof value[key] === 'number' ? (
                <InputNumber
                  disabled={readOnly}
                  value={value[key] as number}
                  onChange={(next) => next !== null && onChange({ ...value, [key]: next })}
                />
              ) : (
                <Input
                  readOnly={readOnly}
                  value={
                    typeof value[key] === 'string'
                      ? (value[key] as string)
                      : value[key] == null
                        ? ''
                        : JSON.stringify(value[key])
                  }
                  onChange={(event) => onChange({ ...value, [key]: event.target.value })}
                />
              )}
            </label>
          );
        })}
      </div>
    </div>
  );
};

export default VendorConfigFields;
