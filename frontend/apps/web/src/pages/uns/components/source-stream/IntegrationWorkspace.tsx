import { sourceHealthLabelKey } from './source-check-message';
import { useEffect, useState, type FC } from 'react';
import { Alert, Empty, Spin } from 'antd';
import { ArrowLeft, Close, Maximize, Minimize } from '@carbon/icons-react';
import ComLayout from '@/components/com-layout';
import ComContent from '@/components/com-layout/ComContent';
import ComButton from '@/components/com-button';
import ComDrawer from '@/components/com-drawer';
import { ButtonPermission } from '@/common-types/button-permission';
import { hasPermission } from '@/utils/auth';
import { useTranslate } from '@/hooks';
import { sameRuntimeInt64 } from '@/apis/core-api/runtime-int64';
import { sourceStreamApi, type Source, type Stream } from '@/apis/core-api/source-stream';
import { metadataApi, type UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useBaseStore } from '@/stores/base';
import { canReadUnsMetadata } from '../../metadata-permission';
import IntegrationTabs, { useIntegrationRoute } from './IntegrationTabs';
import SourceCreateDialog from './SourceCreateDialog';
import SourceProtocolIcon, { protocolIconId } from './SourceProtocolIcon';
import detailStyles from './source-detail.module.scss';
import SourceDetail from './SourceDetail';
import SourceRegistry from './SourceRegistry';
import { ConnectHeaderProvider } from './ConnectHeaderActions';
import StreamDetail from './StreamDetail';
import { CreateStreamEditor } from './ProgramDraftModal';
import pageStyles from './stream-authoring-page.module.scss';
import styles from './index.module.scss';
import StreamRegistry from './StreamRegistry';
import ConnectTagRegistry from './ConnectTagRegistry';
import ConnectWorkspace from './ConnectWorkspace';

function topicSelection(topic: UnsMetadata, ancestors: UnsMetadata[]) {
  if (topic.kind !== 'topic' || topic.deletedAt) throw new Error('Invalid Topic context');
  const names = [topic.data.name];
  const visited = new Set([topic.id]);
  const parents = new Map(ancestors.map((folder) => [folder.id, folder]));
  let parentId = topic.data.parentId;
  while (parentId) {
    if (visited.has(parentId)) throw new Error('Cyclic Topic context');
    visited.add(parentId);
    const folder = parents.get(parentId);
    if (!folder || folder.kind !== 'folder' || folder.deletedAt) throw new Error('Unavailable Topic parent');
    names.unshift(folder.data.name);
    parentId = folder.data.parentId;
  }
  return { id: topic.id, namespace: names.join('/') };
}

const IntegrationWorkspace: FC = () => {
  const t = useTranslate();
  const route = useIntegrationRoute();
  const [source, setSource] = useState<Source>();
  const [expanded, setExpanded] = useState(false);
  const [stream, setStream] = useState<Stream>();
  const [initialTopic, setInitialTopic] = useState<{ id: string; namespace: string }>();
  const [loading, setLoading] = useState(false);
  const [failed, setFailed] = useState(false);
  const [refresh, setRefresh] = useState(0);
  // 权限变化须驱动重新渲染；不能只读取 getState 后保留旧对象上下文。
  const user = useBaseStore((state) => state.currentUserInfo);
  useBaseStore((state) => state.buttonList);
  const systemInfo = useBaseStore((state) => state.systemInfo);
  const sourceAllowed = hasPermission(ButtonPermission['uns.sources']);
  const streamAllowed = hasPermission(ButtonPermission['uns.streams']);
  const allowed =
    route.view === 'tags'
      ? sourceAllowed || streamAllowed
      : hasPermission(ButtonPermission[route.view === 'source' ? 'uns.sources' : 'uns.streams']);
  const metadataAllowed = canReadUnsMetadata(user, systemInfo.authEnable);
  const creatingStream = route.create === 'stream' && !route.streamId;
  const editingProgram = route.view === 'stream' && route.edit === 'stream';
  const requestedSourceId = route.sourceId || (creatingStream ? route.draftSourceId : 0);
  const requestedSource = sourceAllowed && sameRuntimeInt64(source?.id, requestedSourceId) ? source : undefined;
  const topicContextRequested = metadataAllowed && route.view === 'stream' && creatingStream && !!route.metaId;
  useEffect(() => {
    let alive = true;
    const controller = new AbortController();
    setSource(undefined);
    setStream(undefined);
    setInitialTopic(undefined);
    setFailed(false);
    if (!allowed || (!requestedSourceId && !route.streamId && !route.metaId)) {
      setLoading(false);
      return;
    }
    setLoading(true);
    (async () => {
      const selectedStream =
        route.view === 'stream' && route.streamId ? await sourceStreamApi.stream(route.streamId) : undefined;
      const ownerId = selectedStream ? selectedStream.sourceId : requestedSourceId;
      const selectedSource = ownerId && sourceAllowed ? await sourceStreamApi.source(ownerId) : undefined;
      const topic = topicContextRequested
        ? await metadataApi.find('topic', route.metaId!, false, controller.signal)
        : undefined;
      if (!alive) return;
      if (topicContextRequested && !topic) throw new Error('Unavailable Topic context');
      // 祖先一次取回，不随目录深度逐层发起 HTTP 请求。
      const ancestors = topic?.data.parentId
        ? await metadataApi.namespaceAncestors(topic.data.parentId, controller.signal)
        : [];
      const selection = topic ? topicSelection(topic, ancestors) : undefined;
      if (alive) {
        setInitialTopic(selection);
        setStream(selectedStream);
        setSource(selectedSource);
      }
    })()
      .catch(() => {
        if (alive) setFailed(true);
      })
      .finally(() => {
        if (alive) setLoading(false);
      });
    return () => {
      alive = false;
      controller.abort();
    };
  }, [
    requestedSourceId,
    route.streamId,
    route.view,
    topicContextRequested,
    route.metaId,
    allowed,
    sourceAllowed,
    metadataAllowed,
    user.sub,
  ]);
  const selectedTopic =
    allowed &&
    metadataAllowed &&
    !loading &&
    !failed &&
    route.view === 'stream' &&
    route.create === 'stream' &&
    !route.streamId &&
    initialTopic?.id === route.metaId
      ? initialTopic
      : undefined;
  const changedSource = (next?: Source) => {
    setSource(next);
    setRefresh((v) => v + 1);
    if (!next) route.go({ view: 'source' });
  };
  const changedStream = async (next?: Stream) => {
    setStream(next);
    setRefresh((v) => v + 1);
    if (!next) route.go({ view: 'stream', topicId: route.topicId || undefined });
    else if (!route.streamId)
      route.go(
        {
          view: 'stream',
          sourceId: next.sourceId || undefined,
          streamId: next.id,
          topicId: route.topicId || undefined,
        },
        true
      );
    else if (next.sourceId && sourceAllowed) {
      setLoading(true);
      try {
        // 内嵌 Stream 的修改也会更新 Source 修订号，后续测试和部署需使用新版本。
        setSource(await sourceStreamApi.source(next.sourceId));
      } catch {
        setFailed(true);
      } finally {
        setLoading(false);
      }
    }
  };
  const closeCreate = () =>
    route.go(
      route.view === 'source'
        ? { view: 'source', sourceId: route.sourceId || undefined, layout: route.layout, tab: route.tab }
        : { view: 'stream' }
    );
  const createPage = () => {
    if (
      !streamAllowed ||
      !hasPermission(ButtonPermission['uns.streamManage']) ||
      (requestedSourceId && !sourceAllowed)
    ) {
      return <Alert type="error" message={t('SourceStream.forbidden')} showIcon />;
    }
    if (
      loading ||
      (requestedSourceId && sourceAllowed && !requestedSource) ||
      (topicContextRequested && !selectedTopic)
    ) {
      return <Spin />;
    }
    if (requestedSourceId && sourceAllowed && !requestedSource?.document) {
      return <Alert type="error" message={t('SourceStream.forbidden')} showIcon />;
    }
    return (
      <CreateStreamEditor
        key={`${requestedSourceId}:${route.metaId}`}
        initialSource={requestedSource}
        initialTopic={selectedTopic ? `topic:${selectedTopic.id}` : undefined}
        onClose={closeCreate}
        onSaved={changedStream}
      />
    );
  };
  const programEditor = route.view === 'stream';
  const detail = (
    <div
      className={
        editingProgram ? pageStyles.detailHost : programEditor ? styles['stream-workspace-content'] : detailStyles.pane
      }
    >
      <Spin spinning={loading}>
        {!allowed ? (
          <Alert type="error" message={t('SourceStream.forbidden')} showIcon />
        ) : creatingStream && !!route.topicId ? (
          <Alert
            type="warning"
            showIcon
            message={t('Workflow.currentTopicRequired')}
            action={
              <ComButton onClick={() => route.go({ view: 'namespace' })}>{t('SourceStream.namespace')}</ComButton>
            }
          />
        ) : failed ? (
          <Alert
            className={detailStyles.loadError}
            type="error"
            showIcon
            message={t('SourceStream.loadFailed')}
            action={<ComButton onClick={() => window.location.reload()}>{t('SourceStream.refresh')}</ComButton>}
          />
        ) : !loading && route.view === 'stream' ? (
          <StreamDetail
            key={stream?.id || `new-${source?.id || 0}`}
            stream={stream}
            source={source}
            initialTopicName={selectedTopic?.namespace}
            onChanged={changedStream}
          />
        ) : source ? (
          <SourceDetail
            key={source.id}
            source={source}
            onChanged={changedSource}
            embedded
            onCreateStream={() =>
              route.go({ view: 'source', sourceId: source.id, tab: route.tab, layout: route.layout, create: 'stream' })
            }
          />
        ) : (
          !loading && <Empty description={t('SourceStream.selectObject')} />
        )}
      </Spin>
    </div>
  );
  return (
    <ConnectHeaderProvider>
      <ComLayout className="unsContainer">
        <ComContent wrapperStyle={{ minWidth: 0 }} style={{ padding: 0, display: 'flex', minHeight: 0 }}>
          <section className={styles['public-workspace']}>
            {!creatingStream && !editingProgram && (
              <div className={styles['registry-navigation']}>
                <IntegrationTabs />
              </div>
            )}
            {allowed ? (
              <div
                className={`${styles['registry-workspace']} ${creatingStream || editingProgram ? pageStyles.host : route.view === 'tags' || (route.view === 'source' && route.layout === 'canvas') ? styles['connect-canvas-workspace'] : ''}`}
              >
                {creatingStream ? (
                  failed || route.topicId ? (
                    detail
                  ) : (
                    createPage()
                  )
                ) : route.view === 'source' ? (
                  route.layout === 'canvas' ? (
                    <ConnectWorkspace
                      refreshKey={refresh}
                      sourceAllowed={sourceAllowed}
                      streamAllowed={streamAllowed}
                      metadataAllowed={metadataAllowed}
                      onList={() => route.go({ view: 'source', layout: 'list' })}
                    />
                  ) : (
                    <SourceRegistry key={user.sub} refreshKey={refresh} />
                  )
                ) : route.view === 'tags' ? (
                  <ConnectTagRegistry
                    sourceAllowed={sourceAllowed}
                    streamAllowed={streamAllowed}
                    metadataAllowed={metadataAllowed}
                    refreshKey={refresh}
                  />
                ) : route.streamId || route.create ? (
                  <>
                    {!programEditor && (
                      <div className={styles['registry-back']}>
                        <ComButton
                          type="text"
                          icon={<ArrowLeft />}
                          onClick={() => route.go({ view: 'stream', topicId: route.topicId || undefined })}
                        >
                          {t('StreamRegistry.allStreams')}
                        </ComButton>
                      </div>
                    )}
                    {detail}
                  </>
                ) : (
                  <StreamRegistry key={refresh + ':' + route.topicId} />
                )}
                <ComDrawer
                  open={!creatingStream && route.view === 'source' && !!route.sourceId}
                  title={
                    source?.document && sameRuntimeInt64(source.id, route.sourceId) ? (
                      <div className={detailStyles.header}>
                        <SourceProtocolIcon protocol={protocolIconId(source.document)} />
                        <div className={detailStyles.heading}>
                          <div>
                            <strong title={source.name}>{source.name}</strong>
                            <span className={detailStyles.status} data-health={source.health}>
                              {t(sourceHealthLabelKey(source))}
                            </span>
                          </div>
                          {!source.builtin && source.protocol !== 'usb-hid' && (
                            <small title={source.document.endpoint}>{source.document.endpoint}</small>
                          )}
                        </div>
                      </div>
                    ) : (
                      t('SourceStream.source')
                    )
                  }
                  extra={
                    <>
                      <ComButton
                        type="text"
                        aria-label={t(expanded ? 'common.exitFullScreen' : 'common.fullScreen')}
                        icon={expanded ? <Minimize /> : <Maximize />}
                        onClick={() => setExpanded(!expanded)}
                      />
                      <ComButton
                        type="text"
                        aria-label={t('common.close')}
                        icon={<Close />}
                        onClick={() => route.go({ view: 'source', layout: route.layout })}
                      />
                    </>
                  }
                  width={expanded ? 'min(100vw, max(680px, 100vw - 48px))' : 'min(100vw, 680px)'}
                  afterOpenChange={(open) => {
                    if (!open) setExpanded(false);
                  }}
                  destroyOnClose
                  onClose={() => route.go({ view: 'source', layout: route.layout === 'canvas' ? 'canvas' : 'list' })}
                  styles={{ body: { padding: 0 } }}
                >
                  {!creatingStream && route.view === 'source' && detail}
                </ComDrawer>
              </div>
            ) : (
              <div className={styles['registry-workspace']}>{detail}</div>
            )}
          </section>
        </ComContent>
        <SourceCreateDialog
          open={
            allowed &&
            route.view === 'source' &&
            route.create === 'source' &&
            hasPermission(ButtonPermission['uns.sourceManage'])
          }
          onClose={() => route.go({ view: 'source' })}
          onCreated={(created) => {
            setRefresh((v) => v + 1);
            route.go(
              {
                view: 'source',
                sourceId: created.id,
                ...(created.protocol === 'mqtt' && created.document.role === 'server' ? { tab: 'connection' } : {}),
              },
              true
            );
          }}
        />
      </ComLayout>
    </ConnectHeaderProvider>
  );
};

export default IntegrationWorkspace;
