import { useCallback, useEffect, useMemo, useState, type FC, type ReactNode } from 'react';
import { Checkbox, Input, Segmented, Space, Spin, Tag, Tooltip } from 'antd';
import { Add, ChevronDown, ChevronRight, Folder, Renew, Search } from '@carbon/icons-react';
import { Radio } from 'lucide-react';
import { v4 as uuid } from 'uuid';
import type { NativeResource, Source } from '@/apis/core-api/source-stream';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { useNamespaceTopics } from '../metadata/connections/use-namespace-topics';
import {
  effectiveTagResourceRef,
  flattenJsonFields,
  isWildcardMqttTopic,
  sanitizeTagCode,
  type FlattenedJsonField,
  type TagTableRow,
  type TagTableSpec,
} from './tag-table-acquisition';
import styles from './mqtt-workspace.module.scss';

type TreeNode = {
  name: string;
  path: string;
  children: Map<string, TreeNode>;
  payload?: string;
  observed: boolean;
};

type FlatTreeRow = {
  node: TreeNode;
  depth: number;
  hasChildren: boolean;
  isExpanded: boolean;
};

function buildTopicTree(topicPayloads: Map<string, { payload?: string; observed: boolean }>, query: string) {
  const roots = new Map<string, TreeNode>();
  const q = query.trim().toLowerCase();
  for (const [rawPath, meta] of topicPayloads.entries()) {
    const clean = rawPath.replace(/^\/+/, '');
    if (!clean) continue;
    if (q && !clean.toLowerCase().includes(q)) continue;
    const segments = clean.split('/').filter(Boolean);
    let currentMap = roots;
    let prefix = '';
    for (let i = 0; i < segments.length; i++) {
      const seg = segments[i];
      prefix = prefix ? `${prefix}/${seg}` : seg;
      let node = currentMap.get(seg);
      if (!node) {
        node = { name: seg, path: prefix, children: new Map(), observed: false };
        currentMap.set(seg, node);
      }
      if (i === segments.length - 1) {
        if (meta.payload !== undefined) node.payload = meta.payload;
        if (meta.observed) node.observed = true;
      }
      currentMap = node.children;
    }
  }
  return roots;
}

function flattenVisibleTree(roots: Map<string, TreeNode>, expanded: Set<string>, forceExpand: boolean): FlatTreeRow[] {
  const rows: FlatTreeRow[] = [];
  const walk = (map: Map<string, TreeNode>, depth: number) => {
    const sorted = [...map.values()].sort((a, b) => a.name.localeCompare(b.name));
    for (const node of sorted) {
      const hasChildren = node.children.size > 0;
      const isExpanded = hasChildren && (forceExpand || expanded.has(node.path));
      rows.push({ node, depth, hasChildren, isExpanded });
      if (isExpanded) walk(node.children, depth + 1);
    }
  };
  walk(roots, 0);
  return rows;
}

function findTreeNode(roots: Map<string, TreeNode>, path: string): TreeNode | undefined {
  if (!path) return undefined;
  let currentMap = roots;
  let node: TreeNode | undefined;
  for (const seg of path.split('/').filter(Boolean)) {
    node = currentMap.get(seg);
    if (!node) return undefined;
    currentMap = node.children;
  }
  return node;
}

function formatPreviewValue(val: unknown): string {
  if (val === null || val === undefined) return '';
  if (typeof val === 'string') return val.length > 40 ? `${val.slice(0, 40)}…` : val;
  return String(val);
}

const MqttTopicTreeWorkspace: FC<{
  source?: Source;
  spec: TagTableSpec;
  disabled?: boolean;
  onChange: (spec: TagTableSpec) => void;
  onPayloadMapChange?: (map: Map<string, string>) => void;
  selectedTableNode: ReactNode;
}> = ({ source, spec, disabled = false, onChange, onPayloadMapChange, selectedTableNode }) => {
  const t = useTranslate();
  const sourceStreamApi = useSourceStreamApi();
  const isBroker = source?.document?.role === 'server';
  const sourceId = source?.id;
  const sourceRevision = source?.revision;
  const brokerIds = useMemo(() => (isBroker && sourceId ? [sourceId] : []), [isBroker, sourceId]);
  const live = useNamespaceTopics(brokerIds);

  const [discovered, setDiscovered] = useState<NativeResource[]>([]);
  const [scanning, setScanning] = useState(false);
  const [scanError, setScanError] = useState<string>();
  // The MQTT runtime uses a configured subscription list in preference to the scan input.
  const configuredFilters = source?.document?.mqtt?.topicFilters;
  const fixedScan = !isBroker && Boolean(configuredFilters?.length);
  const [scanFilter, setScanFilter] = useState('#');
  const [treeQuery, setTreeQuery] = useState('');
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const [activePath, setActivePath] = useState('');
  const [rightTab, setRightTab] = useState<'browse' | 'selected'>(() =>
    fixedScan && spec.tags.some((tag) => tag.enabled) ? 'selected' : 'browse'
  );
  const [manualTopic, setManualTopic] = useState('');

  const [scan, setScan] = useState<{ parent: string; revision: Source['revision'] }>();
  function runClientScan() {
    if (!sourceRevision || isBroker || disabled || scanning) return;
    const filter = fixedScan ? '' : scanFilter.trim().replace(/^mqtt:/, '');
    setScan({ parent: filter ? `mqtt:${filter}` : '', revision: sourceRevision });
  }

  // First open and explicit refresh share the same scope and cancellation guard.
  useEffect(() => {
    if (!sourceId || !sourceRevision || isBroker) return;
    let active = true;
    const run = async () => {
      if (!active) return;
      setScanning(true);
      setScanError(undefined);
      try {
        const parent = !fixedScan && scan?.revision === sourceRevision ? scan.parent : '';
        const res = await sourceStreamApi.discover(sourceId, sourceRevision, parent);
        if (!active) return;
        const list = res.list ?? [];
        setDiscovered(list);
        setExpanded((prev) => {
          const next = new Set(prev);
          for (const item of list.slice(0, 20)) {
            const seg = item.id.replace(/^mqtt:/, '').split('/')[0];
            if (seg && seg !== '#' && seg !== '+') next.add(seg);
          }
          return next;
        });
      } catch {
        if (active) setScanError(t('MqttTree.scanFailed'));
      } finally {
        if (active) setScanning(false);
      }
    };
    void Promise.resolve().then(run);
    return () => {
      active = false;
    };
  }, [sourceId, sourceRevision, isBroker, fixedScan, scan, sourceStreamApi, t]);

  // Combine all topic sources: live EMQX WebSocket (Broker), discovered scan (Client), declared resources, and current tags.
  const topicPayloads = useMemo(() => {
    const map = new Map<string, { payload?: string; observed: boolean }>();
    // Source-side publish is an acquisition input. A subscribe-only resource is a writeback target.
    for (const res of [...(source?.resources ?? []), ...discovered]) {
      if (!res.id.startsWith('mqtt:') || !res.models?.includes('publish')) continue;
      const topic = res.id.slice(5);
      if (!topic || topic.includes('+') || topic.includes('#')) continue;
      const sample = typeof res.metadata?.samplePayload === 'string' ? res.metadata.samplePayload : undefined;
      map.set(topic, { payload: sample ?? map.get(topic)?.payload, observed: Boolean(res.metadata?.observed) });
    }
    for (const [topic, messages] of live.topics.entries()) {
      const latest = messages?.[0];
      if (!topic || topic.includes('+') || topic.includes('#')) continue;
      map.set(topic, { payload: latest?.payload ?? map.get(topic)?.payload, observed: true });
    }
    for (const tag of spec.tags) {
      const topic = effectiveTagResourceRef('mqtt', tag).replace(/^mqtt:/, '');
      if (!topic || topic.includes('+') || topic.includes('#')) continue;
      if (!map.has(topic)) map.set(topic, { observed: false });
    }
    return map;
  }, [source?.resources, discovered, live.topics, spec.tags]);

  useEffect(() => {
    if (!onPayloadMapChange) return;
    const out = new Map<string, string>();
    for (const [topic, meta] of topicPayloads.entries()) {
      if (meta.payload) out.set(topic, meta.payload);
    }
    onPayloadMapChange(out);
  }, [topicPayloads, onPayloadMapChange]);

  const roots = useMemo(() => buildTopicTree(topicPayloads, treeQuery), [topicPayloads, treeQuery]);
  const flatTree = useMemo(
    () => flattenVisibleTree(roots, expanded, Boolean(treeQuery.trim())),
    [roots, expanded, treeQuery]
  );

  const activeNode = useMemo(() => findTreeNode(roots, activePath), [roots, activePath]);
  const activePayload = activePath ? topicPayloads.get(activePath)?.payload : undefined;
  const activeJsonFields = useMemo<FlattenedJsonField[]>(
    () => (activePayload ? flattenJsonFields(activePayload) : []),
    [activePayload]
  );

  const childNodes = useMemo(() => {
    const map = activePath ? activeNode?.children : roots;
    return map ? [...map.values()].sort((a, b) => a.name.localeCompare(b.name)) : [];
  }, [activePath, activeNode, roots]);

  const activeTags = useMemo(() => spec.tags.filter((tag) => tag.enabled), [spec.tags]);
  const selectedRefs = useMemo(
    () => new Set(activeTags.map((tag) => effectiveTagResourceRef('mqtt', tag))),
    [activeTags]
  );

  const countSelectedUnder = useCallback(
    (prefix: string) => {
      let count = 0;
      for (const tag of activeTags) {
        const topic = effectiveTagResourceRef('mqtt', tag).replace(/^mqtt:/, '');
        if (topic === prefix || topic.startsWith(`${prefix}/`)) count += 1;
      }
      return count;
    },
    [activeTags]
  );

  const wildcardForActive = activePath ? `${activePath}/#` : '#';
  const wildcardRefForActive = `mqtt:${wildcardForActive}`;
  const isWildcardActive = selectedRefs.has(wildcardRefForActive);

  const isWholeTopicSelected = (topic: string) =>
    spec.tags.some(
      (tag) => tag.enabled && effectiveTagResourceRef('mqtt', tag) === `mqtt:${topic}` && !(tag.jsonPath ?? '').trim()
    );

  const isFieldSelected = (topic: string, jsonPath: string) =>
    spec.tags.some(
      (tag) =>
        tag.enabled &&
        effectiveTagResourceRef('mqtt', tag) === `mqtt:${topic}` &&
        (tag.jsonPath ?? '').trim() === jsonPath
    );

  const toggleWholeTopic = (topic: string, payload?: string) => {
    if (disabled) return;
    const ref = `mqtt:${topic}`;
    const exists = spec.tags.some(
      (tag) => effectiveTagResourceRef('mqtt', tag) === ref && !(tag.jsonPath ?? '').trim()
    );
    if (exists) {
      onChange({
        ...spec,
        tags: spec.tags.filter(
          (tag) => !(effectiveTagResourceRef('mqtt', tag) === ref && !(tag.jsonPath ?? '').trim())
        ),
      });
      return;
    }
    const existingCodes = new Set(spec.tags.map((item) => item.tagCode));
    const baseSegment =
      topic
        .split('/')
        .filter((s) => s && s !== '#' && s !== '+')
        .pop() || 'mqtt_all';
    const tagCode = sanitizeTagCode(baseSegment, existingCodes);
    const isWildcard = isWildcardMqttTopic(topic);
    const scalarNum = payload !== undefined && payload.trim() !== '' && Number.isFinite(Number(payload.trim()));
    const newRow: TagTableRow = {
      id: `tag-${uuid()}`,
      enabled: true,
      tagCode,
      name: isWildcard ? `${topic} (auto)` : baseSegment,
      resourceRef: ref,
      address: topic,
      dataType: scalarNum ? 'number' : payload?.trim().startsWith('{') ? 'number' : 'string',
      jsonPath: '',
      scale: 1,
      offset: 0,
      writable: !isWildcard,
    };
    onChange({ ...spec, tags: [...spec.tags, newRow] });
  };

  const toggleJsonField = (topic: string, field: FlattenedJsonField) => {
    if (disabled) return;
    const ref = `mqtt:${topic}`;
    const exists = spec.tags.some(
      (tag) => effectiveTagResourceRef('mqtt', tag) === ref && (tag.jsonPath ?? '').trim() === field.jsonPath
    );
    if (exists) {
      onChange({
        ...spec,
        tags: spec.tags.filter(
          (tag) => !(effectiveTagResourceRef('mqtt', tag) === ref && (tag.jsonPath ?? '').trim() === field.jsonPath)
        ),
      });
      return;
    }
    const existingCodes = new Set(spec.tags.map((item) => item.tagCode));
    const baseSegment = topic.split('/').filter(Boolean).pop() || topic;
    const tagCode = sanitizeTagCode(`${baseSegment}_${field.fieldName}`, existingCodes);
    const newRow: TagTableRow = {
      id: `tag-${uuid()}`,
      enabled: true,
      tagCode,
      name: `${baseSegment}.${field.fieldName}`,
      resourceRef: ref,
      address: topic,
      dataType: field.dataType,
      jsonPath: field.jsonPath,
      scale: 1,
      offset: 0,
      writable: false,
    };
    onChange({ ...spec, tags: [...spec.tags, newRow] });
  };

  const handleManualAdd = () => {
    const clean = manualTopic
      .trim()
      .replace(/^mqtt:/, '')
      .replace(/^\/+/, '');
    if (!clean || /\s/.test(clean) || disabled) return;
    toggleWholeTopic(clean);
    if (!isWildcardMqttTopic(clean)) {
      setActivePath(clean);
    }
    setManualTopic('');
  };

  const toggleExpand = (path: string) =>
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });

  const breadcrumbs = activePath ? activePath.split('/').filter(Boolean) : [];

  return (
    <div className={styles.workspace}>
      {/* LEFT PANE: Hierarchical MQTT Topic Tree */}
      <div className={styles['tree-pane']}>
        <div className={styles['pane-header']}>
          <span className={styles['pane-title']}>
            {isBroker && (live.status === 'live' || live.status === 'partial') && (
              <span className={styles['live-dot']} />
            )}
            <span>{t('MqttTree.topicsTitle')}</span>
            <Tag bordered={false} style={{ marginInlineEnd: 0 }}>
              {topicPayloads.size}
            </Tag>
          </span>
          {!isBroker && (
            <Tooltip title={t('MqttTree.scanHint')}>
              <ComButton
                size="small"
                type="text"
                icon={<Renew />}
                loading={scanning}
                disabled={disabled}
                onClick={runClientScan}
              >
                {t('MqttTree.scan')}
              </ComButton>
            </Tooltip>
          )}
        </div>

        <div className={styles['tree-tools']}>
          <Input
            size="small"
            allowClear
            prefix={<Search size={13} />}
            placeholder={t('UnsTopics.searchTopics')}
            value={treeQuery}
            onChange={(e) => setTreeQuery(e.target.value)}
          />
          {!isBroker && (
            <div className={styles['scan-row']}>
              <ProtocolFieldHelp
                label={t('MqttTree.scanFilter')}
                hint={t(fixedScan ? 'MqttTree.scanConfigured' : 'SourceStream.fieldHelp.mqttScan')}
                showLabel={false}
              />
              <Input
                size="small"
                placeholder="#"
                aria-label={t('MqttTree.scanFilter')}
                readOnly={fixedScan}
                title={fixedScan ? configuredFilters?.join(', ') : undefined}
                value={fixedScan ? configuredFilters?.join(', ') : scanFilter}
                onChange={(e) => setScanFilter(e.target.value)}
                onPressEnter={runClientScan}
              />
              <ComButton size="small" loading={scanning} disabled={disabled} onClick={runClientScan}>
                {t('MqttTree.scan')}
              </ComButton>
            </div>
          )}
        </div>

        <div className={styles['tree-scroll']} role="tree" aria-label={t('MqttTree.topicsTitle')}>
          <button
            type="button"
            className={`${styles['tree-row']} ${activePath === '' ? styles['tree-row-active'] : ''}`}
            onClick={() => {
              setActivePath('');
              setRightTab('browse');
            }}
          >
            <span className={styles['tree-row-main']}>
              <Folder size={14} />
              <span className={styles['tree-label']}>{t('MqttTree.allTopics')}</span>
            </span>
            {selectedRefs.has('mqtt:#') && <span className={styles['selected-pill']}>#</span>}
          </button>

          {scanning && flatTree.length === 0 ? (
            <div className={styles['empty-browse']}>
              <Spin size="small" />
              <span>{t('MqttTree.scanning')}</span>
            </div>
          ) : flatTree.length === 0 ? (
            <div className={styles['empty-browse']}>
              <span>{scanError || t('MqttTree.emptyTreeHint')}</span>
            </div>
          ) : (
            flatTree.map(({ node, depth, hasChildren, isExpanded }) => {
              const selectedCount = countSelectedUnder(node.path);
              const isSelected = activePath === node.path;
              return (
                <button
                  key={node.path}
                  type="button"
                  role="treeitem"
                  aria-selected={isSelected}
                  className={`${styles['tree-row']} ${isSelected ? styles['tree-row-active'] : ''}`}
                  style={{ paddingInlineStart: 8 + Math.min(6, depth) * 14 }}
                  onClick={() => {
                    setActivePath(node.path);
                    setRightTab('browse');
                  }}
                >
                  <span className={styles['tree-row-main']}>
                    {hasChildren ? (
                      <span
                        className={styles['tree-caret']}
                        onClick={(e) => {
                          e.stopPropagation();
                          toggleExpand(node.path);
                        }}
                      >
                        {isExpanded ? <ChevronDown size={13} /> : <ChevronRight size={13} />}
                      </span>
                    ) : (
                      <span className={styles['tree-caret-spacer']} />
                    )}
                    {hasChildren ? <Folder size={13} /> : <Radio size={12} />}
                    <span className={styles['tree-label']} title={node.path}>
                      {node.name}
                    </span>
                  </span>
                  <span className={styles['tree-badges']}>
                    {node.payload !== undefined && (
                      <span className={styles['payload-dot']} title={t('MqttTree.hasPayload')} />
                    )}
                    {selectedCount > 0 && <span className={styles['selected-pill']}>{selectedCount}</span>}
                  </span>
                </button>
              );
            })
          )}
        </div>

        <div className={styles['manual-add-bar']}>
          <ProtocolFieldHelp
            label={t('TagTable.colMqttTopic')}
            hint={t('SourceStream.fieldHelp.address.mqtt')}
            showLabel={false}
          />
          <Input
            size="small"
            disabled={disabled}
            placeholder={t('MqttTree.manualPlaceholder')}
            value={manualTopic}
            onChange={(e) => setManualTopic(e.target.value)}
            onPressEnter={handleManualAdd}
          />
          <ComButton size="small" icon={<Add />} disabled={disabled || !manualTopic.trim()} onClick={handleManualAdd}>
            {t('common.add')}
          </ComButton>
        </div>
      </div>

      {/* RIGHT PANE: Browse (Per-Level Selection + JSON Fields + Wildcard Auto-Add) | Selected Table */}
      <div className={styles['detail-pane']}>
        <div className={styles['pane-header']}>
          <Segmented<'browse' | 'selected'>
            size="small"
            value={rightTab}
            onChange={setRightTab}
            options={[
              { value: 'browse', label: t('MqttTree.tabBrowse') },
              { value: 'selected', label: t('MqttTree.tabSelected', { count: activeTags.length }) },
            ]}
          />
          <Space size={6}>
            {activeTags.some((tag) => isWildcardMqttTopic(effectiveTagResourceRef('mqtt', tag))) && (
              <Tag bordered={false} color="green" style={{ marginInlineEnd: 0 }}>
                {t('MqttTree.autoAddActive')}
              </Tag>
            )}
          </Space>
        </div>

        {rightTab === 'browse' ? (
          <div className={styles['detail-body']}>
            {/* Breadcrumb */}
            <div className={styles['breadcrumb-bar']}>
              <button type="button" className={styles['crumb-btn']} onClick={() => setActivePath('')}>
                {t('MqttTree.allTopics')}
              </button>
              {breadcrumbs.map((seg, idx) => {
                const path = breadcrumbs.slice(0, idx + 1).join('/');
                const isLast = idx === breadcrumbs.length - 1;
                return (
                  <span key={path} style={{ display: 'inline-flex', alignItems: 'center', gap: 4 }}>
                    <span>/</span>
                    <button
                      type="button"
                      className={`${styles['crumb-btn']} ${isLast ? styles['crumb-current'] : ''}`}
                      onClick={() => setActivePath(path)}
                    >
                      {seg}
                    </button>
                  </span>
                );
              })}
            </div>

            {/* Subtree Wildcard Auto-Add Card (Available at EVERY level!) */}
            <div className={`${styles['wildcard-card']} ${isWildcardActive ? styles['wildcard-card-active'] : ''}`}>
              <div className={styles['wildcard-info']}>
                <span className={styles['wildcard-title']}>
                  <span>{t('MqttTree.subscribeSubtree')}</span>
                  <code>{wildcardForActive}</code>
                </span>
                <span className={styles['wildcard-hint']}>{t('MqttTree.wildcardAutoAddHint')}</span>
              </div>
              <ComButton
                size="small"
                type={isWildcardActive ? 'primary' : 'default'}
                disabled={disabled}
                onClick={() => toggleWholeTopic(wildcardForActive)}
              >
                {isWildcardActive ? t('MqttTree.subscribed') : t('MqttTree.subscribeWildcard')}
              </ComButton>
            </div>

            {/* Direct Topic Selection & Nested JSON Fields (for any level that can hold a payload) */}
            {activePath && (
              <div className={styles['section-card']}>
                <div className={styles['section-card-header']}>
                  <span>
                    {t('MqttTree.thisTopic')}: <code>{activePath}</code>
                  </span>
                  <Checkbox
                    checked={isWholeTopicSelected(activePath)}
                    disabled={disabled}
                    onChange={() => toggleWholeTopic(activePath, activePayload)}
                  >
                    {t('MqttTree.selectWholeTopic')}
                  </Checkbox>
                </div>

                {activeJsonFields.length > 0 ? (
                  <div className={styles['item-list']}>
                    {activeJsonFields.map((field) => {
                      const checked = isFieldSelected(activePath, field.jsonPath);
                      return (
                        <div key={field.jsonPath} className={styles['item-row']}>
                          <div className={styles['item-left']}>
                            <Checkbox
                              checked={checked}
                              disabled={disabled}
                              onChange={() => toggleJsonField(activePath, field)}
                            />
                            <div className={styles['item-meta']}>
                              <span className={styles['item-name']}>{field.fieldName}</span>
                              <span className={styles['item-sub']}>{field.jsonPath}</span>
                            </div>
                          </div>
                          <div className={styles['item-right']}>
                            <span className={styles['sample-val']} title={formatPreviewValue(field.sampleValue)}>
                              {formatPreviewValue(field.sampleValue)}
                            </span>
                            <span className={styles['type-badge']}>{field.dataType}</span>
                          </div>
                        </div>
                      );
                    })}
                  </div>
                ) : activePayload !== undefined ? (
                  <div className={styles['item-row']}>
                    <span className={styles['item-sub']}>{activePayload.slice(0, 120)}</span>
                    <span className={styles['type-badge']}>{t('MqttTree.rawPayload')}</span>
                  </div>
                ) : null}
              </div>
            )}

            {/* Child Topics under Active Level */}
            {childNodes.length > 0 && (
              <div className={styles['section-card']}>
                <div className={styles['section-card-header']}>
                  <span>
                    {t('MqttTree.childTopics')} ({childNodes.length})
                  </span>
                </div>
                <div className={styles['item-list']}>
                  {childNodes.map((child) => {
                    const hasSub = child.children.size > 0;
                    const fields = child.payload ? flattenJsonFields(child.payload) : [];
                    const checked = isWholeTopicSelected(child.path) || selectedRefs.has(`mqtt:${child.path}/#`);
                    return (
                      <div key={child.path} className={styles['item-row']}>
                        <div className={styles['item-left']}>
                          <Checkbox
                            checked={checked}
                            disabled={disabled}
                            onChange={() =>
                              toggleWholeTopic(hasSub && !child.payload ? `${child.path}/#` : child.path, child.payload)
                            }
                          />
                          <button
                            type="button"
                            className={styles['crumb-btn']}
                            style={{ textAlign: 'left', padding: 0, minWidth: 0, flex: 1 }}
                            onClick={() => {
                              setActivePath(child.path);
                              if (hasSub) setExpanded((prev) => new Set(prev).add(child.path));
                            }}
                          >
                            <div className={styles['item-meta']}>
                              <span className={styles['item-name']}>
                                {child.name}
                                {hasSub ? '/' : ''}
                              </span>
                              <span className={styles['item-sub']}>
                                {child.payload ? child.payload.slice(0, 68) : child.path}
                              </span>
                            </div>
                          </button>
                        </div>
                        <div className={styles['item-right']}>
                          {fields.length > 0 && (
                            <Tag bordered={false} color="blue" style={{ marginInlineEnd: 0 }}>
                              {fields.length} {t('Workbench.fieldsCount')}
                            </Tag>
                          )}
                          {hasSub && (
                            <Tag bordered={false} style={{ marginInlineEnd: 0 }}>
                              {child.children.size}
                            </Tag>
                          )}
                        </div>
                      </div>
                    );
                  })}
                </div>
              </div>
            )}

            {!activePath && childNodes.length === 0 && (
              <div className={styles['empty-browse']}>
                <span>{t('MqttTree.emptyBrowseGuide')}</span>
                <Space>
                  {!isBroker && (
                    <ComButton
                      size="small"
                      icon={<Renew />}
                      loading={scanning}
                      disabled={disabled}
                      onClick={runClientScan}
                    >
                      {t('MqttTree.scan')}
                    </ComButton>
                  )}
                  <ComButton size="small" type="primary" onClick={() => setRightTab('selected')}>
                    {t('MqttTree.editManually')}
                  </ComButton>
                </Space>
              </div>
            )}
          </div>
        ) : (
          <div style={{ padding: 10 }}>{selectedTableNode}</div>
        )}
      </div>
    </div>
  );
};

export default MqttTopicTreeWorkspace;
