import { useId, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { Add, ArrowLeft, Checkmark, Close, Subtract } from '@carbon/icons-react';
import { Tooltip } from 'antd';
import { useSize } from 'ahooks';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import type { StepVisualState } from './workflow-diagnostics';
import styles from './authoring-steps.module.scss';

export type AuthoringStep = {
  key: string;
  title: string;
  cardTitle?: string;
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
  panelOpen = true,
  onClose,
  onChange,
  renderDiagnostics,
  children,
}: {
  items: AuthoringStep[];
  current: number;
  panelOpen?: boolean;
  onClose?: () => void;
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
  const back = useRef<HTMLButtonElement>(null);

  const revealCurrent = () => {
    activeNode.current?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  };
  useLayoutEffect(revealCurrent, [current, selected?.key, zoom, size?.width, size?.height, panelOpen]);
  useLayoutEffect(() => {
    if (panelOpen && back.current?.offsetWidth) back.current.focus({ preventScroll: true });
  }, [panelOpen]);
  const closePanel = () => {
    onClose?.();
    requestAnimationFrame(() => activeNode.current?.querySelector('button')?.focus({ preventScroll: true }));
  };

  return (
    <div className={styles.workspace}>
      <div className={styles.layout} data-view={onClose ? (panelOpen ? 'editing' : 'overview') : undefined}>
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
                      data-active={(panelOpen && active) || undefined}
                      data-state={item.state}
                    >
                      <button
                        id={`${id}-step-${index}`}
                        className={styles.toggle}
                        type="button"
                        aria-current={panelOpen && active ? 'step' : undefined}
                        aria-expanded={panelOpen && active}
                        aria-controls={panelOpen ? panel : undefined}
                        onClick={() => onChange(index)}
                      >
                        <span className={styles.index}>{String(index + 1).padStart(2, '0')}</span>
                        <span className={styles.icon} aria-hidden>
                          {item.icon}
                        </span>
                        <span className={styles.label}>
                          <strong title={item.title}>{item.cardTitle ?? item.title}</strong>
                          <span
                            className={styles.summary}
                            title={
                              onClose && item.detail
                                ? [item.summary, item.detail].filter(Boolean).join(' · ')
                                : item.summary
                            }
                          >
                            {item.summary || (onClose && item.detail) || item.groupLabel}
                          </span>
                          {!onClose && item.detail && (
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
        {panelOpen && selected && (
          <section
            key={selected.key}
            id={panel}
            aria-labelledby={`${id}-step-${current}`}
            className={styles.panel}
            data-group={selected.group}
          >
            {onClose && (
              <button ref={back} type="button" className={styles.back} onClick={closePanel}>
                <ArrowLeft size={16} /> {t('Workflow.returnToFlow')}
              </button>
            )}
            <header className={styles.heading}>
              <span className={styles.icon} aria-hidden>
                {selected.icon}
              </span>
              <h3>{selected.title}</h3>
              <span>
                {String(current + 1).padStart(2, '0')} · {selected.groupLabel}
              </span>
              {onClose && (
                <ComButton
                  className={styles.close}
                  type="text"
                  size="small"
                  icon={<Close size={18} />}
                  aria-label={t('Workflow.closePanel')}
                  title={t('Workflow.closePanel')}
                  onClick={closePanel}
                />
              )}
            </header>
            {children}
          </section>
        )}
      </div>
    </div>
  );
}
