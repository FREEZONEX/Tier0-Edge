import { useMemo, useState, type FC } from 'react';
import { Alert } from 'antd';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import FlowTagTableView from '../metadata/connections/FlowTagTableView';
import { useConnectWorkspace } from './use-connect-workspace';
import { useIntegrationRoute } from './IntegrationTabs';
import graphStyles from '../metadata/connections/graph.module.scss';

const ConnectTagRegistry: FC<{
  sourceAllowed: boolean;
  streamAllowed: boolean;
  metadataAllowed: boolean;
  refreshKey: number;
}> = ({ sourceAllowed, streamAllowed, metadataAllowed, refreshKey }) => {
  const t = useTranslate();
  const { go } = useIntegrationRoute();
  const [localRefresh, setLocalRefresh] = useState(0);
  const { data, loading } = useConnectWorkspace(
    sourceAllowed,
    streamAllowed,
    metadataAllowed,
    refreshKey + localRefresh
  );

  const brokerSources = useMemo(
    () => data.sources.filter((source) => source.protocol === 'mqtt' && source.role === 'server'),
    [data.sources]
  );

  const failed = !loading && data.unavailable.length === 3;

  return (
    <section className={graphStyles.connectTagsHost} aria-label={t('NamespaceView.tagTableView')}>
      {!loading && data.unavailable.length > 0 && (
        <Alert
          showIcon
          type={failed ? 'error' : 'warning'}
          message={t(failed ? 'SourceStream.loadFailed' : 'UnsGraph.partial')}
          action={
            <ComButton size="small" onClick={() => setLocalRefresh((v) => v + 1)}>
              {t('UnsMeta.retry')}
            </ComButton>
          }
        />
      )}
      {!!data.truncated.length && (
        <Alert showIcon type="warning" message={t('UnsConnect.truncated', { limit: 2000 })} />
      )}
      <FlowTagTableView
        data={data}
        loadingWorkspace={loading}
        brokerSources={brokerSources}
        onOpenSource={(id) => go({ view: 'source', sourceId: id })}
        onOpenAlarm={
          streamAllowed && metadataAllowed
            ? (streamId, collectionId, recordId) =>
                go({ view: 'stream', tab: 'alarms', streamId, collectionId, recordId })
            : undefined
        }
        onOpenStream={(id) => go({ view: 'stream', streamId: id })}
        onOpenCollection={(id) => go({ view: 'namespace', tab: 'table', metaId: id })}
        onRefresh={() => setLocalRefresh((v) => v + 1)}
      />
    </section>
  );
};

export default ConnectTagRegistry;
