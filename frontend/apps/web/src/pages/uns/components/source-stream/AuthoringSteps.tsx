import { useId, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { Add, Checkmark, Subtract } from '@carbon/icons-react';
import { Tooltip } from 'antd';
import { useSize } from 'ahooks';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import type { StepVisualState } from './workflow-diagnostics';
import styles from './authoring-steps.module.scss';

export type AuthoringStep = {
  key: string;
  title: string;
  group: 'input' | 'transform' | 'output';
  groupLabel: string;
  icon: ReactNode;
  state?: StepVisualState;
  statusBadge?: string;
  statusNote?: string;
  summary?: string;
  detail?: string;
  tools?: ReactNode;
  after?: ReactNode;
};

export default function AuthoringSteps({
  items,
  current,
  onChange,
  renderDiagnostics,
  children,
}: {
  items: AuthoringStep[];
  current: number;
  onChange: (index: number) => void;
  renderDiagnostics?: (revealCurrent: () => void) => ReactNode;
  children: ReactNode;
}) {
  const t = useTranslate();
  const id = useId();
  const panel = `${id}-settings`;
  const selected = items[current];
  const viewport = useRef<HTMLDivElement>(null);
  const size = useSize(viewport);
  const activeNode = useRef<HTMLDivElement>(null);
  const [zoom, setZoom] = useState(100);

  const revealCurrent = () => {
    activeNode.current?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  };
  useLayoutEffect(revealCurrent, [current, selected?.key, zoom, size?.width, size?.height]);

  return (
    <div className={styles.workspace}>
      <div className={styles.layout}>
        <div className={styles['canvas-column']}>
          <div className={styles.toolbar}>
            {renderDiagnostics?.(revealCurrent)}
            <div className={styles.zoom}>
              <ComButton
                type="text"
                size="small"
                aria-label={t('UnsOverview.zoomOut')}
                disabled={zoom <= 70}
                icon={<Subtract />}
                onClick={() => setZoom(zoom - 10)}
              />
              <ComButton type="text" size="small" title={t('common.reset')} onClick={() => setZoom(100)}>
                {zoom}%
              </ComButton>
              <ComButton
                type="text"
                size="small"
                aria-label={t('UnsOverview.zoomIn')}
                disabled={zoom >= 130}
                icon={<Add />}
                onClick={() => setZoom(zoom + 10)}
              />
            </div>
          </div>
          <div ref={viewport} className={styles.viewport}>
            <ol className={styles.steps} style={{ zoom: zoom / 100 }}>
              {items.map((item, index) => {
                const active = current === index;
                const statusTitle =
                  item.statusNote && item.statusNote !== item.statusBadge
                    ? `${item.statusBadge} · ${item.statusNote}`
                    : item.statusBadge;
                const connected = !!item.after || index < items.length - 1;
                return (
                  <li key={item.key} data-group={item.group}>
                    <div
                      ref={active ? activeNode : undefined}
                      className={styles.node}
                      data-active={active || undefined}
                      data-state={item.state}
                    >
                      <button
                        id={`${id}-step-${index}`}
                        className={styles.toggle}
                        type="button"
                        aria-current={active ? 'step' : undefined}
                        aria-controls={panel}
                        onClick={() => onChange(index)}
                      >
                        <span className={styles.index}>{String(index + 1).padStart(2, '0')}</span>
                        <span className={styles.icon} aria-hidden>
                          {item.icon}
                        </span>
                        <span className={styles.label}>
                          <strong>{item.title}</strong>
                          <span className={styles.summary} title={item.summary}>
                            {item.summary || item.groupLabel}
                          </span>
                          {item.detail && (
                            <code className={styles.detail} title={item.detail}>
                              {item.detail}
                            </code>
                          )}
                        </span>
                        {item.statusBadge && (
                          <Tooltip title={statusTitle}>
                            <span className={styles.badge} data-state={item.state} aria-label={statusTitle}>
                              {item.state === 'passed' && <Checkmark size={14} />}
                              <span>{item.statusBadge}</span>
                            </span>
                          </Tooltip>
                        )}
                      </button>
                      {item.tools && <div className={styles.tools}>{item.tools}</div>}
                    </div>
                    {connected && (
                      <div className={styles.connector} data-last={index === items.length - 1 || undefined}>
                        {item.after}
                      </div>
                    )}
                  </li>
                );
              })}
            </ol>
          </div>
        </div>
        {selected && (
          <section
            key={selected.key}
            id={panel}
            aria-labelledby={`${id}-step-${current}`}
            className={styles.panel}
            data-group={selected.group}
          >
            <header className={styles.heading}>
              <span className={styles.icon} aria-hidden>
                {selected.icon}
              </span>
              <h3>{selected.title}</h3>
              <span>
                {String(current + 1).padStart(2, '0')} · {selected.groupLabel}
              </span>
            </header>
            {children}
          </section>
        )}
      </div>
    </div>
  );
}
