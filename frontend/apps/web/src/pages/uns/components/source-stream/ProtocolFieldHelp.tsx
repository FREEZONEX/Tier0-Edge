import { CircleHelp } from 'lucide-react';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import styles from './index.module.scss';

export default function ProtocolFieldHelp({
  label,
  hint,
  showLabel = true,
}: {
  label: string;
  hint: string;
  showLabel?: boolean;
}) {
  const t = useTranslate();
  return (
    <span className={styles['protocol-field-help']}>
      {showLabel && label}
      <HelpTooltip
        title={hint}
        trigger={['hover', 'focus']}
        icon={
          <CircleHelp
            className={styles.fieldHelpIcon}
            size={14}
            tabIndex={0}
            aria-label={t('SourceStream.fieldHelp.label', { field: label })}
          />
        }
      />
    </span>
  );
}
