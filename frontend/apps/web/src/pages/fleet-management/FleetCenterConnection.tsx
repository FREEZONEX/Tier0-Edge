import { useCallback, useEffect, useId, useRef, useState, type ReactNode } from 'react';
import { Alert, App, Button, ConfigProvider, Drawer, Form, Input, Modal, Space, Steps, Tag, Typography } from 'antd';
import { Download, FileClock, FileSearch, Inspect, Plug, Settings, Upload, Users } from 'lucide-react';
import { toolbarIconProps } from '@/components/lucide-icon/icon-props';
import { Renew } from '@/components/lucide-icon/carbon';
import { configureCurrentFleetConnection } from '@/apis/core-api/fleet';
import {
  getFleetConnection,
  reconnectFleetConnection,
  saveFleetRemoteAccess,
  getFleetSyncedUsers,
  type FleetConnectionState,
  type FleetSyncedUser,
} from '@/apis/core-api/fleet-connection';
import { getClusterSyncLogs, type CloudSyncLogItem } from '@/apis/core-api/cloudsync';
import { getFleetCollectionStorage, type CollectionStorage } from '@/apis/core-api/collection-storage';
import { AuthButton } from '@/components/auth';
import HelpTooltip from '@/components/help-tooltip';
import ProTable from '@/components/pro-table';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { formatTimestamp } from '@/utils';
import { hasPermission } from '@/utils/auth';
import styles from './FleetCenterConnection.module.scss';
import FleetCollectionSelection from './FleetCollectionSelection';
import { FleetManagementStatus, FleetReportStatus } from './FleetBusinessStatus';
import FleetUploadPolicy from './FleetUploadPolicy';
import FleetSampleRetentionSettings from './FleetSampleRetentionSettings';
import { useFleetCollectionScopeAutoSave } from './useFleetCollectionScopeAutoSave';
import { getFleetUploadPolicy, type FleetUploadPolicyConfig } from '@/apis/core-api/fleet-node-config';
import settingsStyles from './FleetDataSettings.module.scss';

const syncDialogTheme = {
  components: {
    Button: { controlHeightSM: 32 },
    InputNumber: { controlHeight: 36 },
    Select: { controlHeight: 36 },
  },
};

type ConnectionFormValues = {
  accessToken?: string;
};

const connectionReasons: Record<string, string> = {
  FLEET_MANAGEMENT_OFFLINE: 'fleet.link.offline',
  FLEET_AUTH_REVOKED: 'fleet.edge.diag.expired',
  FLEET_BUSINESS_CHECK_TIMEOUT: 'fleet.edge.diag.businessTimeout',
  FLEET_BUSINESS_CHECK_FAILED: 'fleet.edge.diag.businessFailed',
  FLEET_CLOUD_UNAVAILABLE: 'fleet.edge.diag.businessFailed',
  FLEET_INVALID_TOKEN: 'fleet.edge.diag.token',
  FLEET_CENTER_ENDPOINT_NOT_FOUND: 'fleet.edge.diag.endpoint',
  FLEET_NETWORK_BOOTSTRAP_UNAVAILABLE: 'fleet.edge.diag.bootstrap',
  FLEET_NETWORK_BOOTSTRAP_REJECTED: 'fleet.edge.diag.rejected',
  FLEET_AGENT_UNAVAILABLE: 'fleet.edge.diag.agent',
  FLEET_AGENT_NOT_CONFIGURED: 'fleet.edge.diag.agent',
  FLEET_AGENT_AUTH_FAILED: 'fleet.edge.diag.agent',
  FLEET_NETWORK_CLIENT_UNAVAILABLE: 'fleet.edge.diag.client',
  FLEET_NETWORK_PREFERENCES_UNAVAILABLE: 'fleet.edge.diag.client',
  FLEET_NETWORK_STATE_ISOLATION_REQUIRED: 'fleet.edge.diag.isolation',
  FLEET_NETWORK_DISABLED: 'fleet.edge.diag.disabled',
  FLEET_CONNECTION_MODE_MISMATCH: 'fleet.edge.diag.mode',
  FLEET_NETWORK_IDENTITY_ALREADY_BOUND: 'fleet.edge.diag.identity',
  FLEET_NETWORK_IDENTITY_MISMATCH: 'fleet.edge.diag.identity',
  FLEET_NETWORK_CONTROL_PLANE_CONFLICT: 'fleet.edge.diag.identity',
  FLEET_NETWORK_KEY_EXPIRED: 'fleet.edge.diag.expired',
  FLEET_NETWORK_REAUTH_REQUIRED: 'fleet.edge.diag.expired',
  FLEET_NETWORK_KEY_UNAVAILABLE: 'fleet.edge.diag.key',
  FLEET_NETWORK_CREDENTIAL_UNAVAILABLE: 'fleet.edge.diag.key',
  FLEET_NETWORK_PROFILE_LOGIN_FAILED: 'fleet.edge.diag.login',
  FLEET_NETWORK_PROFILE_NAME_FAILED: 'fleet.edge.diag.profile',
  FLEET_NETWORK_PROFILE_UNAVAILABLE: 'fleet.edge.diag.profile',
  FLEET_NETWORK_PROFILES_INVALID: 'fleet.edge.diag.profile',
  FLEET_NETWORK_PROFILE_RESTORE_FAILED: 'fleet.edge.diag.profile',
  FLEET_NETWORK_PROFILE_ROLLBACK_PENDING: 'fleet.edge.diag.profile',
  FLEET_NETWORK_INITIALIZING: 'fleet.edge.diag.initializing',
  FLEET_CONNECTION_PREPARE_FAILED: 'fleet.edge.diag.prepare',
};

const reauthorizationCodes = new Set([
  'FLEET_AUTH_REVOKED',
  'FLEET_INVALID_TOKEN',
  'FLEET_NETWORK_REAUTH_REQUIRED',
  'FLEET_NETWORK_KEY_EXPIRED',
]);
const externalClientCodes = new Set(['FLEET_NETWORK_CLIENT_UNAVAILABLE', 'FLEET_NETWORK_PREFERENCES_UNAVAILABLE']);

export default function FleetCenterConnection() {
  const t = useTranslate();
  const scopeTitleId = useId();
  const { message } = App.useApp();
  const [current, setCurrent] = useState<FleetConnectionState>();
  const [lastStorage, setStorage] = useState<CollectionStorage>();
  const [accountSync, setAccountSync] = useState<{ nodeId: string; log?: CloudSyncLogItem; failed?: boolean }>();
  const [accountRefresh, setAccountRefresh] = useState(0);
  const [open, setOpen] = useState(false);
  const [replacingToken, setReplacingToken] = useState(false);
  const [scopeOpen, setScopeOpen] = useState(false);
  const [uploadPolicy, setUploadPolicy] = useState<FleetUploadPolicyConfig>();
  const [uploadPolicyError, setUploadPolicyError] = useState(false);
  const [connectionError, setConnectionError] = useState('');
  const [storageError, setStorageError] = useState(false);
  const storage = storageError ? undefined : lastStorage;
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState(false);
  const [drawer, setDrawer] = useState<'users' | 'history'>();
  const [users, setUsers] = useState<FleetSyncedUser[]>([]);
  const [logs, setLogs] = useState<CloudSyncLogItem[]>([]);
  const [detail, setDetail] = useState<CloudSyncLogItem>();
  const [page, setPage] = useState(1);
  const [total, setTotal] = useState(0);
  const [drawerBusy, setDrawerBusy] = useState(false);
  const [drawerError, setDrawerError] = useState(false);
  const [syncDetails, setSyncDetails] = useState(false);
  const [form] = Form.useForm<ConnectionFormValues>();
  const [reconnecting, setReconnecting] = useState(false);
  const [expiredRetry, setExpiredRetry] = useState<number>();
  const nextAttempt = current?.managementRetry?.nextAttemptAt;
  useEffect(() => {
    if (!nextAttempt) return;
    const timer = window.setTimeout(() => setExpiredRetry(nextAttempt), Math.max(0, nextAttempt - Date.now()));
    return () => window.clearTimeout(timer);
  }, [nextAttempt]);
  const loadVersion = useRef(0);
  const load = useCallback(async () => {
    const version = ++loadVersion.current;
    try {
      const result = await getFleetConnection();
      if (version !== loadVersion.current) return;
      setCurrent((previous) => ({
        ...result,
        access: previous && previous.access.revision > result.access.revision ? previous.access : result.access,
        collectionScope:
          previous && previous.collectionScope.revision > result.collectionScope.revision
            ? previous.collectionScope
            : result.collectionScope,
      }));
      setError(false);
    } catch {
      if (version === loadVersion.current) setError(true);
    }
  }, []);
  const loadStorage = useCallback(async () => {
    try {
      setStorage(await getFleetCollectionStorage());
      setStorageError(false);
    } catch {
      setStorageError(true);
    }
  }, []);
  const settingsDisabled = saving || error || !hasPermission(ButtonPermission['FleetConnection.configure']);
  const {
    selection,
    saving: scopeSaving,
    failed: scopeFailed,
    resetScope,
    changeScope,
  } = useFleetCollectionScopeAutoSave({
    enabled: !settingsDisabled,
    onSaved: (collectionScope) => {
      setCurrent((previous) =>
        previous && previous.collectionScope.revision <= collectionScope.revision
          ? { ...previous, collectionScope }
          : previous
      );
      void loadStorage();
      message.success(t('UnsMeta.saved'));
    },
    onFailed: () => message.error(t('fleet.collections.saveFailed')),
  });
  useEffect(() => {
    const timer = window.setTimeout(loadStorage, 0);
    return () => window.clearTimeout(timer);
  }, [loadStorage, current?.checkedAt]);
  useEffect(() => {
    let active = true;
    getFleetUploadPolicy().then(
      (value) => {
        if (active) {
          setUploadPolicy((previous) => (previous && previous.revision > value.revision ? previous : value));
          setUploadPolicyError(false);
        }
      },
      () => {
        if (active) {
          setUploadPolicy(undefined);
          setUploadPolicyError(true);
        }
      }
    );
    return () => {
      active = false;
    };
  }, [current?.checkedAt]);
  const pollQuickly =
    !!current?.switch &&
    (!['ready', 'cancelled'].includes(current.switch.state) ||
      (current.switch.state === 'ready' &&
        !!current.managementRetry &&
        (current.managementStatus === 'offline' || current.businessStatus === 'unavailable')));
  useEffect(() => {
    let stopped = false;
    let timer: number;
    const refresh = async () => {
      await load();
      if (!stopped) timer = window.setTimeout(refresh, pollQuickly ? 3000 : 30000);
    };
    if (!reconnecting) timer = window.setTimeout(refresh, 0);
    return () => {
      stopped = true;
      window.clearTimeout(timer);
    };
  }, [load, pollQuickly, reconnecting]);
  const nodeId = current?.connection?.nodeId;
  const lastAccountSync = accountSync?.nodeId === nodeId ? accountSync : undefined;
  const latest = lastAccountSync?.log;
  const syncError = lastAccountSync?.failed;
  useEffect(() => {
    if (!nodeId) return;
    let active = true;
    const refresh = async () => {
      try {
        const result = await getClusterSyncLogs({
          syncType: 'user',
          direction: 'inbound',
          nodeID: nodeId,
          page: 1,
          size: 1,
        });
        if (active) setAccountSync({ nodeId, log: result.list[0] });
      } catch {
        if (active) setAccountSync({ nodeId, failed: true });
      }
    };
    void refresh();
    const timer = window.setInterval(refresh, 30000);
    return () => {
      active = false;
      window.clearInterval(timer);
    };
  }, [nodeId, accountRefresh]);
  const loadDrawer = useCallback(
    async (view: 'users' | 'history', nextPage = 1) => {
      setDrawerBusy(true);
      setDrawerError(false);
      try {
        if (view === 'users') {
          const result = await getFleetSyncedUsers();
          setUsers(result.list.filter((user) => !user.deletedTime));
        } else if (nodeId) {
          const result = await getClusterSyncLogs({
            syncType: 'user',
            direction: 'inbound',
            nodeID: nodeId,
            page: nextPage,
            size: 10,
          });
          setLogs(result.list);
          setTotal(result.total);
          setPage(nextPage);
        }
      } catch {
        setDrawerError(true);
      } finally {
        setDrawerBusy(false);
      }
    },
    [nodeId]
  );
  const openDrawer = (view: 'users' | 'history') => {
    setDetail(undefined);
    setDrawer(view);
    void loadDrawer(view);
  };
  const save = async (values: ConnectionFormValues) => {
    if (saving || connectBlocked || !current) return;
    setSaving(true);
    setConnectionError('');
    try {
      await saveFleetRemoteAccess({
        allowSSH: true,
        allowMetadataWrite: true,
        allowControl: true,
        expectedRevision: current.access.revision,
      });
      if (values.accessToken?.trim()) await configureCurrentFleetConnection({ accessToken: values.accessToken.trim() });
      form.resetFields();
      setOpen(false);
      message.success(t(values.accessToken?.trim() ? 'fleet.edge.tokenSaved' : 'appGui.saveSuccess'));
    } catch (failure) {
      const result = failure as { code?: number; msg?: unknown } | undefined;
      const reason = result?.msg;
      // Only translate known Fleet codes. Raw transport errors can contain credentials.
      const known = typeof reason === 'string' && Object.prototype.hasOwnProperty.call(connectionReasons, reason);
      setConnectionError(
        known ? connectionReasons[reason] : result?.code === 404 ? 'fleet.edge.diag.endpoint' : 'fleet.edge.diag.submit'
      );
    } finally {
      await load();
      setSaving(false);
    }
  };
  const openConnectionForm = () => {
    setReplacingToken(reauthorize);
    setConnectionError('');
    setOpen(true);
  };
  const reconnect = async () => {
    if (!canReconnect || !connection || reconnecting || settingsDisabled) return;
    const { centerId, nodeId, registeredAt } = connection;
    ++loadVersion.current;
    setReconnecting(true);
    try {
      await reconnectFleetConnection({ centerId, nodeId, registeredAt });
    } catch {
      message.error(t('fleet.edge.retryFailed'));
    } finally {
      // Only a fresh status check can confirm recovery.
      setReconnecting(false);
    }
  };
  const openSyncSettings = () => {
    if (!current?.collectionScope || settingsDisabled) return;
    if (!scopeSaving) resetScope(current.collectionScope);
    setScopeOpen(true);
  };
  const time = (value?: number) => (value ? formatTimestamp(value) : '-');
  const field = (label: string, value: ReactNode) => (
    <div className={styles.branchInfoField}>
      <span className={styles.branchInfoLabel}>{label}</span>
      <div className={styles.branchInfoValue} title={typeof value === 'string' ? value : undefined}>
        {value}
      </div>
    </div>
  );
  const syncStatus = (status?: string) => (
    <Tag color={status === 'success' ? 'success' : status === 'failed' ? 'error' : 'default'}>
      {t(
        status === 'success'
          ? 'mqttAuth.syncSuccess'
          : status === 'failed'
            ? 'mqttAuth.syncFailed'
            : status === 'partial'
              ? 'mqttAuth.syncPartial'
              : 'mqttAuth.syncUnknown'
      )}
    </Tag>
  );
  const connected = !error && current?.businessStatus === 'available';
  const activeSwitch =
    current?.switch && !['ready', 'cancelled'].includes(current.switch.state) ? current.switch : undefined;
  const connection = current?.connection;
  const networkMode = activeSwitch
    ? activeSwitch.networkMode
    : (connection?.networkMode ?? (connection?.centerType === 'cloud' ? 'tailscale' : undefined));
  const usesTailscale = networkMode === 'tailscale';
  const networkCode = usesTailscale ? current?.network?.errorCode : undefined;
  const businessCode =
    current?.connectionReason && connectionReasons[current.connectionReason] ? current.connectionReason : undefined;
  const diagnosticCode = !error
    ? [activeSwitch?.causeCode, networkCode, businessCode].find(
        (code) => code && (!externalClientCodes.has(code) || usesTailscale)
      )
    : undefined;
  const diagnosticKey = diagnosticCode ? connectionReasons[diagnosticCode] || 'fleet.edge.diag.prepare' : undefined;
  const connectBlocked = error
    ? 'fleet.edge.diag.status'
    : !current
      ? 'fleet.edge.diag.checking'
      : !current.enabled
        ? 'fleet.edge.diag.localDisabled'
        : undefined;
  const sameTarget =
    !!connection &&
    current?.switch?.nodeId === connection.nodeId &&
    current.switch.centerUrl.replace(/\/+$/, '') === connection.centerUrl.replace(/\/+$/, '');
  const reauthorize =
    !connectBlocked &&
    !!current?.tokenConfigured &&
    current.switch?.state !== 'cancelled' &&
    [activeSwitch?.causeCode, networkCode, businessCode].some((code) => !!code && reauthorizationCodes.has(code));
  const retry = current?.managementRetry;
  const offline = current?.managementStatus === 'offline';
  const canReconnect =
    !connectBlocked &&
    !reauthorize &&
    !!current?.tokenConfigured &&
    !!retry &&
    sameTarget &&
    !!connection?.centerId &&
    connection.registeredAt > 0 &&
    ((activeSwitch?.state === 'verification' && !!activeSwitch.errorCode) ||
      (current.switch?.state === 'ready' &&
        current.registrationStatus === 'registered' &&
        (offline || current.businessStatus === 'unavailable')));
  const retrying = canReconnect && (reconnecting || (offline && !retry?.nextAttemptAt));
  const showSettings = !reauthorize && (connected || canReconnect);
  const stage = connected
    ? 3
    : activeSwitch
      ? ['network', 'registration', 'verification'].indexOf(activeSwitch.state)
      : 0;
  const summary = (log?: CloudSyncLogItem) => {
    if (!log) return '-';
    try {
      const details = JSON.parse(log.details || '{}');
      const stats = details.stats || {};
      return t('fleet.edge.userSummary', {
        created: stats.created || 0,
        updated: stats.updated || 0,
        disabled: stats.disabled || 0,
        deleted: stats.deleted || 0,
        conflicts: stats.conflicts || 0,
      });
    } catch {
      return log.summary || '-';
    }
  };
  const registrationPending = current?.registrationStatus === 'pending';
  const displayedConnection = (registrationPending && current?.requestedConnection) || current?.connection;
  const scopeLabel =
    !current?.collectionScope || error
      ? '—'
      : current.collectionScope.mode === 'selected'
        ? t('fleet.collections.selectedCount', { count: current.collectionScope.collectionIds.length })
        : t('fleet.collections.selectAll');
  const counts = storage?.definitions;
  const syncedDefinitions = counts ? `${counts.synced} / ${counts.total}` : '—';
  const metric = (label: string, value: string | number | undefined, failed = false) => (
    <div className={styles.branchInfoField}>
      <dt className={styles.branchInfoLabel}>{label}</dt>
      <dd className={failed ? styles.failed : styles.branchInfoValue}>{value ?? '—'}</dd>
    </div>
  );
  const detailGroups = (() => {
    if (!detail) return [];
    try {
      const value = JSON.parse(detail.details || '{}') as Record<string, unknown>;
      return ['createdUsers', 'updatedUsers', 'disabledUsers', 'deletedUsers', 'skippedUsers', 'conflicts']
        .map((key) => ({ key, rows: Array.isArray(value[key]) ? (value[key] as Record<string, unknown>[]) : [] }))
        .filter((group) => group.rows.length);
    } catch {
      return [];
    }
  })();
  return (
    <div className={styles.branchPanel}>
      <section className={styles.branchCard} aria-label={t('fleet.sync.connection')}>
        <div className={styles.branchBlockHeader}>
          <h2 className={styles.branchConnectionTitle}>{t('fleet.sync.connection')}</h2>
          <div className={styles.branchBlockActions}>
            <AuthButton
              type={showSettings ? 'default' : 'primary'}
              className={showSettings ? styles.branchMutedAction : styles.branchPrimaryAction}
              icon={showSettings ? <Settings {...toolbarIconProps} /> : <Plug {...toolbarIconProps} />}
              auth={ButtonPermission['FleetConnection.configure']}
              disabled={saving || reconnecting || !!connectBlocked}
              onClick={openConnectionForm}
            >
              {t(
                reauthorize
                  ? 'fleet.edge.reauthorize'
                  : showSettings
                    ? 'nativeApp.connectionSettings'
                    : 'fleet.runtime.connect'
              )}
            </AuthButton>
            {canReconnect && (
              <AuthButton
                type="primary"
                className={styles.branchPrimaryAction}
                icon={<Renew {...toolbarIconProps} />}
                auth={ButtonPermission['FleetConnection.configure']}
                loading={retrying}
                disabled={saving || retrying}
                onClick={reconnect}
              >
                {t(retrying ? 'fleet.edge.retrying' : 'fleet.edge.reconnect')}
              </AuthButton>
            )}
          </div>
        </div>
        <div className={current?.managementTransport ? styles.branchLinkGrid : styles.branchMetaGrid}>
          {field(t('fleet.sync.centerAddress'), displayedConnection?.centerUrl || '—')}
          {field(
            current?.dataTransport ? t('fleet.link.data') : t('mqttAuth.connectionStatus'),
            <Tag
              className={styles.connectionStatus}
              color={!current || error ? 'default' : connected ? 'success' : 'warning'}
            >
              {t(
                !current || error
                  ? 'fleet.collaboration.unchecked'
                  : connected
                    ? 'fleet.ui.connected'
                    : activeSwitch?.state === 'verification'
                      ? 'fleet.edge.verificationPending'
                      : registrationPending
                        ? 'fleet.edge.registrationPending'
                        : 'fleet.sync.notConnected'
              )}
            </Tag>
          )}
          {current?.managementTransport &&
            field(t('fleet.link.transport'), <FleetManagementStatus statusOnly link={error ? undefined : current} />)}
          {current?.reportTransport &&
            field(t('fleet.link.reportTitle'), <FleetReportStatus statusOnly link={error ? undefined : current} />)}
          {canReconnect && offline
            ? field(t('fleet.edge.lastAttempt'), time(retry?.lastAttemptAt))
            : field(t('fleet.edge.lastChecked'), time(current?.checkedAt))}
        </div>
        {connectBlocked && <Alert type={error ? 'error' : 'info'} showIcon message={t(connectBlocked)} />}
        {activeSwitch ? (
          <Steps
            className={styles['connection-steps']}
            size="small"
            current={stage}
            status={error || (activeSwitch.errorCode && !canReconnect) ? 'error' : connected ? 'finish' : 'process'}
            items={['network', 'registration', 'verification'].map((step) => ({
              title: t(`fleet.edge.stage.${step}`),
              icon:
                canReconnect && step === 'verification' ? <span className={styles.retryWarning}>!</span> : undefined,
            }))}
          />
        ) : null}
        {canReconnect && offline ? (
          <Alert
            type="warning"
            showIcon
            message={t('fleet.edge.managementOffline')}
            description={
              <Space direction="vertical" size={4}>
                {diagnosticKey && diagnosticCode !== 'FLEET_MANAGEMENT_OFFLINE' && <span>{t(diagnosticKey)}</span>}
                <span>
                  {!retrying && nextAttempt && nextAttempt !== expiredRetry && !settingsDisabled
                    ? t('fleet.edge.nextRetry', { time: formatTimestamp(nextAttempt, 'HH:mm:ss', true) })
                    : t('fleet.edge.diag.autoRetry')}
                </span>
                {diagnosticCode && (
                  <Typography.Text type="secondary">
                    {t('fleet.edge.diag.code', { code: diagnosticCode })}
                  </Typography.Text>
                )}
              </Space>
            }
          />
        ) : !error && activeSwitch ? (
          <Alert
            type={activeSwitch.errorCode ? 'error' : 'info'}
            showIcon
            message={t(`fleet.edge.switch.${activeSwitch.state}`)}
            description={
              <Space direction="vertical">
                <span>
                  {t(
                    diagnosticKey || (activeSwitch.errorCode ? 'fleet.edge.switchFailed' : 'fleet.edge.diag.autoRetry')
                  )}
                </span>
                {diagnosticCode && (
                  <Typography.Text type="secondary">
                    {t('fleet.edge.diag.code', { code: diagnosticCode })}
                  </Typography.Text>
                )}
              </Space>
            }
          />
        ) : !error && diagnosticKey ? (
          <Alert type="warning" showIcon message={t(diagnosticKey)} />
        ) : current?.connectionReason === 'BUSINESS_REGISTRATION_PENDING' ? (
          <Alert type="warning" showIcon message={t('fleet.edge.registrationMismatch')} />
        ) : null}
      </section>
      <section className={styles.branchDataSync} aria-label={t('fleet.sync.dataSync')}>
        <h2 className={styles.branchDataSyncTitle}>{t('fleet.sync.dataSync')}</h2>
        {current?.connectionReason === 'BUSINESS_REGISTRATION_PENDING' && current.connection && !sameTarget && (
          <Alert
            type="info"
            showIcon
            message={t('fleet.edge.previousCenterResults', { center: current.connection.centerUrl })}
          />
        )}
        <section className={styles.branchCard} aria-label={t('fleet.edge.collectionSync')}>
          <div className={styles.branchBlockHeader}>
            <h3 className={styles.branchBlockTitle}>
              <Upload {...toolbarIconProps} />
              {t('fleet.edge.collectionSync')}
              <HelpTooltip title={t('fleet.collections.scopeHelp')} />
            </h3>
            <div className={styles.branchBlockActions}>
              <Button
                className={styles.branchSecondaryAction}
                icon={<FileSearch {...toolbarIconProps} />}
                onClick={() => setSyncDetails(true)}
              >
                {t('common.detail')}
              </Button>
              <AuthButton
                className={styles.branchDarkAction}
                icon={<Inspect {...toolbarIconProps} />}
                auth={ButtonPermission['FleetConnection.configure']}
                disabled={error || !current?.collectionScope}
                onClick={openSyncSettings}
              >
                {t('nativeApp.syncSettings')}
              </AuthButton>
            </div>
          </div>
          {storageError && <Alert type="error" message={t('collectionStorage.loadFailed')} />}
          <div className={styles.branchMetaGrid}>
            {field(t('fleet.collections.scope'), scopeLabel)}
            {field(
              t('fleet.upload.policy'),
              uploadPolicy
                ? uploadPolicy.config.mode === 'immediate'
                  ? t('fleet.rollout.upload.immediate')
                  : t('fleet.upload.everySeconds', { seconds: uploadPolicy.config.flushIntervalMs / 1000 })
                : uploadPolicyError
                  ? t('fleet.upload.loadFailed')
                  : '—'
            )}
          </div>
          <div className={styles.branchSectionDividerLine} aria-hidden />
          <dl className={styles.metrics}>
            {metric(t('collectionStorage.definitions'), syncedDefinitions)}
            {metric(t('fleet.edge.definitionFailures'), counts?.failed, !!counts?.failed)}
            {metric(t('collectionStorage.pending'), storage?.delivery.pending)}
            {metric(t('fleet.edge.deliveryFailures'), storage?.delivery.failed, !!storage?.delivery.failed)}
          </dl>
          <Drawer width={720} title={t('fleet.sync.dataSync')} open={syncDetails} onClose={() => setSyncDetails(false)}>
            <div className={styles['drawer-body']}>
              <div className={styles.grid}>
                {field(t('fleet.collections.scope'), scopeLabel)}
                {field(t('collectionStorage.definitions'), syncedDefinitions)}
                {field(t('collectionStorage.syncPending'), counts?.pending ?? '—')}
                {field(t('fleet.edge.definitionFailures'), counts?.failed ?? '—')}
                {field(t('collectionStorage.pending'), storage?.delivery.pending ?? '—')}
                {field(t('fleet.edge.deliveryFailures'), storage?.delivery.failed ?? '—')}
                {field(t('collectionStorage.committed'), storage?.delivery.committed ?? '—')}
              </div>
              {!!storage?.historicalDelivery?.pending && (
                <Space wrap>
                  <Tag color="warning">
                    {t('fleet.edge.historicalDelivery', { count: storage.historicalDelivery.pending })}
                  </Tag>
                  <HelpTooltip title={t('fleet.edge.historicalDeliveryHelp')} />
                </Space>
              )}
            </div>
          </Drawer>
        </section>
        <section className={styles.branchCard} aria-label={t('fleet.sync.accountsTab')}>
          <div className={styles.branchBlockHeader}>
            <h3 className={styles.branchBlockTitle}>
              <Download {...toolbarIconProps} />
              {t('fleet.sync.accountsTab')}
              <HelpTooltip title={t('fleet.edge.userHelp')} />
            </h3>
            <div className={styles.branchBlockActions}>
              <Button
                className={styles.branchSecondaryAction}
                icon={<FileClock {...toolbarIconProps} />}
                disabled={!nodeId}
                onClick={() => openDrawer('history')}
              >
                {t('cluster.userSyncHistory')}
              </Button>
              <Button
                className={styles.branchSecondaryAction}
                icon={<Users {...toolbarIconProps} />}
                disabled={!nodeId}
                onClick={() => openDrawer('users')}
              >
                {t('cluster.syncedAccountList')}
              </Button>
              <Button
                type="text"
                aria-label={t('common.refresh')}
                title={t('common.refresh')}
                icon={<Renew size={16} />}
                disabled={!nodeId}
                onClick={() => setAccountRefresh((value) => value + 1)}
              />
            </div>
          </div>
          {syncError && <Alert type="error" showIcon message={t('fleet.resources.unavailable')} />}
          <div className={styles.branchMetaGrid}>
            {field(t('fleet.sync.lastSync'), time(latest?.createdTime))}
            {field(t('mqttAuth.syncStatus'), latest ? syncStatus(latest.status) : '—')}
            {field(
              t('fleet.sync.result'),
              latest ? summary(latest) : lastAccountSync && !syncError ? t('fleet.edge.noAccountSync') : '—'
            )}
          </div>
        </section>
      </section>
      <Drawer
        rootClassName={styles.accountDrawer}
        width={900}
        title={t(drawer === 'users' ? 'cluster.syncedAccountList' : 'cluster.userSyncHistory')}
        open={!!drawer}
        onClose={() => setDrawer(undefined)}
        destroyOnHidden
      >
        <div className={styles['drawer-body']}>
          <div className={styles['drawer-toolbar']}>
            <Button
              icon={<Renew size={16} />}
              loading={drawerBusy}
              onClick={() => drawer && void loadDrawer(drawer, page)}
            >
              {t('common.refresh')}
            </Button>
          </div>
          {drawerError && <Alert type="error" showIcon message={t('fleet.resources.unavailable')} />}
          {drawer === 'users' ? (
            <ProTable
              rowKey="userId"
              loading={drawerBusy}
              dataSource={users}
              pagination={{ pageSize: 10 }}
              columns={[
                { title: t('account.account'), dataIndex: 'userName' },
                { title: t('account.email'), dataIndex: 'email', render: (value: string) => value || '-' },
                {
                  title: t('account.role'),
                  dataIndex: 'roleList',
                  render: (roles: FleetSyncedUser['roleList']) =>
                    roles.map((role) => role.roleName || role.roleCode).join(', ') || '-',
                },
                {
                  title: t('common.status'),
                  dataIndex: 'status',
                  render: (status: number) => (
                    <Tag color={status ? 'success' : 'default'}>
                      {t(status ? 'fleet.edge.enabled' : 'fleet.edge.disabled')}
                    </Tag>
                  ),
                },
              ]}
            />
          ) : (
            <ProTable
              rowKey="id"
              loading={drawerBusy}
              dataSource={logs}
              pagination={{ current: page, total, pageSize: 10, onChange: (next) => void loadDrawer('history', next) }}
              columns={[
                { title: t('mqttAuth.syncTime'), dataIndex: 'createdTime', render: time },
                { title: t('mqttAuth.syncStatus'), dataIndex: 'status', render: syncStatus },
                { title: t('fleet.sync.result'), render: (_: unknown, log: CloudSyncLogItem) => summary(log) },
                {
                  title: t('common.operation'),
                  render: (_: unknown, log: CloudSyncLogItem) => (
                    <Button type="link" onClick={() => setDetail(log)}>
                      {t('common.detail')}
                    </Button>
                  ),
                },
              ]}
            />
          )}
        </div>
      </Drawer>
      <Drawer
        rootClassName={styles.accountDrawer}
        width={720}
        title={t('common.detail')}
        open={!!detail}
        onClose={() => setDetail(undefined)}
        destroyOnHidden
      >
        <Space direction="vertical" style={{ width: '100%' }}>
          <Typography.Text>{time(detail?.createdTime)}</Typography.Text>
          {syncStatus(detail?.status)}
          <Typography.Text>{summary(detail)}</Typography.Text>
          {detail?.errorMessage && <Alert type="error" message={detail.errorMessage} />}
        </Space>
        {detailGroups.map((group) => (
          <div className={styles['detail-group']} key={group.key}>
            <Typography.Title level={5}>{t(`fleet.edge.${group.key}`)}</Typography.Title>
            <ProTable
              rowKey={(_, index) => String(index)}
              pagination={false}
              dataSource={group.rows}
              columns={[
                {
                  title: t('account.account'),
                  render: (_: unknown, row: Record<string, unknown>) =>
                    String(row.username || row.userName || row.sourceUserName || row.userId || '-'),
                },
                {
                  title: t('fleet.sync.result'),
                  render: (_: unknown, row: Record<string, unknown>) =>
                    String(row.reason || row.errorMessage || row.targetRoleName || '-'),
                },
              ]}
            />
          </div>
        ))}
      </Drawer>
      <ConfigProvider theme={syncDialogTheme}>
        <Modal
          title={t('fleet.edge.collectionSync')}
          open={scopeOpen}
          onCancel={() => setScopeOpen(false)}
          width={672}
          footer={null}
          centered
          rootClassName={settingsStyles['sync-dialog']}
        >
          <section className={settingsStyles.section} aria-labelledby={scopeTitleId}>
            <h3 id={scopeTitleId} className={settingsStyles.heading}>
              {t('fleet.collections.scope')}
              <HelpTooltip title={t('fleet.collections.scopeHelp')} />
            </h3>
            <FleetCollectionSelection
              value={selection}
              disabled={settingsDisabled}
              onChange={changeScope}
              aria-labelledby={scopeTitleId}
            />
            {scopeSaving && (
              <Typography.Text type="secondary" className={settingsStyles.hint} role="status">
                {t('fleet.settings.saving')}
              </Typography.Text>
            )}
            {scopeFailed && <Alert type="error" showIcon message={t('fleet.collections.saveFailed')} />}
          </section>
          <FleetUploadPolicy disabled={settingsDisabled} onSaved={setUploadPolicy} />
          <FleetSampleRetentionSettings disabled={settingsDisabled} />
          {error && !scopeFailed && <Alert type="error" showIcon message={t('fleet.edge.diag.status')} />}
        </Modal>
      </ConfigProvider>
      <Modal
        title={t('fleet.runtime.connectTitle')}
        open={open}
        onCancel={() => setOpen(false)}
        onOk={() => form.submit()}
        okText={t('common.save')}
        confirmLoading={saving}
        okButtonProps={{ disabled: !!connectBlocked }}
        destroyOnHidden
      >
        {(connectionError || connectBlocked) && (
          <Alert type="error" showIcon message={t(connectionError || connectBlocked!)} />
        )}
        <Form form={form} layout="vertical" className={styles['connection-form']} preserve={false} onFinish={save}>
          <div className={styles['connection-section']}>
            {current?.tokenConfigured && !replacingToken ? (
              <div className={styles['connection-row']}>
                <div className={styles['connection-token']}>
                  <span>{t('fleet.runtime.accessToken')}</span>
                  <HelpTooltip title={t('fleet.edge.tokenRetained')} />
                  <Tag color="success">{t('fleet.edge.tokenConfigured')}</Tag>
                </div>
                <Button onClick={() => setReplacingToken(true)}>{t('fleet.edge.replaceToken')}</Button>
              </div>
            ) : (
              <Form.Item
                name="accessToken"
                label={t('fleet.runtime.accessToken')}
                rules={[{ required: true, whitespace: true, message: t('fleet.runtime.tokenRequired') }]}
              >
                <Input.Password autoComplete="new-password" placeholder={t('fleet.runtime.tokenPlaceholder')} />
              </Form.Item>
            )}
          </div>
        </Form>
      </Modal>
    </div>
  );
}
