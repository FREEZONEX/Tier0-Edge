import { useCallback, useEffect, useState } from 'react';
import { Alert, App, Empty, Space, Tag } from 'antd';
import { Add, Edit, TrashCan } from '@carbon/icons-react';
import { ComContent, ComLayout, ProTable } from '@/components';
import ComButton from '@/components/com-button';
import { openConfirmModal } from '@/components/confirm-modal';
import { useTranslate } from '@/hooks';
import {
  deleteIdentityProvider,
  listIdentityProviders,
  type IdentityProvider,
} from '@/apis/core-api/identity-provider';
import ProviderEditor from './components/ProviderEditor';
import styles from './index.module.scss';

const permission = 'IdentityProvider.manage';
const guideKeys = ['identityProvider.guideConnect', 'identityProvider.guidePolicy', 'identityProvider.guideEnable'];
const IdentityProviders = () => {
  const t = useTranslate();
  const { modal } = App.useApp();
  const [rows, setRows] = useState<IdentityProvider[]>([]);
  const [enabled, setEnabled] = useState(true);
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);
  const [editor, setEditor] = useState<{ provider?: IdentityProvider; tab: number }>();
  const acceptList = useCallback((result: { list: IdentityProvider[]; enabled: boolean }) => {
    setRows(result.list);
    setEnabled(result.enabled);
    setFailed(false);
  }, []);
  const load = async () => {
    setLoading(true);
    try {
      acceptList(await listIdentityProviders());
    } catch {
      setFailed(true);
    } finally {
      setLoading(false);
    }
  };
  useEffect(() => {
    let active = true;
    void listIdentityProviders()
      .then((result) => {
        if (active) acceptList(result);
      })
      .catch(() => {
        if (active) setFailed(true);
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [acceptList]);
  const onSaved = (provider: IdentityProvider) =>
    setRows((previous) =>
      [...previous.filter((row) => row.id !== provider.id), provider].sort((a, b) => a.name.localeCompare(b.name))
    );
  const remove = (row: IdentityProvider) =>
    openConfirmModal(modal, {
      title: t('identityProvider.deleteTitle'),
      content: t('identityProvider.deleteHelp', { name: row.name }),
      okText: t('common.delete'),
      cancelText: t('common.cancel'),
      danger: true,
      onOk: async () => {
        await deleteIdentityProvider(row.id);
        setRows((previous) => previous.filter((item) => item.id !== row.id));
      },
    });
  return (
    <ComLayout loading={loading}>
      <ComContent
        title={t('identityProvider.title')}
        mustHasBack={false}
        extra={
          <ComButton auth={permission} type="primary" icon={<Add size={16} />} onClick={() => setEditor({ tab: 0 })}>
            {t('identityProvider.add')}
          </ComButton>
        }
      >
        <div className={styles.page}>
          <div className={styles['page-intro']}>
            <p>{t('identityProvider.pageIntro')}</p>
            <ol className={styles['setup-guide']}>
              {guideKeys.map((key, index) => (
                <li key={key}>
                  <span className={styles['step-number']}>{index + 1}</span>
                  {t(key)}
                </li>
              ))}
            </ol>
          </div>
          {!enabled && <Alert type="warning" showIcon message={t('identityProvider.globalDisabled')} />}
          {failed ? (
            <Alert
              type="error"
              showIcon
              message={t('identityProvider.loadFailed')}
              action={<ComButton onClick={load}>{t('identityProvider.retry')}</ComButton>}
            />
          ) : (
            <ProTable
              rowKey="id"
              dataSource={rows}
              pagination={false}
              locale={{
                emptyText: <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('identityProvider.empty')} />,
              }}
              columns={[
                { title: t('identityProvider.displayName'), dataIndex: 'name', ellipsis: true },
                { title: t('identityProvider.issuer'), dataIndex: 'issuer', ellipsis: true },
                {
                  title: t('identityProvider.status'),
                  dataIndex: 'enabled',
                  width: 120,
                  render: (value: boolean) => <Tag>{t(value ? 'identityProvider.on' : 'identityProvider.off')}</Tag>,
                },
                {
                  title: t('identityProvider.firstLogin'),
                  dataIndex: 'allowRegistration',
                  width: 170,
                  render: (value: boolean) => t(value ? 'identityProvider.allowCreate' : 'identityProvider.linkOnly'),
                },
                {
                  title: t('common.operation'),
                  width: 190,
                  render: (_: unknown, row: IdentityProvider) => (
                    <Space size={4}>
                      <ComButton
                        auth={permission}
                        type="link"
                        icon={<Edit size={16} />}
                        onClick={() => setEditor({ provider: row, tab: row.enabled ? 0 : 2 })}
                      >
                        {t(row.enabled ? 'identityProvider.configure' : 'identityProvider.resume')}
                      </ComButton>
                      <ComButton
                        auth={permission}
                        type="text"
                        danger
                        icon={<TrashCan size={16} />}
                        aria-label={t('common.delete')}
                        title={t('common.delete')}
                        onClick={() => remove(row)}
                      />
                    </Space>
                  ),
                },
              ]}
            />
          )}
        </div>
      </ComContent>
      {editor && (
        <ProviderEditor
          initial={editor.provider}
          initialTab={editor.tab}
          globalEnabled={enabled}
          onSaved={onSaved}
          onClose={() => setEditor(undefined)}
        />
      )}
    </ComLayout>
  );
};
export default IdentityProviders;
