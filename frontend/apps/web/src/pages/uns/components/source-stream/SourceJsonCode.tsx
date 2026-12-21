import { useState } from 'react';
import CodeMirror from '@uiw/react-codemirror';
import { json } from '@codemirror/lang-json';
import { Copy, ChevronDown, ChevronUp } from '@carbon/icons-react';
import { useClipboard, useTranslate } from '@/hooks';
import { codemirrorTheme } from '@/theme/codemirror-theme';
import styles from './index.module.scss';

const extensions = [json()];

export default function SourceJsonCode({
  value,
  onChange,
  readOnly,
  fill = false,
}: {
  value: string;
  onChange: (text: string) => void;
  readOnly?: boolean;
  fill?: boolean;
}) {
  const t = useTranslate();
  const { copy } = useClipboard();
  const [collapsed, setCollapsed] = useState(false);
  const canCollapse = value.split('\n').length > 6;
  const compact = canCollapse && collapsed;
  const Chevron = compact ? ChevronDown : ChevronUp;
  return (
    <div className={styles.jsonSnippet} data-fill={fill} data-compact={compact}>
      <CodeMirror
        value={value}
        onChange={onChange}
        readOnly={readOnly}
        theme={codemirrorTheme}
        extensions={extensions}
        height="100%"
        basicSetup={{ foldGutter: false }}
      />
      <button type="button" className={styles.jsonCopy} aria-label={t('common.copy')} onClick={() => copy(value)}>
        <Copy size={16} />
      </button>
      {canCollapse && (
        <button
          type="button"
          className={styles.jsonExpand}
          aria-expanded={!compact}
          onClick={() => setCollapsed(!collapsed)}
        >
          {t(compact ? 'uns.showMore' : 'uns.showLess')} <Chevron size={16} />
        </button>
      )}
    </div>
  );
}
