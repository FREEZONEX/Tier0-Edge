import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useEffect, useState } from 'react';
import { Input, Pagination } from 'antd';
import { ArrowUpRight, DataBase, Document, Plug, Time } from '@carbon/icons-react';
import Markdown from 'react-markdown';
import remarkGfm from 'remark-gfm';
import {
  type ProgramDocument,
  type ProgramEntry,
  type ProgramManifest,
  type Stream,
} from '@/apis/core-api/source-stream';

import { getModelInfo } from '@/apis/core-api/uns';
import { ButtonPermission } from '@/common-types/button-permission';
import { hasPermission } from '@/utils/auth';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import { canReadUnsMetadata } from '../../metadata-permission';
import { useIntegrationRoute } from './IntegrationTabs';
import type { ProgramPreview } from './program-preview';
import {
  entryMode,
  matchingSubscriptions,
  readmeDescription,
  readmeManifest,
  readmeTriggers,
  subscriptionPreviewSize,
} from './stream-readme';
import { programResourceKey } from './program-document';
import WritebackPreview from './WritebackPreview';
import WorkflowPreview from './WorkflowPreview';
import ResourceRefs from './ResourceRefs';
import ProgramScriptView from './ProgramScriptView';
import styles from './stream-readme.module.scss';

type ProgramResource = ProgramManifest['topics'][number];

function SourceSubscriptions({ entries }: { entries: ProgramEntry[] }) {
  const t = useTranslate();
  const [expanded, setExpanded] = useState(false);
  const [search, setSearch] = useState('');
  const [page, setPage] = useState(1);
  const query = search.trim().toLowerCase();
  const matches = matchingSubscriptions(entries, search);
  const pageSize = 20;
  const current = Math.min(page, Math.ceil(matches.length / pageSize) || 1);
  const visible = expanded
    ? matches.slice((current - 1) * pageSize, current * pageSize)
    : entries.slice(0, subscriptionPreviewSize);
  const label = t('SourceStream.entry.source-event');
  return (
    <section className={styles.subscriptions} aria-label={label} data-searching={!!query || undefined}>
      <div className={styles.line}>
        <strong>
          {label} ({entries.length.toLocaleString()})
        </strong>
        <button
          type="button"
          className={styles.disclosure}
          aria-expanded={expanded}
          onClick={() => {
            setExpanded(!expanded);
            setSearch('');
            setPage(1);
          }}
        >
          {t(expanded ? 'uns.showLess' : 'uns.showMore')}
        </button>
      </div>
      {expanded && (
        <Input
          allowClear
          aria-label={t('StreamReadme.subscriptionSearch')}
          placeholder={t('StreamReadme.subscriptionSearch')}
          value={search}
          onChange={(event) => {
            setSearch(event.target.value);
            setPage(1);
          }}
        />
      )}
      {visible.map((entry) => (
        <div key={entry.id} className={styles.entry}>
          <code title={entry.id}>{entry.id}</code>
          {entry.resourceRefs?.length === 1 ? (
            <span title={entry.resourceRefs[0]}>{entry.resourceRefs[0]}</span>
          ) : entry.resourceRefs?.length ? (
            <ResourceRefs
              key={expanded ? query : undefined}
              label={t('SourceStream.nativeResources')}
              refs={entry.resourceRefs}
              query={query}
            />
          ) : null}
        </div>
      ))}
      {!matches.length && (
        <span role="status" className={styles.muted}>
          {t('NamespaceView.noMatch')}
        </span>
      )}
      {expanded && matches.length > pageSize && (
        <Pagination
          size="small"
          simple
          current={current}
          pageSize={pageSize}
          total={matches.length}
          showSizeChanger={false}
          onChange={setPage}
        />
      )}
    </section>
  );
}

function metadataKind(resource: ProgramResource) {
  if (resource.space === 'legacy') return undefined;
  if (resource.collectionId) return 'collection';
  if (resource.space === 'metadata' || !/^\d+$/.test(resource.topicId ?? '')) return 'topic';
}

const resourceLabelKey = (resource: ProgramResource) =>
  `resource:${resource.location ?? 'local'}:${programResourceKey(resource)}`;

export default function StreamReadme({
  document,
  preview,
  manifest: savedManifest,
  stream,
  initialSourceName,
  initialTopicName,
}: {
  document?: ProgramDocument;
  preview?: ProgramPreview;
  manifest?: ProgramManifest;
  stream?: Stream;
  canManage: boolean;
  initialSourceName?: string;
  initialTopicName?: string;
}) {
  const sourceStreamApi = useSourceStreamApi();
  const { nodeId, engineerSite, findMetadata } = useSourceStreamScope();
  const t = useTranslate();
  const { go } = useIntegrationRoute();
  const [showCode, setShowCode] = useState(false);
  const manifest = readmeManifest(savedManifest);
  const { triggers, subscriptions } = readmeTriggers(manifest?.entries ?? []);
  const description = readmeDescription(document);
  const sourceAllowed = !!stream && hasPermission(ButtonPermission['uns.sources']);
  const user = useBaseStore((state) => state.currentUserInfo);
  const authEnable = useBaseStore((state) => state.systemInfo?.authEnable);
  const metadataAllowed = !!stream && canReadUnsMetadata(user, authEnable);
  const sourceKey = JSON.stringify(
    preview?.kind === 'workflow'
      ? []
      : (manifest?.sources.map((source) => source.id) ?? document?.sources?.map((source) => source.sourceId) ?? [])
  );
  const resourceKey = JSON.stringify(manifest?.topics ?? []);
  const [labels, setLabels] = useState<{
    key: string;
    names: Record<string, string>;
    loading: boolean;
    failed: boolean;
  }>();
  const labelKey = JSON.stringify([nodeId, sourceKey, resourceKey, sourceAllowed, metadataAllowed]);
  useEffect(() => {
    let alive = true;
    setLabels({ key: labelKey, names: {}, loading: true, failed: false });
    const sources: string[] = JSON.parse(sourceKey);
    const resources: ProgramManifest['topics'] = JSON.parse(resourceKey);
    Promise.allSettled([
      ...(sourceAllowed ? sources.map(async (id) => ['source:' + id, (await sourceStreamApi.source(id)).name]) : []),
      ...(metadataAllowed
        ? resources
            .filter((resource) => !nodeId || resource.location !== 'cloud')
            .map(async (resource) => {
              const key = resourceLabelKey(resource);
              const kind = metadataKind(resource);
              if (kind) {
                const meta = await findMetadata(kind, resource.collectionId ?? resource.topicId!);
                if (!meta) throw new Error('StreamReadme.namesFailed');
                return [key, meta.data.name];
              }
              const id = Number(resource.topicId);
              if (!Number.isSafeInteger(id) || id <= 0) throw new Error('StreamReadme.namesFailed');
              if (nodeId) return [key, String(id)];
              const node = await getModelInfo({ id });
              return [key, node.displayName || node.name || node.path || node.alias || String(id)];
            })
        : []),
    ]).then((results) => {
      if (!alive) return;
      const names: Record<string, string> = {};
      for (const result of results) if (result.status === 'fulfilled') names[result.value[0]] = result.value[1];
      setLabels({
        key: labelKey,
        names,
        loading: false,
        failed: results.some((result) => result.status === 'rejected'),
      });
    });
    return () => {
      alive = false;
    };
  }, [sourceKey, resourceKey, labelKey, sourceAllowed, metadataAllowed, sourceStreamApi, nodeId, findMetadata]);
  const names = labels?.key === labelKey ? labels.names : {};
  const showResource = (resource: ProgramResource) => {
    const id = resource.collectionId ?? resource.topicId;
    const name = names[resourceLabelKey(resource)];
    if (nodeId && !engineerSite && id && name && resource.location !== 'cloud' && metadataKind(resource)) {
      return (
        <button
          type="button"
          className={styles.link}
          onClick={() => go({ view: 'namespace', metaId: id, detail: 'data' })}
        >
          {name}
          <ArrowUpRight aria-hidden />
        </button>
      );
    }
    return <strong>{name ?? id}</strong>;
  };
  const showSource = (id: string, label: string) =>
    sourceAllowed ? (
      <button type="button" className={styles.link} onClick={() => go({ view: 'source', sourceId: id })}>
        {label}
        <ArrowUpRight aria-hidden />
      </button>
    ) : (
      <strong>{label}</strong>
    );
  if (!document)
    return (
      <article className={styles['create-page']}>
        <Document size={28} />
        <h1>{t('StreamReadme.createTitle')}</h1>
        {initialSourceName && (
          <p>
            {t('SourceStream.source')}: {initialSourceName}
          </p>
        )}
        {initialTopicName && (
          <p>
            {t('uns.topic')}: {initialTopicName}
          </p>
        )}
      </article>
    );
  const sourceName = (id: string) => names['source:' + id] ?? id;
  return (
    <section className={styles.page} aria-label={document.name}>
      <article className={styles.overview} aria-busy={labels?.key !== labelKey || labels.loading}>
        {document.name !== stream?.name && <h1>{document.name}</h1>}
        {description.trim() && (
          <div className={styles.markdown}>
            <Markdown remarkPlugins={[remarkGfm]} skipHtml components={{ img: () => null }}>
              {description}
            </Markdown>
          </div>
        )}
        <div className={styles['code-bar']}>
          {preview ? (
            <div role="group" aria-label={t('Workflow.workflow')}>
              <button type="button" aria-pressed={!showCode} onClick={() => setShowCode(false)}>
                {t('Workflow.workflow')}
              </button>
              <button type="button" aria-pressed={showCode} onClick={() => setShowCode(true)}>
                {t('SourceStream.code')}
              </button>
            </div>
          ) : (
            <strong>{t('Workflow.javascript')}</strong>
          )}
        </div>
        {preview && !showCode ? (
          <div className={styles.preview}>
            {preview.kind === 'writeback' ? (
              <WritebackPreview
                spec={preview.writeback}
                name={sourceName(String(preview.writeback.sourceId))}
                showSource={showSource}
                timeoutMs={document.timeoutMs}
              />
            ) : (
              <WorkflowPreview
                preview={preview}
                timeoutMs={document.timeoutMs}
                sourceName={sourceName}
                showSource={showSource}
                showTarget={showResource}
                targetName={(ref) => names[resourceLabelKey(ref)]}
              />
            )}
          </div>
        ) : (
          <ProgramScriptView code={document.script} />
        )}
        {!preview && stream && (
          <>
            <section className={styles.row}>
              <h2>
                <Time aria-hidden />
                {t('Workflow.runMode')}
              </h2>
              <div className={styles.line}>
                <div className={styles.entries}>
                  {manifest?.entries.length ? (
                    triggers.map((entry) => {
                      const mode = entryMode(entry.kind);
                      return (
                        <div key={entry.id} className={styles.entry}>
                          <strong title={t('StreamReadme.run.' + mode, { seconds: (entry.intervalMs ?? 0) / 1000 })}>
                            {t('StreamReadme.mode.' + mode)}
                          </strong>
                          {entry.kind === 'interval' && entry.intervalMs != null && (
                            <span>{t('StreamReadme.seconds', { seconds: entry.intervalMs / 1000 })}</span>
                          )}
                          {entry.kind === 'http-request' && (
                            <code>
                              {entry.method} {entry.path}
                            </code>
                          )}
                          {!!entry.topicIds?.length && <code>{entry.topicIds.join(', ')}</code>}
                          {manifest.entries.length > 1 && <code>{entry.id}</code>}
                        </div>
                      );
                    })
                  ) : (
                    <span className={styles.muted}>{t('StreamReadme.noManifest')}</span>
                  )}
                  {!!subscriptions.length && <SourceSubscriptions entries={subscriptions} />}
                </div>
                {!!document.timeoutMs && (
                  <span className={styles.meta}>
                    {t('StreamReadme.timeout')}{' '}
                    <b>{t('StreamReadme.seconds', { seconds: document.timeoutMs / 1000 })}</b>
                  </span>
                )}
              </div>
            </section>
            {!!manifest?.sources.length && (
              <section className={styles.row}>
                <h2 title={t('Workflow.sourceOwnsAuth')}>
                  <Plug aria-hidden />
                  {t('Workflow.connections')}
                </h2>
                <ul className={styles.resources}>
                  {manifest.sources.map((source) => {
                    const label = names['source:' + source.id] ?? source.alias ?? source.id;
                    return (
                      <li key={JSON.stringify([source.id, source.alias])}>
                        <div className={styles.line}>
                          {showSource(source.id, label)}
                          {!!source.resources.length && (
                            <ResourceRefs label={t('SourceStream.nativeResources')} refs={source.resources} />
                          )}
                        </div>
                      </li>
                    );
                  })}
                </ul>
              </section>
            )}
            {!!manifest?.topics.length && (
              <section className={styles.row}>
                <h2 title={t('StreamReadme.resourceHint')}>
                  <DataBase aria-hidden />
                  {t('SourceStream.topics')}
                </h2>
                <ul className={styles.resources}>
                  {manifest.topics.map((target) => {
                    return (
                      <li key={resourceLabelKey(target)} className={styles.line}>
                        {showResource(target)}
                        <span className={styles.meta}>
                          {target.collectionId ? t('UnsMeta.collection') : t('uns.topic')} ·{' '}
                          {t('StreamReadme.access.' + (target.access ?? 'unknown'))}
                        </span>
                      </li>
                    );
                  })}
                </ul>
              </section>
            )}
          </>
        )}
        {labels?.key === labelKey && labels.failed && (
          <p role="status" className={styles.muted}>
            {t('StreamReadme.namesFailed')}
          </p>
        )}
      </article>
    </section>
  );
}
