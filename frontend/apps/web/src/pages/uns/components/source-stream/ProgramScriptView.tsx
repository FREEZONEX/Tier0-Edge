import { useMemo, useState, type FC } from 'react';
import { javascript } from '@codemirror/lang-javascript';
import { EditorView } from '@codemirror/view';
import ProCodemirror from '@/components/pro-codemirror';
import { useTranslate } from '@/hooks';
import { useThemeStore } from '@/stores/theme-store';
import { formatProgramScript } from './program-format';
import { getStreamCodemirrorTheme } from './stream-codemirror-theme';
import styles from './stream-readme.module.scss';

const ProgramScriptView: FC<{ code: string }> = ({ code }) => {
  const t = useTranslate();
  const theme = useThemeStore((state) => state.theme);
  const [mode, setMode] = useState('formatted');
  const formatted = useMemo(() => formatProgramScript(code), [code]);
  return (
    <div>
      <div className={styles['code-bar']}>
        <div role="group" aria-label={t('SourceStream.code')} title={t('SourceStream.formatPreviewHint')}>
          {(['formatted', 'original'] as const).map((value) => (
            <button type="button" key={value} aria-pressed={value === mode} onClick={() => setMode(value)}>
              {t(value === 'formatted' ? 'SourceStream.formattedView' : 'SourceStream.originalCode')}
            </button>
          ))}
        </div>
        <span className={styles.muted}>{t('StreamReadme.codeHint')}</span>
      </div>
      {!formatted.valid && <p role="alert">{t('SourceStream.formatFailed')}</p>}
      <ProCodemirror
        theme={getStreamCodemirrorTheme(theme)}
        value={mode === 'formatted' ? formatted.code : code}
        extensions={[javascript(), EditorView.lineWrapping]}
        readOnly
        editable={false}
        maxHeight="560px"
        showHint={false}
      />
    </div>
  );
};
export default ProgramScriptView;
