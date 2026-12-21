import { useState, type ReactNode } from 'react';
import { Tag, Tooltip } from 'antd';
import { ChevronDown } from '@carbon/icons-react';
import type { Source } from '@/apis/core-api/source-stream';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import SourceCreateDialog from './SourceCreateDialog';
import SourcePicker, { SourcePickerList } from './SourcePicker';
import SourceProtocolIcon, { protocolIconId } from './SourceProtocolIcon';
import { sourceTypeLabelKey } from './source-types';
import styles from './stream-authoring-page.module.scss';

export default function StreamDraftSourceField({
  source,
  disabled,
  disabledReason,
  extra,
  hint,
  inline = false,
  onChange,
}: {
  source?: Source;
  disabled: boolean;
  disabledReason?: (source: Source) => string | undefined;
  extra?: ReactNode;
  hint?: ReactNode;
  inline?: boolean;
  onChange: (source: Source) => void;
}) {
  const t = useTranslate();
  const [dialog, setDialog] = useState<'pick' | 'create'>();
  const canCreate = !disabledReason && hasPermission(ButtonPermission['uns.sourceManage']);
  const select = (next: Source) => {
    setDialog(undefined);
    onChange(next);
  };
  const options = { onSelect: select, disabledReason, onCreate: canCreate ? () => setDialog('create') : undefined };
  const protocolLabel = source
    ? t(
        source.document.sourceType
          ? `SourceStream.vendorName.${source.document.sourceType}`
          : sourceTypeLabelKey(source.document)
      )
    : '';
  return (
    <>
      {source ? (
        <div className={inline ? styles['authoring-bar-inline'] : styles['authoring-bar']}>
          <div className={styles['authoring-bar-main']}>
            {inline ? (
              <Tooltip title={t('common.change')}>
                <button
                  type="button"
                  className={styles['source-pill']}
                  disabled={disabled}
                  aria-label={`${source.name} (${protocolLabel}) - ${t('common.change')}`}
                  onClick={() => setDialog('pick')}
                >
                  <SourceProtocolIcon small protocol={protocolIconId(source.document)} />
                  <strong title={source.name}>{source.name}</strong>
                  <Tag bordered={false} className={styles['protocol-tag']}>
                    {protocolLabel}
                  </Tag>
                  <ChevronDown size={14} className={styles['source-pill-caret']} />
                </button>
              </Tooltip>
            ) : (
              <div className={styles['selected-source-info']}>
                <SourceProtocolIcon protocol={protocolIconId(source.document)} />
                <span className={styles['source-kicker']}>{t('SourceStream.source')}</span>
                <strong>{source.name}</strong>
                <Tag bordered={false} className={styles['protocol-tag']}>
                  {protocolLabel}
                </Tag>
                <ComButton size="small" type="default" disabled={disabled} onClick={() => setDialog('pick')}>
                  {t('common.change')}
                </ComButton>
              </div>
            )}
            {extra && <div className={styles['authoring-bar-extra']}>{extra}</div>}
          </div>
          {hint && <div className={styles['authoring-bar-hint']}>{hint}</div>}
        </div>
      ) : inline ? (
        <ComButton size="small" disabled={disabled} onClick={() => setDialog('pick')}>
          {t('SourceStream.chooseSource')}
        </ComButton>
      ) : (
        <section className={styles['source-list']}>
          <h2>{t('SourceStream.chooseSource')}</h2>
          <SourcePickerList {...options} />
        </section>
      )}
      {dialog === 'pick' && <SourcePicker {...options} currentId={source?.id} onClose={() => setDialog(undefined)} />}
      {dialog === 'create' && canCreate && (
        <SourceCreateDialog open onClose={() => setDialog(source ? 'pick' : undefined)} onCreated={select} />
      )}
    </>
  );
}
