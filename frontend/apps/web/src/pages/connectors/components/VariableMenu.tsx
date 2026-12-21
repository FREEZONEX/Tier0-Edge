import { type FC } from 'react';
import { ChevronDown } from '@carbon/icons-react';
import { Dropdown, Form } from 'antd';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { insertVariable, VARIABLES, type EditorValues } from './webhook';

type Props = {
  name: 'titleTemplate' | 'messageTemplate' | 'bodyTemplate';
  getInput: () => HTMLInputElement | HTMLTextAreaElement | null | undefined;
};

const items = VARIABLES.map((key) => ({ key, label: '{{' + key + '}}' }));
const VariableMenu: FC<Props> = ({ name, getInput }) => {
  const form = Form.useFormInstance<EditorValues>();
  const t = useTranslate();
  const insert = ({ key }: { key: string }) => {
    const input = getInput();
    if (!input) return;
    const start = input.selectionStart ?? input.value.length;
    const end = input.selectionEnd ?? start;
    const token = '{{' + key + '}}';
    const { text, cursor } =
      name === 'bodyTemplate'
        ? insertVariable(input.value, key, start, end)
        : { text: input.value.slice(0, start) + token + input.value.slice(end), cursor: start + token.length };
    form.setFieldValue(['config', name], text);
    void form.validateFields([['config', name]]).catch(() => undefined);
    requestAnimationFrame(() => {
      input.focus();
      input.setSelectionRange(cursor, cursor);
    });
  };
  return (
    <Dropdown trigger={['click']} menu={{ items, onClick: insert }}>
      <ComButton size="small" type="text">
        {t('connector.insertVariable')} <ChevronDown size={16} />
      </ComButton>
    </Dropdown>
  );
};

export default VariableMenu;
