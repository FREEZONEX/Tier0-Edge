import { type FC, useState } from 'react';
import { Form } from 'antd';
import Markdown from 'react-markdown';
import type { ChatKind, ChatSettings } from '@/apis/core-api/connector';
import { useTranslate } from '@/hooks';
import { chatText, mentionedUsers, validDetailUrl } from './chat';
import { sampleMessage, type EditorValues } from './webhook';
import styles from './Webhook.module.scss';

// 只呈现文本样式，不加载模板里的图片，也不激活链接。
const markdownElements = ['p', 'br', 'strong', 'em', 'pre', 'code', 'blockquote', 'ul', 'ol', 'li'];

const ChatPreview: FC<{ kind: ChatKind }> = ({ kind }) => {
  const t = useTranslate();
  const form = Form.useFormInstance<EditorValues>();
  const config: ChatSettings = Form.useWatch('config', form) || {};
  const [timestamp] = useState(() => new Date().toISOString());
  const title = sampleMessage(config.titleTemplate || '', timestamp);
  const content = sampleMessage(config.messageTemplate || '', timestamp);
  const heading = title?.trim().replace(/\r\n?|\n/g, ' ') || 'Tier0';
  const body = content?.trim() ? content : 'Connector test';
  const markdown = config.messageFormat === 'markdown';
  const text = chatText(kind, (heading + '\n' + body).trim(), markdown);
  const mentions = mentionedUsers(config);
  return (
    <aside className={styles.preview}>
      <div>{t('connector.messagePreview')}</div>
      <div className={styles.message}>
        {title === undefined || content === undefined ? (
          t('connector.unknownVariable')
        ) : kind === 'teams' || config.messageFormat === 'card' ? (
          <>
            <strong className={styles['card-title']}>{heading}</strong>
            <div>{body}</div>
            {config.detailUrl && validDetailUrl(config.detailUrl) && <span className={styles.detail}>Tier0</span>}
          </>
        ) : (
          <>
            {kind === 'discord' && config.senderName && <strong>{config.senderName}</strong>}
            {markdown ? (
              <Markdown skipHtml allowedElements={markdownElements} unwrapDisallowed>
                {text}
              </Markdown>
            ) : (
              <div>{text}</div>
            )}
            {mentions.length > 0 && (
              <div className={styles.mentions}>{mentions.map((entry) => '@' + entry).join(' ')}</div>
            )}
          </>
        )}
      </div>
    </aside>
  );
};

export default ChatPreview;
