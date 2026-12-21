import type { ReactNode } from 'react';
import { Close } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import ComDrawer from '@/components/com-drawer';
import { useTranslate } from '@/hooks';
import DetailFacts, { type DetailFact } from './DetailFacts';
import RunStatusTag from './RunStatusTag';
import styles from './index.module.scss';

export default function IssueDetailDrawer({
  detail,
  onClose,
  children,
}: {
  detail?: { status: string; title: string; facts: DetailFact[] };
  onClose: () => void;
  children?: ReactNode;
}) {
  const t = useTranslate();
  const title = t('SourceStream.diag.issueDetails');
  return (
    <ComDrawer
      open={Boolean(detail)}
      title={title}
      aria-label={title}
      width="min(640px, 100vw)"
      onClose={onClose}
      extra={<ComButton type="text" aria-label={t('common.close')} icon={<Close size={16} />} onClick={onClose} />}
    >
      {detail && (
        <div className={styles['run-detail-root']}>
          <div className={styles['run-detail-head']}>
            <RunStatusTag status={detail.status} />
          </div>
          <section className={styles['run-detail-diagnosis']}>
            <h3>{detail.title}</h3>
          </section>
          <DetailFacts facts={detail.facts} />
          {children}
        </div>
      )}
    </ComDrawer>
  );
}
