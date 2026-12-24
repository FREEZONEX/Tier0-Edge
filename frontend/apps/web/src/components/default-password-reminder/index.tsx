import { mcpPrefix } from '@/utils/mcp-page';
import { type ReactNode, useMemo, useState } from 'react';
import { App, Form, Modal, Typography, theme } from 'antd';
import { isLocalEdgeDesktop } from '@/utils/product-edition';
import { useTranslate } from '@/hooks';
import { userResetPwd } from '@/apis/core-api/user-manage';
import { updateForUserInfo, useBaseStore } from '@/stores/base';
import { useLocation } from 'react-router';
import { getSessionHint } from '@/utils/auth';
import ChangePasswordFields from '@/components/change-password-fields';
import { logout } from '@/utils/logout';
import { LOGIN_URL } from '@/common-types/constans';
import { ForegroundDialogContext } from '@/contexts/foreground-dialog-context';

const tokenFingerprint = (token?: string) => {
  let hash = 5381;
  const value = token || '';
  for (let index = 0; index < value.length; index += 1) {
    hash = (hash * 33) ^ value.charCodeAt(index);
  }
  return (hash >>> 0).toString(36);
};

const suppressKey = (userId?: string, token?: string) =>
  userId && token ? `tier0.defaultPassword.suppress:${userId}:${tokenFingerprint(token)}` : '';

const isSuppressed = (key: string) => {
  if (!key) return false;
  try {
    return window.sessionStorage.getItem(key) === '1';
  } catch {
    return false;
  }
};

const suppressForCurrentSession = (key: string) => {
  if (!key) return;
  try {
    window.sessionStorage.setItem(key, '1');
  } catch {
    // Ignore storage failures in strict privacy modes.
  }
};

const DefaultPasswordReminder = ({ children }: { children?: ReactNode }) => {
  const { pathname, search } = useLocation();
  const localDesktop = useBaseStore((state) => isLocalEdgeDesktop(state.systemInfo));
  const isMcpAuthorization =
    pathname === '/mcp-authorize' ||
    (pathname === LOGIN_URL &&
      new URLSearchParams(search).get('redirectUri')?.split(/[?#]/)[0] === mcpPrefix + '/mcp-authorize');
  const formatMessage = useTranslate();
  const { message } = App.useApp();
  const [form] = Form.useForm();
  const currentUserInfo = useBaseStore((state) => state.currentUserInfo);
  const [dismissedKey, setDismissedKey] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const { token: themeToken } = theme.useToken();
  const token = getSessionHint();
  const storageKey = useMemo(() => suppressKey(currentUserInfo?.sub, token), [currentUserInfo?.sub, token]);

  // Derive this before child dialogs mount, rather than opening in a later effect.
  const open = Boolean(
    !localDesktop &&
    !isMcpAuthorization &&
    currentUserInfo?.forceChangePassword &&
    storageKey &&
    dismissedKey !== storageKey &&
    !isSuppressed(storageKey)
  );

  const handleLater = () => {
    suppressForCurrentSession(storageKey);
    setDismissedKey(storageKey);
    form.resetFields();
  };

  const handleSubmit = async () => {
    const values = await form.validateFields();
    setSubmitting(true);
    try {
      await userResetPwd({
        oldPassword: values.oldPassword,
        newPassword: values.password,
      });
      message.success(formatMessage('common.settingSuccess'));
      updateForUserInfo({ forceChangePassword: false });
      setDismissedKey(storageKey);
      form.resetFields();
      await logout(useBaseStore.getState().systemInfo?.loginPath);
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <ForegroundDialogContext.Provider value={open}>
      {children}
      <Modal
        open={open}
        zIndex={themeToken.zIndexPopupBase + 200}
        title={formatMessage('account.passwordResetTitle')}
        onCancel={handleLater}
        onOk={handleSubmit}
        okText={formatMessage('account.changePasswordNow')}
        cancelText={formatMessage('common.later')}
        confirmLoading={submitting}
        destroyOnHidden
      >
        <Typography.Paragraph>{formatMessage('account.passwordResetDesc')}</Typography.Paragraph>
        <Form name="passwordResetReminder" form={form} layout="vertical">
          <ChangePasswordFields />
        </Form>
      </Modal>
    </ForegroundDialogContext.Provider>
  );
};

export default DefaultPasswordReminder;
