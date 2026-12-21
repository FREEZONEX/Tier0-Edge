import { sourceHealthLabelKey } from './source-check-message';
import { Fragment, useEffect, useMemo, useState, type ReactNode } from 'react';
import { Add, Flow, DataBase } from '@carbon/icons-react';
import { Spin } from 'antd';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import { resolveMqttWebsocketUrl } from '@/utils/mqtt';
import { isProgramDocument, type Source, type Stream } from '@/apis/core-api/source-stream';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { getModelInfo } from '@/apis/core-api/uns';
import SourceProtocolIcon, { protocolIconId } from './SourceProtocolIcon';
import { sourceIntegrationLabelKey } from './source-types';
import styles from './source-detail.module.scss';

type OutputTarget = {
  id: string;
  kind: 'topic' | 'collection';
  space: 'metadata' | 'legacy';
  location?: 'cloud';
};

function Node({
  icon,
  name,
  caption,
  onClick,
}: {
  icon: ReactNode;
  name: string;
  caption: string;
  onClick?: () => void;
}) {
  const label = (
    <>
      <span className={styles.nodeName}>
        {icon}
        <strong title={name}>{name}</strong>
      </span>
      <small>{caption}</small>
    </>
  );
  return onClick ? (
    <button type="button" className={styles.node} onClick={onClick}>
      {label}
    </button>
  ) : (
    <div className={styles.node}>{label}</div>
  );
}
export default function SourceLineage({
  source,
  streams,
  loading,
  onCreate,
  onStream,
  onTopic,
}: {
  source: Source;
  streams: Stream[];
  loading: boolean;
  onCreate?: () => void;
  onStream: (stream: Stream) => void;
  onTopic?: (target: { canonicalId?: string; numericId?: number }) => void;
}) {
  const t = useTranslate();
  const { nodeId, engineerSite, loadMetadata } = useSourceStreamScope();
  const systemInfo = useBaseStore((state) => (source.builtin && !nodeId ? state.systemInfo : undefined));
  const endpoint = source.builtin ? systemInfo && resolveMqttWebsocketUrl(systemInfo) : source.document.endpoint;
  const icon = <SourceProtocolIcon small protocol={protocolIconId(source.document)} />;
  const type = t(sourceIntegrationLabelKey(source.document));
  const outputTargets = useMemo(() => {
    const outputs = new Map<string, OutputTarget>();
    const add = (target: OutputTarget) =>
      outputs.set(`${target.location ?? ''}:${target.kind}:${target.space}:${target.id}`, target);
    for (const stream of streams) {
      const { document } = stream;
      if (!document) continue;
      if (isProgramDocument(document)) {
        for (const target of (stream.manifest ?? stream.draftManifest)?.topics ?? []) {
          if (target.access !== 'write' && target.access !== 'read-write') continue;
          if (target.collectionId) {
            add({ id: target.collectionId, kind: 'collection', space: 'metadata', location: target.location });
          } else if (target.topicId) {
            add({
              id: target.topicId,
              kind: 'topic',
              space: target.space ?? (/^\d+$/.test(target.topicId) ? 'legacy' : 'metadata'),
              location: target.location,
            });
          }
        }
      } else {
        if (document.metadataTarget?.topicId)
          add({ id: document.metadataTarget.topicId, kind: 'topic', space: 'metadata' });
        if (stream.model !== 'subscribe') {
          for (const id of document.topicIds ?? []) add({ id: String(id), kind: 'topic', space: 'legacy' });
        }
      }
    }
    return [...outputs.entries()];
  }, [streams]);
  const [resolvedTopics, setResolvedTopics] = useState<{
    targets: typeof outputTargets;
    nodeId?: string;
    names: Map<string, string>;
  }>();
  useEffect(() => {
    if (!outputTargets.length) return;
    const controller = new AbortController();
    const canonical = outputTargets.filter(
      ([, target]) => target.space === 'metadata' && (!nodeId || (!engineerSite && target.location !== 'cloud'))
    );
    const legacy = nodeId
      ? []
      : outputTargets.filter(([, target]) => target.space === 'legacy' && toNumericId(target.id));
    Promise.allSettled([
      canonical.length
        ? loadMetadata(false, controller.signal).then((items) => {
            const byIdentity = new Map(items.map((item) => [`${item.kind}:${item.id}`, item.data.name]));
            return canonical.flatMap(([key, { id, kind }]): [string, string][] => {
              const name = byIdentity.get(`${kind}:${id}`);
              return name ? [[key, name]] : [];
            });
          })
        : Promise.resolve([]),
      ...legacy.map(([key, { id }]) =>
        getModelInfo({ id: Number(id) }).then((node): [string, string][] => [
          [key, node.displayName || node.name || node.path || node.alias || id],
        ])
      ),
    ]).then((results) => {
      if (controller.signal.aborted) return;
      const names = new Map(results.flatMap((result) => (result.status === 'fulfilled' ? result.value : [])));
      setResolvedTopics({ targets: outputTargets, nodeId, names });
    });
    return () => controller.abort();
  }, [outputTargets, nodeId, engineerSite, loadMetadata]);
  const topicNames =
    resolvedTopics?.targets === outputTargets && resolvedTopics.nodeId === nodeId ? resolvedTopics.names : undefined;
  const layers: { label: string; nodes: ReactNode[]; pending?: boolean; empty?: ReactNode }[] = [];
  if (
    endpoint &&
    source.protocol !== 'usb-hid' &&
    !(source.document.role === 'server' && ['http-api', 'mqtt'].includes(source.protocol))
  )
    layers.push({
      label: t('SourceStream.endpoint'),
      nodes: [<Node key="endpoint" icon={icon} name={endpoint} caption={type} />],
    });
  layers.push(
    {
      label: t('SourceStream.source'),
      nodes: [<Node key="source" name={source.name} icon={icon} caption={t(sourceHealthLabelKey(source))} />],
    },
    {
      label: t('SourceStream.stream'),
      pending: loading,
      empty: onCreate && (
        <button type="button" className={styles.createStream} onClick={onCreate}>
          <Add aria-hidden />
          {t('SourceStream.addStream')}
        </button>
      ),
      nodes: streams.map((stream) => (
        <Node
          key={stream.id}
          icon={<Flow />}
          name={stream.name}
          caption={t(
            'SourceStream.' +
              (stream.status === 'enabled' && stream.executionState
                ? 'execution.' + stream.executionState
                : 'status.' + stream.status)
          )}
          onClick={() => onStream(stream)}
        />
      )),
    },
    {
      label: t('SourceLineage.linkedTable'),
      pending: loading,
      nodes: outputTargets.map(([key, target]) => {
        const name = topicNames?.get(key);
        const numericId = target.space === 'legacy' ? toNumericId(target.id) : undefined;
        const topicTarget = target.space === 'metadata' ? { canonicalId: target.id } : numericId && { numericId };
        const canClick = topicTarget && onTopic && (!nodeId || (!engineerSite && target.location !== 'cloud' && name));
        return (
          <Node
            key={key}
            name={name || target.id}
            icon={<DataBase />}
            caption={t('SourceLineage.linkedTable')}
            onClick={canClick ? () => onTopic(topicTarget) : undefined}
          />
        );
      }),
    }
  );
  return (
    <section>
      <h3>{t('UnsMeta.topology')}</h3>
      <div className={styles.map}>
        {layers.map(({ label, nodes, pending, empty }, i) => (
          <Fragment key={label}>
            {i > 0 && <div className={styles.wire} data-active={nodes.length > 0} aria-hidden />}
            <span className={styles.layer}>{label}</span>
            <div className={styles.nodes}>
              {nodes.length ? (
                nodes
              ) : (
                <span className={styles.placeholder}>{pending ? <Spin size="small" /> : empty || '—'}</span>
              )}
            </div>
          </Fragment>
        ))}
      </div>
    </section>
  );
}

function toNumericId(value: string) {
  const id = Number(value);
  return /^\d+$/.test(value) && Number.isSafeInteger(id) && id > 0 ? id : undefined;
}
