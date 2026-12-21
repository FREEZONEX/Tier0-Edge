import {
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type DragEvent,
  type MouseEvent,
  type ReactNode,
} from 'react';
import { Button, Input, Pagination, Tag } from 'antd';
import { ChevronDown, ChevronRight, DataTable, DotMark, DragVertical, Edit, Folder, Help } from '@carbon/icons-react';
import HelpTooltip from '@/components/help-tooltip';
import type { MetaSchema } from '@/apis/core-api/uns-metadata';
import { useTranslate } from '@/hooks';
import { RecordRows, TableFields } from './OpcuaDestinationPreview';
import type { Point } from './opcua-collection';
import collectorStyles from './opcua-collector.module.scss';
import styles from './opcua-routing-canvas.module.scss';

export type RoutingGroup = { key: string; name: string; points: Point[]; defaultTable?: string };
export type RoutingTable = {
  key: string;
  name: string;
  points: Point[];
  schema?: MetaSchema;
  folder?: string;
  badge?: string;
  badgeTone?: 'planned' | 'existing';
  editable?: boolean;
  error?: string;
  actions?: ReactNode;
};

type SourceSelection = { port: string; name: string; points: Point[] };
type Connection = { from: string; to: string };
const pageSize = 12;
const dragType = 'application/x-tier0-point-selection';
const allPort = 'all';
const pointName = (point: Point) => point.alias || point.name || point.ref.replace(/^opcua:/, '');
const groupPort = (key: string) => 'group:' + key;
const pointPort = (key: string) => 'point:' + key;
const tablePort = (key: string) => 'table:' + key;

function findSource(groups: RoutingGroup[], port?: string) {
  if (!port) return;
  for (const group of groups) {
    if (port === groupPort(group.key)) return { port, name: group.name, points: group.points };
    const point = group.points.find((entry) => port === pointPort(entry.key));
    if (point) return { port, name: pointName(point), points: [point] };
  }
}

// Measure the actual endpoints after expansion, pagination, wrapping and zoom.
function Connections({ links, activePort }: { links: Connection[]; activePort?: string }) {
  const svg = useRef<SVGSVGElement>(null);
  useLayoutEffect(() => {
    const layer = svg.current;
    const board = layer?.parentElement;
    if (!layer || !board) return;
    const ports = Array.from(board.querySelectorAll<HTMLElement>('[data-routing-port]'));
    const lines = Array.from(layer.querySelectorAll<SVGPathElement>('path'));
    const position = () => {
      if (!layer.clientWidth) return;
      const bounds = layer.getBoundingClientRect();
      const positions = new Map(
        ports.map((port) => {
          const rect = port.getBoundingClientRect();
          return [
            port.dataset.routingPort,
            { x: rect.left + rect.width / 2 - bounds.left, y: rect.top + rect.height / 2 - bounds.top },
          ];
        })
      );
      for (const line of lines) {
        const from = positions.get(line.dataset.from);
        const to = positions.get(line.dataset.to);
        if (!from || !to) {
          line.removeAttribute('d');
          continue;
        }
        const mid = (from.x + to.x) / 2;
        line.setAttribute('d', `M ${from.x} ${from.y} C ${mid} ${from.y}, ${mid} ${to.y}, ${to.x} ${to.y}`);
      }
    };
    position();
    const observer = new ResizeObserver(position);
    observer.observe(board);
    board.querySelectorAll('[data-routing-card], [data-routing-heading]').forEach((node) => observer.observe(node));
    return () => observer.disconnect();
  }, [links]);
  return (
    <svg ref={svg} aria-hidden="true" className={styles.connections}>
      {links.map(({ from, to }) => (
        <path
          key={JSON.stringify([from, to])}
          data-from={from}
          data-to={to}
          className={
            activePort === allPort || activePort === from || activePort === to ? styles['active-connection'] : undefined
          }
        />
      ))}
    </svg>
  );
}

function Port({ id, source }: { id: string; source?: boolean }) {
  return (
    <span aria-hidden="true" data-routing-port={id} className={source ? styles['source-port'] : styles['table-port']} />
  );
}

export default function OpcuaRoutingCanvas({
  groups,
  tables,
  actions,
  summary,
  disabled,
  readOnlyRouting,
  dynamicCount,
  onRoute,
  onRename,
}: {
  groups: RoutingGroup[];
  tables: RoutingTable[];
  actions?: ReactNode;
  summary?: string;
  disabled?: boolean;
  readOnlyRouting?: boolean;
  dynamicCount?: boolean;
  onRoute: (pointKeys: string[], tableKey: string, groupKeys?: string[]) => void;
  onRename?: (tableKey: string, name: string) => void;
}) {
  const t = useTranslate();
  const instructionsId = useId();
  const [groupOpen, setGroupOpen] = useState<Record<string, boolean>>({});
  const [tableOpen, setTableOpen] = useState<Record<string, boolean>>({});
  const [pages, setPages] = useState<Record<string, number>>({});
  const [selected, setSelected] = useState<string>();
  const [over, setOver] = useState<string>();
  const [hovered, setHovered] = useState<string>();
  const [editing, setEditing] = useState<{ key: string; original: string }>();
  const [dragging, setDragging] = useState(false);
  const interactive = !disabled && !readOnlyRouting;
  const all = useMemo(() => {
    if (!interactive || groups.length < 2) return;
    const points = groups.flatMap((group) => group.points);
    if (points.length) return { port: allPort, name: t('Acquisition.allPoints', { count: points.length }), points };
  }, [groups, interactive, t]);
  const assigned = useMemo(() => {
    const map = new Map<string, RoutingTable>();
    tables.forEach((table) => table.points.forEach((point) => map.set(point.key, table)));
    return map;
  }, [tables]);
  const sources = useMemo(
    () =>
      groups.map((group, index) => {
        const open = groupOpen[group.key] ?? index === 0;
        const page = Math.min(pages[group.key] || 1, Math.max(1, Math.ceil(group.points.length / pageSize)));
        const start = (page - 1) * pageSize;
        return { group, open, page, start, visible: open ? group.points.slice(start, start + pageSize) : [] };
      }),
    [groups, groupOpen, pages]
  );
  const links = useMemo(() => {
    const result: Connection[] = [];
    for (const { group, open, start } of sources) {
      const collapsedTargets = new Set<string>();
      if (group.defaultTable) collapsedTargets.add(tablePort(group.defaultTable));
      group.points.forEach((point, index) => {
        const target = assigned.get(point.key);
        if (!target) return;
        if (open && index >= start && index < start + pageSize) {
          result.push({ from: pointPort(point.key), to: tablePort(target.key) });
        } else collapsedTargets.add(tablePort(target.key));
      });
      if (readOnlyRouting && !group.points.length && tables.length === 1)
        collapsedTargets.add(tablePort(tables[0].key));
      for (const to of collapsedTargets) result.push({ from: groupPort(group.key), to });
    }
    return result;
  }, [assigned, sources, readOnlyRouting, tables]);
  const activeSelection = selected === allPort ? all : findSource(groups, interactive ? selected : undefined);
  const unmapped = groups.reduce((total, group) => total + group.points.filter((p) => !assigned.has(p.key)).length, 0);
  const stop = () => {
    setDragging(false);
    setSelected(undefined);
    setOver(undefined);
  };
  const assign = (selection: SourceSelection, table: RoutingTable) => {
    if (interactive)
      onRoute(
        selection.points.map((p) => p.key),
        table.key,
        selection.port === allPort
          ? groups.map(({ key }) => key)
          : groups.filter(({ key }) => groupPort(key) === selection.port).map(({ key }) => key)
      );
    stop();
  };
  const sourceProps = (selection: SourceSelection) => ({
    type: 'button' as const,
    'data-routing-source': selection.port,
    draggable: interactive && selection.points.length > 0,
    'aria-pressed': interactive ? activeSelection?.port === selection.port : undefined,
    'aria-describedby': interactive ? instructionsId : undefined,
    disabled: !interactive || !selection.points.length,
    onClick: (event: MouseEvent<HTMLButtonElement>) => {
      const port = selected === selection.port ? undefined : selection.port;
      setSelected(port);
      if (port && event.detail === 0)
        event.currentTarget
          .closest('[data-routing-board]')
          ?.querySelector<HTMLButtonElement>('[data-route-to]')
          ?.focus();
    },
    onMouseEnter: () => setHovered(selection.port),
    onMouseLeave: () => setHovered(undefined),
    onDragStart: (event: DragEvent<HTMLButtonElement>) => {
      if (!interactive) return;
      setDragging(true);
      setSelected(selection.port);
      event.dataTransfer.setData(dragType, selection.port);
      event.dataTransfer.effectAllowed = 'move';
    },
    onDragEnd: stop,
  });
  return (
    <section
      className={styles.routing}
      aria-label={t('Acquisition.recordsPreview')}
      onKeyDown={(event) => {
        if (event.key === 'Escape') stop();
      }}
    >
      {(!readOnlyRouting || summary || actions) && (
        <div className={styles.toolbar}>
          <div className={styles['instructions-meta']} role="status">
            {summary && <span>{summary}</span>}
            {!readOnlyRouting && (
              <HelpTooltip
                title={t('Acquisition.routingHint')}
                trigger={['hover', 'focus']}
                icon={<Help size={16} tabIndex={0} aria-label={t('Acquisition.routingHint')} />}
              />
            )}
            {unmapped > 0 && (
              <span className={styles.unmapped}>{t('Acquisition.unmappedPoints', { count: unmapped })}</span>
            )}
          </div>
          {actions && <div className={styles.actions}>{actions}</div>}
        </div>
      )}
      {!readOnlyRouting && (
        <div id={instructionsId} role="status" className={activeSelection ? styles.selection : styles['sr-only']}>
          {activeSelection
            ? t('Acquisition.selectRoutingTarget', { name: activeSelection.name })
            : t('Acquisition.routingHint')}
        </div>
      )}
      <div data-routing-board className={styles.board}>
        <Connections links={links} activePort={over ? tablePort(over) : (activeSelection?.port ?? hovered)} />
        <section className={styles.column}>
          <header data-routing-heading>
            <h4>{t('Acquisition.sourceGroup')}</h4>
            {all && (
              <button {...sourceProps(all)} className={styles['all-points']}>
                <DragVertical size={15} />
                {all.name}
              </button>
            )}
          </header>
          {sources.map(({ group, open, visible, page }) => {
            const port = groupPort(group.key);
            const targets = [...new Set(group.points.map((p) => assigned.get(p.key)?.name).filter(Boolean))];
            const count = group.points.length;
            return (
              <div className={styles['source-card']} key={group.key} data-routing-card>
                <div className={styles['group-row']}>
                  <button
                    type="button"
                    className={styles.arrow}
                    aria-expanded={open}
                    aria-label={t(open ? 'UnsGraph.collapse' : 'UnsGraph.expand') + ' ' + group.name}
                    onClick={() => setGroupOpen((prev) => ({ ...prev, [group.key]: !open }))}
                  >
                    {open ? <ChevronDown size={16} /> : <ChevronRight size={16} />}
                  </button>
                  <button {...sourceProps({ port, name: group.name, points: group.points })} className={styles.source}>
                    <Folder size={16} />
                    <span className={styles.label} title={group.name}>
                      {group.name}
                    </span>
                    <small>{dynamicCount ? t('Acquisition.ruleMatched') : count}</small>
                    <Port id={port} source />
                  </button>
                </div>
                {!open && targets.length > 0 && (
                  <span className={styles['mobile-target']}>→ {targets.join(' · ')}</span>
                )}
                {visible.map((point) => {
                  const name = pointName(point);
                  const port = pointPort(point.key);
                  const destination = assigned.get(point.key)?.name;
                  return (
                    <div key={point.key} className={styles['point-row']}>
                      <button {...sourceProps({ port, name, points: [point] })} className={styles.source}>
                        <DotMark size={12} />
                        <span className={styles.label} title={name}>
                          {name}
                        </span>
                        <Port id={port} source />
                      </button>
                      {destination && <span className={styles['mobile-target']}>→ {destination}</span>}
                    </div>
                  );
                })}
                {open && count > pageSize && (
                  <Pagination
                    simple={{ readOnly: true }}
                    size="small"
                    current={page}
                    pageSize={pageSize}
                    total={count}
                    showSizeChanger={false}
                    onChange={(next) => setPages((prev) => ({ ...prev, [group.key]: next }))}
                  />
                )}
              </div>
            );
          })}
          {!groups.length && <div className={styles.empty}>{t('Acquisition.noSelection')}</div>}
        </section>
        <section className={styles.column}>
          <header data-routing-heading>
            <h4>{t('Acquisition.destinationTables')}</h4>
          </header>
          {tables.map((table) => {
            const open = !!tableOpen[table.key];
            const port = tablePort(table.key);
            const name = table.name || t('Acquisition.newTable');
            const toggleLabel = t(open ? 'Acquisition.hideTableRows' : 'Acquisition.showTableRows', { name });
            const toggle = () => setTableOpen((prev) => ({ ...prev, [table.key]: !open }));
            return (
              <div
                key={table.key}
                data-routing-table={table.key}
                data-routing-card
                className={styles['table-card']}
                data-over={over === table.key}
                data-accept={!!activeSelection}
                onMouseEnter={() => setHovered(port)}
                onMouseLeave={() => setHovered(undefined)}
                onDragOver={(event) => {
                  if (!interactive || !dragging) return;
                  event.preventDefault();
                  event.dataTransfer.dropEffect = 'move';
                  setOver(table.key);
                }}
                onDragLeave={(event) => {
                  if (event.relatedTarget instanceof Node && event.currentTarget.contains(event.relatedTarget)) return;
                  setOver((key) => (key === table.key ? undefined : key));
                }}
                onDrop={(event) => {
                  if (!dragging || !activeSelection || event.dataTransfer.getData(dragType) !== activeSelection.port)
                    return;
                  event.preventDefault();
                  assign(activeSelection, table);
                }}
              >
                <div className={styles['table-row']}>
                  <Port id={port} />
                  <button
                    className={styles.arrow}
                    type="button"
                    aria-expanded={open}
                    aria-label={toggleLabel}
                    onClick={toggle}
                  >
                    {open ? <ChevronDown size={16} /> : <ChevronRight size={16} />}
                  </button>
                  <button
                    type="button"
                    className={styles['table-name']}
                    data-route-to={table.key}
                    disabled={disabled}
                    aria-label={activeSelection ? t('Acquisition.routeToTable', { name }) : name}
                    onClick={() => (activeSelection ? assign(activeSelection, table) : toggle())}
                  >
                    <DataTable size={16} />
                    {editing?.key !== table.key && (
                      <strong className={styles.label} title={name}>
                        {name}
                      </strong>
                    )}
                  </button>
                  {editing?.key === table.key && (
                    <Input
                      autoFocus
                      size="small"
                      value={table.name}
                      className={styles['name-input']}
                      aria-label={t('Acquisition.tableName')}
                      status={table.error ? 'error' : undefined}
                      disabled={disabled}
                      onChange={(event) => onRename?.(table.key, event.target.value)}
                      onBlur={() => setEditing(undefined)}
                      onKeyDown={(event) => {
                        if (event.key === 'Escape') {
                          onRename?.(table.key, editing.original);
                          setEditing(undefined);
                        }
                        if (event.key === 'Enter') {
                          event.preventDefault();
                          setEditing(undefined);
                        }
                      }}
                    />
                  )}
                  {table.editable && onRename && editing?.key !== table.key && (
                    <Button
                      type="text"
                      size="small"
                      aria-label={t('common.edit') + ' ' + name}
                      title={t('common.edit')}
                      icon={<Edit size={14} />}
                      disabled={disabled}
                      onClick={() => setEditing({ key: table.key, original: table.name })}
                    />
                  )}
                  {table.badge && editing?.key !== table.key && (
                    <Tag className={styles.badge} color={table.badgeTone === 'planned' ? 'blue' : undefined}>
                      {table.badge}
                    </Tag>
                  )}
                  <small
                    title={
                      !dynamicCount && table.editable && !table.points.length
                        ? t('Acquisition.emptyDraftTable')
                        : undefined
                    }
                  >
                    {dynamicCount
                      ? t('Acquisition.ruleMatched')
                      : t('Acquisition.groupRows', { count: table.points.length })}
                  </small>
                  {table.actions}
                </div>
                {table.folder && (
                  <div className={styles['table-folder']} title={table.folder}>
                    <Folder size={12} />
                    {table.folder}
                  </div>
                )}
                {table.error && (
                  <div className={styles.error} role="alert">
                    {table.error}
                  </div>
                )}
                {open && (
                  <div className={collectorStyles['plan-details'] + ' ' + styles.details}>
                    <RecordRows
                      points={table.points}
                      emptyLabel={t(table.editable ? 'Acquisition.emptyDraftTable' : 'Acquisition.noPointRows')}
                    />
                    <TableFields schema={table.schema} />
                  </div>
                )}
              </div>
            );
          })}
          {!tables.length && <div className={styles.empty}>{t('Output.chooseCollection')}</div>}
        </section>
      </div>
    </section>
  );
}
