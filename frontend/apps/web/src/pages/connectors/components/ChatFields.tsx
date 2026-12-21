import { type FC, type RefObject } from 'react';
import { Launch } from '@carbon/icons-react';
import { Checkbox, Form, Input, Radio, Select, Space } from 'antd';
import type { ChatKind, Connector } from '@/apis/core-api/connector';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import { useI18nStore } from '@/stores/i18n-store';
import { MAX_LENGTHS } from '@/utils/limits';
import { hasMessageSettings, MAX_MENTIONS, validDetailUrl, validMentions } from './chat';
import ChatTemplateField from './ChatTemplateField';
import { webhookOrigin, type EditorValues } from './webhook';
import styles from './Webhook.module.scss';

type Props = { kind: ChatKind; initial?: Connector; optionsSection: RefObject<HTMLDetailsElement> };
const guides = {
  teams: 'https://support.microsoft.com/en-us/workflows/send-messages-in-teams-using-incoming-webhooks',
  feishu: 'https://open.feishu.cn/document/client-docs/bot-v3/add-custom-bot',
  lark: 'https://open.larksuite.com/document/client-docs/bot-v3/add-custom-bot',
  wecom: 'https://developer.work.weixin.qq.com/document/path/91770',
  slack: 'https://docs.slack.dev/messaging/sending-messages-using-incoming-webhooks/',
  discord: 'https://support.discord.com/hc/en-us/articles/228383668-Intro-to-Webhooks',
};
const trim = (value: string) => value.trim();

const ChatFields: FC<Props> = ({ kind, initial, optionsSection }) => {
  const t = useTranslate();
  const lang = useI18nStore((state) => state.lang);
  const guide = kind === 'feishu' && !lang.startsWith('zh') ? guides.lark : guides[kind];
  const form = Form.useFormInstance<EditorValues>();
  const format = Form.useWatch(['config', 'messageFormat'], form);
  const clear = Form.useWatch('clearSigningSecret', form);
  const formats = [
    { value: 'text', label: t('connector.text') },
    kind === 'feishu'
      ? { value: 'card', label: t('connector.card') }
      : { value: 'markdown', label: t('connector.markdown') },
  ];
  const urlLabel = (
    <Space>
      {t(kind === 'teams' ? 'connector.workflowUrl' : 'connector.url')}
      <a
        className={styles.guide}
        href={guide}
        target="_blank"
        rel="noopener noreferrer"
        title={t('connector.urlHelp')}
        aria-label={t('connector.urlHelp')}
      >
        <Launch size={16} />
      </a>
    </Space>
  );
  const urlRules = [
    { required: !initial, message: t('rule.required') },
    {
      validator: async (_: unknown, value?: string) => {
        if (value && !webhookOrigin(value)?.startsWith('https://')) throw new Error(t('connector.invalidUrl'));
      },
    },
  ];
  const senderRules = [
    { max: MAX_LENGTHS.name, message: t('rule.customCharacterLimit', { length: MAX_LENGTHS.name }) },
    { pattern: /^\P{Cc}*$/u, message: t('connector.controlInvalid') },
  ];
  const detailRules = [
    {
      validator: async (_: unknown, value?: string) => {
        if (value && !validDetailUrl(value)) throw new Error(t('connector.detailInvalid'));
      },
    },
  ];
  const mentions = (mobile: boolean) => [
    {
      validator: async (_: unknown, values?: string[]) => {
        if (values && !validMentions(values, mobile)) {
          throw new Error(t(mobile ? 'connector.mobilesInvalid' : 'connector.usersInvalid', { max: MAX_MENTIONS }));
        }
      },
    },
  ];
  return (
    <>
      <Form.Item name={['config', 'url']} label={urlLabel} normalize={trim} rules={urlRules}>
        <Input.Password autoComplete="new-password" placeholder={initial ? t('connector.keepSecret') : 'https://'} />
      </Form.Item>
      <details ref={optionsSection} open={hasMessageSettings(initial)} className={styles.headers}>
        <summary>{t('connector.messageSettings')}</summary>
        {kind === 'feishu' && (
          <>
            <Form.Item
              name={['config', 'signingSecret']}
              label={t('connector.signingSecret')}
              dependencies={['clearSigningSecret', ['config', 'url']]}
              rules={[
                ({ getFieldValue }) => ({
                  required:
                    initial?.hasSigningSecret &&
                    !getFieldValue('clearSigningSecret') &&
                    !!getFieldValue(['config', 'url']),
                  whitespace: true,
                  message: t('connector.secretChanged'),
                }),
              ]}
            >
              <Input.Password
                autoComplete="new-password"
                disabled={!!clear}
                placeholder={initial?.hasSigningSecret && !clear ? t('connector.keepSecret') : undefined}
              />
            </Form.Item>
            {initial?.hasSigningSecret && (
              <Form.Item name="clearSigningSecret" valuePropName="checked">
                <Checkbox>{t('connector.clearSecret')}</Checkbox>
              </Form.Item>
            )}
          </>
        )}
        {kind === 'discord' && (
          <Form.Item name={['config', 'senderName']} label={t('connector.senderName')} rules={senderRules}>
            <Input />
          </Form.Item>
        )}
        {(kind === 'feishu' || kind === 'wecom') && (
          <Form.Item name={['config', 'messageFormat']} label={t('connector.messageFormat')}>
            <Radio.Group options={formats} />
          </Form.Item>
        )}
        <ChatTemplateField name="titleTemplate" />
        <ChatTemplateField name="messageTemplate" />
        {kind === 'teams' && (
          <Form.Item
            name={['config', 'detailUrl']}
            normalize={trim}
            rules={detailRules}
            label={
              <Space>
                {t('connector.detailUrl')}
                <HelpTooltip title={t('connector.detailHelp')} />
              </Space>
            }
          >
            <Input placeholder="https://" />
          </Form.Item>
        )}
        {kind === 'wecom' && format === 'text' && (
          <>
            {(['mentionUsers', 'mentionMobiles'] as const).map((key) => (
              <Form.Item
                key={key}
                name={['config', key]}
                label={t('connector.' + key)}
                rules={mentions(key === 'mentionMobiles')}
              >
                <Select
                  mode="tags"
                  open={false}
                  suffixIcon={null}
                  allowClear
                  tokenSeparators={[',', '，', ' ', '\n']}
                  placeholder={t('connector.mentionHint')}
                />
              </Form.Item>
            ))}
          </>
        )}
      </details>
    </>
  );
};

export default ChatFields;
