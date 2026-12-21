import { useId, type ReactNode } from 'react';
import { Tooltip } from 'antd';
import { ChevronRight, Trash2 } from 'lucide-react';
import { AuthButton } from '@/components/auth';
import { useTranslate } from '@/hooks';
import styles from './RoleCard.module.scss';

export default function RoleCard({
  title,
  position,
  description,
  summary,
  action,
  headerAction,
  permission,
  disabled,
  onDelete,
  deleteDisabled,
}: {
  title: string;
  position: number;
  description: string;
  summary: { label: ReactNode; value: ReactNode; onClick?: () => void; accessibleName?: string };
  action: { label: string; icon: ReactNode; onClick: () => void };
  headerAction?: { label: string; icon: ReactNode; onClick: () => void };
  permission?: string;
  disabled?: boolean;
  onDelete?: () => void;
  deleteDisabled?: boolean;
}) {
  const t = useTranslate();
  const headingId = useId();
  const summaryContent = (
    <>
      {summary.label}
      <span className={styles.count}>
        {summary.value}
        {summary.onClick && <ChevronRight size={14} />}
      </span>
    </>
  );
  return (
    <article className={styles.card} aria-labelledby={headingId}>
      <header className={styles.cardHeading}>
        <h3 id={headingId} title={title} className={[styles.orange, styles.blue, undefined][position % 3]}>
          {title}
        </h3>
        {(headerAction || onDelete) && (
          <div className={styles.headerActions}>
            {headerAction && (
              <Tooltip title={headerAction.label}>
                <AuthButton
                  type="text"
                  size="small"
                  aria-label={headerAction.label}
                  icon={headerAction.icon}
                  onClick={headerAction.onClick}
                />
              </Tooltip>
            )}
            {onDelete && (
              <Tooltip title={t('common.delete')}>
                <AuthButton
                  type="text"
                  size="small"
                  className={styles.deleteAction}
                  danger
                  auth={permission}
                  aria-label={t('common.delete')}
                  icon={<Trash2 size={16} />}
                  disabled={disabled || deleteDisabled}
                  onClick={onDelete}
                />
              </Tooltip>
            )}
          </div>
        )}
        <p title={description}>{description || '—'}</p>
      </header>
      {summary.onClick ? (
        <button
          type="button"
          className={styles.summary}
          aria-label={summary.accessibleName}
          disabled={disabled}
          onClick={summary.onClick}
        >
          {summaryContent}
        </button>
      ) : (
        <div className={styles.summary}>{summaryContent}</div>
      )}
      <AuthButton
        auth={permission}
        block
        color="default"
        variant="filled"
        className={styles.action}
        disabled={disabled}
        icon={action.icon}
        onClick={action.onClick}
      >
        {action.label}
      </AuthButton>
    </article>
  );
}
