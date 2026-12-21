import { hasRuntimeID, type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useMemo, useState, type FC } from 'react';
import { Checkbox, Empty, Input, Modal, Space, Tag } from 'antd';
import { ChevronDown, ChevronRight } from '@carbon/icons-react';
import { v4 as uuid } from 'uuid';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { useNamespaceTopics } from '../metadata/connections/use-namespace-topics';
import { visibleTopics } from '../metadata/connections/topic-tree';
import { flattenJsonFields, sanitizeTagCode, type TagDataType, type TagTableRow } from './tag-table-acquisition';
import styles from './writeback.module.scss';

export type JsonFieldCandidate = {
  jsonPath: string;
  fieldName: string;
  dataType: TagDataType;
};

/** Inspects a JSON payload and extracts scalar fields (including nested objects) for MQTT jsonPath tag generation. */
export function extractJsonFieldCandidates(payload: string): JsonFieldCandidate[] {
  return flattenJsonFields(payload).map(({ jsonPath, fieldName, dataType }) => ({
    jsonPath,
    fieldName,
    dataType,
  }));
}

export function buildMqttTagRowsFromTopics(
  entries: { topic: string; payload: string }[],
  existingCodes: Set<string>,
  expandJsonFields: boolean
): TagTableRow[] {
  const used = new Set(existingCodes);
  const rows: TagTableRow[] = [];
  for (const { topic, payload } of entries) {
    const cleanTopic = topic.replace(/^\/+/, '');
    if (!cleanTopic) continue;
    const baseSegment = cleanTopic.split('/').filter(Boolean).pop() || cleanTopic;
    const fields = expandJsonFields ? extractJsonFieldCandidates(payload) : [];
    if (fields.length > 0) {
      for (const field of fields) {
        const tagCode = sanitizeTagCode(`${baseSegment}_${field.fieldName}`, used);
        rows.push({
          id: `tag-${uuid()}`,
          enabled: true,
          tagCode,
          name: `${baseSegment}.${field.fieldName}`,
          resourceRef: `mqtt:${cleanTopic}`,
          address: cleanTopic,
          dataType: field.dataType,
          jsonPath: field.jsonPath,
          scale: 1,
          offset: 0,
          writable: false,
        });
      }
    } else {
      const tagCode = sanitizeTagCode(baseSegment, used);
      rows.push({
        id: `tag-${uuid()}`,
        enabled: true,
        tagCode,
        name: cleanTopic,
        resourceRef: `mqtt:${cleanTopic}`,
        address: cleanTopic,
        dataType: 'number',
        scale: 1,
        offset: 0,
        writable: false,
      });
    }
  }
  return rows;
}

const LiveMqttTopicPicker: FC<{
  open: boolean;
  sourceId: RuntimeInt64;
  mode: 'collect' | 'writeback';
  existingTagCodes?: Set<string>;
  onClose: () => void;
  onConfirmCollect?: (rows: TagTableRow[]) => void;
  onSelectWritebackTopic?: (topic: string, samplePayload: string) => void;
}> = ({ open, sourceId, mode, existingTagCodes, onClose, onConfirmCollect, onSelectWritebackTopic }) => {
  const t = useTranslate();
  const sourceIDs = useMemo(() => (open && hasRuntimeID(sourceId) ? [sourceId] : []), [open, sourceId]);
  const live = useNamespaceTopics(sourceIDs);
  const [query, setQuery] = useState('');
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const [selected, setSelected] = useState<Set<string>>(() => new Set());
  const [expandJson, setExpandJson] = useState(true);

  const { rows } = useMemo(() => visibleTopics(live.topics, expanded, query), [live.topics, expanded, query]);
  const hasSubscription = live.status === 'live' || live.status === 'partial';

  const toggleExpand = (path: string) =>
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });

  const toggleSelect = (path: string) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });

  const handleConfirmCollect = () => {
    if (!onConfirmCollect) return;
    const entries = [...selected]
      .filter((path) => !path.includes('+') && !path.includes('#'))
      .map((path) => ({
        topic: path,
        payload: live.topics.get(path)?.[0]?.payload ?? '',
      }));
    const newRows = buildMqttTagRowsFromTopics(entries, existingTagCodes ?? new Set(), expandJson);
    if (newRows.length > 0) onConfirmCollect(newRows);
    setSelected(new Set());
    onClose();
  };

  return (
    <Modal
      open={open}
      title={t('MqttPicker.browseLiveTopics')}
      width={620}
      maskClosable={false}
      onCancel={onClose}
      footer={
        mode === 'collect' ? (
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12 }}>
            <Checkbox checked={expandJson} onChange={(e) => setExpandJson(e.target.checked)}>
              {t('MqttPicker.expandJsonFields')}
            </Checkbox>
            <Space>
              <ComButton onClick={onClose}>{t('common.cancel')}</ComButton>
              <ComButton type="primary" disabled={selected.size === 0} onClick={handleConfirmCollect}>
                {t('MqttPicker.confirmAdd', { count: selected.size })}
              </ComButton>
            </Space>
          </div>
        ) : (
          <ComButton onClick={onClose}>{t('common.close')}</ComButton>
        )
      }
    >
      <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
        <Input
          allowClear
          placeholder={t('UnsTopics.searchTopics')}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
        {!hasSubscription || rows.length === 0 ? (
          <Empty
            image={Empty.PRESENTED_IMAGE_SIMPLE}
            description={t(
              live.status === 'unavailable'
                ? 'UnsTopics.topicsUnavailable'
                : !hasSubscription
                  ? 'UnsTopics.topicsConnecting'
                  : query
                    ? 'UnsTopics.noMatchingTopics'
                    : 'UnsTopics.awaitingTopics'
            )}
          />
        ) : (
          <div className={styles['candidate-list']} style={{ maxHeight: 360 }}>
            {rows.map(({ node, depth }) => {
              const messages = live.topics.get(node.path);
              const latest = messages?.[0];
              const hasPayload = !!latest;
              const isOpen = !!query.trim() || expanded.has(node.path);
              const canPick = hasPayload && !node.path.includes('+') && !node.path.includes('#');
              const checked = selected.has(node.path);
              const fieldCount = latest ? extractJsonFieldCandidates(latest.payload).length : 0;

              return (
                <div
                  key={node.path}
                  className={`${styles['candidate-row']} ${checked ? styles['candidate-row-selected'] : ''}`}
                  style={{ paddingInlineStart: 10 + Math.min(8, depth) * 14 }}
                  onClick={() => {
                    if (!canPick) {
                      if (node.hasChildren) toggleExpand(node.path);
                      return;
                    }
                    if (mode === 'writeback') {
                      onSelectWritebackTopic?.(node.path, latest?.payload ?? '{}');
                      onClose();
                    } else {
                      toggleSelect(node.path);
                    }
                  }}
                >
                  <div className={styles['candidate-main']}>
                    {node.hasChildren ? (
                      <ComButton
                        type="text"
                        size="small"
                        icon={isOpen ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
                        onClick={(e) => {
                          e.stopPropagation();
                          toggleExpand(node.path);
                        }}
                      />
                    ) : (
                      <span style={{ width: 22, flexShrink: 0 }} />
                    )}
                    {mode === 'collect' && canPick && <Checkbox checked={checked} />}
                    <div className={styles['candidate-meta']}>
                      <span className={styles['candidate-name']}>{node.name || '/'}</span>
                      {hasPayload && (
                        <span className={styles['candidate-ref']}>
                          {node.path} · {latest.payload.slice(0, 72)}
                        </span>
                      )}
                    </div>
                  </div>
                  {fieldCount > 0 && mode === 'collect' && (
                    <Tag bordered={false} color="blue">
                      {fieldCount} JSON
                    </Tag>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>
    </Modal>
  );
};

export default LiveMqttTopicPicker;
