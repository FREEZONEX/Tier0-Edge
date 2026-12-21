import { useEffect, useMemo, useState, type ReactNode } from 'react';
import { App, Popover, Segmented, Select, Tooltip } from 'antd';
import { ChevronDown, ChevronRight, Copy, DataTable, Json, TreeView } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { displayValue } from './workflow-data';
import { isRecord, recordFields, recordLists } from './workflow-records';
import styles from './collection-workbench.module.scss';

type ViewMode = 'tree' | 'table' | 'json';

function valueTypeKind(value: unknown): string {
  if (value === null) return 'null';
  if (value === undefined) return 'any';
  if (Array.isArray(value)) return 'array';
  if (typeof value === 'number') return Number.isInteger(value) ? 'integer' : 'number';
  return typeof value;
}

function formatScalarPreview(value: unknown): { text: string; kind: string } {
  if (value === null) return { text: 'null', kind: 'null' };
  if (value === undefined) return { text: 'undefined', kind: 'null' };
  if (typeof value === 'string') {
    const clipped = value.length > 72 ? `${value.slice(0, 72)}…` : value;
    return { text: `"${clipped}"`, kind: 'string' };
  }
  if (typeof value === 'number') return { text: String(value), kind: 'number' };
  if (typeof value === 'boolean') return { text: String(value), kind: 'boolean' };
  return { text: displayValue(value), kind: 'other' };
}

function summarizeContainer(value: unknown): string {
  if (Array.isArray(value)) return `[${value.length}]`;
  if (isRecord(value)) return `{${Object.keys(value).length}}`;
  return displayValue(value);
}

function inferColumnType(records: Record<string, unknown>[], key: string): string {
  const types = new Set<string>();
  for (const row of records.slice(0, 20)) {
    const v = row[key];
    if (v === null || v === undefined) continue;
    if (Array.isArray(v)) types.add('array');
    else if (typeof v === 'number') types.add(Number.isInteger(v) ? 'integer' : 'number');
    else types.add(typeof v);
  }
  if (types.size === 0) return 'any';
  if (types.size === 1) return [...types][0];
  if (types.size === 2 && types.has('integer') && types.has('number')) return 'number';
  return 'mixed';
}

function highlightJsonLine(line: string, lineIndex: number): ReactNode {
  const tokenRegex = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)/g;
  const parts: ReactNode[] = [];
  let lastIndex = 0;
  let match: RegExpExecArray | null;
  let idx = 0;
  while ((match = tokenRegex.exec(line)) !== null) {
    if (match.index > lastIndex) parts.push(line.slice(lastIndex, match.index));
    if (match[1] !== undefined) {
      if (match[2] !== undefined) {
        parts.push(
          <span key={`${lineIndex}-${idx++}`} className={styles['json-key']}>
            {match[1]}
          </span>
        );
        parts.push(match[2]);
      } else {
        parts.push(
          <span key={`${lineIndex}-${idx++}`} className={styles['json-string']}>
            {match[1]}
          </span>
        );
      }
    } else if (match[3] !== undefined) {
      parts.push(
        <span
          key={`${lineIndex}-${idx++}`}
          className={match[3] === 'null' ? styles['json-null'] : styles['json-boolean']}
        >
          {match[3]}
        </span>
      );
    } else if (match[4] !== undefined) {
      parts.push(
        <span key={`${lineIndex}-${idx++}`} className={styles['json-number']}>
          {match[4]}
        </span>
      );
    }
    lastIndex = tokenRegex.lastIndex;
  }
  if (lastIndex < line.length) parts.push(line.slice(lastIndex));
  return parts;
}

function PayloadTreeNode({
  label,
  value,
  path,
  depth,
  activeListPath,
  expandedPaths,
  onToggleExpand,
  onCopyPath,
  t,
}: {
  label: string;
  value: unknown;
  path: string;
  depth: number;
  activeListPath?: string;
  expandedPaths: Set<string>;
  onToggleExpand: (path: string) => void;
  onCopyPath: (path: string) => void;
  t: (key: string, params?: Record<string, unknown>) => string;
}) {
  const isArr = Array.isArray(value);
  const isObj = isRecord(value);
  const isContainer = isArr || isObj;
  const nodeKey = path || '$';
  const expanded = expandedPaths.has(nodeKey);
  const isRowRoot = isArr && activeListPath !== undefined && path === activeListPath;
  const typeKind = valueTypeKind(value);

  if (!isContainer) {
    const preview = formatScalarPreview(value);
    return (
      <div className={styles['tree-row']} style={{ paddingInlineStart: `${depth * 14 + 8}px` }}>
        <span className={styles['tree-spacer']} />
        <Tooltip title={path || '$'} mouseEnterDelay={0.4}>
          <span className={styles['tree-key']}>{label}</span>
        </Tooltip>
        <span className={`${styles['type-badge']} ${styles[`type-${typeKind}`] || ''}`}>{typeKind}</span>
        <span className={`${styles['tree-val']} ${styles[`json-${preview.kind}`] || ''}`}>{preview.text}</span>
        {path && (
          <span className={styles['tree-actions']}>
            <button type="button" className={styles['tree-action-btn']} onClick={() => onCopyPath(path)}>
              <Copy size={10} /> {path}
            </button>
          </span>
        )}
      </div>
    );
  }

  const entries: { key: string; val: unknown; nextPath: string }[] = isArr
    ? (value as unknown[]).slice(0, 5).map((item, idx) => ({
        key: `[${idx}]`,
        val: item,
        nextPath: path ? `${path}[${idx}]` : `[${idx}]`,
      }))
    : Object.entries(value as Record<string, unknown>)
        .slice(0, 50)
        .map(([k, v]) => ({
          key: k,
          val: v,
          nextPath: path ? `${path}.${k}` : k,
        }));

  return (
    <div className={isRowRoot ? styles['tree-root-highlight'] : undefined}>
      <div className={styles['tree-row']} style={{ paddingInlineStart: `${depth * 14 + 8}px` }}>
        <button
          type="button"
          className={styles['tree-toggle']}
          aria-expanded={expanded}
          onClick={() => onToggleExpand(nodeKey)}
        >
          {expanded ? <ChevronDown size={13} /> : <ChevronRight size={13} />}
        </button>
        <span className={styles['tree-key']}>{label}</span>
        <span className={styles['tree-meta']}>
          {isArr ? `[${(value as unknown[]).length}]` : `{${Object.keys(value as Record<string, unknown>).length}}`}
        </span>
        {isRowRoot && <span className={styles['row-root-badge']}>{t('Workbench.rowRoot')}</span>}
      </div>
      {expanded && depth < 6 && (
        <div>
          {entries.map((entry) => (
            <PayloadTreeNode
              key={entry.nextPath}
              label={entry.key}
              value={entry.val}
              path={entry.nextPath}
              depth={depth + 1}
              activeListPath={activeListPath}
              expandedPaths={expandedPaths}
              onToggleExpand={onToggleExpand}
              onCopyPath={onCopyPath}
              t={t}
            />
          ))}
          {isArr && (value as unknown[]).length > 5 && (
            <div className={styles['tree-more']} style={{ paddingInlineStart: `${(depth + 1) * 14 + 24}px` }}>
              {t('Workbench.moreRows', { count: (value as unknown[]).length - 5 })}
            </div>
          )}
        </div>
      )}
    </div>
  );
}

export default function WorkflowDataView({ value }: { value: unknown }) {
  const t = useTranslate();
  const { message } = App.useApp();
  const lists = useMemo(() => recordLists(value), [value]);
  const [selectedListPath, setSelectedListPath] = useState<string>(() => lists[0]?.path ?? '');
  const activeList = useMemo(
    () => lists.find((item) => item.path === selectedListPath) ?? lists[0],
    [lists, selectedListPath]
  );

  const defaultMode: ViewMode = lists.length > 0 && activeList && activeList.records.length > 0 ? 'table' : 'tree';
  const [mode, setMode] = useState<ViewMode>(defaultMode);

  useEffect(() => {
    if (lists.length > 0 && !lists.some((item) => item.path === selectedListPath)) {
      setSelectedListPath(lists[0].path);
    }
  }, [lists, selectedListPath]);

  const initialExpanded = useMemo(() => {
    const set = new Set<string>(['$']);
    if (activeList?.path) {
      let cur = '';
      for (const seg of activeList.path.split('.')) {
        cur = cur ? `${cur}.${seg}` : seg;
        set.add(cur);
      }
      set.add(`${activeList.path}[0]`);
    } else if (Array.isArray(value)) {
      set.add('[0]');
    }
    return set;
  }, [activeList?.path, value]);

  const [expandedPaths, setExpandedPaths] = useState<Set<string>>(initialExpanded);

  useEffect(() => {
    setExpandedPaths(initialExpanded);
  }, [initialExpanded]);

  const toggleExpand = (path: string) => {
    setExpandedPaths((prev) => {
      const next = new Set(prev);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });
  };

  const fields = useMemo(() => (activeList ? recordFields(activeList.records) : []), [activeList]);
  const formattedJsonLines = useMemo(() => (JSON.stringify(value, null, 2) ?? '—').split('\n'), [value]);

  const handleCopyJson = () => {
    void navigator.clipboard?.writeText(JSON.stringify(value, null, 2) ?? '');
    message.success(t('common.copySuccess'));
  };

  const handleCopyPath = (path: string) => {
    void navigator.clipboard?.writeText(path);
    message.success(t('common.copySuccess'));
  };

  const activeView: ViewMode = mode === 'table' && (!activeList || activeList.records.length === 0) ? 'tree' : mode;

  return (
    <div className={styles['inspector-surface']}>
      <div className={styles['extract-strip']}>
        <div className={styles['extract-strip-left']}>
          <Segmented<ViewMode>
            size="small"
            value={activeView}
            onChange={setMode}
            options={[
              {
                value: 'tree',
                label: (
                  <span className={styles['seg-label']}>
                    <TreeView size={13} />
                    {t('Workbench.viewTree')}
                  </span>
                ),
              },
              ...(activeList && activeList.records.length > 0
                ? [
                    {
                      value: 'table' as const,
                      label: (
                        <span className={styles['seg-label']}>
                          <DataTable size={13} />
                          {t('Workbench.viewTable')} ({activeList.records.length})
                        </span>
                      ),
                    },
                  ]
                : []),
              {
                value: 'json',
                label: (
                  <span className={styles['seg-label']}>
                    <Json size={13} />
                    JSON
                  </span>
                ),
              },
            ]}
          />

          {lists.length > 1 && (
            <Select
              size="small"
              value={activeList?.path ?? ''}
              style={{ minWidth: 130 }}
              options={lists.map((item) => ({
                value: item.path,
                label: `${item.path ? `$.${item.path}` : '$'} (${item.records.length})`,
              }))}
              onChange={setSelectedListPath}
            />
          )}
        </div>

        <div className={styles['extract-strip-right']}>
          <ComButton size="small" type="text" icon={<Copy size={13} />} onClick={handleCopyJson}>
            {t('common.copy')}
          </ComButton>
        </div>
      </div>

      {activeView === 'table' && activeList && activeList.records.length > 0 ? (
        <div className={styles['inspector-table-scroll']}>
          <table className={styles['inspector-table']}>
            <thead>
              <tr>
                <th className={styles['row-num-col']}>#</th>
                {fields.map((col) => {
                  const colType = inferColumnType(activeList.records, col);
                  return (
                    <th key={col}>
                      <span className={styles['col-header-cell']}>
                        <span>{col}</span>
                        <span className={`${styles['type-badge']} ${styles[`type-${colType}`] || ''}`}>{colType}</span>
                      </span>
                    </th>
                  );
                })}
              </tr>
            </thead>
            <tbody>
              {activeList.records.slice(0, 20).map((row, rowIndex) => (
                <tr key={rowIndex}>
                  <td className={styles['row-num-col']}>{rowIndex + 1}</td>
                  {fields.map((col) => {
                    const cellVal = row[col];
                    const isNested = isRecord(cellVal) || Array.isArray(cellVal);
                    return (
                      <td key={col}>
                        {isNested ? (
                          <Popover
                            trigger="click"
                            title={col}
                            content={
                              <pre className={styles['cell-popover-pre']}>{JSON.stringify(cellVal, null, 2)}</pre>
                            }
                          >
                            <button type="button" className={styles['nested-cell-chip']}>
                              {summarizeContainer(cellVal)}
                            </button>
                          </Popover>
                        ) : cellVal === null || cellVal === undefined ? (
                          <span className={styles['null-cell']}>null</span>
                        ) : (
                          <span className={styles['scalar-cell']} title={String(cellVal)}>
                            {displayValue(cellVal)}
                          </span>
                        )}
                      </td>
                    );
                  })}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : activeView === 'json' ? (
        <div className={styles['json-code-scroll']}>
          <table className={styles['json-code-table']}>
            <tbody>
              {formattedJsonLines.map((line, index) => (
                <tr key={index}>
                  <td className={styles['json-line-no']}>{index + 1}</td>
                  <td className={styles['json-line-code']}>{highlightJsonLine(line, index)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <div className={styles['tree-scroll']}>
          <PayloadTreeNode
            label="$"
            value={value}
            path=""
            depth={0}
            activeListPath={activeList?.path}
            expandedPaths={expandedPaths}
            onToggleExpand={toggleExpand}
            onCopyPath={handleCopyPath}
            t={t}
          />
        </div>
      )}
    </div>
  );
}
