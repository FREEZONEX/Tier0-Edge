import { type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useEffect, useState, type FC } from 'react';
import { Spin } from 'antd';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { getModelInfo } from '@/apis/core-api/uns';

import { hasPermission } from '@/utils/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import { useIntegrationRoute } from './IntegrationTabs';
import styles from './index.module.scss';

export const TopicLink: FC<{
  id: number | string;
  space?: 'metadata' | 'legacy';
  kind?: 'topic' | 'collection';
  location?: 'cloud';
}> = ({ id, space, kind, location }) => {
  const { nodeId, engineerSite, findMetadata, loadMetadata } = useSourceStreamScope();
  const t = useTranslate();
  const { go } = useIntegrationRoute();
  const [result, setResult] = useState<{ key: string; name?: string }>();
  const identity = String(id);
  const hasNumericId = /^\d+$/.test(identity);
  const numericId =
    space !== 'metadata' && hasNumericId && Number.isSafeInteger(Number(id)) && Number(id) > 0 ? Number(id) : undefined;
  const canonicalId =
    space !== 'legacy' &&
    (space === 'metadata' || !hasNumericId) &&
    (kind ? identity.length > 0 : /^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/.test(identity))
      ? identity
      : undefined;
  const remoteInert = !!nodeId && (!canonicalId || !kind || location === 'cloud' || !!engineerSite);
  const lookupKey = JSON.stringify([nodeId, canonicalId, numericId, kind]);
  const resolved = result?.key === lookupKey ? result : undefined;
  useEffect(() => {
    if (remoteInert || (!canonicalId && numericId === undefined)) return;
    const controller = new AbortController();
    const lookup = canonicalId
      ? (kind
          ? findMetadata(kind, canonicalId, false, controller.signal)
          : loadMetadata(false, controller.signal).then((items) => items.find((meta) => meta.id === canonicalId))
        ).then((item) => item?.data.name)
      : getModelInfo({ id: numericId }).then(
          (node) => node.displayName || node.name || node.path || node.alias || identity
        );
    lookup
      .then((name) => {
        if (!controller.signal.aborted) setResult({ key: lookupKey, name });
      })
      .catch(() => {
        if (!controller.signal.aborted) setResult({ key: lookupKey });
      });
    return () => controller.abort();
  }, [identity, numericId, canonicalId, kind, remoteInert, lookupKey, findMetadata, loadMetadata]);
  if (remoteInert || (nodeId && !resolved?.name)) return <span>{identity}</span>;
  if ((resolved && !resolved.name) || (numericId === undefined && !canonicalId))
    return (
      <span>
        {t('SourceStream.referenceUnavailable')} · {id}
      </span>
    );
  return (
    <ComButton
      className={styles['resource-link']}
      type="link"
      onClick={() =>
        go(
          canonicalId
            ? { view: 'namespace', metaId: canonicalId, detail: 'data' }
            : { view: 'namespace', namespaceId: numericId }
        )
      }
    >
      {resolved?.name || <Spin size="small" />}
    </ComButton>
  );
};

export const SourceLink: FC<{ id: RuntimeInt64 }> = ({ id }) => {
  const sourceStreamApi = useSourceStreamApi();
  const t = useTranslate();
  const { go } = useIntegrationRoute();
  const [name, setName] = useState<string>();
  const [failed, setFailed] = useState(false);
  const allowed = hasPermission(ButtonPermission['uns.sources']);
  useEffect(() => {
    if (!allowed) return;
    let alive = true;
    sourceStreamApi
      .source(id)
      .then((source) => alive && setName(source.name))
      .catch(() => alive && setFailed(true));
    return () => {
      alive = false;
    };
  }, [id, allowed]);
  if (!allowed || failed)
    return (
      <span>
        {t(failed ? 'SourceStream.referenceUnavailable' : 'SourceStream.source')} · {id}
      </span>
    );
  return (
    <ComButton className={styles['resource-link']} type="link" onClick={() => go({ view: 'source', sourceId: id })}>
      {name || <Spin size="small" />}
    </ComButton>
  );
};
