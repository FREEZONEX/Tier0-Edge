import { useId, type ReactNode } from 'react';
import { Tooltip } from 'antd';
import { ArrowLeft } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import styles from './stream-authoring-page.module.scss';

export default function StreamAuthoringPage({
  title,
  acquisition = false,
  onBack,
  backLabel,
  nameInput,
  headerContent,
  headerActions,
  toolbar,
  children,
  footer,
}: {
  title: string;
  acquisition?: boolean;
  onBack?: () => void;
  backLabel?: string;
  nameInput?: ReactNode;
  headerContent?: ReactNode;
  headerActions?: ReactNode;
  toolbar?: ReactNode;
  children: ReactNode;
  footer?: ReactNode;
}) {
  const heading = useId();
  return (
    <section
      data-stream-authoring-page=""
      data-flow-page={toolbar ? true : undefined}
      data-acquisition-page={acquisition || undefined}
      className={styles.page}
      aria-labelledby={heading}
    >
      <header className={styles.header}>
        <div className={styles['header-main']}>
          {onBack && (
            <Tooltip title={backLabel}>
              <ComButton
                type="text"
                size="small"
                className={styles['back-button']}
                icon={<ArrowLeft size={16} />}
                aria-label={backLabel || title}
                onClick={onBack}
              />
            </Tooltip>
          )}
          {nameInput ? (
            <div className={styles['header-name']}>
              <span id={heading} className={styles['sr-only']}>
                {title}
              </span>
              {nameInput}
            </div>
          ) : (
            <h1 id={heading}>{title}</h1>
          )}
          {headerContent && <div className={styles['header-inline']}>{headerContent}</div>}
          {headerActions && (
            <div className={styles['header-actions']}>
              {headerActions}
            </div>
          )}
        </div>
      </header>
      {toolbar && <div className={styles['flow-toolbar']}>{toolbar}</div>}
      <div className={styles.content}>{children}</div>
      {footer && <footer className={styles.footer}>{footer}</footer>}
    </section>
  );
}
