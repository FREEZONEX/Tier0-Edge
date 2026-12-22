import { type FC, type KeyboardEventHandler, useState } from 'react';
import { ChevronDown } from '@carbon/icons-react';
import { Dropdown, type MenuProps } from 'antd';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { ALARM_VARIABLES, MESSAGE_VARIABLES, type Sample, type Variable } from './template';
import styles from './index.module.scss';

type Props = {
  sample: Sample;
  onChange: (next: string) => void;
  getInput: () => HTMLInputElement | HTMLTextAreaElement | null | undefined;
};

const VariableMenu: FC<Props> = ({ sample, getInput, onChange }) => {
  const t = useTranslate('fleet.alarm');
  const [open, setOpen] = useState(false);
  const hints: Partial<Record<Variable, string>> = {
    deviceName: t('deviceHint'),
    threshold: t('thresholdHint'),
    value: t('valueHint'),
    severity: t('severityHint'),
  };
  const variable = (key: Variable) => ({
    key,
    label: (
      <div className={styles.variable}>
        <strong>{t('variable.' + key)}</strong>
        <code>{'{{' + key + '}}'}</code>
        <span className={styles.example} title={[sample[key], hints[key]].filter(Boolean).join(' · ')}>
          {sample[key]}
          {hints[key] && <span>{' · ' + hints[key]}</span>}
        </span>
      </div>
    ),
  });
  const items: MenuProps['items'] = [
    { type: 'group', label: t('alarmVariables'), children: ALARM_VARIABLES.map(variable) },
    { type: 'group', label: t('commonVariables'), children: MESSAGE_VARIABLES.map(variable) },
  ];
  const onKeyDown: KeyboardEventHandler<HTMLElement> = (event) => {
    if (!open || event.key !== 'Escape') return;
    event.stopPropagation();
    setOpen(false);
    getInput()?.focus();
  };
  const insert = ({ key }: { key: string }) => {
    const input = getInput();
    if (!input) return;
    const start = input.selectionStart ?? input.value.length;
    const end = input.selectionEnd ?? start;
    const token = '{{' + key + '}}';
    const cursor = start + token.length;
    onChange(input.value.slice(0, start) + token + input.value.slice(end));
    requestAnimationFrame(() => {
      input.focus();
      input.setSelectionRange(cursor, cursor);
    });
  };
  return (
    <Dropdown
      trigger={['click']}
      open={open}
      onOpenChange={setOpen}
      autoFocus
      destroyOnHidden
      placement="bottomRight"
      align={{ overflow: { shiftX: true, adjustY: true } }}
      menu={{
        items,
        onClick: insert,
        onKeyDown,
        onFocus: (event) => {
          if (!event.currentTarget.contains(event.relatedTarget)) event.currentTarget.scrollTop = 0;
        },
        className: styles.variables,
      }}
    >
      <ComButton size="small" type="text" onKeyDown={onKeyDown}>
        {t('insertVariable')} <ChevronDown size={16} />
      </ComButton>
    </Dropdown>
  );
};

export default VariableMenu;
