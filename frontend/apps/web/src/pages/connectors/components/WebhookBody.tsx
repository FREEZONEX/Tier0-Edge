import type { FC } from 'react';
import { Form, Input, Radio, Space } from 'antd';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import { bodyIssue, JSON_VARIABLES, type EditorValues } from './webhook';

const WebhookBody: FC = () => {
  const t = useTranslate();
  const form = Form.useFormInstance<EditorValues>();
  const mode = Form.useWatch('bodyMode', form);
  const templateRules = [
    {
      validator: async (_: unknown, value: string) => {
        const error = bodyIssue(value);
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
      <Form.Item
        name="bodyMode"
        label={
          <Space>
            {t('connector.body')}
            {mode === 'custom' && (
              <HelpTooltip title={t('connector.templateHelp', { fields: JSON_VARIABLES.join(', ') })} />
            )}
          </Space>
        }
      >
        <Radio.Group options={bodyOptions} />
      </Form.Item>
      {mode === 'custom' && (
        <Form.Item name={['config', 'bodyTemplate']} rules={templateRules}>
          <Input.TextArea
            aria-label={t('connector.template')}
            spellCheck={false}
            autoSize={{ minRows: 4, maxRows: 12 }}
          />
        </Form.Item>
      )}
    </>
  );
};

export default WebhookBody;
