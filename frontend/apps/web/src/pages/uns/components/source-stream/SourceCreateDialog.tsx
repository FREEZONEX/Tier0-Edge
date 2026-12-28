import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useCallback, useEffect, useRef, useState, type FC } from 'react';
import { Alert, App, Button, Select, Skeleton } from 'antd';
import { ArrowLeft, ChevronDown } from 'lucide-react';
import { Chemistry } from '@carbon/icons-react';
import { v4 as uuid } from 'uuid';
import { isEqual } from 'lodash-es';
import ProModal from '@/components/pro-modal';
import { hasPermission } from '@/utils/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import { useI18nStore } from '@/stores/i18n-store';
import { useTranslate } from '@/hooks';
import { focusInvalidSourceField, sourceFieldIssues } from './source-field-validation';
import {
  type ProtocolDefinition,
  type Source,
  type SourceDocument,
  type SourceTypeDefinition,
} from '@/apis/core-api/source-stream';
import SourceConfigEditor, { readSourceDocument } from './SourceConfigEditor';
import { sourceCatalogPreset } from './source-catalog-preset';
import SourceProtocolIcon, { protocolIconId } from './SourceProtocolIcon';
import { catalogMatch } from './source-catalog-search';
import SourceProtocolCatalog, { type CatalogPosition, type SourceCatalogPreset } from './SourceProtocolCatalog';
import SourceCredentialsFields, {
  EMPTY_SOURCE_CREDENTIALS,
  type SourceCredentialsDraft,
} from './SourceCredentialsFields';
import styles from './index.module.scss';
import { authorizeSource } from './SourceOAuth';
import {
  credentialKindForDocument,
  credentialDraftEntered,
  credentialDraftKeys,
  credentialPayload,
  namedSecretValues,
  tlsCredentialFields,
  tlsCredentialIssue,
  type SourceCredentialPayload,
} from './source-credentials';
import {
  databaseType,
  influxDestination,
  type DatabaseType,
  sourceTypeLabelKey,
  sqlDatabases,
  vendorCredentialDraft,
  missingVendorCredentials,
} from './source-types';
import SourceTLSFields from './SourceTLSFields';
import { withHTTPAuthentication } from './http-source-draft';
import { sourceRequestErrorMessage } from './configuration-error';
import OpcuaCheckDetails from './OpcuaCheckDetails';
import { sourceCheckMessage, sourceCheckSuccess } from './source-check-message';

const inlineErrors = { _noMessage: true };

export function initialSourceDocument(definition: ProtocolDefinition, role?: 'client' | 'server'): SourceDocument {
  const doc = definition.document;
  return {
    ...doc,
    ...(doc.protocol === 'usb-hid' ? { endpoint: '' } : {}),
    ...(doc.protocol === 'tcp' && role === 'server' ? { endpoint: '' } : {}),
    ...(role ? { role } : {}),
    ...(doc.protocol === 'open-protocol'
      ? {
          endpoint: doc.endpoint || 'tcp://127.0.0.1:4545',
          openProtocol: {
            controllerName: doc.openProtocol?.controllerName || 'Controller1',
            cellId: doc.openProtocol?.controllerName ? (doc.openProtocol.cellId ?? 1) : 1,
            channelId: doc.openProtocol?.controllerName ? (doc.openProtocol.channelId ?? 1) : 1,
            ...(doc.openProtocol?.bufferLimit ? { bufferLimit: doc.openProtocol.bufferLimit } : {}),
            ...(doc.openProtocol?.historyStartId ? { historyStartId: doc.openProtocol.historyStartId } : {}),
            ...(doc.openProtocol?.historyEndId ? { historyEndId: doc.openProtocol.historyEndId } : {}),
          },
        }
      : {}),
    ...(doc.protocol === 'file-read'
      ? {
          endpoint: doc.endpoint || 'https://files.example.com',
          file: {
            ...doc.file,
            resources:
              doc.file?.resources?.length || doc.file?.directories?.length
                ? doc.file.resources
                : [{ id: 'file_1', path: 'data.csv' }],
          },
        }
      : {}),
    ...(doc.mqtt && (role ?? doc.role) !== 'server' && !doc.endpoint ? { endpoint: 'mqtt://' } : {}),
    ...(doc.mqtt ? { mqtt: { ...doc.mqtt, clientId: doc.mqtt.clientId || 'tier0-' + uuid() } } : {}),
    ...(doc.protocol === 'http-api' && role
      ? {
          endpoint: role === 'server' ? 'http://managed' : doc.endpoint,
          http: {
            ...doc.http,
            ...(role === 'server'
              ? { authentication: 'bearer' as const, anonymous: false, port: 0 }
              : { authentication: 'none' as const, anonymous: undefined, port: undefined }),
          },
        }
      : {}),
  };
}
const SourceCreateDialog: FC<{
  open: boolean;
  mqttClient?: boolean;
  onClose: () => void;
  onCreated: (source: Source) => void;
  proposal?: { name: string; protocol: string; endpoint: string; topicFilter?: string };
  confirmDocument?: (document: SourceDocument, credential: SourceCredentialPayload | undefined) => Promise<Source>;
}> = ({ open, mqttClient = false, proposal, confirmDocument, onClose, onCreated }) => {
  // The workflow read refreshes its object without changing the proposal.
  const proposedName = proposal?.name;
  const proposedProtocol = proposal?.protocol;
  const proposedEndpoint = proposal?.endpoint;
  const proposedTopicFilter = proposal?.topicFilter;
  const sourceStreamApi = useSourceStreamApi();
  const sourceScope = useSourceStreamScope();
  const t = useTranslate();
  const { message } = App.useApp();
  const [protocols, setProtocols] = useState<ProtocolDefinition[]>([]);
  const [sourceTypes, setSourceTypes] = useState<SourceTypeDefinition[]>([]);
  const [raw, setRaw] = useState('');
  const [selected, setSelected] = useState<string>();
  const messages = useI18nStore((state) => state.langMessages);
  const catalogPosition = useRef<CatalogPosition>();
  const [search, setSearch] = useState('');
  const [categoryFilter, setCategoryFilter] = useState('all');
  const [catalogOpen, setCatalogOpen] = useState(!mqttClient);
  const drafts = useRef<Record<string, string>>({});
  const [draftKey, setDraftKey] = useState('');
  const httpOAuthDraft = useRef<NonNullable<SourceDocument['http']>['oauth']>();
  const [error, setError] = useState<string>();
  const [showValidation, setShowValidation] = useState(false);
  const [loading, setLoading] = useState(false);
  const [pendingAction, setPendingAction] = useState<'save' | 'test'>();
  const saving = Boolean(pendingAction);
  const formRef = useRef<HTMLDivElement>(null);
  const [readingTLS, setReadingTLS] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [failed, setFailed] = useState(false);
  const [credentials, setCredentials] = useState<Record<string, SourceCredentialsDraft>>({});
  const [createdSource, setCreatedSource] = useState<Source>();
  const [configurationIssue, setConfigurationIssue] = useState<string>();
  const onConfigValidityChange = useCallback((_valid: boolean, _dirty: boolean, issue?: string) => {
    setConfigurationIssue(issue);
  }, []);
  const savedCredential = useRef<ReturnType<typeof credentialPayload>>();
  const createIntent = useRef<{ fingerprint: string; key: string }>();
  const document = readSourceDocument(raw);
  const isOAuth = (document?.protocol || selected) === 'oauth2';
  const isHid = selected === 'usb-hid';
  const protocol = protocols.find((item) => item.id === (document?.protocol || selected));
  const profile = sourceTypes.find((item) => item.id === document?.sourceType);
  const operations = profile?.operations;
  const reads = operations?.filter((operation) => operation.readOnly === true).length || 0;
  const writes = operations?.filter((operation) => operation.readOnly === false).length || 0;
  const isHTTPClient = Boolean(document?.http && document.role !== 'server');
  const isGenericHTTP = isHTTPClient && !document?.sourceType;
  const database = document && databaseType(document);
  const preset = document && sourceCatalogPreset(document.protocol, document.extensions?.catalogPreset, document.role);
  const profileName = profile
    ? t(`SourceStream.vendorName.${profile.id}`)
    : preset
      ? t(`SourceStream.catalogName.${preset}`)
      : (database || document?.protocol === 'rtsp') && document
        ? t(sourceTypeLabelKey(document))
        : isHTTPClient
          ? t('SourceStream.catalogName.http-client')
          : protocol?.name;
  const connectorDescription =
    document &&
    ((profile && messages[`SourceStream.vendorHint.${profile.id}`]) ||
      messages[`SourceStream.catalogHint.${protocolIconId(document)}`] ||
      profile?.description ||
      (isHTTPClient && messages['SourceStream.catalogHint.http-client']));
  const httpTemplates = sourceTypes.filter(
    (item) =>
      item.id !== 'plant0-simctl' &&
      protocols.some(
        (protocol) =>
          protocol.id === item.protocol && (protocol.roles?.includes('client') ?? item.document.role === 'client')
      )
  );
  const fileScheme = document?.protocol === 'file-read' ? document.endpoint.split(':', 1)[0] : undefined;
  const { scope: credentialScope, key: credentialKey } = credentialDraftKeys(document, draftKey);
  const canManageCredentials = hasPermission(ButtonPermission['uns.sourceCredentials']);
  const supportsCredentials = Boolean(protocol?.credentialKinds.length);
  const draftCredential =
    credentials[credentialKey] ||
    (isOAuth
      ? { ...EMPTY_SOURCE_CREDENTIALS, kind: 'oauth2' as const }
      : {
          ...EMPTY_SOURCE_CREDENTIALS,
          kind: document
            ? credentialKindForDocument(document, document.protocol === 'edge-sql' ? 'basic' : 'none')
            : 'none',
        });
  const credential: SourceCredentialsDraft = {
    ...draftCredential,
    tls: !fileScheme || fileScheme === 'https' ? credentials[credentialScope]?.tls : undefined,
    kind:
      document?.role === 'server' && document.protocol !== 'http-api'
        ? 'basic'
        : isOAuth
          ? 'oauth2'
          : document && (!createdSource || document.http)
            ? credentialKindForDocument(document, draftCredential.kind)
            : draftCredential.kind,
  };
  const submittedCredential = vendorCredentialDraft(profile, credential);
  const missingKeys = missingVendorCredentials(profile, submittedCredential);
  const credentialIssue = () => {
    if (!document || (sourceScope.nodeId && document.protocol === 'rtsp')) return 'invalidConfiguration';
    if (
      supportsCredentials &&
      !canManageCredentials &&
      (credential.kind !== 'none' || credentialDraftEntered(credential))
    )
      return 'credentialPermission';
    if (missingKeys.length)
      return profile?.credentialAnyOf?.includes(missingKeys[0]) ? 'credentialAlternatives' : 'missingVendorCredential';
    const tlsIssue = tlsCredentialIssue(document, submittedCredential);
    if (tlsIssue) return tlsIssue;
    if (!namedSecretValues(submittedCredential)) return 'invalidNamedSecrets';
    const oauth = document.http?.oauth;
    if (oauth && oauth.clientAuthentication !== 'none' && !credential.secret) return 'oauth.secretRequired';
    if (!supportsCredentials || (credential.kind === 'none' && !credentialDraftEntered(credential))) return;
    if (!credentialPayload(document, submittedCredential))
      return document.extensions?.influxdb2 ? 'influxTokenRequired' : 'credentialsRequired';
  };
  const update = (value: string) => {
    setRaw(value);
    setError(undefined);
    if (draftKey) drafts.current[draftKey] = value;
  };
  const authenticationFields = supportsCredentials && (
    <SourceCredentialsFields
      showValidation={showValidation}
      protocol={document?.protocol === 'mqtt' || document?.protocol === 'opcua' ? document.protocol : undefined}
      snmp={document?.protocol === 'snmp'}
      influx={document && influxDestination(document)}
      fixedKind={Boolean(profile) || document?.protocol === 'opcda' || database === 'odbc'}
      allowBearer={isHTTPClient || document?.protocol === 'http-api'}
      allowMQTTCertificates={
        document?.protocol === 'mqtt' && document.role !== 'server' && document.endpoint.startsWith('mqtts://')
      }
      allowOAuth={isOAuth || (isGenericHTTP && !database && protocols.some((item) => item.id === 'oauth2'))}
      requireOAuthSecret={document?.http?.oauth?.clientAuthentication !== 'none'}
      allowAnonymous={document?.role !== 'server' || Boolean(document?.http?.anonymous)}
      fileKinds={fileScheme ? protocol?.credentialSchemes?.[fileScheme] : undefined}
      vendorKeys={profile?.credentialKeys}
      missingKeys={missingKeys}
      credentialAnyOf={profile?.credentialAnyOf}
      allowNamedSecrets={isGenericHTTP && !database}
      serverBearer={document?.protocol === 'http-api' && document.role === 'server'}
      value={credential}
      canManage={canManageCredentials}
      disabled={saving}
      retry={Boolean(createdSource && (isHTTPClient || createdSource.document.credentialRef))}
      onChange={(value) => {
        if (saving || !canManageCredentials) return;
        if (createdSource && value.kind !== credential.kind && (isHTTPClient || createdSource.document.credentialRef))
          return;
        if (document && isGenericHTTP && value.kind !== credential.kind) {
          if (document.http?.oauth) httpOAuthDraft.current = document.http.oauth;
          const nextKey = `${credentialScope}:${value.kind}`;
          setCredentials((current) => ({
            ...current,
            [credentialKey]: credential,
            [nextKey]: current[nextKey] || { ...EMPTY_SOURCE_CREDENTIALS, kind: value.kind },
          }));
          update(
            JSON.stringify(
              withHTTPAuthentication(
                document,
                value.kind,
                httpOAuthDraft.current || protocols.find((item) => item.id === 'oauth2')?.document.http?.oauth
              ),
              null,
              2
            )
          );
        } else {
          setCredentials((current) => ({ ...current, [credentialKey]: value }));
          if (document?.protocol === 'http-api' && value.kind !== credential.kind)
            update(JSON.stringify({ ...document, http: { ...document.http, authentication: value.kind } }, null, 2));
          setError(undefined);
        }
      }}
    />
  );
  useEffect(() => {
    if (!open) {
      setCredentials({});
      setCreatedSource(undefined);
      drafts.current = {};
      httpOAuthDraft.current = undefined;
      savedCredential.current = undefined;
      createIntent.current = undefined;
      return;
    }
    let alive = true;
    setLoading(true);
    setFailed(false);
    setRaw('');
    setDraftKey('');
    setSelected(undefined);
    setCatalogOpen(!mqttClient);
    setShowValidation(false);
    catalogPosition.current = undefined;
    setSearch('');
    setCategoryFilter('all');
    setError(undefined);
    setConfigurationIssue(undefined);
    setCredentials({});
    setCreatedSource(undefined);
    httpOAuthDraft.current = undefined;
    savedCredential.current = undefined;
    createIntent.current = undefined;
    drafts.current = {};
    sourceStreamApi
      .protocols()
      .then((result) => {
        if (alive) {
          const available = sourceScope.nodeId
            ? result.list.filter((item) => !['rtsp', 'usb-hid'].includes(item.id))
            : result.list;
          setProtocols(available);
          setSourceTypes(result.sourceTypes || []);
          if (mqttClient) {
            const broker = result.list.find((item) => item.id === 'mqtt' && item.roles?.includes('client'));
            if (broker) select(broker, 'client');
            else setFailed(true);
          } else if (proposedProtocol) {
            const proposed = available.find((item) => item.id === proposedProtocol);
            if (proposed) select(proposed, proposed.roles?.includes('client') ? 'client' : undefined);
          }
        }
      })
      .catch(() => alive && setFailed(true))
      .finally(() => alive && setLoading(false));
    return () => {
      alive = false;
    };
  }, [
    attempt,
    open,
    mqttClient,
    sourceStreamApi,
    proposedProtocol,
    proposedName,
    sourceScope.nodeId,
    proposedEndpoint,
    proposedTopicFilter,
  ]);
  const select = (
    definition: ProtocolDefinition,
    role?: 'client' | 'server',
    sourceType?: SourceTypeDefinition,
    database?: DatabaseType,
    preset?: SourceCatalogPreset
  ) => {
    if (saving || createdSource) return;
    const initial = sourceType
      ? { ...sourceType.document, sourceType: sourceType.id, role: 'client' as const }
      : initialSourceDocument(definition, role);
    if (preset) initial.extensions = { ...initial.extensions, catalogPreset: preset };
    if (preset === 'sinumerik' && initial.opcua) {
      initial.opcua = { ...initial.opcua, nodeIds: ['ns=2;s=/Channel/Parameter/R'] };
    }
    if (preset === 'telegraf' && initial.mqtt) {
      initial.name = t('SourceStream.catalogName.telegraf');
      initial.mqtt = {
        ...initial.mqtt,
        qos: 1,
        topicFilters: ['telegraf/#'],
        publishTopics: ['tier0/telegraf/return'],
      };
    }
    if ((preset === 'aws-iot-core' || preset === 'azure-iot-hub') && initial.mqtt) {
      initial.endpoint = 'mqtts://';
      initial.mqtt = { ...initial.mqtt, deviceIdentity: true, qos: 1, topicFilters: [] };
      if (preset === 'azure-iot-hub') {
        initial.mqtt.clientId = 'device-id';
        initial.mqtt.topicFilters = ['devices/device-id/messages/devicebound/#'];
        initial.mqtt.publishTopics = ['devices/device-id/messages/events/'];
      }
      const { key } = credentialDraftKeys(initial, preset);
      setCredentials((current) => ({
        ...current,
        [key]: current[key] || {
          ...EMPTY_SOURCE_CREDENTIALS,
          kind: preset === 'aws-iot-core' ? 'custom' : 'basic',
        },
      }));
    }
    if (database === 'influxdb') {
      initial.extensions = { ...initial.extensions, influxdb18: { database: '' } };
      initial.endpoint = '';
    } else if (database === 'odbc') {
      initial.endpoint = 'odbc://';
      initial.sql = {};
    } else if (database) {
      initial.endpoint = database + '://:' + sqlDatabases[database].port + '/';
      initial.sql = { tlsMode: 'verify-full' };
    }
    if (proposedProtocol === definition.id) {
      if (proposedName) initial.name = proposedName;
      if (proposedEndpoint) initial.endpoint = proposedEndpoint;
      if (initial.mqtt && initial.role !== 'server' && proposedTopicFilter) {
        initial.mqtt = { ...initial.mqtt, topicFilters: [proposedTopicFilter] };
      }
    }
    const key = preset || database || sourceType?.id || (role ? `${definition.id}:${role}` : definition.id);
    const value = (definition.id !== 'usb-hid' && drafts.current[key]) || JSON.stringify(initial, null, 2);
    setDraftKey(key);
    setSelected(definition.id);
    setRaw(value);
    drafts.current[key] = value;
    setConfigurationIssue(definition.id === 'usb-hid' ? 'hid.confirmRequired' : undefined);
    setError(undefined);
    setCatalogOpen(false);
    setShowValidation(false);
    if (sourceType) {
      const { key: credentialKey } = credentialDraftKeys(initial, key);
      setCredentials((current) => ({
        ...current,
        [credentialKey]: current[credentialKey] || {
          ...EMPTY_SOURCE_CREDENTIALS,
          kind: credentialKindForDocument(initial),
          namedSecrets:
            initial.http?.authentication === 'custom'
              ? sourceType.credentialKeys?.map((name) => ({ name, value: '' }))
              : undefined,
        },
      }));
    }
  };
  const save = async (test = false, authorize = false) => {
    if (saving || readingTLS) return;
    setShowValidation(true);
    const issues = sourceFieldIssues(document);
    const issue = Object.values(issues)[0] || configurationIssue || credentialIssue();
    if (issue || !document) {
      const shownInline = await focusInvalidSourceField(formRef.current);
      setError(
        shownInline
          ? undefined
          : t('SourceStream.' + (issue || 'invalidConfiguration'), {
              fields: missingKeys.map((key) => t(`SourceStream.vendorField.${key}`, undefined, key)).join(' / '),
            })
      );
      return;
    }
    const credentialInput = credentialPayload(document, submittedCredential);
    const missingTLS = tlsCredentialFields.find(
      (field) => savedCredential.current?.values?.[field] && !credentialInput?.values?.[field]
    );
    if (missingTLS) {
      setError(t('SourceStream.tls.keepSaved', { field: t(`SourceStream.tls.${missingTLS}`) }));
      return;
    }
    if (savedCredential.current && !credentialInput) {
      setError(t('SourceStream.credentialsRequired'));
      return;
    }
    setError(undefined);
    setPendingAction(test ? 'test' : 'save');
    let source = createdSource;
    let failureKey = 'SourceStream.createFailed';
    const remember = (saved: Source) => {
      setCreatedSource(saved);
      setRaw(JSON.stringify(saved.document, null, 2));
      return saved;
    };
    try {
      if (!source) {
        if (confirmDocument) {
          source = remember(await confirmDocument(document, credentialInput));
        } else {
          const fingerprint = JSON.stringify({ document, credentialInput });
          if (createIntent.current?.fingerprint !== fingerprint) createIntent.current = { fingerprint, key: uuid() };
          source = remember(
            await sourceStreamApi.createSourceDocument(
              document,
              credentialInput,
              createIntent.current.key,
              inlineErrors
            )
          );
        }
        savedCredential.current = credentialInput;
        createIntent.current = undefined;
      } else {
        if (!isEqual(document, readSourceDocument(JSON.stringify(source.document)))) {
          source = remember(
            await sourceStreamApi.updateSource(source.id, document, { expectedRevision: source.revision }, inlineErrors)
          );
        }
        if (credentialInput && !isEqual(credentialInput, savedCredential.current)) {
          failureKey = 'SourceStream.credentialSaveFailed';
          source = remember(
            await sourceStreamApi.credentials(
              source.id,
              { ...credentialInput, expectedRevision: source.revision },
              inlineErrors
            )
          );
          savedCredential.current = credentialInput;
        }
      }
      if (test) {
        failureKey = 'SourceStream.connectionTestFailed';
        const check = await sourceStreamApi.probe(source.id, undefined, 'connection', inlineErrors);
        source = {
          ...source,
          health: check.health,
          connectionCheck: check,
          checkedAt: check.checkedAt,
          healthMessage: check.health === 'healthy' ? '' : check.message,
        };
        setCreatedSource(source);
        if (check.health !== 'healthy') {
          setError(sourceCheckMessage(check, source.protocol, t));
          return;
        }
      }
      if (
        (isOAuth && document.http?.oauth?.grantType !== 'client_credentials') ||
        (document.sourceType === 'ngp' && authorize)
      ) {
        failureKey = 'SourceStream.oauth.startFailed';
        await authorizeSource(source.id, sourceStreamApi);
        return;
      }
      setCredentials({});
      message.success(
        test && source.connectionCheck?.health === 'healthy'
          ? t('SourceStream.savedAndChecked', { result: sourceCheckSuccess(source.connectionCheck, source, t) })
          : t('SourceStream.created')
      );
      onCreated(source);
    } catch (cause) {
      setError(sourceRequestErrorMessage(cause, t, failureKey, Boolean(source)));
    } finally {
      setPendingAction(undefined);
    }
  };
  const saveSourceButton = (
    <Button
      type={mqttClient ? 'default' : 'primary'}
      className={mqttClient ? undefined : styles['manage-button']}
      loading={pendingAction === 'save'}
      disabled={!document || saving || readingTLS}
      onClick={() => void save(false, document?.sourceType === 'ngp')}
    >
      {t(document?.sourceType === 'ngp' ? 'SourceStream.oauth.continue' : 'SourceStream.saveSource')}
    </Button>
  );
  const saveAndTestButton = (
    <Button
      type={mqttClient ? 'primary' : 'default'}
      className={mqttClient ? styles['manage-button'] : undefined}
      icon={<Chemistry />}
      loading={pendingAction === 'test'}
      disabled={!document || saving || readingTLS}
      onClick={() => void save(true)}
    >
      {t('SourceStream.saveAndTest')}
    </Button>
  );
  return (
    <ProModal
      footer={
        catalogOpen ? null : (
          <div className={styles['source-submit']}>
            {createdSource && !error && !saving && (
              <Alert type="info" showIcon message={t('SourceStream.sourceSavedForRetry', { id: createdSource.id })} />
            )}
            {error && (
              <Alert
                className={styles['source-submit-error']}
                type="error"
                showIcon
                message={error}
                description={
                  createdSource ? (
                    <>
                      <div>{t('SourceStream.sourceSavedForRetry', { id: createdSource.id })}</div>
                      <OpcuaCheckDetails source={createdSource} check={createdSource.connectionCheck} />
                    </>
                  ) : undefined
                }
              />
            )}
            <div className={styles['wizard-footer']}>
              <div className={styles['wizard-actions']}>
                {isHid ? (
                  <Button
                    type="primary"
                    loading={saving}
                    disabled={!document || Boolean(configurationIssue)}
                    onClick={() => void save()}
                  >
                    {t('SourceStream.saveSource')}
                  </Button>
                ) : isOAuth ? (
                  <Button
                    type="primary"
                    className={styles['manage-button']}
                    loading={saving}
                    onClick={() => void save()}
                    disabled={!document || readingTLS}
                  >
                    {t(
                      document?.http?.oauth?.grantType === 'client_credentials'
                        ? 'SourceStream.saveSource'
                        : 'SourceStream.oauth.continue'
                    )}
                  </Button>
                ) : (
                  <>
                    {mqttClient ? saveSourceButton : saveAndTestButton}
                    {mqttClient ? saveAndTestButton : saveSourceButton}
                  </>
                )}
              </div>
            </div>
          </div>
        )
      }
      open={open}
      title={
        catalogOpen ? (
          <div className={styles.dialogTitle}>
            <strong>{t('SourceStream.addSource')}</strong>
          </div>
        ) : (
          <div className={styles.configureHeader}>
            <Button
              type="text"
              className={styles.headerBack}
              disabled={saving || Boolean(createdSource)}
              icon={<ArrowLeft size={16} aria-hidden />}
              onClick={() => {
                if (mqttClient) return onClose();
                setCatalogOpen(true);
                setError(undefined);
              }}
            >
              {t('common.back')}
            </Button>
            <h3 className={styles.configHeading}>{t('SourceStream.configureConnection')}</h3>
          </div>
        )
      }
      width={catalogOpen ? 1040 : 900}
      styles={{
        content: { padding: 0, borderRadius: 4, overflow: 'hidden', background: 'var(--ui-bg-color)' },
        header: { margin: 0 },
        footer: { padding: '12px 20px', margin: 0 },
      }}
      className={
        catalogOpen
          ? styles['catalog-modal']
          : `${styles['source-wizard']} ${styles['source-create']} ${isHid ? styles['oauth-create'] : ''}`
      }
      fullScreenable={false}
      draggable={false}
      closable={!saving}
      maskClosable={!saving}
      keyboard={!saving}
      onCancel={() => {
        if (saving) return;
        setCredentials({});
        if (createdSource) onCreated(createdSource);
        else onClose();
      }}
      destroyOnHidden
    >
      <>
        {loading ? (
          <div className={styles.loadingBody}>
            <Skeleton active paragraph={{ rows: 5 }} />
          </div>
        ) : failed ? (
          <Alert
            type="error"
            message={t('SourceStream.loadFailed')}
            showIcon
            action={<Button onClick={() => setAttempt((value) => value + 1)}>{t('UnsMeta.retry')}</Button>}
          />
        ) : catalogOpen ? (
          !loading && (
            <SourceProtocolCatalog
              position={catalogPosition}
              protocols={protocols}
              sourceTypes={sourceTypes}
              search={search}
              setSearch={setSearch}
              categoryFilter={categoryFilter}
              setCategoryFilter={setCategoryFilter}
              onSelect={select}
            />
          )
        ) : (
          <div className={styles['wizard-layout']}>
            <aside className={styles.protocolRail}>
              <div className={styles.railIdentity}>
                {document && <SourceProtocolIcon protocol={protocolIconId(document)} />}
                <strong>{profileName || selected}</strong>
              </div>
              {connectorDescription && <p>{connectorDescription}</p>}
              {operations?.length && reads + writes === operations.length ? (
                <p>{t('SourceStream.declaredOperations', { reads, writes })}</p>
              ) : null}
            </aside>
            <div ref={formRef} className={styles['wizard-content']}>
              <SourceConfigEditor
                protocol={selected}
                definition={protocol}
                key={draftKey}
                profile={profile}
                creating
                showValidation={showValidation}
                sourceId={createdSource?.id}
                readOnly={saving}
                value={raw}
                onChange={update}
                onValidityChange={onConfigValidityChange}
                section="connection"
                templateField={
                  isHTTPClient &&
                  !database && (
                    <label className={`${styles.field} ${styles['http-template']}`}>
                      <span>{t('SourceStream.httpTemplate')}</span>
                      <Select
                        aria-label={t('SourceStream.httpTemplate')}
                        suffixIcon={<ChevronDown size={16} aria-hidden />}
                        showSearch
                        filterOption={(input, option) => {
                          const template = httpTemplates.find((item) => item.id === option?.value);
                          return Boolean(
                            catalogMatch(
                              input,
                              option?.value || 'http-client',
                              option?.label || '',
                              template?.name,
                              undefined,
                              template?.operations
                            )
                          );
                        }}
                        value={profile?.id || ''}
                        optionRender={({ data }) => (
                          <span className={styles['source-type-option']}>
                            <SourceProtocolIcon small protocol={String(data.value || 'http-client')} />
                            {data.label}
                          </span>
                        )}
                        disabled={saving || Boolean(createdSource)}
                        options={[
                          { value: '', label: t('SourceStream.httpGeneric') },
                          ...httpTemplates.map((item) => ({
                            value: item.id,
                            label: t(`SourceStream.vendorName.${item.id}`),
                          })),
                        ]}
                        onChange={(id) => {
                          const next = httpTemplates.find((item) => item.id === id);
                          const definition = protocols.find((item) => item.id === (next?.protocol || 'http-api'));
                          if (definition) select(definition, 'client', next);
                        }}
                      />
                    </label>
                  )
                }
                connectionExtra={authenticationFields}
              />
              {document && (
                <SourceTLSFields
                  key={credentialScope}
                  document={document}
                  onDocumentChange={saving ? undefined : (next) => update(JSON.stringify(next, null, 2))}
                  canManageCredentials={canManageCredentials}
                  value={credential}
                  savedValues={savedCredential.current?.values}
                  onReadingChange={setReadingTLS}
                  disabled={saving || !canManageCredentials}
                  onChange={(value) => {
                    setCredentials((current) => ({
                      ...current,
                      [credentialScope]: {
                        ...(current[credentialScope] ||
                          (credentialKey === credentialScope ? credential : EMPTY_SOURCE_CREDENTIALS)),
                        tls: value.tls,
                      },
                    }));
                    setError(undefined);
                  }}
                />
              )}
            </div>
          </div>
        )}
      </>
    </ProModal>
  );
};
export default SourceCreateDialog;
