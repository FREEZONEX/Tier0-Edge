import { useState } from 'react';
import { Button, Radio, Space } from 'antd';
import type { AlarmConnectorMessage } from '@/apis/core-api/fleet-alarms';
import HelpTooltip from '@/components/help-tooltip';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import TemplateField from './TemplateField';
import { alarmExample, DEFAULT_TEMPLATES, invalidMessage, previewMessage } from './template';
import styles from './index.module.scss';

interface Props {
  value: AlarmConnectorMessage;
  disabled?: boolean;
  onChange: (template: AlarmConnectorMessage) => void;
}

export default function ConnectorMessage({ value, disabled, onChange }: Props) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const [editing, setEditing] = useState(false);
  const custom = !!(value.titleTemplate || value.messageTemplate);
  return (
    <>
      <div className={styles.mode}>
        <span>
          {t('connectorMessage')}
          <HelpTooltip title={t('connectorMessageHelp')} trigger={['hover', 'focus', 'click']} />
        </span>
        <div className={styles.actions}>
          <Radio.Group
            aria-label={t('connectorMessage')}
            disabled={disabled}
            value={custom}
            onChange={(event) => (event.target.value ? setEditing(true) : onChange({}))}
          >
            <Radio value={false}>{t('defaultMessage')}</Radio>
            <Radio value={true}>{common('custom')}</Radio>
          </Radio.Group>
          {custom && (
            <Button htmlType="button" size="small" disabled={false} onClick={() => setEditing(true)}>
              {t(disabled ? 'viewTemplate' : 'editTemplate')}
            </Button>
          )}
        </div>
      </div>
      {editing && (
        <MessageDialog
          value={custom ? value : DEFAULT_TEMPLATES}
          onChange={onChange}
          disabled={disabled}
          onClose={() => setEditing(false)}
        />
      )}
    </>
  );
}

function MessageDialog({ value, disabled, onChange, onClose }: Props & { onClose: () => void }) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const [draft, setDraft] = useState<AlarmConnectorMessage>(() => ({
    titleTemplate: value.titleTemplate,
    messageTemplate: value.messageTemplate,
  }));
  const sample = alarmExample(t);
  const preview = !invalidMessage(draft) && previewMessage(draft, sample);
  const apply = () => {
    if (disabled || !preview) return;
    onChange(draft);
    onClose();
  };

  return (
    <ProModal
      open
      width={900}
      className={styles.modal}
      title={t('connectorTemplate')}
      draggable={false}
      fullScreenable={false}
      maskClosable={false}
      onCancel={onClose}
      footer={
        <Space>
          <Button htmlType="button" disabled={false} onClick={onClose}>
            {common(disabled ? 'close' : 'cancel')}
          </Button>
          {!disabled && (
            <Button htmlType="button" type="primary" disabled={!preview} onClick={apply}>
              {t('applyTemplate')}
            </Button>
          )}
        </Space>
      }
    >
      <div className={styles.layout}>
        <div className={styles.fields}>
          {(['titleTemplate', 'messageTemplate'] as const).map((field) => (
            <TemplateField
              key={field}
              field={field}
              value={draft[field]}
              disabled={disabled}
              sample={sample}
              onChange={(text) => setDraft({ ...draft, [field]: text })}
            />
          ))}
        </div>
        <aside>
          <div className={styles['preview-title']}>
            {t('messagePreview')} <span>{t('alarmExample')}</span>
          </div>
          {preview ? (
            <div className={styles.preview}>
              <strong>{preview.title}</strong>
              <div>{preview.content}</div>
            </div>
          ) : (
            <div className={styles.preview}>—</div>
          )}
          <div className={styles.hint}>{t('alarmFieldsHint')}</div>
        </aside>
      </div>
    </ProModal>
  );
}
