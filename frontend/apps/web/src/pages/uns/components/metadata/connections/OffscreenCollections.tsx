import { ChevronDown, ChevronUp } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import type { TreeTarget } from './use-tree-targets';
import styles from './graph.module.scss';

export function OffscreenCollections({
  targets,
  targetKeys,
  onReveal,
}: {
  targets: Record<string, TreeTarget>;
  targetKeys: Iterable<string>;
  onReveal: (key: string) => void;
}) {
  const t = useTranslate();
  const keys = [...new Set(targetKeys)];
  return (['above', 'below'] as const).map((direction) => {
    const matches = keys.filter((key) => targets[key]?.offscreen === direction);
    const first = matches[0];
    if (!first) return null;
    const name = matches.every((key) => key.startsWith('metadata:collection:')) ? 'tables' : 'items';
    const label = `UnsGraph.${name}${direction === 'above' ? 'Above' : 'Below'}`;
    return (
      <ComButton
        key={direction}
        size="small"
        className={styles.offscreenCollections}
        style={{ top: targets[first].y }}
        icon={direction === 'above' ? <ChevronUp size={14} /> : <ChevronDown size={14} />}
        onClick={() => onReveal(first)}
      >
        {t(label, { count: matches.length })}
      </ComButton>
    );
  });
}
