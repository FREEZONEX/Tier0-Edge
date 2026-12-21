import { type RuntimeInt64 } from '../../../../../apis/core-api/runtime-int64.ts';
import { useEffect, useMemo, useState } from 'react';
import { Button, Input } from 'antd';
import { ChevronDown, ChevronRight, RefreshCw } from 'lucide-react';
import { sourceStreamApi, type NativeResource } from '@/apis/core-api/source-stream';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { visibleTopics } from './topic-tree';
import styles from './mqtt-topics.module.scss';

function observedPaths(resources: NativeResource[]) {
  return resources
    .filter((item) => item.id.startsWith('mqtt:') && item.metadata?.observed === true)
    .map((item) => item.id.slice(5));
}

export function LocalBrokerTopics({ sourceId }: { sourceId: RuntimeInt64 }) {
  const t = useTranslate();
  const canScan = hasPermission(ButtonPermission['uns.sourceManage']);
  const [paths, setPaths] = useState<Set<string>>(new Set());
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [query, setQuery] = useState('');
  const [refresh, setRefresh] = useState(0);
  const [status, setStatus] = useState<'loading' | 'ready' | 'failed'>('loading');
  useEffect(() => {
    let active = true;
    async function load() {
      setStatus('loading');
      try {
        const source = await sourceStreamApi.source(sourceId);
        if (!active) return;
        const known = observedPaths(source.resources ?? []);
        setPaths(new Set(known));
        if (canScan) {
          const result = await sourceStreamApi.discover(sourceId, source.revision);
          if (!active) return;
          setPaths(new Set([...known, ...observedPaths(result.list)]));
        }
        setStatus('ready');
      } catch {
        if (active) setStatus('failed');
      }
    }
    void load();
    return () => {
      active = false;
    };
  }, [sourceId, canScan, refresh]);
  const { rows } = useMemo(() => visibleTopics(paths, expanded, query), [paths, expanded, query]);
  return (
    <div className={styles.tree}>
      <div className={styles.toolbar}>
        <Input
          size="small"
          type="search"
          allowClear
          placeholder={t('UnsTopics.searchTopics')}
          aria-label={t('UnsTopics.searchTopics')}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
        <Button
          type="text"
          size="small"
          loading={status === 'loading'}
          aria-label={t('SourceStream.refresh')}
          title={t(canScan ? 'MqttTree.scanHint' : 'SourceStream.refresh')}
          icon={<RefreshCw size={12} />}
          onClick={() => setRefresh((value) => value + 1)}
        />
      </div>
      {status === 'failed' && <p role="status">{t('SourceStream.loadFailed')}</p>}
      {status === 'ready' && !rows.length && (
        <p role="status">{t(query.trim() ? 'UnsTopics.noMatchingTopics' : 'UnsTopics.noDiscoveredTopics')}</p>
      )}
      {rows.map(({ node, depth }) => (
        <div key={node.path} className={styles.row} style={{ paddingInlineStart: Math.min(depth, 8) * 10 }}>
          {node.hasChildren ? (
            <button
              type="button"
              className={styles['topic-row']}
              title={node.path || '/'}
              aria-expanded={!!query.trim() || expanded.has(node.path)}
              onClick={() =>
                setExpanded((previous) => {
                  const next = new Set(previous);
                  if (next.has(node.path)) next.delete(node.path);
                  else next.add(node.path);
                  return next;
                })
              }
            >
              {query.trim() || expanded.has(node.path) ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
              <span className={styles.name}>{node.name || '/'}</span>
            </button>
          ) : (
            <span className={styles['topic-row']} title={node.path}>
              <span className={styles.spacer} />
              <span className={styles.name}>{node.name || '/'}</span>
            </span>
          )}
        </div>
      ))}
    </div>
  );
}
