import { useEffect, useState } from 'react';
import { Alert, Empty, Spin, Tag } from 'antd';
import { useTranslate } from '@/hooks';
import { metadataApi, type UnsMetadata, type UnsRecord } from '@/apis/core-api/uns-metadata';
import { displayValue } from './data-values';
import { schemaFieldType } from './schema-field-model';
import styles from './index.module.scss';

export default function CollectionPreview({
  collection,
  readRecords = metadataApi.records,
}: {
  collection: UnsMetadata;
  readRecords?: typeof metadataApi.records;
}) {
  const t = useTranslate();
  const [result, setResult] = useState<{ id: string; records?: UnsRecord[]; failed?: boolean }>();
  useEffect(() => {
    const controller = new AbortController();
    readRecords(collection.id, { page: 1, size: 5 }, controller.signal)
      .then((page) => {
        if (!controller.signal.aborted) setResult({ id: collection.id, records: page.list });
      })
      .catch(() => {
        if (!controller.signal.aborted) setResult({ id: collection.id, failed: true });
      });
    return () => controller.abort();
  }, [collection.id, readRecords]);
  const properties = collection.data.recordSchema?.properties ?? {};
  const rows = result?.id === collection.id ? (result.records ?? []) : [];
  const names = [...new Set([...Object.keys(properties), ...rows.flatMap((row) => Object.keys(row.data))])].filter(
    (name) => collection.data.sampleSchemaMode !== 'record' || name !== 'sampleSchema'
  );
  return (
    <section className={styles['collection-preview']}>
      <strong>{t('UnsMeta.collectionPreview')}</strong>
      <Spin spinning={result?.id !== collection.id}>
        {result?.id === collection.id &&
          (result.failed ? (
            <Alert type="warning" message={t('UnsMeta.previewFailed')} />
          ) : rows.length ? (
            <div className={styles['preview-table']}>
              <table>
                <thead>
                  <tr>
                    <th scope="col">ID</th>
                    {names.map((name) => (
                      <th key={name} scope="col">
                        {properties[name]?.title || name}
                        {properties[name]?.unit && ' (' + properties[name].unit + ')'}
                      </th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {rows.map((row) => (
                    <tr key={row.id}>
                      <td title={row.id}>{row.id}</td>
                      {names.map((name) => {
                        const value = displayValue(row.data[name]);
                        return (
                          <td key={name} title={value}>
                            {value}
                          </td>
                        );
                      })}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : (
            <>
              <div className={styles['preview-fields']}>
                {names.map((name) => (
                  <Tag key={name}>
                    {name} · {schemaFieldType(properties[name])}
                    {properties[name].unit ? ' · ' + properties[name].unit : ''}
                  </Tag>
                ))}
              </div>
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('UnsMeta.noPreviewRecords')} />
            </>
          ))}
      </Spin>
    </section>
  );
}
