import { streamPointsOnly } from './scalar-fields.ts';
import dayjs from 'dayjs';
import { ChevronRight } from 'lucide-react';
import OpcuaCheckDetails from './OpcuaCheckDetails';
import { sourceCheckMessage, sourceCheckSuccess } from './source-check-message';
import { useCapabilityReadiness, CapabilityReadinessNotice } from './useCapabilityReadiness';
import SNMPPointPreview from './SNMPPointPreview';
import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useCallback, useEffect, useRef, useState, type FC } from 'react';
import { isEqual, omit } from 'lodash-es';
import {
  Alert,
  App,
  Collapse,
  Descriptions,
  Space,
  Typography,
  Pagination,
  Dropdown,
  Input,
  Tag,
  type MenuProps,
} from 'antd';
import {
  Add,
  ArrowLeft,
  TrashCan,
  Save,
  Edit,
  Flow,
  OverflowMenuHorizontal,
  Renew,
  Chemistry,
} from '@carbon/icons-react';
import { ButtonPermission } from '@/common-types/button-permission';
import { useBaseStore } from '@/stores/base';
import { hasPermission } from '@/utils/auth';
import ComButton from '@/components/com-button';
import ComDrawer from '@/components/com-drawer';
import ProTable from '@/components/pro-table';
import { openConfirmModal } from '@/components/confirm-modal';
import { usePagination, useTranslate } from '@/hooks';
import {
  activateSourceCertificateCandidate,
  isProgramDocument,
  probeSourceCertificateCandidate,
  type Source,
  type SourceCertificateStatus,
  type SourceImpact,
  type SourceProtocolCatalog,
  type Stream,
} from '@/apis/core-api/source-stream';
import { authorizeSource } from './SourceOAuth';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { focusInvalidSourceField, sourceFieldIssues } from './source-field-validation';
import SourceConfigEditor, { readSourceDocument } from './SourceConfigEditor';
import SourceLineage from './SourceLineage';
import CameraPreview from './CameraPreview';
import { MqttBrokerFields } from '@/pages/mqtt-auth/MqttBroker';
import SourceIngressAccess from './SourceIngressAccess';
import detailStyles from './source-detail.module.scss';
import { formatRegistryTime } from './registry-time';
import TopicLinks from './TopicLinks';
import { TopicLink } from './resource-links';
import { programResourceKey } from './program-document';
import SourceCredentialsFields, { type SourceCredentialsDraft } from './SourceCredentialsFields';
import {
  credentialDraftEntered,
  credentialDraftKeys,
  credentialKindForDocument,
  credentialPayload,
  namedSecretValues,
} from './source-credentials';
import SourceTLSFields from './SourceTLSFields';
import { useIntegrationDirty, useIntegrationRoute } from './IntegrationTabs';
import styles from './index.module.scss';
import { influxDestination, sourceIntegrationLabelKey, missingVendorCredentials } from './source-types';
import OdbcSchemaBrowser from './OdbcSchemaBrowser';
import { isOdbc, isOdbcWriter } from './odbc';
import { configurationErrorMessage } from './configuration-error';

const SourceStreams: FC<{ source: Source; listOnly?: boolean; onCreate?: () => void }> = ({
  source,
  listOnly = false,
  onCreate,
}) => {
  const sourceId = source.id;
  const sourceStreamApi = useSourceStreamApi();
  const t = useTranslate();
  const { go } = useIntegrationRoute();
  const [failed, setFailed] = useState(false);
  const { data, loading, pagination } = usePagination<Stream>({
    fetchApi: async ({ pageNo, pageSize }: { pageNo: number; pageSize: number }) => {
      try {
        const r = await sourceStreamApi.streams({ sourceId, page: pageNo, size: pageSize });
        setFailed(false);
        return { data: r.list, total: r.total, pageNo };
      } catch (error) {
        setFailed(true);
        throw error;
      }
    },
  });
  const showList = listOnly;
  const pager = (
    <Pagination
      size="small"
      hideOnSinglePage
      showSizeChanger={false}
      current={pagination.page}
      pageSize={pagination.pageSize}
      total={pagination.total}
      onChange={(page) => pagination.onChange(page)}
    />
  );
  return (
    <div className={detailStyles.streamsGroup}>
      {failed && <Alert type="error" message={t('SourceStream.loadFailed')} showIcon />}
      {!failed && !listOnly && (
        <>
          <SourceLineage
            onCreate={onCreate}
            source={source}
            streams={data}
            loading={loading}
            onStream={(stream) => go({ view: 'stream', sourceId, streamId: stream.id })}
            onTopic={(target) =>
              go(
                target.canonicalId
                  ? { view: 'namespace', metaId: target.canonicalId }
                  : { view: 'namespace', namespaceId: target.numericId }
              )
            }
          />
          {!showList && pager}
        </>
      )}
      {showList && (
        <section>
          <h3>
            {t('SourceStream.mappingRelations')} · {pagination.total}
          </h3>
          {!loading && !failed && !data.length ? (
            <div className={detailStyles.empty}>{t('common.noData')}</div>
          ) : (
            <div className={detailStyles.usageList} aria-busy={loading}>
              {data.map((stream) => {
                const { document } = stream;
                const manifest = stream.manifest ?? stream.draftManifest;
                const programTopics = new Map(
                  manifest?.topics.map((target) => [`${target.location ?? ''}:${programResourceKey(target)}`, target])
                );
                return (
                  <div key={stream.id} className={detailStyles.usageRow}>
                    <Flow size={18} className={detailStyles.usageIcon} />
                    <div className={detailStyles.usageMain}>
                      <ComButton
                        type="link"
                        className={detailStyles.streamLink}
                        onClick={() => go({ view: 'stream', sourceId, streamId: stream.id })}
                      >
                        {stream.name}
                      </ComButton>
                      {document &&
                        (isProgramDocument(document)
                          ? programTopics.size > 0 && (
                              <div className={detailStyles.usageTopics}>
                                {Array.from(programTopics, ([key, target]) => {
                                  const id = target.collectionId ?? target.topicId;
                                  if (!id) return null;
                                  return (
                                    <TopicLink
                                      key={key}
                                      id={id}
                                      kind={target.collectionId ? 'collection' : 'topic'}
                                      space={target.collectionId ? 'metadata' : target.space}
                                      location={target.location}
                                    />
                                  );
                                })}
                              </div>
                            )
                          : (document.topicIds.length > 0 || document.metadataTarget?.topicId) && (
                              <div className={detailStyles.usageTopics}>
                                <TopicLinks ids={document.topicIds} metadataId={document.metadataTarget?.topicId} />
                              </div>
                            ))}
                    </div>
                    <Tag className={detailStyles.usageStatus}>
                      {t(
                        'SourceStream.' +
                          (stream.status === 'enabled' && stream.executionState
                            ? 'execution.' + stream.executionState
                            : 'status.' + stream.status)
                      )}
                    </Tag>
                  </div>
                );
              })}
              {pager}
            </div>
          )}
        </section>
      )}
    </div>
  );
};

const SourceDetail: FC<{
  source: Source;
  onChanged: (source?: Source) => void;
  embedded?: boolean;
  onCreateStream?: () => void;
}> = ({ source, onChanged, embedded = false, onCreateStream }) => {
  const sourceStreamApi = useSourceStreamApi();
  const capability = useCapabilityReadiness('source');
  const sourceScope = useSourceStreamScope();
  const remoteReadOnly = sourceScope.readOnly || (source.protocol === 'rtsp' && !!sourceScope.nodeId);
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const { tab, go } = useIntegrationRoute();
  const [catalogResult, setCatalogResult] = useState<{
    api: typeof sourceStreamApi;
    catalog?: SourceProtocolCatalog;
  }>();
  const configOpen = !source.builtin && ['connection', 'resources', 'health'].includes(tab);
  const configRef = useRef<HTMLDivElement>(null);
  const currentResult = catalogResult?.api === sourceStreamApi ? catalogResult : undefined;
  const catalog = currentResult?.catalog;
  useEffect(() => {
    if (!configOpen || currentResult) return;
    let alive = true;
    sourceStreamApi
      .protocols()
      .then((result) => {
        if (alive) setCatalogResult({ api: sourceStreamApi, catalog: result });
      })
      .catch(() => alive && setCatalogResult({ api: sourceStreamApi }));
    return () => {
      alive = false;
    };
  }, [configOpen, sourceStreamApi, currentResult]);
  const [raw, setRaw] = useState(() => JSON.stringify(source.document, null, 2));
  const [credentialEntry, setCredentialEntry] = useState<{ key: string; value: SourceCredentialsDraft }>();
  const [savingSource, setSavingSource] = useState(false);
  const [saveError, setSaveError] = useState<string>();
  const [showValidation, setShowValidation] = useState(false);
  const [readingTLS, setReadingTLS] = useState(false);
  const [certificateStatus, setCertificateStatus] = useState<SourceCertificateStatus>();
  const [certificateStatusError, setCertificateStatusError] = useState<string>();
  const [credentialSaveFailed, setCredentialSaveFailed] = useState(false);
  const [managing, setManaging] = useState(false);
  const [probing, setProbing] = useState<'connection' | 'data'>();
  const [parentResourceRef, setParentResourceRef] = useState('');
  const [discovering, setDiscovering] = useState(false);
  const [{ valid: parametersValid, hasInvalidDraft, issue: configIssue }, setConfigValidity] = useState<{
    valid: boolean;
    hasInvalidDraft: boolean;
    issue?: string;
  }>({
    valid: true,
    hasInvalidDraft: false,
  });
  const onConfigValidityChange = useCallback((valid: boolean, hasInvalidDraft: boolean, issue?: string) => {
    setConfigValidity({ valid, hasInvalidDraft, issue });
  }, []);
  const document = readSourceDocument(raw);
  const profile = catalog?.sourceTypes?.find((item) => item.id === document?.sourceType);
  const { key: credentialKey } = credentialDraftKeys(document);
  const credentialsDraft = credentialEntry?.key === credentialKey ? credentialEntry.value : undefined;
  const setCredentials = (value?: SourceCredentialsDraft, key = credentialKey) =>
    setCredentialEntry(value && { key, value });
  const definition = catalog?.list.find((item) => item.id === source.protocol);
  const fileScheme = document?.protocol === 'file-read' ? document.endpoint.split(':', 1)[0] : undefined;
  const savedCredentialKind = credentialKindForDocument(source.document);
  const credentialInput = credentialsDraft ?? { kind: savedCredentialKind, username: '', secret: '' };
  const credentials: SourceCredentialsDraft = {
    ...credentialInput,
    kind:
      (document?.protocol === 'file-read' || document?.protocol === 'mqtt') && credentialsDraft
        ? credentialsDraft.kind
        : document
          ? credentialKindForDocument(document, credentialInput.kind)
          : credentialInput.kind,
  };
  const httpAuthenticationDirty =
    Boolean(document?.http) &&
    (document?.http?.authentication ?? (document?.role === 'server' ? 'bearer' : 'none')) !==
      (source.document.http?.authentication ?? (source.document.role === 'server' ? 'bearer' : 'none'));
  const configDirty = raw !== JSON.stringify(source.document, null, 2);
  const hasCredentials = Boolean(source.document.credentialRef);
  const canEdit = !source.builtin && !remoteReadOnly && hasPermission(ButtonPermission['uns.sourceManage']);
  const canManageCredentials =
    !source.builtin && !remoteReadOnly && hasPermission(ButtonPermission['uns.sourceCredentials']);
  const oauthConfigDirty =
    Boolean(document?.http?.oauth) &&
    (JSON.stringify(document?.http) !== JSON.stringify(source.document.http) ||
      document?.endpoint !== source.document.endpoint);
  const influxToken = Boolean(document?.extensions?.influxdb2);
  const needsInfluxToken = influxToken && !source.credentialKeys?.includes('token');
  const credentialInputEntered = credentialDraftEntered(credentials);
  const credentialDirty =
    credentialInputEntered ||
    (credentials.kind !== 'none' &&
      (!hasCredentials || oauthConfigDirty || httpAuthenticationDirty || needsInfluxToken));
  const missingKeys = missingVendorCredentials(profile, credentials);
  const credentialValid =
    Boolean(namedSecretValues(credentials)) &&
    (!credentialDirty || (!missingKeys.length && Boolean(document && credentialPayload(document, credentials))));
  const dirty = configDirty || credentialDirty || !parametersValid;
  // 离开确认只跟踪用户输入。凭据是否可提交由保存流程校验。
  const hasUnsavedChanges =
    (canEdit && (configDirty || hasInvalidDraft)) ||
    (canManageCredentials &&
      (credentialInputEntered || (!!credentialsDraft && credentials.kind !== savedCredentialKind)));
  const clearDraftGuard = useIntegrationDirty(`source-${source.id}`, hasUnsavedChanges);
  const canReadCertificateStatus =
    hasPermission(ButtonPermission['uns.sourceManage']) &&
    source.protocol === 'opcua' &&
    source.document.role !== 'server';
  const certificateStatusRequest = `${source.id}:${source.revision}:${source.dataCheck?.checkedAt ?? 0}`;
  const certificateStatusFailed = certificateStatusError === certificateStatusRequest;
  useEffect(() => {
    if (!canReadCertificateStatus) return;
    const request = new AbortController();
    sourceStreamApi
      .certificateStatus(source.id, source.revision, request.signal)
      .then((status) => {
        if (!request.signal.aborted) {
          setCertificateStatus(status);
          setCertificateStatusError(undefined);
        }
      })
      .catch(() => {
        if (!request.signal.aborted) setCertificateStatusError(certificateStatusRequest);
      });
    return () => request.abort();
  }, [canReadCertificateStatus, source.id, source.revision, certificateStatusRequest, sourceStreamApi]);
  const discover = async () => {
    setDiscovering(true);
    try {
      await sourceStreamApi.discover(source.id, source.revision, parentResourceRef);
      onChanged(await sourceStreamApi.source(source.id));
    } catch {
      // 请求层显示浏览失败的原因。
    } finally {
      setDiscovering(false);
    }
  };
  useEffect(() => {
    setRaw(JSON.stringify(source.document, null, 2));
    setSaveError(undefined);
    setShowValidation(false);
  }, [source.id, source.revision]);
  useEffect(() => {
    const warn = (e: BeforeUnloadEvent) => {
      if (hasUnsavedChanges) {
        e.preventDefault();
        e.returnValue = '';
      }
    };
    window.addEventListener('beforeunload', warn);
    return () => window.removeEventListener('beforeunload', warn);
  }, [hasUnsavedChanges]);
  const confirmImpact = (impact: SourceImpact, action: string): Promise<boolean> =>
    new Promise((resolve) => {
      openConfirmModal(modal, {
        title: t(`SourceStream.${action}`),
        content: (
          <div className={styles.section}>
            {action === 'deleteSource' && <span>{t('SourceStream.deleteSourceHint')}</span>}
            <span>
              {t(action === 'deleteSource' ? 'SourceStream.deleteImpactHint' : 'SourceStream.impactHint', {
                count: impact.count,
              })}
            </span>
            {impact.streams.length > 0 && (
              <ul>
                {impact.streams.map((item) => (
                  <li key={item.id}>
                    {item.name} · {t(`SourceStream.status.${item.status}`)}
                  </li>
                ))}
              </ul>
            )}
          </div>
        ),
        okText: t('common.confirm'),
        cancelText: t('common.cancel'),
        danger: action === 'deleteSource',
        onOk: () => resolve(true),
        onCancel: () => resolve(false),
      });
    });
  const save = async () => {
    if (readingTLS) return;
    if (
      !document ||
      !parametersValid ||
      !credentialValid ||
      savingSource ||
      (configDirty && !canEdit) ||
      (credentialDirty && !canManageCredentials)
    )
      return;
    setShowValidation(true);
    const fieldIssue = configDirty && Object.values(sourceFieldIssues(document))[0];
    if (fieldIssue) {
      const shownInline = await focusInvalidSourceField(configRef.current);
      setSaveError(shownInline ? undefined : t('SourceStream.' + fieldIssue));
      return;
    }
    setSavingSource(true);
    setSaveError(undefined);
    setCredentialSaveFailed(false);
    let saved = source;
    try {
      const connectionChanged = !isEqual(
        omit(source.document, ['name', 'description']),
        omit(document, ['name', 'description'])
      );
      let impact = connectionChanged || credentialDirty ? await sourceStreamApi.impact(source.id) : undefined;
      if (impact?.count && !(await confirmImpact(impact, 'saveSource'))) return;
      if (configDirty)
        saved = await sourceStreamApi.updateSource(source.id, document, {
          expectedRevision: saved.revision,
          confirmedImpactRevision: impact?.impactRevision,
        });
      if (credentialDirty) {
        const credentialInput = credentialPayload(document, credentials);
        if (!credentialInput) return;
        if (configDirty) impact = await sourceStreamApi.impact(source.id);
        const mutation = { expectedRevision: saved.revision, confirmedImpactRevision: impact?.impactRevision };
        if (
          !sourceScope.nodeId &&
          document.protocol === 'opcua' &&
          document.role !== 'server' &&
          document.opcua?.securityMode === 'SignAndEncrypt' &&
          credentialInput.values?.clientCertificatePem
        ) {
          const probe = await probeSourceCertificateCandidate(source.id, saved.revision, credentialInput);
          await activateSourceCertificateCandidate(source.id, mutation, credentialInput, probe.probeToken);
          saved = await sourceStreamApi.source(source.id);
        } else {
          saved = await sourceStreamApi.credentials(source.id, { ...credentialInput, ...mutation });
        }
      }
      setCredentials(undefined);
      onChanged(saved);
      message.success(t('SourceStream.saved'));
    } catch (error) {
      setSaveError(configurationErrorMessage(error, t));
      if (saved.revision !== source.revision) {
        onChanged(saved);
        setCredentialSaveFailed(true);
      }
      /* 保留未保存的认证输入，重试使用最新的 Source 版本。 */
    } finally {
      setSavingSource(false);
    }
  };
  const probe = async (mode: 'connection' | 'data' = 'connection') => {
    if (probing) return;
    setProbing(mode);
    try {
      const result = await sourceStreamApi.probe(source.id, undefined, mode);
      if (result.health === 'healthy') message.success(sourceCheckSuccess(result, source, t));
      else message.error(sourceCheckMessage(result, source.protocol, t));
    } catch {
      // The request layer presents the protocol/runtime failure. Refresh health
      // below without leaving a rejected click-handler promise in the page.
    } finally {
      try {
        onChanged(await sourceStreamApi.source(source.id));
      } catch {
        // A failed refresh must not replace the primary probe error.
      } finally {
        setProbing(undefined);
      }
    }
  };
  const remove = async () => {
    const impact = await sourceStreamApi.impact(source.id);
    if (await confirmImpact(impact, 'deleteSource')) {
      await sourceStreamApi.deleteSource(source.id, {
        expectedRevision: source.revision,
        confirmedImpactRevision: impact.impactRevision,
      });
      onChanged();
    }
  };
  const manageAction = async (action: () => Promise<void>) => {
    setManaging(true);
    try {
      await action();
    } catch {
      /* 接口错误由 API adapter 提示，保留当前页面。 */
    } finally {
      setManaging(false);
    }
  };
  const subject = useBaseStore((state) => state.currentUserInfo.sub);
  const canViewStreams = hasPermission(ButtonPermission['uns.streams']);
  const canCreateStream = !remoteReadOnly && canViewStreams && hasPermission(ButtonPermission['uns.streamManage']);
  const isIngress = source.document.role === 'server' && ['http-api', 'mqtt'].includes(source.protocol);
  const pendingRefresh = useRef<symbol | undefined>(undefined);
  useEffect(
    () => () => {
      pendingRefresh.current = undefined;
    },
    [source.id, sourceStreamApi, subject, canViewStreams]
  );
  const refreshSource = () =>
    manageAction(async () => {
      const request = Symbol();
      pendingRefresh.current = request;
      const updated = await sourceStreamApi.source(source.id);
      if (pendingRefresh.current === request) onChanged(updated);
    });
  const manageItems: MenuProps['items'] = [
    {
      key: 'refresh',
      label: t('SourceStream.refresh'),
      icon: <Renew />,
      onClick: () => void refreshSource(),
    },
    ...(canCreateStream
      ? [
          {
            key: 'stream',
            label: t('SourceStream.addStream'),
            icon: <Add />,
            disabled: dirty,
            onClick: () =>
              onCreateStream
                ? onCreateStream()
                : go({
                    view: 'stream',
                    sourceId: source.id,
                    create: source.protocol === 'oauth2' ? 'script' : 'stream',
                  }),
          },
        ]
      : []),
    ...(canEdit
      ? [
          { type: 'divider' as const },
          {
            key: 'delete',
            label: t('SourceStream.deleteSource'),
            icon: <TrashCan />,
            danger: true,
            disabled: dirty,
            onClick: () => {
              void manageAction(remove);
            },
          },
        ]
      : []),
  ];
  const summary = [
    [t('SourceStream.protocol'), t(sourceIntegrationLabelKey(source.document))],
    ...(source.builtin ||
    source.protocol === 'usb-hid' ||
    (source.document.role === 'server' && ['http-api', 'mqtt'].includes(source.protocol))
      ? []
      : [[t('SourceStream.endpoint'), source.document.endpoint]]),
    [
      t('SourceStream.model'),
      t(
        source.document.role === 'server' || source.protocol === 'usb-hid' || source.protocol === 'rtsp'
          ? 'Workflow.receiveData'
          : source.protocol === 'mqtt'
            ? 'common.subscribe'
            : 'Workflow.kind.source'
      ),
    ],
    [t('SourceRegistry.updatedAt'), formatRegistryTime(source.updatedAt)],
  ];
  const showHttpClientAccess =
    source.protocol === 'http-api' && source.document.role !== 'server' && !influxDestination(source.document);
  const overview = (
    <dl className={detailStyles.summary}>
      {source.builtin && !sourceScope.nodeId && <MqttBrokerFields />}
      {summary.map(([label, value]) => (
        <div key={label}>
          <dt>{label}</dt>
          <dd title={value}>
            {label === t('SourceStream.endpoint') && value ? (
              <Typography.Text ellipsis copyable={{ text: value }}>
                {value}
              </Typography.Text>
            ) : (
              value || '—'
            )}
          </dd>
        </div>
      ))}
    </dl>
  );
  const closeConfig = () => {
    if (savingSource) return;
    if (!hasUnsavedChanges) go({ view: 'source', sourceId: source.id });
    else
      openConfirmModal(modal, {
        title: t('SourceStream.unsaved'),
        content: t('SourceStream.discardHint'),
        okText: t('SourceStream.discard'),
        cancelText: t('common.cancel'),
        onOk: () => {
          setRaw(JSON.stringify(source.document, null, 2));
          setCredentials(undefined);
          setConfigValidity({ valid: true, hasInvalidDraft: false });
          setCredentialSaveFailed(false);
          clearDraftGuard();
          go({ view: 'source', sourceId: source.id });
        },
      });
  };
  const deviceAccessCard = source.opcuaServer && (
    <section className={styles.card}>
      <h3>{t('SourceStream.deviceAccess')}</h3>
      <Alert type="info" showIcon message={t('SourceStream.opcuaPrivateListener')} />
      <pre className={styles.code}>{JSON.stringify(source.opcuaServer, null, 2)}</pre>
    </section>
  );
  const resources = (
    <Collapse
      ghost
      className={styles['config-advanced']}
      expandIcon={({ isActive }) => (
        <ChevronRight size={16} aria-hidden style={{ transform: isActive ? 'rotate(90deg)' : undefined }} />
      )}
      items={[
        {
          key: 'resources',
          label: (
            <Space size={6}>
              {t('SourceStream.nativeResources')}
              <span className={styles.muted}>{source.resources?.length ?? 0}</span>
            </Space>
          ),
          children: (
            <div className={styles.section}>
              {deviceAccessCard}
              {canEdit && isOdbc(source.document) && !isOdbcWriter(source.document) && (
                <OdbcSchemaBrowser key={source.revision} source={source} disabled={dirty || managing || savingSource} />
              )}
              {canEdit && !isOdbc(source.document) && (
                <Space.Compact block>
                  {source.protocol === 'opcua' && source.document.role !== 'server' && (
                    <Input
                      value={parentResourceRef}
                      aria-label={t('SourceStream.parentNode')}
                      placeholder={t('SourceStream.parentNode')}
                      onChange={(event) => setParentResourceRef(event.target.value)}
                    />
                  )}
                  <ComButton
                    auth={ButtonPermission['uns.sourceManage']}
                    loading={discovering}
                    disabled={dirty || managing || capability.blocked('discover')}
                    onClick={discover}
                  >
                    {t('SourceStream.discover')}
                  </ComButton>
                </Space.Compact>
              )}
              <ProTable
                rowKey="id"
                dataSource={source.resources || []}
                pagination={false}
                columns={[
                  { title: t('SourceStream.name'), dataIndex: 'name' },
                  { title: t('SourceStream.resourceId'), dataIndex: 'id', ellipsis: true },
                  {
                    title: t('SourceStream.model'),
                    dataIndex: 'models',
                    render: (models: string[]) =>
                      models.map((model) => <Tag key={model}>{t(`SourceStream.model.${model}`)}</Tag>),
                  },
                ]}
              />
            </div>
          ),
        },
      ]}
    />
  );
  const config = (
    <div ref={configRef} className={`${styles.section} ${styles['drawer-content']}`}>
      {hasUnsavedChanges && <Alert type="warning" showIcon message={t('SourceStream.unsaved')} />}
      {saveError && <Alert type="error" showIcon message={saveError} />}
      {configIssue && configDirty && <Alert type="error" showIcon message={t('SourceStream.' + configIssue)} />}
      {credentialSaveFailed && <Alert type="error" showIcon message={t('SourceStream.credentialSaveFailed')} />}
      {currentResult && !catalog && (
        <Alert
          type="error"
          showIcon
          message={t(source.document.sourceType ? 'SourceStream.vendorLoadFailed' : 'SourceStream.loadFailed')}
          action={<ComButton onClick={() => setCatalogResult(undefined)}>{t('UnsMeta.retry')}</ComButton>}
        />
      )}
      {!remoteReadOnly &&
        ((source.document.http?.oauth && source.document.http.oauth.grantType !== 'client_credentials') ||
          source.document.sourceType === 'ngp') && (
          <Space>
            <Tag>
              {t(source.oauthStatus === 'authorized' ? 'SourceStream.oauth.authorized' : 'SourceStream.oauth.required')}
            </Tag>
            <ComButton
              auth={ButtonPermission['uns.sourceCredentials']}
              disabled={dirty || savingSource || !hasCredentials}
              loading={managing}
              onClick={() => {
                void manageAction(() => authorizeSource(source.id, sourceStreamApi));
              }}
            >
              {t(
                source.oauthStatus === 'authorized' ? 'SourceStream.oauth.reauthorize' : 'SourceStream.oauth.authorize'
              )}
            </ComButton>
          </Space>
        )}
      <SourceConfigEditor
        protocol={source.protocol}
        definition={definition}
        profile={profile}
        sourceId={source.id}
        value={raw}
        onChange={(value) => {
          setRaw(value);
          setSaveError(undefined);
        }}
        readOnly={!canEdit || savingSource}
        showValidation={showValidation}
        onValidityChange={onConfigValidityChange}
        connectionExtra={
          Boolean(definition?.credentialKinds.length) && (
            <SourceCredentialsFields
              protocol={source.protocol === 'mqtt' || source.protocol === 'opcua' ? source.protocol : undefined}
              snmp={source.protocol === 'snmp'}
              influx={document && influxDestination(document)}
              fixedKind={
                Boolean(document?.sourceType) ||
                document?.protocol === 'oauth2' ||
                document?.protocol === 'opcda' ||
                isOdbc(source.document) ||
                (!canEdit && document?.protocol === 'http-api')
              }
              allowOAuth={document?.protocol === 'oauth2'}
              requireOAuthSecret={document?.http?.oauth?.clientAuthentication !== 'none'}
              allowBearer={document?.protocol === 'http-api'}
              allowMQTTCertificates={
                document?.protocol === 'mqtt' && document.role !== 'server' && document.endpoint.startsWith('mqtts://')
              }
              allowAnonymous={document?.role !== 'server' || Boolean(document?.http?.anonymous)}
              fileKinds={fileScheme ? definition?.credentialSchemes?.[fileScheme] : undefined}
              vendorKeys={profile?.credentialKeys}
              missingKeys={missingKeys}
              credentialAnyOf={profile?.credentialAnyOf}
              allowNamedSecrets={
                document?.protocol === 'http-api' && (!document.sourceType || !!source.credentialKeys?.length)
              }
              existingKeys={source.credentialKeys}
              serverBearer={document?.protocol === 'http-api' && document.role === 'server'}
              value={credentials}
              onChange={(value) => {
                setSaveError(undefined);
                if (document?.protocol === 'http-api' && value.kind !== credentials.kind) {
                  // OAuth uses a separate protocol, which is immutable after creation.
                  if (!canEdit || value.kind === 'oauth2') return;
                  const authentication =
                    value.kind === savedCredentialKind ? source.document.http?.authentication : value.kind;
                  const next = { ...document, http: { ...document.http, authentication } };
                  setCredentials(value, credentialDraftKeys(next).key);
                  setRaw(JSON.stringify(next, null, 2));
                } else setCredentials(value);
              }}
              existing={hasCredentials}
              showValidation={showValidation || credentialInputEntered}
              canManage={canManageCredentials}
              disabled={savingSource}
            />
          )
        }
      />
      {document && (
        <SourceTLSFields
          key={credentialKey}
          document={document}
          onDocumentChange={canEdit && !savingSource ? (next) => setRaw(JSON.stringify(next, null, 2)) : undefined}
          canManageCredentials={canManageCredentials}
          value={credentials}
          onReadingChange={setReadingTLS}
          disabled={savingSource || !canManageCredentials}
          onChange={setCredentials}
        />
      )}
      {source.protocol === 'snmp' && <SNMPPointPreview source={source} />}
      {canReadCertificateStatus && certificateStatusFailed && (
        <Alert type="info" showIcon message={t('SourceStream.certificateStatusUnavailable')} />
      )}
      {canReadCertificateStatus &&
        certificateStatus?.revision === source.revision &&
        certificateStatus.sourceId === String(source.id) &&
        !certificateStatusFailed && (
          <section className={styles.card}>
            <h3>{t('SourceStream.certificateStatus')}</h3>
            <Space wrap>
              {certificateStatus.securityMode && <Tag>{certificateStatus.securityMode}</Tag>}
              {certificateStatus.policy && <Tag>{certificateStatus.policy}</Tag>}
              <Tag>{t(`SourceStream.certificateCheck.${certificateStatus.lastCheck.outcome}`)}</Tag>
              {certificateStatus.lastCheck.checkedAt > 0 && (
                <span>{dayjs(certificateStatus.lastCheck.checkedAt).format('YYYY-MM-DD HH:mm:ss Z')}</span>
              )}
              {certificateStatus.lastCheck.reason && <span>{certificateStatus.lastCheck.reason}</span>}
            </Space>
            {certificateStatus.entries.map((entry) => (
              <Descriptions
                key={`${entry.usage}:${entry.fingerprint ?? ''}`}
                size="small"
                column={1}
                title={t(`SourceStream.certificateUsage.${entry.usage}`)}
              >
                <Descriptions.Item label={t('SourceStream.status')}>
                  <Tag
                    color={
                      entry.status === 'expired' || entry.status === 'notYetValid'
                        ? 'error'
                        : entry.status === 'expiring'
                          ? 'warning'
                          : 'default'
                    }
                  >
                    {t(`SourceStream.certificateLife.${entry.status}`)}
                  </Tag>
                </Descriptions.Item>
                {entry.fingerprint && (
                  <>
                    <Descriptions.Item label={t('SourceStream.certificateFingerprint')}>
                      {entry.fingerprint}
                    </Descriptions.Item>
                    <Descriptions.Item label={t('SourceStream.certificateIssuer')}>{entry.issuer}</Descriptions.Item>
                    {entry.notBefore && entry.notAfter && (
                      <Descriptions.Item label={t('SourceStream.certificateValidPeriod')}>
                        {dayjs(entry.notBefore).format('YYYY-MM-DD HH:mm:ss Z')} –{' '}
                        {dayjs(entry.notAfter).format('YYYY-MM-DD HH:mm:ss Z')}
                      </Descriptions.Item>
                    )}
                  </>
                )}
              </Descriptions>
            ))}
          </section>
        )}
      {source.protocol !== 'modbus-tcp' && !streamPointsOnly(source.protocol) && resources}
    </div>
  );
  const cameraPreview = source.protocol === 'rtsp' && canEdit && (
    <CameraPreview
      key={source.id + ':' + source.configRevision}
      source={source}
      disabled={dirty || managing || savingSource || !!probing || capability.blocked('test')}
    />
  );
  const configFooter = (
    <div className={styles['wizard-footer']}>
      {!remoteReadOnly && (
        <ComButton
          auth={ButtonPermission['uns.sourceManage']}
          loading={probing === 'connection'}
          onClick={() => probe('connection')}
          disabled={dirty || savingSource || !!probing || capability.blocked('test')}
        >
          {t('SourceStream.testConnection')}
        </ComButton>
      )}
      {cameraPreview}
      {!remoteReadOnly && source.protocol !== 'rtsp' && !streamPointsOnly(source.protocol) && (
        <ComButton
          auth={ButtonPermission['uns.sourceManage']}
          loading={probing === 'data'}
          onClick={() => probe('data')}
          disabled={dirty || savingSource || !!probing || capability.blocked('test')}
        >
          {t('SourceStream.validateData')}
        </ComButton>
      )}
      <Space>
        {!embedded && (
          <ComButton onClick={closeConfig} disabled={savingSource}>
            {t('common.cancel')}
          </ComButton>
        )}
        {(canEdit || canManageCredentials) && (
          <ComButton
            className={styles['manage-button']}
            icon={<Save />}
            loading={savingSource}
            onClick={save}
            disabled={
              !document ||
              readingTLS ||
              capability.blocked('configure') ||
              !parametersValid ||
              !dirty ||
              !credentialValid ||
              (configDirty && !canEdit) ||
              (credentialDirty && !canManageCredentials)
            }
          >
            {t('SourceStream.saveSource')}
          </ComButton>
        )}
      </Space>
    </div>
  );
  const overviewPanel = (
    <div className={detailStyles.panel}>
      <div className={detailStyles.body}>
        {!embedded && <h2>{source.name}</h2>}
        <CapabilityReadinessNotice value={capability} />
        {tab !== 'streams' && (
          <>
            {isIngress && (
              <SourceIngressAccess
                source={source}
                onRefresh={refreshSource}
                onCredentials={
                  canManageCredentials
                    ? () => go({ view: 'source', sourceId: source.id, tab: 'connection' })
                    : undefined
                }
                onStream={
                  canViewStreams ? (streamId) => go({ view: 'stream', streamId, sourceId: source.id }) : undefined
                }
                onCreate={canCreateStream ? onCreateStream : undefined}
              />
            )}
            {source.healthMessage && (
              <Alert
                type="warning"
                showIcon
                description={
                  source.protocol === 'opcua' &&
                  source.connectionCheck && <OpcuaCheckDetails source={source} check={source.connectionCheck} />
                }
                message={
                  <span title={t('SourceStream.checkedAt') + ' · ' + formatRegistryTime(source.checkedAt)}>
                    {source.connectionCheck
                      ? sourceCheckMessage(source.connectionCheck, source.protocol, t)
                      : t(source.healthMessage)}
                  </span>
                }
              />
            )}
            {source.dataCheck && (
              <Alert
                type={source.dataCheck.health === 'healthy' ? 'success' : 'warning'}
                showIcon
                message={`${t('SourceStream.validateData')}: ${source.dataCheck.health === 'healthy' ? sourceCheckSuccess(source.dataCheck, source, t) : sourceCheckMessage(source.dataCheck, source.protocol, t)}`}
                description={
                  source.protocol === 'opcua' &&
                  source.dataCheck.health !== 'healthy' && (
                    <OpcuaCheckDetails source={source} check={source.dataCheck} />
                  )
                }
              />
            )}
            <section className={detailStyles.overviewSection}>
              {overview}
              {source.document.description && <p className={detailStyles.description}>{source.document.description}</p>}
            </section>
            {showHttpClientAccess && (
              <section className={detailStyles.httpSummary}>
                <h3>
                  <ProtocolFieldHelp
                    label={t('SourceStream.catalogName.http-client')}
                    hint={t('SourceStream.httpClientAccessHint')}
                  />
                </h3>
                <dl className={detailStyles.httpSummaryFields}>
                  {[
                    {
                      label: t('SourceStream.publicParameters'),
                      keys: Object.keys(source.document.http?.parameters ?? {}),
                    },
                    { label: t('SourceStream.namedSecrets'), keys: source.credentialKeys ?? [] },
                  ].map(({ label, keys }) => (
                    <div key={label}>
                      <dt>{label}</dt>
                      <dd>
                        {keys.length ? (
                          keys.map((key) => (
                            <span key={key} className={detailStyles.configKey}>
                              {key}
                            </span>
                          ))
                        ) : (
                          <span className={detailStyles.configEmpty}>{t('common.none')}</span>
                        )}
                      </dd>
                    </div>
                  ))}
                </dl>
              </section>
            )}
            {deviceAccessCard}
          </>
        )}
        {canViewStreams && (
          <SourceStreams
            key={source.revision}
            source={source}
            listOnly={tab === 'streams'}
            onCreate={canCreateStream && !isIngress && !dirty && !managing ? onCreateStream : undefined}
          />
        )}
      </div>
      <footer className={detailStyles.footer}>
        <Dropdown menu={{ items: manageItems }} placement="topRight" trigger={['click']}>
          <ComButton disabled={managing} icon={<OverflowMenuHorizontal />} aria-label={t('SourceStream.manage')} />
        </Dropdown>
        {canEdit && (
          <ComButton
            disabled={dirty || managing || !!probing || capability.blocked('test')}
            loading={probing === 'connection'}
            icon={<Chemistry />}
            onClick={() => void manageAction(() => probe('connection'))}
          >
            {t('SourceStream.testConnection')}
          </ComButton>
        )}
        {cameraPreview}
        {(canEdit || canManageCredentials) && (
          <ComButton
            type="primary"
            icon={<Edit />}
            disabled={managing}
            onClick={() => go({ view: 'source', sourceId: source.id, tab: 'connection' })}
          >
            {t('common.edit')}
          </ComButton>
        )}
      </footer>
    </div>
  );
  if (source.builtin) return overviewPanel;
  if (embedded) {
    return configOpen ? (
      <div className={detailStyles.config}>
        <ComButton type="text" icon={<ArrowLeft />} onClick={closeConfig} disabled={savingSource}>
          {t('common.back')}
        </ComButton>
        {config}
        {configFooter}
      </div>
    ) : (
      overviewPanel
    );
  }
  return (
    <>
      {overviewPanel}
      <ComDrawer
        closable={!savingSource}
        maskClosable={!savingSource}
        keyboard={!savingSource}
        destroyOnHidden
        extra={null}
        open={configOpen}
        title={
          <div>
            {t('SourceStream.connection')}
            <div className={styles['drawer-subtitle']}>
              {source.name} · {t(sourceIntegrationLabelKey(source.document ?? source))}
            </div>
          </div>
        }
        width={800}
        styles={{
          body: { padding: 24 },
          header: { borderBottom: '1px solid var(--ui-line-color)' },
          footer: { padding: '16px 24px' },
        }}
        footer={configFooter}
        onClose={closeConfig}
      >
        {config}
      </ComDrawer>
    </>
  );
};

export default SourceDetail;
