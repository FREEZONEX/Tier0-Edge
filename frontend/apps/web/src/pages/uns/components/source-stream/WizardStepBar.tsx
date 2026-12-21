import { Fragment, type ReactNode } from 'react';
import { Checkmark, ChevronRight } from '@carbon/icons-react';
import styles from './wizard-step-bar.module.scss';

export interface WizardStepItem {
  title: string;
  disabled?: boolean;
}

export default function WizardStepBar({
  items,
  current,
  onChange,
  controls,
}: {
  items: WizardStepItem[];
  current: number;
  onChange: (index: number) => void;
  controls?: ReactNode;
}) {
  return (
    <div className={styles.bar}>
      <ol className={styles.steps} role="list">
        {items.map((item, index) => {
          const active = index === current;
          const done = index < current;
          const state = active ? 'active' : done ? 'done' : 'pending';
          return (
            <Fragment key={`${index}-${item.title}`}>
              {index > 0 && <ChevronRight size={14} className={styles.separator} aria-hidden="true" />}
              <li>
                <button
                  type="button"
                  className={styles.step}
                  data-state={state}
                  aria-current={active ? 'step' : undefined}
                  disabled={item.disabled}
                  onClick={() => onChange(index)}
                >
                  <span className={styles.badge} aria-hidden="true">
                    {done ? <Checkmark size={12} /> : index + 1}
                  </span>
                  <span className={styles.title}>{item.title}</span>
                </button>
              </li>
            </Fragment>
          );
        })}
      </ol>
      {controls && <div className={styles.controls}>{controls}</div>}
    </div>
  );
}
