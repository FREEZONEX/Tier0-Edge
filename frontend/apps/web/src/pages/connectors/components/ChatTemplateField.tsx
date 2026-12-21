import { type FC, useRef } from 'react';
import { Form, Input, type InputRef } from 'antd';
import type { TextAreaRef } from 'antd/es/input/TextArea';
import { useTranslate } from '@/hooks';
import { DEFAULT_MESSAGE, DEFAULT_TITLE, MESSAGE_LIMIT, TITLE_LIMIT } from './chat';
import VariableMenu from './VariableMenu';
import { sampleMessage } from './webhook';
import styles from './Webhook.module.scss';

const ChatTemplateField: FC<{ name: 'titleTemplate' | 'messageTemplate' }> = ({ name }) => {
  const t = useTranslate();
  const input = useRef<InputRef>(null);
  const area = useRef<TextAreaRef>(null);
  const title = name === 'titleTemplate';
  const label = t('connector.' + name);
  const limit = title ? TITLE_LIMIT : MESSAGE_LIMIT;
  const rules = [
    { max: limit, message: t('rule.customCharacterLimit', { length: limit }) },
    {
      validator: async (_: unknown, value = '') => {
        if (title ? /\p{Cc}/u.test(value) : value.includes('\0')) throw new Error(t('connector.controlInvalid'));
        if (sampleMessage(value, '') === undefined) throw new Error(t('connector.unknownVariable'));
      },
    },
  ];
  return (
    <>
      <div className={styles.toolbar}>
        <label htmlFor={'config_' + name}>{label}</label>
        <VariableMenu
          name={name}
          getInput={() => (title ? input.current?.input : area.current?.resizableTextArea?.textArea)}
        />
      </div>
      <Form.Item name={['config', name]} rules={rules} validateFirst>
        {title ? (
          <Input ref={input} aria-label={label} placeholder={DEFAULT_TITLE} />
        ) : (
          <Input.TextArea
            ref={area}
            aria-label={label}
            placeholder={DEFAULT_MESSAGE}
            autoSize={{ minRows: 3, maxRows: 8 }}
          />
        )}
      </Form.Item>
    </>
  );
};

export default ChatTemplateField;
