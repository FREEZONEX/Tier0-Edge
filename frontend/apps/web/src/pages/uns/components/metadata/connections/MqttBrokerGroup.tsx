import { compareRuntimeInt64 } from '../../../../../apis/core-api/runtime-int64.ts';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Button, Input, Popover } from 'antd';
import { ChevronDown, ChevronRight, Pause, Play } from '@carbon/icons-react';
import { ListTree } from 'lucide-react';
import type { ConnectSource } from '@/apis/core-api/connect-workspace';
import { useTranslate } from '@/hooks';
import { useNamespaceTopics } from './use-namespace-topics';
import { visibleTopics } from './topic-tree';
import { TopicPayloadCard } from './topic-payload-card';
import type { TopicSnapshot } from './namespace-topic-subscription';
import styles from './mqtt-topics.module.scss';
import graphStyles from './graph.module.scss';

export function BrokerTopicTree({ sources }: { sources: ConnectSource[] }) {
  const t = useTranslate();
  const sourceIDs = useMemo(() => sources.map((s) => s.id), [sources]);
  const sourceNames = useMemo(() => new Map(sources.map((s) => [String(s.id), s.name])), [sources]);
  const live = useNamespaceTopics(sourceIDs);
  const hasSubscription = live.status === 'live' || live.status === 'partial';
  const [paused, setPaused] = useState<TopicSnapshot['topics']>();
  const [open, setOpen] = useState<Set<string>>(new Set());
  const [query, setQuery] = useState('');
  const [card, setCard] = useState<{ path: string; pinned: boolean; anchor: HTMLButtonElement }>();
  const timer = useRef<ReturnType<typeof setTimeout>>();
  const cardRef = useRef<HTMLDivElement>(null);
  const tree = useRef<HTMLDivElement>(null);
  const previousTopics = useRef<TopicSnapshot['topics']>();
  const topics = live.status === 'live' ? (paused ?? live.topics) : live.topics;
  const { rows, activityTargets } = useMemo(() => visibleTopics(topics, open, query), [topics, open, query]);
  const showActivity = hasSubscription && !paused;
  const cardVisible =
    hasSubscription && !!card && topics.has(card.path) && rows.some(({ node }) => node.path === card.path);
  const cancelHover = () => clearTimeout(timer.current);
  const closeCard = () => {
    cancelHover();
    setCard(undefined);
  };
  const leavePreview = () => {
    cancelHover();
    if (!card?.pinned) timer.current = setTimeout(() => setCard(undefined), 200);
  };
  useEffect(() => () => clearTimeout(timer.current), []);
  useEffect(() => {
    if (!cardVisible) return;
    const close = (event: PointerEvent) => {
      if (!cardRef.current?.contains(event.target as Node) && !card?.anchor.contains(event.target as Node))
        setCard(undefined);
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        setCard(undefined);
        if (card?.pinned) card.anchor.focus();
      }
    };
    document.addEventListener('pointerdown', close);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('pointerdown', close);
      document.removeEventListener('keydown', escape);
    };
  }, [cardVisible, card]);
  useEffect(() => {
    const previous = previousTopics.current;
    previousTopics.current = showActivity ? topics : undefined;
    if (
      !showActivity ||
      !previous ||
      previous === topics ||
      window.matchMedia('(prefers-reduced-motion: reduce)').matches
    )
      return;
    const changed = new Set<string>();
    for (const [path, row] of activityTargets) if (previous.get(path)?.[0] !== topics.get(path)?.[0]) changed.add(row);
    for (const dot of tree.current?.querySelectorAll<HTMLElement>('[data-topic-activity]') ?? []) {
      if (!changed.has(dot.dataset.topicActivity!) || !dot.animate || dot.getAnimations().length) continue;
      dot.animate([{ opacity: 0 }, { opacity: 1, offset: 0.2 }, { opacity: 1, offset: 0.4 }, { opacity: 0 }], {
        duration: 650,
        easing: 'ease-out',
      });
    }
  }, [showActivity, topics, activityTargets]);
  // Drop paused and inspected content as soon as the subscription becomes unavailable.
  if (!hasSubscription && (paused || card)) {
    if (paused) setPaused(undefined);
    if (card) setCard(undefined);
  }
  const toggle = (path: string) =>
    setOpen((previous) => {
      const next = new Set(previous);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });
  return (
    <div className={styles.tree} ref={tree}>
      <div className={styles.toolbar}>
        <Input
          size="small"
          allowClear
          type="search"
          placeholder={t('UnsTopics.searchTopics')}
          aria-label={t('UnsTopics.searchTopics')}
          value={query}
          onChange={(e) => {
            setQuery(e.target.value);
            closeCard();
          }}
        />
        <Button
          type="text"
          size="small"
          icon={paused ? <Play size={12} /> : <Pause size={12} />}
          aria-label={t(paused ? 'UnsTopics.resumeTopics' : 'UnsTopics.pauseTopics')}
          title={t(paused ? 'UnsTopics.resumeTopics' : 'UnsTopics.pauseTopics')}
          aria-pressed={!!paused}
          disabled={live.status !== 'live'}
          onClick={() => setPaused(paused ? undefined : live.topics)}
        />
      </div>
      {live.status === 'partial' && <p role="status">{t('UnsTopics.partialTopics')}</p>}
      {!hasSubscription || !rows.length ? (
        <p role="status">
          {t(
            live.status === 'unavailable'
              ? 'UnsTopics.topicsUnavailable'
              : !hasSubscription
                ? 'UnsTopics.topicsConnecting'
                : query
                  ? 'UnsTopics.noMatchingTopics'
                  : 'UnsTopics.awaitingTopics'
          )}
        </p>
      ) : (
        rows.map(({ node, depth }) => {
          const messages = topics.get(node.path),
            hasMessage = !!messages?.length,
            expanded = !!query.trim() || open.has(node.path),
            collapsed = node.hasChildren && !expanded;
          const dot = showActivity && (
            <i className={styles['activity-dot']} data-topic-activity={node.path} aria-hidden="true" />
          );
          return (
            <div key={node.path} className={styles.row} style={{ paddingInlineStart: Math.min(8, depth) * 10 }}>
              {node.hasChildren && hasMessage && (
                <Button
                  type="text"
                  size="small"
                  className={styles.disclosure}
                  aria-label={node.path || '/'}
                  aria-expanded={expanded}
                  icon={expanded ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
                  onClick={() => {
                    toggle(node.path);
                    closeCard();
                  }}
                />
              )}
              <Popover
                open={cardVisible && card?.path === node.path}
                trigger={[]}
                placement="rightTop"
                overlayInnerStyle={{ padding: 0 }}
                content={
                  messages && (
                    <div
                      ref={cardRef}
                      tabIndex={-1}
                      role="dialog"
                      aria-label={t('UnsTopics.topic')}
                      onMouseEnter={cancelHover}
                      onMouseLeave={leavePreview}
                    >
                      <TopicPayloadCard
                        path={node.path}
                        messages={messages}
                        sourceNames={sourceNames}
                        onClose={() => {
                          closeCard();
                          card?.anchor.focus();
                        }}
                      />
                    </div>
                  )
                }
              >
                <button
                  className={styles['topic-row']}
                  data-topic-path={node.path}
                  aria-haspopup={hasMessage ? 'dialog' : undefined}
                  aria-expanded={hasMessage ? cardVisible && card?.path === node.path : expanded}
                  title={hasMessage ? undefined : node.path || '/'}
                  onMouseEnter={
                    hasMessage
                      ? (e) => {
                          cancelHover();
                          if (card?.pinned || card?.path === node.path) return;
                          const anchor = e.currentTarget;
                          timer.current = setTimeout(() => {
                            if (anchor.isConnected) setCard({ path: node.path, anchor, pinned: false });
                          }, 160);
                        }
                      : undefined
                  }
                  onMouseLeave={hasMessage ? leavePreview : undefined}
                  onClick={(e) => {
                    if (!hasMessage) {
                      toggle(node.path);
                      return;
                    }
                    cancelHover();
                    if (card?.path === node.path && card.pinned) {
                      closeCard();
                      return;
                    }
                    setCard({ path: node.path, pinned: true, anchor: e.currentTarget });
                  }}
                >
                  {!hasMessage && (expanded ? <ChevronDown size={12} /> : <ChevronRight size={12} />)}
                  {!node.hasChildren && <span className={styles.spacer} aria-hidden="true" />}
                  <span className={styles.name}>{node.name || '/'}</span>
                  {collapsed && <span className={styles.activity}>{dot}</span>}
                  {messages?.[0] && (
                    <span className={styles.preview}>
                      {!collapsed && dot}
                      {messages[0].payload.slice(0, 96)}
                    </span>
                  )}
                </button>
              </Popover>
            </div>
          );
        })
      )}
      {live.limited && <p>{t('UnsTopics.topicLimit')}</p>}
    </div>
  );
}
export function MqttBrokerGroup({ sources }: { sources: ConnectSource[] }) {
  const t = useTranslate();
  const [expanded, setExpanded] = useState(false);
  const ids = sources
    .map((s) => s.id)
    .sort((a, b) => compareRuntimeInt64(a, b))
    .join(',');
  return (
    <div className={graphStyles.locationSection} data-expanded={expanded}>
      <button className={graphStyles.locationGroup} aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
        {expanded ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
        <ListTree size={15} />
        <span>{t('UnsTopics.mqttTopics')}</span>
      </button>
      {expanded &&
        (!sources.length ? (
          <p className={styles.empty}>{t('UnsTopics.noMqttSources')}</p>
        ) : (
          <BrokerTopicTree key={ids} sources={sources} />
        ))}
    </div>
  );
}
