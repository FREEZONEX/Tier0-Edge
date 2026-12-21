import { useState } from 'react';
import { Pagination } from 'antd';
import { useTranslate } from '@/hooks';
import type { MetaSchema } from '@/apis/core-api/uns-metadata';
import { schemaFieldType } from '../metadata/schema-field-model';
import type { Point } from './opcua-collection';
import { groupingPath } from './opcua-table-groups';
import styles from './opcua-collector.module.scss';

const pageSize = 8;

export function RecordRows({
  points,
  discoveryPath,
  emptyLabel,
}: {
  points: Point[];
  discoveryPath?: string;
  emptyLabel: string;
}) {
  const t = useTranslate();
  const [page, setPage] = useState(1);
  const current = Math.min(page, Math.max(1, Math.ceil(points.length / pageSize)));
  if (!points.length) return <p className={styles['preview-empty']}>{emptyLabel}</p>;
  return (
    <>
      <table aria-label={t('UnsMeta.pointRecords')}>
        <thead>
          <tr>
            <th>{t('UnsMeta.pointRecords')}</th>
            <th>{t('Acquisition.sourceFolder')}</th>
            <th>{t('Acquisition.pointType')}</th>
          </tr>
        </thead>
        <tbody>
          {points.slice((current - 1) * pageSize, current * pageSize).map((point) => {
            const path =
              groupingPath(point)
                .map((folder) => folder.name)
                .join(' / ') || discoveryPath;
            const nodeId = point.ref.replace(/^opcua:/, '');
            return (
              <tr key={point.key}>
                <td title={nodeId}>{point.alias || point.name || nodeId}</td>
                <td title={path}>{path || '—'}</td>
                <td>{point.type === 'unresolved' ? '—' : t('Acquisition.type.' + point.type)}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
      {points.length > pageSize && (
        <Pagination
          size="small"
          simple={{ readOnly: true }}
          current={current}
          pageSize={pageSize}
          total={points.length}
          onChange={setPage}
          showSizeChanger={false}
        />
      )}
    </>
  );
}

export function TableFields({ schema }: { schema?: MetaSchema }) {
  const t = useTranslate();
  const fields = Object.entries(schema?.properties ?? {});
  if (!fields.length) return null;
  return (
    <details className={styles['preview-fields']}>
      <summary>{t('Acquisition.tableFields')}</summary>
      <dl>
        {fields.map(([key, field]) => {
          const type = schemaFieldType(field);
          return (
            <div key={key}>
              <dt title={key}>{field.title?.trim() || key}</dt>
              <dd title={type}>{t('UnsMeta.schemaType.' + type, undefined, type)}</dd>
            </div>
          );
        })}
      </dl>
    </details>
  );
}
