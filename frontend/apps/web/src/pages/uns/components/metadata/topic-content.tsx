import type { ReactNode } from 'react';
import { Descriptions, Empty, Tabs } from 'antd';
import { Edit } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { metadataApi, type UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useIntegrationRoute } from '../source-stream/IntegrationTabs';
import DataPanel, { SchemaView, displayTime } from './data-panel';
import { columnReader, projectCollection } from './topic-composer-model';
import TopicFields from './topic-fields';
import DataSection from './data-section';

export default function TopicContent({
  meta,
  collection,
  items,
  path,
  topology,
  onSelect,
  onEditSchema,
  api = metadataApi,
  alarmAction,
}: {
  meta: UnsMetadata;
  collection?: UnsMetadata;
  items: UnsMetadata[];
  path: string;
  topology?: ReactNode;
  onSelect: (id: string) => void;
  onEditSchema?: () => void;
  api?: Pick<typeof metadataApi, 'records' | 'samples' | 'view' | 'latestSamples'>;
  alarmAction?: (recordId: string) => ReactNode;
}) {
  const t = useTranslate();
  const route = useIntegrationRoute();
  const columns = meta.data.columns;
  const source = collection && columns ? projectCollection(collection, columns) : collection;
  const dataApi = columns ? { ...api, records: columnReader(api, columns) } : api;
  return (
    <Tabs
      activeKey={
        (collection && route.detail === 'schema') ||
        route.detail === 'details' ||
        (topology && route.detail === 'topology')
          ? route.detail
          : 'data'
      }
      onChange={(detail) => route.go({ view: 'namespace', metaId: meta.id, detail })}
      items={[
        {
          key: 'data',
          label: t('NamespaceView.records'),
          children: (
            <>
              {source ? (
                <DataPanel
                  tableMode
                  key={`${meta.id}-${meta.revision}-${source.id}-${source.revision}`}
                  collection={source}
                  api={dataApi}
                  alarmAction={alarmAction}
                />
              ) : (
                !meta.data.fields?.length && <Empty description={t('UnsMeta.noDefaultCollection')} />
              )}
              {!!meta.data.fields?.length && <TopicFields meta={meta} items={items} onSelect={onSelect} api={api} />}
            </>
          ),
        },
        ...(source
          ? [
              {
                key: 'schema',
                label: t('NamespaceView.schema'),
                children: (
                  <DataSection
                    compact
                    title={t('UnsUi.schema')}
                    extra={
                      !columns &&
                      onEditSchema &&
                      !source.mountId &&
                      !meta.mountId && (
                        <ComButton
                          type="text"
                          icon={<Edit />}
                          auth={ButtonPermission['uns.metadataWrite']}
                          aria-label={t('UnsUi.editSchema')}
                          onClick={(event) => {
                            event.stopPropagation();
                            onEditSchema();
                          }}
                        />
                      )
                    }
                  >
                    <SchemaView collection={source} />
                  </DataSection>
                ),
              },
            ]
          : []),
        {
          key: 'details',
          label: t('common.detail'),
          children: (
            <Descriptions
              column={1}
              bordered
              size="small"
              items={[
                { key: 'name', label: t('UnsMeta.name'), children: meta.data.name },
                { key: 'path', label: t('UnsUi.path'), children: path },
                { key: 'description', label: t('UnsMeta.description'), children: meta.data.description || '—' },
                { key: 'created', label: t('UnsUi.createdAt'), children: displayTime(meta.createdAt) },
                { key: 'updated', label: t('UnsMeta.updatedAt'), children: displayTime(meta.updatedAt) },
              ]}
            />
          ),
        },
        ...(topology ? [{ key: 'topology', label: t('UnsMeta.topology'), children: topology }] : []),
      ]}
    />
  );
}
