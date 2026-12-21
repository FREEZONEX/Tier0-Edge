import { useRef, useState } from 'react';
import { Share } from '@carbon/icons-react';
import { useRequest } from 'ahooks';
import { App, Button, Form, Input, Select, Spin } from 'antd';
import { v4 as uuid } from 'uuid';
import { getConnectorOptionsApi, sendConnectorApi, type ConnectorOption } from '@/apis/core-api/connector';
import { ButtonPermission } from '@/common-types/button-permission';
import { AuthWrapper } from '@/components/auth';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';

const titleLimit = 200;
const contentLimit = 10000;
const characters = (value: string) => Array.from(value).length;

interface SendDialogProps {
  target?: ConnectorOption;
  title?: string;
  content?: string | (() => string);
  onClose: () => void;
}

export function ConnectorSendDialog({ target, title = '', content = '', onClose }: SendDialogProps) {
  const t = useTranslate();
  const { message } = App.useApp();
  const { data, error, loading, refresh } = useRequest(getConnectorOptionsApi, { ready: !target });
  const options = target ? [target] : data;
  const [selected, setSelected] = useState(target);
  const [subject, setSubject] = useState(() => title.replace(/[\r\n]+/g, ' '));
  const [body, setBody] = useState(content);
  const [sending, setSending] = useState(false);
  const intent = useRef<string>();

  const canSend =
    selected && subject.trim() && body.trim() && characters(subject) <= titleLimit && characters(body) <= contentLimit;

  async function send() {
    if (!selected || !canSend || sending) return;
    setSending(true);
    // 不确定请求是否入队时，重试同一份消息必须沿用原请求标识。
    intent.current ??= uuid();
    try {
      await sendConnectorApi({
        id: selected.id,
        revision: selected.revision,
        title: subject.trim(),
        content: body.trim(),
        idempotencyKey: intent.current,
      });
      message.success(t('connector.queued'));
      onClose();
    } catch {
      // ApiWrapper 已展示错误，保留草稿供用户调整或重试。
      setSending(false);
    }
  }

  return (
    <ProModal
      open
      size="xs"
      fullScreenable={false}
      getContainer={() => document.body}
      title={t('connectorShare.action')}
      closable={!sending}
      maskClosable={false}
      keyboard={!sending}
      onCancel={onClose}
      footer={[
        <Button key="cancel" disabled={sending} onClick={onClose}>
          {t('common.cancel')}
        </Button>,
        <Button key="send" type="primary" loading={sending} disabled={!canSend} onClick={send}>
          {t('common.send')}
        </Button>,
      ]}
    >
      {loading ? (
        <Spin />
      ) : !options?.length ? (
        <p role="status">
          {t(error ? 'connector.loadFailed' : 'connectorShare.empty')}
          <Button type="link" onClick={refresh}>
            {t('common.refresh')}
          </Button>
        </p>
      ) : (
        <Form layout="vertical" component={false} disabled={sending}>
          <Form.Item label={t('connectorShare.destination')} required>
            <Select
              aria-label={t('connectorShare.destination')}
              placeholder={t('connectorShare.choose')}
              showSearch
              getPopupContainer={() => document.body}
              optionFilterProp="label"
              disabled={!!target || sending}
              value={selected?.id}
              options={options.map(({ id, name, kind }) => ({
                value: id,
                label: name + ' · ' + t(`connector.${kind}`),
              }))}
              onChange={(id) => {
                setSelected(options.find((item) => item.id === id));
                intent.current = undefined;
              }}
            />
          </Form.Item>
          <Form.Item label={t('notificationManage.colTitle')} required>
            <Input
              aria-label={t('notificationManage.colTitle')}
              autoComplete="off"
              count={{ show: true, max: titleLimit, strategy: characters }}
              value={subject}
              onChange={(event) => {
                setSubject(event.target.value);
                intent.current = undefined;
              }}
            />
          </Form.Item>
          <Form.Item label={t('messageCenter.messageContent')} required>
            <Input.TextArea
              aria-label={t('messageCenter.messageContent')}
              autoComplete="off"
              autoSize={{ minRows: 5, maxRows: 10 }}
              count={{ show: true, max: contentLimit, strategy: characters }}
              value={body}
              onChange={(event) => {
                setBody(event.target.value);
                intent.current = undefined;
              }}
            />
          </Form.Item>
        </Form>
      )}
    </ProModal>
  );
}

export function ConnectorShare({ title, content }: Required<Pick<SendDialogProps, 'title' | 'content'>>) {
  const t = useTranslate();
  const [open, setOpen] = useState(false);
  return (
    <AuthWrapper auth={ButtonPermission['Connector.send']}>
      <Button type="text" size="small" icon={<Share size={16} />} onClick={() => setOpen(true)}>
        {t('connectorShare.action')}
      </Button>
      {open && <ConnectorSendDialog title={title} content={content} onClose={() => setOpen(false)} />}
    </AuthWrapper>
  );
}
