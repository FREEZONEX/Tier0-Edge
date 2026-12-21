import { useEffect, useState } from 'react';
import { useSearchParams } from 'react-router';
import { Alert, Descriptions, Spin } from 'antd';
import { isProgramDocument, type Stream } from '@/apis/core-api/source-stream';
import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { editorProgramDocument } from '@/apis/core-api/source-stream-program-codec';
import { useTranslate } from '@/hooks';
import { collectorAcquisition } from './workflow-collector';
import { documentedWorkflow } from './stream-readme';
import { savedAcquisition } from './opcua-collection';
import { pointDestinationKey, folderDestinationKey, groupingPath, SINGLE_TABLE_KEY } from './opcua-table-groups';

export default function StructureMapping({ stream }: { stream: Stream }) {
  const t = useTranslate();
  const [params] = useSearchParams();
  const version = Number(params.get('version'));
  const target = params.get('collectionId') ?? '';
  const api = useSourceStreamApi();
  const scope = useSourceStreamScope();
  const key = JSON.stringify([stream.id, version, target]);
  const [loaded, setLoaded] = useState<{
    key: string;
    mapping: { source: string; table: string; paths: string[] } | null;
  }>();
  const mapping = loaded?.key === key ? loaded.mapping : undefined;
  useEffect(() => {
    let alive = true;
    async function load() {
      let document = version === stream.activeVersion ? stream.activeDocument : undefined;
      if (!Number.isSafeInteger(version) || version <= 0 || !target) return null;
      for (let page = 1; alive && !document; page++) {
        const result = await api.versions(stream.id, page);
        const published = result.list.find((item) => item.id === version);
        if (published) document = editorProgramDocument(published.document);
        if (!result.list.length || page * 20 >= result.total) break;
      }
      if (!document || !isProgramDocument(document)) return null;
      const config = document.extensions?.structureNotifications;
      if (!config || (config.target !== target && !config.outputs?.includes(target))) return null;
      const [source, table] = await Promise.all([
        api.source(config.sourceId),
        scope.findMetadata('collection', target),
      ]);
      const names = { source: source.name, table: table?.data.name || target };
      const form =
        documentedWorkflow(document)?.trigger.collector === 'opcua'
          ? collectorAcquisition(document)
          : savedAcquisition(document);
      if (!form) {
        const paths =
          config.target === target
            ? (document.sources?.find((binding) => binding.sourceId === config.sourceId)?.resources ?? [])
            : Object.entries({ ...config.folderRoutes, ...config.routes })
                .filter(([, index]) => config.outputs?.[index] === target)
                .map(([path]) => path);
        return { ...names, paths };
      }
      const routing = form.mapping;
      if (!(routing ? Object.values(routing.targets).includes(target) : form.target === target)) return null;
      const paths = new Set<string>();
      if (form.mode === 'rule' && (!routing || (routing.single && routing.targets[SINGLE_TABLE_KEY] === target)))
        paths.add(form.rootPath?.map((f) => f.name).join(' / ') || form.root);
      for (const point of form.points) {
        if (
          form.mode === 'rule' &&
          routing &&
          !routing.single &&
          routing.targets[folderDestinationKey(point, routing)] === target
        ) {
          paths.add(
            groupingPath(point)
              .slice(0, routing.depth + 1)
              .map((f) => f.name)
              .join(' / ') || form.root
          );
        }
        if (!routing || routing.targets[pointDestinationKey(point, routing)] === target) {
          paths.add([...(point.path ?? []).map((f) => f.name), point.name || point.ref].join(' / '));
        }
      }
      return { ...names, paths: [...paths] };
    }
    load()
      .then((result) => {
        if (alive) setLoaded({ key, mapping: result });
      })
      .catch(() => {
        if (alive) setLoaded({ key, mapping: null });
      });
    return () => {
      alive = false;
    };
  }, [api, scope, key, stream.id, stream.activeVersion, stream.activeDocument, version, target]);

  if (mapping === undefined) return <Spin />;
  if (!mapping) return <Alert showIcon type="warning" message={t('SourceStream.mappingUnavailable')} />;
  return (
    <Descriptions
      column={1}
      items={[
        { key: 'source', label: t('Acquisition.source'), children: mapping.source },
        { key: 'stream', label: 'Stream', children: stream.name },
        { key: 'target', label: t('Acquisition.destination'), children: mapping.table },
        {
          key: 'points',
          label: t('Acquisition.pointSource'),
          children: (
            <div>
              {mapping.paths.map((path) => (
                <div key={path}>{path}</div>
              ))}
            </div>
          ),
        },
      ]}
    />
  );
}
