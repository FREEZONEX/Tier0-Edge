import type { ReactNode } from 'react';
import styles from './index.module.scss';

export type DetailFact = [label: string, value: ReactNode];

export default function DetailFacts({ facts }: { facts: DetailFact[] }) {
  return (
    <dl className={styles['run-detail-facts']}>
      {facts
        .filter(([, value]) => value != null && value !== '')
        .map(([label, value]) => (
          <div key={label} className={styles['run-detail-fact']}>
            <dt>{label}</dt>
            <dd>{value}</dd>
          </div>
        ))}
    </dl>
  );
}
