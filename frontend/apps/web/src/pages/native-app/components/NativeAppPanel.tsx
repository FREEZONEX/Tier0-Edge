import { cloneElement, type ReactElement, useCallback, useEffect, useRef, useState } from 'react';
import { Alert, App, Button, Dropdown, Flex, Space, Spin, Steps } from 'antd';
import { useSearchParams } from 'react-router';
import Drawer from '@/components/com-drawer';
import { ArrowLeft, ChevronDown, Plus, Settings, Trash2 } from 'lucide-react';
import ComLayout from '@/components/com-layout';
import ComContent from '@/components/com-layout/ComContent';
import NativeAppCatalog from './NativeAppCatalog';
import NativeAppOverview from './NativeAppOverview';
import NativeAppInstaller from './NativeAppInstaller';
import { Renew } from '@carbon/icons-react';
import { v4 as uuid } from 'uuid';
import {
  actOnNativeApp,
  getNativeAppJob,
  getNativeAppConfiguration,
  getNativeAppLogs,
  nativeAppErrorMessage,
  nativeAppAccessError,
  nativeAppOpenUrl,
  normalizeNativeAppAccess,
  installNativeApp,
  listNativeApps,
  trashNativeApp,
  purgeNativeApp,
  getNativeAppTrashImpact,
  previewNativeApp,
  uploadNativeApp,
  type NativeAppBundle,
  type NativeAppConfiguration,
  type NativeAppAction,
  type NativeAppGrant,
  type NativeAppInstallation,
  type NativeAppJob,
} from '@/apis/core-api/native-app';
import { openConfirmModal } from '@/components/confirm-modal';
import { useNativeAppRoleAccess } from '@/hooks/use-native-app-roles';
import { recordAppWork } from '@/apis/core-api/home';
import { useActivate } from '@/contexts/tabs-lifecycle-context';
import { useTranslate } from '@/hooks';
import { readAppBundleContents } from '@/utils/app-bundle-meta';
import { useBaseStore } from '@/stores/base';
import AppEditor, { type AppEditorState } from './AppEditor';
import AppRoleCards from './AppRoleCards';
import { savedSecretStatus } from '../environment';
import styles from './NativeAppPanel.module.scss';

const stages = ['queued', 'preparing', 'extracting', 'building', 'starting', 'ready'];
const terminal = (job: NativeAppJob) => ['succeeded', 'failed', 'canceled'].includes(job.status);

export default function NativeAppPanel({ launchpad = false }: { launchpad?: boolean }) {
  const t = useTranslate();
  const { message, modal } = App.useApp();
  const [params, setParams] = useSearchParams();
  const userId = useBaseStore((state) => state.currentUserInfo?.sub);
  const jobStorageKey = userId ? `nativeApp.job.${userId}` : '';
  const [catalog, setCatalog] = useState<{ archived: boolean; items: NativeAppInstallation[] }>();
  const [showInstaller, setShowInstaller] = useState(false);
  const [view, setView] = useState(launchpad ? 'card' : 'list');
  const [search, setSearch] = useState('');
  const [sort, setSort] = useState<'updated' | 'name'>('updated');
  const [editor, setEditor] = useState<AppEditorState>();
  const [skipInvalidRoles, setSkipInvalidRoles] = useState(false);
  const [renameRoles, setRenameRoles] = useState<string[]>([]);
  const listRequest = useRef(0);
  const [loading, setLoading] = useState(true);
  const [listError, setListError] = useState(false);
  const [operationError, setOperationError] = useState('');
  const [uploading, setUploading] = useState(false);
  const [uploadPercent, setUploadPercent] = useState(0);
  const [bundle, setBundle] = useState<NativeAppBundle>();
  const [fileId, setFileId] = useState('');
  const [packageFile, setPackageFile] = useState<File>();
  const [configuration, setConfiguration] = useState<NativeAppConfiguration>();
  const savedEnvironment = useRef<NativeAppConfiguration['environment']>([]);
  const [mediaBusy, setMediaBusy] = useState(false);
  const [replace, setReplace] = useState<NativeAppInstallation>();
  const [grants, setGrants] = useState<NativeAppGrant[]>([]);
  const [submitting, setSubmitting] = useState(false);
  const [job, setJob] = useState<NativeAppJob>();
  const [jobId, setJobId] = useState('');
  const submittedJob = useRef<string>();
  const [jobError, setJobError] = useState(false);
  const [busyApp, setBusyApp] = useState('');
  const [logApp, setLogApp] = useState<NativeAppInstallation>();
  const detailId = launchpad ? null : params.get('appId');
  const [logs, setLogs] = useState('');
  const [logsBusy, setLogsBusy] = useState(false);
  const [logsError, setLogsError] = useState(false);
  const abortUpload = useRef<AbortController>();
  const logRequest = useRef(0);
  const installKey = useRef(uuid());
  const mounted = useRef(true);
  const managementAccess = useNativeAppRoleAccess();
  const canManage = !launchpad && managementAccess;
  const archived = canManage && !detailId && params.get('view') === 'trash';
  const apps = catalog?.archived === archived ? catalog.items : [];
  const rolesAppId = canManage ? params.get('rolesApp') : null;
  const installing = !!jobId && (!job || !terminal(job));
  const busy = uploading || mediaBusy || submitting || installing;
  const retainGrants = !!(replace && replace.status !== 'notInstalled') || !!bundle?.existingApp;
  const openInstaller = (target?: NativeAppInstallation) => {
    setReplace(target);
    setRenameRoles([]);
    setBundle(undefined);
    setFileId('');
    setPackageFile(undefined);
    setConfiguration(undefined);
    setMediaBusy(false);
    setGrants([]);
    setOperationError('');
    installKey.current = uuid();
    setShowInstaller(true);
  };
  const detail = apps.find((app) => app.appId === detailId);
  const visitedId =
    canManage && !listError ? detail?.appId || apps.find((app) => app.appId === rolesAppId)?.appId : undefined;
  useEffect(() => {
    if (userId && visitedId) recordAppWork(visitedId, 'visit');
  }, [userId, visitedId]);
  useActivate(() => {
    if (userId && visitedId) recordAppWork(visitedId, 'visit');
  });
  const listParams = new URLSearchParams(params);
  listParams.delete('appId');
  listParams.delete('tab');
  const openDetail = (app: NativeAppInstallation, tab: string) => {
    const next = new URLSearchParams(listParams);
    next.set('appId', app.appId);
    next.delete('view');
    if (tab !== 'overview') next.set('tab', tab);
    setParams(next);
  };

  const openRoles = (app: NativeAppInstallation) => openDetail(app, 'roles');
  const section = canManage && params.get('tab') === 'roles' ? 'roles' : 'overview';
  const sections = [
    { key: 'overview', label: t('settings.basicInfo') },
    ...(canManage ? [{ key: 'roles', label: t('project.tabRoles') }] : []),
  ];
  const changeArchive = (next: boolean) => {
    const target = new URLSearchParams(listParams);
    if (next) target.set('view', 'trash');
    else target.delete('view');
    setParams(target);
  };
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      abortUpload.current?.abort();
    };
  }, []);
  const load = useCallback(async () => {
    const request = ++listRequest.current;
    setLoading(true);
    try {
      const result = await listNativeApps(archived && canManage, launchpad);
      if (mounted.current && request === listRequest.current) {
        setCatalog({ archived, items: result.items });
        setListError(false);
      }
    } catch {
      if (mounted.current && request === listRequest.current) setListError(true);
    } finally {
      if (mounted.current && request === listRequest.current) setLoading(false);
    }
  }, [archived, canManage, launchpad]);
  useEffect(() => {
    void load();
    const timer = window.setInterval(() => void load(), 15000);
    return () => window.clearInterval(timer);
  }, [load]);
  useEffect(() => {
    if (!canManage || !jobStorageKey) return;
    try {
      const saved = sessionStorage.getItem(jobStorageKey);
      if (saved && /^[a-f0-9]{64}$/.test(saved)) setJobId(saved);
    } catch {
      // 无法持久化浏览器会话时，安装仍在后端继续，列表可查看状态。
    }
  }, [canManage, jobStorageKey]);
  // 请求超时保留同一幂等键；重试不会启动第二个安装任务。
  useEffect(() => {
    if (!canManage || !jobId) return;
    let active = true;
    let timer: number;
    const poll = async () => {
      try {
        const result = await getNativeAppJob(jobId);
        if (!active) return;
        setJob(result);
        setJobError(false);
        if (terminal(result)) {
          if (result.status === 'succeeded' && result.appId && submittedJob.current === jobId) {
            submittedJob.current = undefined;
            recordAppWork(result.appId, 'activity');
          }
          void load();
          return;
        }
      } catch {
        if (!active) return;
        setJobError(true);
      }
      timer = window.setTimeout(() => void poll(), 2000);
    };
    void poll();
    return () => {
      active = false;
      window.clearTimeout(timer);
    };
  }, [canManage, jobId, load]);
  const upload = async (file: File) => {
    if (!file.name.toLowerCase().endsWith('.zip') || file.size > 500 * 1024 * 1024) {
      setBundle(undefined);
      setFileId('');
      setPackageFile(undefined);
      setConfiguration(undefined);
      setOperationError(t('nativeApp.zipRequired'));
      return;
    }
    const controller = new AbortController();
    abortUpload.current?.abort();
    abortUpload.current = controller;
    setPackageFile(file);
    setConfiguration(undefined);
    setMediaBusy(false);
    setGrants([]);
    setUploading(true);
    setUploadPercent(0);
    setOperationError('');
    setBundle(undefined);
    setFileId('');
    installKey.current = uuid();
    try {
      const result = await uploadNativeApp(file, controller.signal, (percent) => {
        if (abortUpload.current === controller && !controller.signal.aborted) setUploadPercent(percent);
      });
      if (controller.signal.aborted) return;
      if (!result?.filePath) throw new Error(t('nativeApp.uploadFailed'));
      const preview = await previewNativeApp(result.filePath);
      let nextConfiguration = preview.configuration || {
        accessMode: preview.capabilities?.access?.defaultMode || 'path',
        port: 0,
        domains: [],
        name: preview.name,
        description: preview.description || '',
        iconAssetId: '',
        coverAssetId: '',
        environment: [],
      };
      const existingId = replace?.status !== 'notInstalled' ? replace?.appId || preview.existingApp?.appId : undefined;
      // 同源预检已合并已安装应用的部署设置和新包信息，再读旧配置会覆盖新名称。
      const sameApp = preview.existingApp?.appId === existingId;
      if (existingId && (!sameApp || !preview.configuration)) {
        const saved = await getNativeAppConfiguration(existingId);
        nextConfiguration = {
          ...saved.configuration,
          accessMode: saved.configuration.accessMode || 'path',
          port: saved.configuration.port || 0,
          domains: saved.configuration.domains || [],
          ...(sameApp ? { name: preview.name, description: preview.description || '' } : {}),
        };
        preview.capabilities = saved.capabilities;
      }
      if (!mounted.current || controller.signal.aborted) return;
      setSkipInvalidRoles(false);
      setRenameRoles([]);
      setFileId(result.filePath);
      setBundle(preview);
      savedEnvironment.current = nextConfiguration.environment;
      setConfiguration(nextConfiguration);
    } catch (error) {
      if (mounted.current && !controller.signal.aborted) {
        const failure = nativeAppErrorMessage(error, 'nativeApp.uploadFailed', t);
        setOperationError(failure);
      }
    } finally {
      if (mounted.current && abortUpload.current === controller) setUploading(false);
    }
  };
  const install = async () => {
    if (!fileId || !configuration) return;
    const accessError = nativeAppAccessError(configuration, bundle?.capabilities);
    if (accessError) {
      setOperationError(t(accessError));
      return;
    }
    if (!configuration.name.trim()) {
      setOperationError(t('nativeApp.nameRequired'));
      return;
    }
    const invalidEnvironment = configuration.environment.some(
      (variable) => !/^[A-Za-z_][A-Za-z0-9_]*$/.test(variable.key.trim())
    );
    const duplicateEnvironment = ['build', 'runtime'].some((scope) => {
      const keys = configuration.environment
        .filter((variable) => variable.scope === scope || variable.scope === 'both')
        .map((variable) => variable.key.trim());
      return new Set(keys).size !== keys.length;
    });
    if (invalidEnvironment || duplicateEnvironment) {
      setOperationError(t('nativeApp.invalidEnvironment'));
      return;
    }
    if (
      configuration.environment.some(
        (item) => savedSecretStatus(savedEnvironment.current, configuration.environment, item) === 'moved'
      )
    ) {
      setOperationError(t('nativeApp.secretScopeChanged'));
      return;
    }
    const aliases = grants.map((grant) => grant.alias.trim());
    if (
      !retainGrants &&
      !bundle?.metadata &&
      !bundle?.cloudCollections &&
      (grants.some((grant) => !grant.alias.trim() || !grant.collectionId || !grant.permissions.length) ||
        new Set(aliases).size !== aliases.length)
    ) {
      setOperationError(t('nativeApp.invalidGrants'));
      return;
    }
    setSubmitting(true);
    setOperationError('');
    try {
      if (bundle?.rolePlan || bundle?.collectionPlanDigest) {
        const latest = await previewNativeApp(fileId);
        const rolePlanChanged = !!bundle.rolePlan && latest.rolePlan?.digest !== bundle.rolePlan.digest;
        const collectionPlanChanged = latest.collectionPlanDigest !== bundle.collectionPlanDigest;
        if (rolePlanChanged || collectionPlanChanged) {
          setBundle(latest);
          setRenameRoles([]);
          setOperationError(
            collectionPlanChanged ? t('nativeApp.collectionPlanChanged') : t('nativeApp.rolePlanChanged')
          );
          return;
        }
      }
      let resolvedConfiguration = configuration;
      if (packageFile && (!configuration.iconAssetId || !configuration.coverAssetId)) {
        let contents: Awaited<ReturnType<typeof readAppBundleContents>> | undefined;
        try {
          contents = await readAppBundleContents(packageFile);
        } catch {
          contents = undefined;
        }
        if (contents) {
          for (const kind of ['icon', 'cover'] as const) {
            const field = kind === 'icon' ? 'iconAssetId' : 'coverAssetId';
            const image = contents[kind];
            if (!resolvedConfiguration[field] && image) {
              const extension = image.type === 'image/jpeg' ? 'jpg' : 'png';
              const uploaded = await uploadNativeApp(
                new File([image], `app-${kind}.${extension}`, { type: image.type || 'image/png' }),
                new AbortController().signal,
                () => undefined
              );
              if (!uploaded?.filePath) throw new Error(t('nativeApp.uploadFailed'));
              resolvedConfiguration = { ...resolvedConfiguration, [field]: uploaded.filePath };
              setConfiguration(resolvedConfiguration);
            }
          }
        }
      }
      const result = await installNativeApp({
        fileId,
        configuration: {
          ...normalizeNativeAppAccess(resolvedConfiguration),
          name: configuration.name.trim(),
          environment: configuration.environment.map((variable) => ({ ...variable, key: variable.key.trim() })),
        },
        appId: replace?.appId || bundle?.existingApp?.appId,
        idempotencyKey: installKey.current,
        skipInvalidRoles,
        rolePlanDigest: bundle?.rolePlan?.digest,
        collectionPlanDigest: bundle?.collectionPlanDigest,
        renameRoleKeys: renameRoles,
        collections:
          retainGrants || bundle?.metadata || bundle?.cloudCollections
            ? []
            : grants.map((grant) => ({ ...grant, alias: grant.alias.trim() })),
      });
      if (!mounted.current) return;
      setJob(undefined);
      submittedJob.current = result.jobId;
      setJobId(result.jobId);
      setShowInstaller(false);
      try {
        if (jobStorageKey) sessionStorage.setItem(jobStorageKey, result.jobId);
      } catch {
        // 浏览器存储不可用不影响已经受理的安装任务。
      }
      setBundle(undefined);
      setFileId('');
      setPackageFile(undefined);
      setConfiguration(undefined);
      setMediaBusy(false);
      setReplace(undefined);
      setGrants([]);
    } catch (error) {
      if (mounted.current) {
        const failure = nativeAppErrorMessage(error, 'nativeApp.installFailed', t);
        setOperationError(failure);
      }
    } finally {
      if (mounted.current) setSubmitting(false);
    }
  };
  const action = async (app: NativeAppInstallation, name: NativeAppAction) => {
    setBusyApp(app.appId);
    try {
      await actOnNativeApp(app.appId, name);
      message.success(t('nativeApp.actionDone'));
    } catch (error) {
      const failure = nativeAppErrorMessage(error, 'nativeApp.actionFailed', t);
      message.error(failure);
    } finally {
      await load();
      if (mounted.current) setBusyApp('');
    }
  };
  const runAction = (app: NativeAppInstallation, name: 'start' | 'stop' | 'restart') => {
    if (name === 'start') {
      void action(app, name);
      return;
    }
    openConfirmModal(modal, {
      title: t(`nativeApp.${name}`),
      content: t('nativeApp.actionConfirm', { name: app.name }),
      okText: t('common.confirm'),
      cancelText: t('common.cancel'),
      onOk: () => action(app, name),
    });
  };
  const loadLogs = async (app: NativeAppInstallation) => {
    const request = ++logRequest.current;
    setLogsBusy(true);
    setLogsError(false);
    try {
      const result = await getNativeAppLogs(app.appId);
      if (mounted.current && request === logRequest.current) setLogs(result.text);
    } catch {
      if (mounted.current && request === logRequest.current) setLogsError(true);
    } finally {
      if (mounted.current && request === logRequest.current) setLogsBusy(false);
    }
  };
  const changeTrash = async (app: NativeAppInstallation, action: 'trash' | 'restore' | 'purge', impactDigest = '') => {
    setBusyApp(app.appId);
    try {
      if (action === 'purge') {
        const jobs = await purgeNativeApp(app, impactDigest);
        if (jobs.length) message.success(t('nativeApp.purgeQueued'));
      } else {
        await trashNativeApp(app, action === 'trash', impactDigest);
      }
      await load();
    } catch (e) {
      const failure = nativeAppErrorMessage(e, 'nativeApp.actionFailed', t);
      message.error(failure);
    } finally {
      setBusyApp('');
    }
  };
  const confirmTrash = async (app: NativeAppInstallation, purge = false) => {
    setBusyApp(app.appId);
    try {
      const impact = await getNativeAppTrashImpact(app.appId);
      if (!mounted.current) return;
      openConfirmModal(modal, {
        title: t(purge ? 'nativeApp.purge' : 'nativeApp.moveToTrash'),
        content: (
          <>
            <p>{t(purge ? 'nativeApp.purgeConfirm' : 'nativeApp.trashConfirm', { name: app.name })}</p>
            {impact.collections.length > 0 && (
              <>
                <strong>{t('nativeApp.affectedCollections', { count: impact.collections.length })}</strong>
                <ul style={{ maxHeight: 240, overflowY: 'auto', overflowWrap: 'anywhere', paddingInlineStart: 20 }}>
                  {impact.collections.map((c) => (
                    <li key={c.id}>
                      {c.name || c.id}
                      {c.archived && <span> · {t('nativeApp.alreadyTrashed')}</span>}
                      {c.references.length > 0 && (
                        <ul aria-label={t('nativeApp.referencedBy')}>
                          {c.references.map((r) => (
                            <li key={r.kind + ':' + r.id}>
                              {t('nativeApp.reference.' + r.kind)} · {r.name || r.id}
                            </li>
                          ))}
                        </ul>
                      )}
                    </li>
                  ))}
                </ul>
              </>
            )}
          </>
        ),
        okText: t(purge ? 'nativeApp.purge' : 'nativeApp.moveToTrash'),
        cancelText: t('common.cancel'),
        danger: true,
        onOk: () => changeTrash(app, purge ? 'purge' : 'trash', impact.digest),
      });
    } catch (e) {
      message.error(nativeAppErrorMessage(e, 'nativeApp.impactFailed', t));
    } finally {
      if (mounted.current) setBusyApp('');
    }
  };
  const completedApp = job?.status === 'succeeded' ? apps.find((app) => app.appId === job.appId) : undefined;
  if (rolesAppId) {
    const app = apps.find((item) => item.appId === rolesAppId);
    const listParams = new URLSearchParams(params);
    listParams.delete('rolesApp');
    return (
      <ComLayout>
        <ComContent
          title={app ? t('nativeApp.appRolesTitle', { name: app.name }) : t('nativeApp.businessRoles')}
          backPath={{ pathname: '/app', search: listParams.toString() }}
          style={{ padding: '24px' }}
        >
          <section data-app-role-page="">
            {app ? (
              <AppRoleCards key={app.appId} appId={app.appId} />
            ) : listError ? (
              <Alert
                type="error"
                message={t('nativeApp.listFailed')}
                action={<Button onClick={() => void load()}>{t('common.refresh')}</Button>}
              />
            ) : loading ? (
              <Spin />
            ) : (
              <Alert type="warning" message={t('common.notFound')} />
            )}
          </section>
        </ComContent>
      </ComLayout>
    );
  }
  const content = (
    <section className={styles.panel} aria-label={t('nativeApp.title')}>
      {canManage && jobId && (
        <div className={styles.job}>
          {(!job || !terminal(job)) && (
            <Steps
              size="small"
              current={
                job?.status === 'succeeded' ? stages.length : Math.max(0, stages.indexOf(job?.stage || 'queued'))
              }
              status={
                job?.status === 'failed' || job?.status === 'canceled'
                  ? 'error'
                  : job?.status === 'succeeded'
                    ? 'finish'
                    : 'process'
              }
              items={stages.map((stage) => ({ title: t(`nativeApp.stage.${stage}`) }))}
            />
          )}
          {jobError && <Alert type="warning" showIcon message={t('nativeApp.pollFailed')} />}
          {job?.error && (
            <Alert
              type="error"
              showIcon
              message={nativeAppErrorMessage({ message: job.error }, 'nativeApp.installFailed', t)}
            />
          )}
          {job?.status === 'succeeded' && (
            <Alert
              type="success"
              message={t('nativeApp.installDone')}
              action={
                completedApp && (
                  <Space>
                    {completedApp.canOpen && (
                      <Button
                        type="link"
                        href={nativeAppOpenUrl(completedApp)}
                        target="_blank"
                        rel="noopener noreferrer"
                      >
                        {t('nativeApp.open')}
                      </Button>
                    )}
                    <Button type="link" onClick={() => openRoles(completedApp)}>
                      {t('nativeApp.access')}
                    </Button>
                  </Space>
                )
              }
              closable
              onClose={() => {
                setJobId('');
                try {
                  if (jobStorageKey) sessionStorage.removeItem(jobStorageKey);
                } catch {
                  /* 安装结果仍保存在后端。 */
                }
              }}
            />
          )}
        </div>
      )}
      {listError && (
        <Alert
          type="error"
          showIcon
          message={t('nativeApp.listFailed')}
          action={<Button onClick={() => void load()}>{t('common.refresh')}</Button>}
        />
      )}
      {detailId ? (
        detail ? (
          <div className={styles['settings-layout']}>
            <nav className={styles['settings-nav']} aria-label={t('common.settings')}>
              <div className={styles['nav-label']}>
                <Settings size={14} />
                {t('common.settings')}
              </div>
              {sections.map((item) => (
                <Button
                  key={item.key}
                  type="text"
                  aria-current={section === item.key ? 'page' : undefined}
                  disabled={item.key !== section && busy}
                  onClick={() => openDetail(detail, item.key)}
                >
                  {item.label}
                </Button>
              ))}
            </nav>
            <section className={styles['settings-content']}>
              <h2>{sections.find((item) => item.key === section)?.label}</h2>
              {section === 'overview' ? (
                <NativeAppOverview key={detail.appId} app={detail} editable={canManage && !busy} onSaved={load} />
              ) : (
                <section data-app-role-page="">
                  <AppRoleCards key={detail.appId} appId={detail.appId} />
                </section>
              )}
            </section>
          </div>
        ) : loading ? (
          <Spin />
        ) : (
          !listError && <Alert type="warning" message={t('common.notFound')} />
        )
      ) : (
        <NativeAppCatalog
          apps={apps}
          canManage={canManage}
          archived={archived && canManage}
          launchpad={launchpad}
          view={view}
          onViewChange={setView}
          search={search}
          onSearchChange={setSearch}
          loading={loading}
          busy={busy || !!busyApp}
          sort={sort}
          onSortChange={setSort}
          onRefresh={() => void load()}
          onEdit={(app) => setEditor({ mode: 'edit', app })}
          onAccess={openRoles}
          onImport={openInstaller}
          onRun={runAction}
          onLogs={(app) => {
            setLogApp(app);
            setLogs('');
            void loadLogs(app);
          }}
          onTrash={(app) => confirmTrash(app)}
          onPurge={(app) => confirmTrash(app, true)}
          onRestore={(app) => void changeTrash(app, 'restore')}
        />
      )}
      <NativeAppInstaller
        open={canManage && showInstaller}
        bundle={bundle}
        configuration={configuration}
        onConfigurationChange={(value) => {
          const environment = value.environment.map((item) => {
            if (!item.secret || item.value !== undefined) return item;
            const status = savedSecretStatus(savedEnvironment.current, value.environment, item);
            return { ...item, configured: status === 'retained' };
          });
          setConfiguration({ ...value, environment });
          if (operationError === t('nativeApp.secretScopeChanged')) setOperationError('');
          installKey.current = uuid();
        }}
        onMediaBusyChange={setMediaBusy}
        onError={setOperationError}
        file={packageFile}
        replacing={!!replace}
        retainGrants={retainGrants}
        uploading={uploading}
        uploadPercent={uploadPercent}
        submitting={submitting}
        busy={busy}
        error={operationError}
        grants={grants}
        skipInvalidRoles={skipInvalidRoles}
        renameRoles={renameRoles}
        onClose={() => {
          if (submitting) return;
          abortUpload.current?.abort();
          setUploading(false);
          setMediaBusy(false);
          setConfiguration(undefined);
          setShowInstaller(false);
        }}
        onUpload={(file) => void upload(file)}
        onInstall={() => void install()}
        onSkipInvalidRoles={setSkipInvalidRoles}
        onRenameRole={(key, checked) => {
          setRenameRoles((current) => (checked ? [...current, key] : current.filter((value) => value !== key)));
          installKey.current = uuid();
        }}
        onGrantsChange={(value) => {
          setGrants(value);
          installKey.current = uuid();
        }}
      />
      {canManage && editor && (
        <AppEditor
          editor={editor}
          onClose={() => setEditor(undefined)}
          onSaved={() => {
            setEditor(undefined);
            void load();
          }}
        />
      )}
      <Drawer
        width={800}
        title={t('nativeApp.logsTitle', { name: logApp?.name || '' })}
        open={!!logApp}
        onClose={() => {
          logRequest.current++;
          setLogApp(undefined);
        }}
      >
        <Button icon={<Renew size={16} />} loading={logsBusy} onClick={() => logApp && void loadLogs(logApp)}>
          {t('common.refresh')}
        </Button>
        {logsError ? (
          <Alert type="error" message={t('nativeApp.logsFailed')} />
        ) : (
          <pre className={styles.logs}>{logs || t('nativeApp.noLogs')}</pre>
        )}
      </Drawer>
    </section>
  );
  if (launchpad) return content;
  return (
    <ComLayout>
      <ComContent hasBack={false}>
        <div className={styles.workspace}>
          <header className={styles['workspace-header']}>
            <div className={styles['heading-group']}>
              {(detailId || archived) && (
                <Button
                  type="text"
                  icon={<ArrowLeft size={18} />}
                  aria-label={t('common.back')}
                  onClick={() => (archived ? changeArchive(false) : setParams(listParams))}
                />
              )}
              <h1>
                {detailId ? detail?.name || t('common.detail') : t(archived ? 'nativeApp.trash' : 'nativeApp.allApps')}
              </h1>
            </div>
            <div className={styles['heading-actions']}>
              {detail?.canOpen && (
                <Button type="primary" href={nativeAppOpenUrl(detail)} target="_blank" rel="noopener noreferrer">
                  {t('nativeApp.open')}
                </Button>
              )}
              {!detailId && canManage && !archived && (
                <>
                  <Button icon={<Trash2 size={16} />} onClick={() => changeArchive(true)}>
                    {t('nativeApp.trash')}
                  </Button>
                  <Dropdown.Button
                    type="primary"
                    trigger={['click']}
                    icon={<ChevronDown size={14} />}
                    disabled={busy}
                    onClick={() => setEditor({ mode: 'create' })}
                    buttonsRender={([primary, more]) => [
                      primary,
                      cloneElement(more as ReactElement, { 'aria-label': t('common.more') }),
                    ]}
                    menu={{ items: [{ key: 'import', label: t('project.importApp') }], onClick: () => openInstaller() }}
                  >
                    <Flex align="center" gap={6}>
                      <Plus size={16} />
                      {t('nativeApp.create')}
                    </Flex>
                  </Dropdown.Button>
                </>
              )}
            </div>
          </header>
          {content}
        </div>
      </ComContent>
    </ComLayout>
  );
}
