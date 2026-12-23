import { useId, useRef } from 'react';
import { Input, type InputRef } from 'antd';
import type { TextAreaRef } from 'antd/es/input/TextArea';
import { useTranslate } from '@/hooks';
import VariableMenu from './VariableMenu';
import { DEFAULT_TEMPLATES, templateIssue, type Sample, type TemplateField as Field } from './template';
import styles from './index.module.scss';

interface Props {
  field: Field;
  value?: string;
  sample: Sample;
  disabled?: boolean;
  onChange: (text: string) => void;
}

export default function TemplateField({ field, value = '', sample, disabled, onChange }: Props) {
  const t = useTranslate();
  const id = useId();
  const input = useRef<InputRef>(null);
  const area = useRef<TextAreaRef>(null);
  const title = field === 'titleTemplate';
  const issue = templateIssue(field, value);
  const props = {
    id,
    value,
    disabled,
    placeholder: DEFAULT_TEMPLATES[field],
    'aria-invalid': !!issue,
    'aria-describedby': issue ? id + '-issue' : undefined,
    status: issue ? ('error' as const) : undefined,
    onChange: (event: React.ChangeEvent<HTMLInputElement | HTMLTextAreaElement>) => onChange(event.target.value),
  };
  return (
    <div>
      <div className={styles.toolbar}>
        <label htmlFor={id}>{t('fleet.alarm.' + field)}</label>
        {!disabled && (
          <VariableMenu
            getInput={() => (title ? input.current?.input : area.current?.resizableTextArea?.textArea)}
            sample={sample}
            onChange={onChange}
          />
        )}
      </div>
      {title ? (
        <Input {...props} ref={input} />
      ) : (
        <Input.TextArea {...props} ref={area} autoSize={{ minRows: 6, maxRows: 12 }} />
      )}
      {issue && (
        <div id={id + '-issue'} role="alert" className={styles.issue}>
          {t(issue.key, { length: issue.length })}
        </div>
      )}
    </div>
  );
}
