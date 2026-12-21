import { Form, Input } from 'antd';
import { useTranslate } from '@/hooks';
import { changePasswordRules } from '@/utils/user-password';

export default function ChangePasswordFields({ disabled }: { disabled?: boolean }) {
  const t = useTranslate();
  const rules = changePasswordRules(t);

  return (
    <>
      <Form.Item label={t('account.oldPassWord')} name="oldPassword" rules={rules.oldPassword}>
        <Input.Password
          placeholder={t('account.oldPasswordPlaceholder', undefined, t('account.oldPassWord'))}
          autoComplete="current-password"
          disabled={disabled}
        />
      </Form.Item>
      <Form.Item
        label={t('account.newpassWord')}
        name="password"
        dependencies={['oldPassword']}
        validateFirst
        rules={rules.password}
      >
        <Input.Password
          placeholder={t('account.newPasswordPlaceholder', undefined, t('appGui.password'))}
          autoComplete="new-password"
          disabled={disabled}
        />
      </Form.Item>
      <Form.Item
        label={t('account.confirmpassWord')}
        name="confirm_password"
        dependencies={['password']}
        validateFirst
        rules={rules.confirmPassword}
      >
        <Input.Password
          placeholder={t('account.confirmPasswordPlaceholder', undefined, t('appGui.password'))}
          autoComplete="new-password"
          disabled={disabled}
        />
      </Form.Item>
    </>
  );
}
