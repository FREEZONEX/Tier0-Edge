import { useEffect, useRef } from 'react';
import { Alert, Button, Checkbox, Progress, Space, Tag, Tooltip, Upload } from 'antd';
import { DocumentAttachment } from '@carbon/icons-react';
import type {
  NativeAppBundle,
  NativeAppGrant,
  NativeAppConfiguration,
  NativeAppMetadataChange,
  NativeAppMetadataChangeDetail,
} from '@/apis/core-api/native-app';
import { AuthButton } from '@/components/auth';
import HelpTooltip from '@/components/help-tooltip';
import ProModal from '@/components/pro-modal';
import ProTable from '@/components/pro-table';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import AppBundleUploadContent from './AppBundleUploadContent';
import NativeAppGrants from './NativeAppGrants';
import NativeAppConfigurationEditor from './NativeAppConfigurationEditor';
import styles from './NativeAppInstaller.module.scss';

interface NativeAppInstallerProps {
  open: boolean;
  bundle?: NativeAppBundle;
  configuration?: NativeAppConfiguration;
  onConfigurationChange: (configuration: NativeAppConfiguration) => void;
  onMediaBusyChange: (busy: boolean) => void;
  onError: (error: string) => void;
  file?: File;
  replacing: boolean;
  retainGrants: boolean;
  uploading: boolean;
  uploadPercent: number;
  submitting: boolean;
  busy: boolean;
  error: string;
  grants: NativeAppGrant[];
  skipInvalidRoles: boolean;
  renameRoles: string[];
  onClose: () => void;
  onUpload: (file: File) => void;
  onInstall: () => void;
  onSkipInvalidRoles: (skip: boolean) => void;
  onRenameRole: (key: string, rename: boolean) => void;
  onGrantsChange: (grants: NativeAppGrant[]) => void;
}

export default function NativeAppInstaller(props: NativeAppInstallerProps) {
  const {
    open,
    bundle,
    configuration,
    onConfigurationChange,
    onMediaBusyChange,
    onError,
    file,
    replacing,
    retainGrants,
    uploading,
    uploadPercent,
    submitting,
    busy,
    error,
    grants,
    skipInvalidRoles,
    renameRoles,
    onClose,
    onUpload,
    onInstall,
    onSkipInvalidRoles,
    onRenameRole,
    onGrantsChange,
  } = props;
  const t = useTranslate();
  const input = useRef<HTMLInputElement>(null);
  const errorAlert = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open || !error) return;
    const frame = window.requestAnimationFrame(() => {
      const alert = errorAlert.current;
      const wrapper = alert?.closest<HTMLElement>('.ant-modal-wrap');
      const body = alert?.closest<HTMLElement>('.ant-modal-body');
      if (
        !alert ||
        !wrapper ||
        !body ||
        !wrapper.getClientRects().length ||
        window.getComputedStyle(wrapper).visibility === 'hidden'
      )
        return;
      const top = body.scrollTop + alert.getBoundingClientRect().top - body.getBoundingClientRect().top - 8;
      body.scrollTo({ top: Math.max(0, top), behavior: 'smooth' });
    });
    return () => window.cancelAnimationFrame(frame);
  }, [open, error]);
  const collections = bundle?.cloudCollections?.collections || [];
  const records = collections.reduce((sum, item) => sum + item.exportedCount, 0);
  const submitLabel = replacing || bundle?.existingApp ? 'nativeApp.updateApp' : 'common.import';
  return (
    <ProModal
      width={bundle ? 760 : 560}
      className={styles.installer}
      fullScreenable={false}
      title={t(replacing ? 'nativeApp.update' : 'project.importApp')}
      open={open}
      onCancel={onClose}
      closable={!submitting}
      maskClosable={false}
      keyboard={!submitting}
      footer={
        <Space className={styles.actions}>
          <Button disabled={submitting} onClick={onClose}>
            {t('common.cancel')}
          </Button>
          <AuthButton
            auth={ButtonPermission['uns.appManage']}
            type="primary"
            loading={submitting}
            disabled={!bundle || !configuration?.name.trim() || busy || (bundle.invalidRoles && !skipInvalidRoles)}
            onClick={onInstall}
          >
            {t(submitLabel)}
          </AuthButton>
          <HelpTooltip title={t('nativeApp.trustHint')} />
        </Space>
      }
    >
      <div className={styles.content}>
        <input
          ref={input}
          type="file"
          accept=".zip"
          hidden
          disabled={busy}
          onChange={(event) => {
            const selected = event.currentTarget.files?.[0];
            event.currentTarget.value = '';
            if (selected && !busy) onUpload(selected);
          }}
        />
        {file ? (
          <div className={styles['package-file']}>
            <DocumentAttachment size={24} />
            <div className={styles['file-info']}>
              <span className={styles['file-name']} title={file.name}>
                {file.name}
              </span>
              <span className={styles['file-size']}>{(file.size / (1024 * 1024)).toFixed(1)} MB</span>
            </div>
            <Button type="link" disabled={busy} onClick={() => input.current?.click()}>
              {t('nativeApp.changePackage')}
            </Button>
          </div>
        ) : (
          <div
            onClick={() => {
              if (!busy) input.current?.click();
            }}
          >
            <Upload.Dragger
              className={styles.upload}
              accept=".zip"
              maxCount={1}
              multiple={false}
              showUploadList={false}
              disabled={busy}
              openFileDialogOnClick={false}
              beforeUpload={(selected) => {
                onUpload(selected);
                return false;
              }}
            >
              <AppBundleUploadContent />
              <Button
                disabled={busy}
                onClick={(event) => {
                  event.stopPropagation();
                  input.current?.click();
                }}
              >
                {t('nativeApp.chooseZip')}
              </Button>
            </Upload.Dragger>
          </div>
        )}
        {uploading && (
          <div className={styles.progress} role="status">
            <Progress percent={uploadPercent} size="small" />
            <span>{t(uploadPercent === 100 ? 'nativeApp.validating' : 'nativeApp.uploading')}</span>
          </div>
        )}
        {error && (
          <div ref={errorAlert}>
            <Alert type="error" showIcon message={error} />
          </div>
        )}
        {bundle && open && (
          <>
            {configuration && (
              <NativeAppConfigurationEditor
                bundle={bundle}
                file={file}
                value={configuration}
                disabled={busy}
                onChange={onConfigurationChange}
                onMediaBusyChange={onMediaBusyChange}
                onError={onError}
              />
            )}
            {bundle.existingApp && (
              <Alert
                type="info"
                showIcon
                message={t('nativeApp.updateNotice', {
                  name: bundle.existingApp.name,
                  version: bundle.existingApp.version,
                })}
              />
            )}
            {bundle.invalidRoles && (
              <Alert
                type="warning"
                showIcon
                message={t('nativeApp.invalidRoleFile')}
                description={
                  <Checkbox
                    checked={skipInvalidRoles}
                    disabled={busy}
                    onChange={(event) => onSkipInvalidRoles(event.target.checked)}
                  >
                    {t('nativeApp.skipInvalidRoles')}
                  </Checkbox>
                }
              />
            )}
            {!!bundle.rolePlan?.items.length && (
              <section className={styles.section}>
                <h4>{t('nativeApp.importRoles')}</h4>
                <div className={styles.roles}>
                  {bundle.rolePlan.items.map((role) => (
                    <div className={styles.role} key={role.role_key}>
                      <div className={styles['role-heading']}>
                        <Tooltip title={role.description || role.role_key}>
                          <span>{role.existingName || role.name}</span>
                        </Tooltip>
                        <Tag>{t(role.existingName ? 'nativeApp.meta.reuse' : 'nativeApp.meta.create')}</Tag>
                      </div>
                      {role.existingName && role.name !== role.existingName && (
                        <Checkbox
                          disabled={busy}
                          checked={renameRoles.includes(role.role_key)}
                          onChange={(event) => onRenameRole(role.role_key, event.target.checked)}
                        >
                          {t('nativeApp.renameRole', { name: role.name })}
                        </Checkbox>
                      )}
                    </div>
                  ))}
                </div>
              </section>
            )}
            {!!bundle.ignoredResources.length && (
              <Alert type="info" message={t('nativeApp.ignored', { resources: bundle.ignoredResources.join(', ') })} />
            )}
            {bundle.metadata || bundle.cloudCollections || bundle.metadataPlan ? (
              <section className={styles.section}>
                <div className={styles['section-heading']}>
                  <h4>{t('nativeApp.importData')}</h4>
                  <HelpTooltip title={t('nativeApp.metadataHint')} />
                  {!!collections.length && (
                    <span>{t('nativeApp.packageRecords', { collections: collections.length, records })}</span>
                  )}
                </div>
                {collections.some((item) => item.truncated) && (
                  <Alert type="warning" showIcon message={t('nativeApp.snapshotPartial')} />
                )}
                {!!bundle.metadataPlan?.length && (
                  <Space wrap size={[8, 8]}>
                    {(['create', 'reuse', 'update', 'retain'] as const).map((action) => {
                      const count = bundle.metadataPlan?.filter((item) => item.action === action).length || 0;
                      return count ? (
                        <Tag key={action}>
                          {t(`nativeApp.meta.${action}`)} · {count}
                        </Tag>
                      ) : null;
                    })}
                  </Space>
                )}
                <ProTable
                  size="small"
                  resizeable={false}
                  rowNavigationIndicator={false}
                  className={styles['resource-table']}
                  rowKey={(item) => `${item.kind}:${item.key}`}
                  pagination={false}
                  dataSource={bundle.metadataPlan || []}
                  columns={[
                    {
                      title: t('common.name'),
                      dataIndex: 'name',
                      width: '50%',
                      render: (name: string, item) => (
                        <div className={styles['resource-name']}>
                          <Tooltip title={item.alias}>
                            <span>{name}</span>
                          </Tooltip>
                          <Tag>{t(`nativeApp.meta.${item.action}`)}</Tag>
                        </div>
                      ),
                    },
                    {
                      title: t('nativeApp.planChanges'),
                      width: 190,
                      responsive: ['sm'],
                      render: (_, item) =>
                        item.action === 'update' && item.changes?.length
                          ? item.changes
                              .map((change: NativeAppMetadataChange) => t(`nativeApp.change.${change}`))
                              .join(', ')
                          : item.action === 'retain'
                            ? t('nativeApp.planRetainedHint')
                            : '—',
                    },
                    {
                      title: t('nativeApp.recordCount'),
                      width: 110,
                      responsive: ['sm'],
                      render: (_, item) =>
                        collections.find((collection) => collection.collectionId === item.key)?.exportedCount ?? '—',
                    },
                    {
                      title: t('nativeApp.permissions'),
                      dataIndex: 'permissions',
                      render: (permissions: string[]) =>
                        permissions.map((permission) => t(`nativeApp.${permission}`)).join(' / '),
                    },
                  ]}
                  expandable={{
                    rowExpandable: (item) => item.action === 'update' && !!item.changeDetails?.length,
                    expandedRowRender: (item) => (
                      <div className={styles['change-details']}>
                        {(item.changeDetails || []).map((detail: NativeAppMetadataChangeDetail) => (
                          <div className={styles['change-detail']} key={`${detail.kind}:${detail.path}`}>
                            <span className={styles['change-detail-kind']}>
                              {t(`nativeApp.change.${detail.kind}`, {}, detail.kind)}
                            </span>
                            <div className={styles['change-detail-values']}>
                              <div className={styles['change-detail-value']}>
                                <span>{t('nativeApp.changeDetailPath')}</span>
                                <code title={detail.path}>{detail.path}</code>
                              </div>
                              <div className={styles['change-detail-value']}>
                                <span>{t('nativeApp.changeDetailBefore')}</span>
                                <code title={detail.before}>{detail.before}</code>
                              </div>
                              <div className={styles['change-detail-value']}>
                                <span>{t('nativeApp.changeDetailAfter')}</span>
                                <code title={detail.after}>{detail.after}</code>
                              </div>
                            </div>
                          </div>
                        ))}
                      </div>
                    ),
                  }}
                />
                {bundle.metadataPlan?.some((item) => item.kind === 'source' || item.kind === 'stream') && (
                  <Alert type="info" showIcon message={t('nativeApp.importResourcesInactive')} />
                )}
              </section>
            ) : retainGrants ? (
              <p className={styles.hint}>{t('nativeApp.retainGrants')}</p>
            ) : (
              <NativeAppGrants value={grants} onChange={onGrantsChange} disabled={busy} />
            )}
          </>
        )}
      </div>
    </ProModal>
  );
}
