import { useRef, useState, type Dispatch, type SetStateAction, type ReactNode } from 'react';
import { Button, Popover } from 'antd';
import { Filter } from 'lucide-react';
import { useTranslate } from '@/hooks';
import styles from './index.module.scss';

interface Props<T> {
  value: T;
  emptyValue: T;
  count: number;
  onApply: (next: T) => void;
  onOpen?: () => void;
  className?: string;
  children: (draft: T, setDraft: Dispatch<SetStateAction<T>>) => ReactNode;
}

export default function ComFilterPopover<T>({
  value,
  emptyValue,
  count,
  onApply,
  onOpen,
  className,
  children,
}: Props<T>) {
  const t = useTranslate();
  const [open, setOpen] = useState(false);
  const [draft, setDraft] = useState(value);
  const trigger = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLFormElement>(null);

  const close = () => {
    setOpen(false);
    trigger.current?.focus();
  };
  const apply = () => {
    onApply(draft);
    close();
  };

  return (
    <Popover
      trigger="click"
      placement="bottomLeft"
      open={open}
      afterOpenChange={(visible) => {
        if (visible && (document.activeElement === trigger.current || document.activeElement === document.body)) {
          panel.current?.querySelector<HTMLElement>('input:not([type=hidden]), button')?.focus();
        }
      }}
      onOpenChange={(next) => {
        if (next) {
          setDraft(value);
          onOpen?.();
        }
        setOpen(next);
      }}
      content={
        <form
          ref={panel}
          onSubmit={(event) => {
            event.preventDefault();
            apply();
          }}
          role="dialog"
          aria-label={t('common.filter')}
          className={[styles.filterPanel, className].filter(Boolean).join(' ')}
          onKeyDown={(event) => {
            if (event.key === 'Escape') close();
          }}
        >
          {children(draft, setDraft)}
          <div className={styles.filterActions}>
            <Button
              onClick={() => {
                setDraft(emptyValue);
                onApply(emptyValue);
              }}
            >
              {t('common.reset')}
            </Button>
            <Button type="primary" htmlType="submit">
              {t('common.apply')}
            </Button>
          </div>
        </form>
      }
    >
      <Button
        ref={trigger}
        icon={<Filter size={16} />}
        aria-haspopup="dialog"
        aria-expanded={open}
        className={count ? styles.activeFilter : undefined}
      >
        {t('common.filter')}
        {count > 0 && <span className={styles.filterCount}>{count}</span>}
      </Button>
    </Popover>
  );
}
