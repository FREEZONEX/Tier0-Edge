import { useEffect, useRef, type PointerEvent } from 'react';
import styles from './column-resize.module.scss';

type Props = {
  label?: string;
  minWidth: number;
  maxWidth?: number | ((cell: HTMLElement) => number);
  onResize: (width: number, cell: HTMLElement) => void;
  onReset?: () => void;
};

export default function ColumnResizeHandle({ label, minWidth, maxWidth, onResize, onReset }: Props) {
  const active = useRef<{
    pointerId: number;
    update: (clientX: number) => number;
    startX: number;
    cleanup: () => void;
  }>();
  const stop = () => {
    active.current?.cleanup();
    active.current = undefined;
  };
  useEffect(() => stop, []);
  const start = (event: PointerEvent<HTMLSpanElement>) => {
    const handle = event.currentTarget;
    const cell = handle.parentElement;
    const table = cell?.closest('.ant-table-container, [role="table"]');
    if (!cell || !table || active.current || !event.isPrimary || event.button !== 0) return;
    event.preventDefault();
    event.stopPropagation();
    const rect = cell.getBoundingClientRect();
    const limit = typeof maxWidth === 'function' ? maxWidth(cell) : (maxWidth ?? Infinity);
    const startX = event.clientX;
    const guide = document.createElement('div');
    guide.className = styles.guide;
    guide.setAttribute('aria-hidden', 'true');
    const body = document.body;
    const { cursor, userSelect } = body.style;
    const update = (x: number) => {
      const width = Math.min(limit, Math.max(minWidth, rect.width + x - startX));
      guide.style.left = cell.getBoundingClientRect().left + width - 1 + 'px';
      return width;
    };
    const position = () => {
      const bounds = table.getBoundingClientRect();
      guide.style.top = bounds.top + 'px';
      guide.style.height = bounds.height + 'px';
    };
    position();
    update(startX);
    handle.setPointerCapture(event.pointerId);
    body.appendChild(guide);
    body.style.cursor = 'col-resize';
    body.style.userSelect = 'none';
    window.addEventListener('scroll', position, true);
    window.addEventListener('resize', position);
    active.current = {
      pointerId: event.pointerId,
      startX,
      update,
      cleanup() {
        window.removeEventListener('scroll', position, true);
        window.removeEventListener('resize', position);
        guide.remove();
        body.style.cursor = cursor;
        body.style.userSelect = userSelect;
      },
    };
  };
  return (
    <span
      className={`react-resizable-line ${styles.handle}`}
      role={label ? 'separator' : undefined}
      aria-label={label}
      aria-orientation={label ? 'vertical' : undefined}
      onPointerDown={start}
      onPointerMove={(event) => {
        if (active.current?.pointerId === event.pointerId) active.current.update(event.clientX);
      }}
      onPointerUp={(event) => {
        const drag = active.current;
        if (!drag || drag.pointerId !== event.pointerId) return;
        const cell = event.currentTarget.parentElement;
        const width = drag.update(event.clientX);
        stop();
        if (cell && event.clientX !== drag.startX) onResize(width, cell);
      }}
      onLostPointerCapture={(event) => {
        if (active.current?.pointerId === event.pointerId) stop();
      }}
      onClick={(event) => event.stopPropagation()}
      onDoubleClick={(event) => {
        event.stopPropagation();
        onReset?.();
      }}
    />
  );
}
