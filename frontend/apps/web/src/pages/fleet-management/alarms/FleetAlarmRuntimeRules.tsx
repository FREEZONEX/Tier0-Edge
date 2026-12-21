import { ConnectionSignal, DataBase, PlayOutline } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import { SourceName } from './SourceWatchAlarm';
import styles from './FleetAlarms.module.scss';

export default function FleetAlarmRuntimeRules({
  active,
  onSelect,
  showWrite,
  sourceIds,
  aliases,
}: {
  active: string;
  onSelect: (id: string) => void;
  showWrite: boolean;
  sourceIds: string[];
  aliases: Map<string, string | undefined>;
}) {
  const t = useTranslate('fleet.alarm');
  return (
    <>
      <h3>{t('stream')}</h3>
      {(['streamExecution', 'streamWrite'] as const).map((kind) => {
        if (kind === 'streamWrite' && !showWrite) return null;
        const Icon = kind === 'streamExecution' ? PlayOutline : DataBase;
        return (
          <button
            type="button"
            key={kind}
            className={styles.target}
            aria-pressed={active === kind}
            onClick={() => onSelect(kind)}
          >
            <Icon size={16} aria-hidden />
            <span>{t(kind === 'streamExecution' ? 'executionFailure' : kind)}</span>
          </button>
        );
      })}
      {!!sourceIds.length && <h3>{t('sourceAlarms')}</h3>}
      {sourceIds.map((id) => (
        <button
          key={id}
          type="button"
          className={styles.target}
          aria-pressed={active === id}
          onClick={() => onSelect(id)}
        >
          <ConnectionSignal size={16} aria-hidden />
          <SourceName sourceId={id} alias={aliases.get(id)} />
        </button>
      ))}
    </>
  );
}
