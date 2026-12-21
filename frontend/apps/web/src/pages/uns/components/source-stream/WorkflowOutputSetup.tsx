import { useState } from 'react';
import { Alert } from 'antd';
import { Add, Renew } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import ComButton from '@/components/com-button';
import { ButtonPermission } from '@/common-types/button-permission';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import CollectionSelect from '../metadata/collection-select';
import MetadataEditor from '../metadata/metadata-editor';
import { outputCollection } from './use-workflow-metadata';
import type useWorkflowMetadata from './use-workflow-metadata';
import styles from './workflow.module.scss';
import { validWorkflowTarget } from './program-workflow';
import { inferRecordSchema, recordFields } from './workflow-records';

export default function WorkflowOutputSetup({
  target,
  metadata,
  onChange,
  records,
  tagRecord,
}: {
  target: string;
  metadata: ReturnType<typeof useWorkflowMetadata>;
  onChange: (target: string, created?: UnsMetadata) => void;
  tagRecord?: boolean;
  records?: Record<string, unknown>[];
}) {
  const { nodeId } = useSourceStreamScope();
  const t = useTranslate();
  const [creating, setCreating] = useState(false);
  const collection = outputCollection(target, metadata.items);
  const inferred = records?.length ? inferRecordSchema(records) : undefined;
  // A healthy first value cannot define the type for mixed PLC points
  // or the null value reported with bad quality. Keep the field open.
  if (tagRecord && inferred?.properties) delete inferred.properties.value;
  const untyped = records ? recordFields(records).filter((key) => !inferred?.properties?.[key]) : [];
  const saved = (item: UnsMetadata) => {
    metadata.saved(item);
    onChange(`collection:${item.id}`, item);
    setCreating(false);
  };
  return (
    <div className={styles['form-stack']}>
      <div className={styles.field}>
        <div className={styles['field-heading']}>
          <span>
            {t('Output.collection')} <span className={styles['required-mark']}>*</span>
          </span>
          <div className={styles['table-header-actions']}>
            {!nodeId && (
              <ComButton
                type="link"
                size="small"
                icon={<Add size={14} />}
                auth={ButtonPermission['uns.metadataWrite']}
                onClick={() => setCreating(true)}
              >
                {t('Output.newCollection')}
              </ComButton>
            )}
            <ComButton
              type="text"
              size="small"
              icon={<Renew size={14} />}
              aria-label={t('UnsMeta.refresh')}
              onClick={metadata.refresh}
            />
          </div>
        </div>
        <CollectionSelect
          items={metadata.items}
          value={collection?.id}
          loading={metadata.loading}
          canSelect={(item) => validWorkflowTarget(`collection:${item.id}`)}
          onChange={(id) => onChange(id ? `collection:${id}` : '')}
        />
      </div>
      {!!records?.length && !collection && <Alert type="info" message={t('Ingest.inferredSchema')} />}
      {!!untyped.length && !collection && (
        <Alert type="warning" message={t('Ingest.untypedFields', { fields: untyped.join(', ') })} />
      )}
      {metadata.failed && <Alert type="error" showIcon message={t('UnsMeta.loadFailed')} />}
      {target && !collection && !metadata.loading && !metadata.failed && (
        <Alert type="warning" showIcon message={t('Output.targetUnavailable')} />
      )}
      {creating && (
        <MetadataEditor
          kind="collection"
          initialData={inferred ? { recordSchema: inferred } : undefined}
          standalone
          items={metadata.items}
          onClose={() => setCreating(false)}
          onSaved={saved}
        />
      )}
    </div>
  );
}
