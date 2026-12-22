import { useState } from 'react';
import { Drawer, Dropdown } from 'antd';
import { OverflowMenuHorizontal } from '@carbon/icons-react';
import { Braces, SquareCode } from 'lucide-react';
import { json } from '@codemirror/lang-json';
import { EditorView } from '@codemirror/view';
import { type ProgramDocument } from '@/apis/core-api/source-stream';
import ComButton from '@/components/com-button';
import ProCodemirror from '@/components/pro-codemirror';
import { useTranslate } from '@/hooks';
import { useThemeStore } from '@/stores/theme-store';
import { getStreamCodemirrorTheme } from './stream-codemirror-theme';
import styles from './stream-authoring-page.module.scss';

export default function WorkflowMore({
  document,
  onConvert,
  disabled,
}: {
  document: ProgramDocument;
  onConvert?: () => void;
  disabled: boolean;
}) {
  const t = useTranslate();
  const theme = useThemeStore((state) => state.theme);
  const [preview, setPreview] = useState<string>();
  const title = t('Workflow.viewJson');
  return (
    <>
      <Dropdown
        trigger={['click']}
        placement="bottomRight"
        menu={{
          items: [
            {
              key: 'json',
              label: title,
              icon: <Braces size={16} />,
              onClick: () => {
                const { script, ...configuration } = document;
                setPreview(JSON.stringify({ ...configuration, script }, null, 2));
              },
            },
            onConvert ? { type: 'divider' } : null,
            onConvert
              ? {
                  key: 'convert',
                  label: t('Workflow.toCode'),
                  icon: <SquareCode size={16} />,
                  disabled,
                  onClick: onConvert,
                }
              : null,
          ],
        }}
      >
        <ComButton
          type="text"
          aria-label={`${t('Workflow.workflow')} · ${t('common.more')}`}
          title={t('common.more')}
          icon={<OverflowMenuHorizontal size={20} />}
        />
      </Dropdown>
      {preview && (
        <Drawer
          title={title}
          extra={<span className={styles['json-note']}>{t('Workflow.draftReadOnly')}</span>}
          width="min(800px, 100vw)"
          open
          onClose={() => setPreview(undefined)}
        >
          <ProCodemirror
            theme={getStreamCodemirrorTheme(theme)}
            value={preview}
            extensions={[json(), EditorView.lineWrapping]}
            readOnly
            editable={false}
            height="calc(100dvh - 150px)"
            showHint={false}
          />
        </Drawer>
      )}
    </>
  );
}
