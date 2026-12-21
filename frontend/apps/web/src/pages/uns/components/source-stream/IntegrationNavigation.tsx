import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { useEffect, useState, type FC } from 'react';
import { Tabs } from 'antd';
import { Flow, Plug, TagGroup } from '@carbon/icons-react';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import { hasPermission } from '@/utils/auth';

import { useRegistryRevision, type useIntegrationRoute } from './IntegrationTabs';
import { ConnectHeaderSlot, useConnectTagCount } from './ConnectHeaderActions';
import styles from './integration-navigation.module.scss';

const IntegrationNavigation: FC<ReturnType<typeof useIntegrationRoute>> = ({
  view,
  go,
  sourceId,
  streamId,
  create,
}) => {
  const sourceStreamApi = useSourceStreamApi();
  const t = useTranslate();
  const { tagCount } = useConnectTagCount();
  const { revision } = useRegistryRevision();
  const user = useBaseStore((state) => state.currentUserInfo);
  useBaseStore((state) => state.buttonList);
  useBaseStore((state) => state.systemInfo?.authEnable);
  const sourceAllowed = hasPermission(ButtonPermission['uns.sources']);
  const streamAllowed = hasPermission(ButtonPermission['uns.streams']);
  const [counts, setCounts] = useState<{ source?: number; stream?: number }>({});
  useEffect(() => {
    const controller = new AbortController();
    setCounts({});
    if (view !== 'namespace' && view !== 'edge') {
      if (sourceAllowed)
        sourceStreamApi
          .sources({ page: 1, size: 1 }, controller.signal)
          .then((result) => {
            if (!controller.signal.aborted) setCounts((previous) => ({ ...previous, source: result.total }));
          })
          .catch(() => {});
      if (streamAllowed)
        sourceStreamApi
          .streams({ page: 1, size: 1 }, controller.signal)
          .then((result) => {
            if (!controller.signal.aborted) setCounts((previous) => ({ ...previous, stream: result.total }));
          })
          .catch(() => {});
    }
    return () => controller.abort();
  }, [sourceAllowed, streamAllowed, view, sourceId, streamId, create, user?.sub, revision]);
  if (view === 'namespace') return null;
  const items = [
    ...(sourceAllowed
      ? [
          {
            key: 'source',
            label: (
              <>
                <Plug size={18} />
                {t('SourceStream.source')}
                {counts.source !== undefined && <span className={styles.count}>{counts.source}</span>}
              </>
            ),
          },
        ]
      : []),
    ...(streamAllowed
      ? [
          {
            key: 'stream',
            label: (
              <>
                <Flow size={18} />
                {t('SourceStream.stream')}
                {counts.stream !== undefined && <span className={styles.count}>{counts.stream}</span>}
              </>
            ),
          },
        ]
      : []),
    ...(sourceAllowed || streamAllowed
      ? [
          {
            key: 'tags',
            label: (
              <>
                <TagGroup size={18} />
                {t('NamespaceView.tagTableView')}
                {tagCount !== undefined && <span className={styles.count}>{tagCount}</span>}
              </>
            ),
          },
        ]
      : []),
  ];
  return (
    <header className={styles.navigation}>
      <div className={styles.heading}>
        <h1>{t('UnsConnect.connect')}</h1>
        <div className={styles.actions}>
          <ConnectHeaderSlot className={styles.actions} />
        </div>
      </div>
      <Tabs activeKey={view} items={items} onChange={(next) => go({ view: next as 'source' | 'stream' | 'tags' })} />
    </header>
  );
};
export default IntegrationNavigation;
