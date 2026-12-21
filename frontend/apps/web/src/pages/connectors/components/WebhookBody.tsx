import { type FC, useRef } from 'react';
import { Form, Input, Radio, Space } from 'antd';
import type { TextAreaRef } from 'antd/es/input/TextArea';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import { previewBody, type EditorValues } from './webhook';
import VariableMenu from './VariableMenu';
import styles from './Webhook.module.scss';

const WebhookBody: FC = () => {
  const t = useTranslate();
  const form = Form.useFormInstance<EditorValues>();
  const mode = Form.useWatch('bodyMode', form);
  const editor = useRef<TextAreaRef>(null);
  const templateRules = [
    {
      validator: async (_: unknown, value: string) => {
        const { error } = previewBody(value, new Date().toISOString());
        if (error) throw new Error(t(error));
      },
    },
  ];
  const bodyOptions = [
    { value: 'default', label: t('connector.defaultJson') },
    { value: 'custom', label: t('connector.customJson') },
  ];
  return (
    <>
      <Form.Item name="bodyMode" label={t('connector.body')}>
        <Radio.Group options={bodyOptions} />
      </Form.Item>
      {mode === 'custom' && (
        <>
          <div className={styles.toolbar}>
            <Space>
              {t('connector.template')}
              <HelpTooltip title={t('connector.templateHelp')} />
            </Space>
            <VariableMenu name="bodyTemplate" getInput={() => editor.current?.resizableTextArea?.textArea} />
          </div>
          <Form.Item name={['config', 'bodyTemplate']} rules={templateRules}>
            <Input.TextArea
              ref={editor}
              aria-label={t('connector.template')}
              spellCheck={false}
              autoSize={{ minRows: 6, maxRows: 12 }}
            />
          </Form.Item>
        </>
      )}
    </>
  );
};

export default WebhookBody;
