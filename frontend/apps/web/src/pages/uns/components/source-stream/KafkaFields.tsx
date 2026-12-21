import { Plus, Trash2 } from 'lucide-react';
import { Button, Input, InputNumber } from 'antd';
import { useTranslate } from '@/hooks';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';

type Options = NonNullable<SourceDocument['kafka']>;
export default function KafkaFields({
  value,
  readOnly,
  onChange,
}: {
  value: Options;
  readOnly?: boolean;
  onChange: (value: Options) => void;
}) {
  const t = useTranslate();
  function setPartition(index: number, patch: Partial<Options['partitions'][number]>) {
    onChange({ ...value, partitions: value.partitions.map((p, i) => (i === index ? { ...p, ...patch } : p)) });
  }
  return (
    <div className={styles.repeatFields}>
      <label className={styles.field}>
        {t('Kafka.group')}
        <Input
          readOnly={readOnly}
          value={value.group ?? ''}
          onChange={(e) => onChange({ ...value, group: e.target.value })}
        />
      </label>
      <div className={styles.repeatFieldsHeading}>
        <strong>{t('Kafka.partitions')}</strong>
      </div>
      <div className={styles.configGroupList}>
        {value.partitions.map((p, i) => (
          <div key={i} className={styles.kafkaPartition}>
            <label className={styles.field}>
              {t('Kafka.topic')}
              <Input readOnly={readOnly} value={p.topic} onChange={(e) => setPartition(i, { topic: e.target.value })} />
            </label>
            <label className={styles.field}>
              {t('Kafka.partition')}
              <InputNumber
                disabled={readOnly}
                min={0}
                precision={0}
                value={p.partition}
                onChange={(n) => n !== null && setPartition(i, { partition: n })}
              />
            </label>
            {!readOnly && (
              <Button
                icon={<Trash2 size={16} aria-hidden />}
                aria-label={t('Kafka.remove')}
                onClick={() => onChange({ ...value, partitions: value.partitions.filter((_, index) => i !== index) })}
              />
            )}
          </div>
        ))}
        {!readOnly && (
          <Button
            className={styles.formAddButton}
            icon={<Plus size={16} aria-hidden />}
            disabled={value.partitions.length >= 128}
            onClick={() => onChange({ ...value, partitions: [...value.partitions, { topic: '', partition: 0 }] })}
          >
            {t('Kafka.add')}
          </Button>
        )}
      </div>
    </div>
  );
}
