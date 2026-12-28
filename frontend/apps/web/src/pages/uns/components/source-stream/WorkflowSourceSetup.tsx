import { sourceCheckMessage, sourceCheckSuccess, sourceHealthLabelKey } from './source-check-message';
import { useEffect, useMemo, useState } from 'react';
import { Alert, App, AutoComplete, Badge, Input, Select, Spin, Tag } from 'antd';
import { ChevronDown, Plug } from '@carbon/icons-react';
import { sql as sqlLang } from '@codemirror/lang-sql';
import { EditorView } from '@codemirror/view';
import { sameRuntimeInt64 } from '@/apis/core-api/runtime-int64';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { type Source } from '@/apis/core-api/source-stream';
import { useTranslate } from '@/hooks';
import { useThemeStore } from '@/stores/theme-store';
import ComButton from '@/components/com-button';
import ProCodemirror from '@/components/pro-codemirror';
import SourceProtocolIcon, { protocolIconId } from './SourceProtocolIcon';
import { getStreamCodemirrorTheme } from './stream-codemirror-theme';
import { hasPermission } from '@/utils/auth';
import { credentialKindForDocument } from './source-credentials';
import { isOdbc, isOdbcWriter } from './odbc';
import OdbcSchemaBrowser from './OdbcSchemaBrowser';
import WorkflowEventResources from './WorkflowEventResources';
import SourcePicker from './SourcePicker';
import SourceCreateDialog from './SourceCreateDialog';
import { ButtonPermission } from '@/common-types/button-permission';
import { isWorkflowHTTP as isHTTP, usesResourceCatalog } from './workflow-initial';
import { CAMERA_EVENTS, sourceInsertionModes } from './program-document';
import { workflowSource, type WorkflowSource, type WorkflowConnection } from './program-workflow';
import HelpTooltip from '@/components/help-tooltip';
import styles from './workflow.module.scss';

function resourceLabel(source: Source) {
  if (source.document.sourceType) return 'Workflow.apiOperation';
  switch (source.protocol) {
    case 'mqtt':
      return 'SourceStream.topicFilters';
    case 'modbus-tcp':
      return 'Workflow.modbusRange';
    case 'usb-hid':
      return 'Workflow.readerInput';
    case 'edge-sql':
      return 'SourceStream.sql.queryName';
    case 'file-read':
      return 'Workflow.fileResource';
    case 'open-protocol':
      return 'Workflow.toolResult';
    case 'opcua':
      return 'SourceStream.nodeIds';
    default:
      return 'SourceStream.nativeResource';
  }
}

export default function WorkflowSourceSetup({
  value,
  event,
  onChange,
  operation,
  boundSource,
  stepId,
  connections = [],
  onSourceLoaded,
}: {
  value?: WorkflowSource;
  event: boolean;
  onChange: (source: WorkflowSource, operation?: 'read' | 'request') => void;
  operation?: 'read' | 'request';
  boundSource?: Source;
  stepId: string;
  connections?: WorkflowConnection[];
  onSourceLoaded?: (source: Source) => void;
}) {
  const t = useTranslate();
  const theme = useThemeStore((state) => state.theme);
  const { message } = App.useApp();
  const sourceStreamApi = useSourceStreamApi();
  const [enabling, setEnabling] = useState(false);
  const [picker, setPicker] = useState(false);
  const [creating, setCreating] = useState(false);
  const [source, setSource] = useState<Source>();
  const [catalog, setCatalog] = useState<Awaited<ReturnType<typeof sourceStreamApi.resourceCatalog>>['resources']>([]);
  const [loading, setLoading] = useState(false);
  const [failed, setFailed] = useState(false);
  const [retry, setRetry] = useState(0);
  useEffect(() => {
    let alive = true;
    setSource(undefined);
    setCatalog([]);
    setLoading(!!value?.id);
    setFailed(false);
    if (value?.id) {
      setLoading(true);
      (boundSource && sameRuntimeInt64(boundSource.id, value.id) && !retry
        ? Promise.resolve(boundSource)
        : sourceStreamApi.source(value.id)
      )
        .then(async (item) => {
          if (!alive) return;
          setSource(item);
          onSourceLoaded?.(item);
          if (usesResourceCatalog(item)) {
            const result = await sourceStreamApi.resourceCatalog(item.id, item.configRevision);
            if (alive) setCatalog(result.resources);
          }
        })
        .catch(() => {
          if (alive) setFailed(true);
        })
        .finally(() => {
          if (alive) setLoading(false);
        });
    }
    return () => {
      alive = false;
    };
  }, [value?.id, boundSource, retry, sourceStreamApi]);
  const canViewConfig = hasPermission(ButtonPermission['uns.sourceManage']);
  const resources = useMemo(() => {
    const resources = new Map(
      (source?.resources ?? [])
        .filter(
          (item) => source && sourceInsertionModes(source, item.id, item).includes(event ? 'source-event' : 'read')
        )
        .map((item) => [item.id, item.name])
    );
    for (const item of catalog) {
      const supported = event
        ? source && ['mqtt', 'modbus-tcp'].includes(source.protocol) && item.modes?.includes('receive')
        : source?.protocol !== 'mqtt' && (item.modes?.includes('read') || item.metadata?.streamReadSupported === true);
      if (supported) {
        const controller = source?.protocol === 'open-protocol' && item.metadata?.controllerName;
        resources.set(item.resourceRef, typeof controller === 'string' ? item.name + ' · ' + controller : item.name);
      }
    }
    if (source?.protocol === 'rtsp' && event) resources.set(CAMERA_EVENTS, t('SourceStream.camera.events'));
    if (source?.protocol === 'usb-hid' && event) resources.set('usb-hid:text', t('Workflow.deviceText'));
    if (source?.protocol === 'tcp' && event) resources.set('tcp:frames', t('TCP.frames'));
    if (source?.protocol === 'opcua' && source.document.role === 'server') {
      for (const node of source.document.opcua?.serverNodes ?? []) {
        const eligibleNode =
          node.nodeClass === 'Variable' && (event ? node.direction !== 'egress' : node.direction !== 'ingress');
        const ref = 'opcua:' + node.id;
        if (eligibleNode && !resources.has(ref)) {
          resources.set(ref, `${node.name || node.id} (${node.dataType})`);
        }
      }
    }
    if (source?.protocol === 'modbus-tcp') {
      for (const range of source.document.modbus?.ranges ?? []) {
        const ref = 'modbus:' + range.id;
        if (resources.has(ref)) {
          const unitId = range.unitId ?? source.document.modbus?.unitId;
          const rangeLabel = `${range.table} · ${range.address}–${range.address + range.quantity - 1}`;
          resources.set(
            ref,
            [range.id, unitId === undefined ? '' : t('SourceStream.unitId') + ' ' + unitId, rangeLabel]
              .filter(Boolean)
              .join(' · ')
          );
        }
      }
    }
    if (source?.protocol === 'file-read' && canViewConfig) {
      for (const file of source.document.file?.resources ?? []) {
        const ref = 'file:' + file.id;
        if (resources.has(ref)) resources.set(ref, file.path);
        for (const table of file.tables ?? []) {
          const tableRef = 'qc2000:' + file.id + ':' + table;
          if (resources.has(tableRef)) resources.set(tableRef, file.path + ' · ' + table);
        }
      }
    }
    return resources;
  }, [source, event, catalog, t, canViewConfig]);
  const selectedResource = value?.resource ?? '';
  const streamSQL =
    !event &&
    source?.protocol === 'edge-sql' &&
    !isOdbcWriter(source.document) &&
    !source.document.sql?.query &&
    !Object.keys(source.document.sql?.queries ?? {}).length;
  const selectedQuery =
    source?.protocol === 'edge-sql' && selectedResource.startsWith('sql:')
      ? source.document.sql?.queries?.[selectedResource.slice(4)]
      : undefined;
  const selectResource = (resource: string, additionalResources?: string[]) => {
    if (!source) return;
    const next = workflowSource(source, resource);
    if (event && additionalResources?.length) next.additionalResources = additionalResources;
    if (event && source.protocol === 'mqtt' && value?.qos !== undefined) next.qos = value.qos;
    onChange(next);
  };
  const soleResource = !loading && !failed && resources.size === 1 ? [...resources.keys()][0] : undefined;
  useEffect(() => {
    if (!source || !soleResource || value?.resource) return;
    const next = workflowSource(source, soleResource);
    if (event && source.protocol === 'mqtt' && value?.qos !== undefined) next.qos = value.qos;
    onChange(next);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [source?.id, soleResource, value?.resource]);
  const canDiscover = (item: Source) =>
    (!event && !!item.document.sourceType) ||
    (item.document.role === 'server' && (item.protocol === 'opcua' || (event && item.protocol === 'mqtt')));
  const eligible = (item: Source) =>
    !isOdbcWriter(item.document) &&
    ((!event &&
      (isHTTP(item) ||
        (boundSource?.protocol === 'opcua' && item.document.role !== 'server' && item.protocol !== 'rtsp'))) ||
      (event && (item.protocol === 'usb-hid' || item.protocol === 'rtsp')) ||
      (usesResourceCatalog(item) &&
        (event ? ['mqtt', 'modbus-tcp'].includes(item.protocol) : item.protocol !== 'mqtt')) ||
      canDiscover(item) ||
      item.resources.some((resource) =>
        sourceInsertionModes(item, resource.id, resource).includes(event ? 'source-event' : 'read')
      ));
  const probe = async () => {
    if (!source) return;
    setEnabling(true);
    try {
      const result = await sourceStreamApi.probe(source.id);
      if (result.health === 'healthy') message.success(sourceCheckSuccess(result, source, t));
      else message.warning(sourceCheckMessage(result, source.protocol, t));
      setRetry((count) => count + 1);
    } catch {
      /* 请求层报告错误；保留来源配置。 */
    } finally {
      setEnabling(false);
    }
  };
  const authentication = source && isHTTP(source) && credentialKindForDocument(source.document);
  const authLabel = {
    none: 'authNone',
    basic: 'authBasic',
    bearer: 'authBearer',
    custom: 'authCustom',
    oauth2: 'authOAuth',
  };
  return (
    <div className={styles['form-stack']}>
      {!boundSource && (
        <div className={styles.field}>
          <div className={styles['inline-row']}>
            {t('SourceStream.source')}
            <HelpTooltip title={t('Workflow.connectionHint')} />
            {source && (
              <Badge
                className={styles['source-health']}
                status={source.health === 'healthy' ? 'success' : source.health === 'unhealthy' ? 'error' : 'default'}
                text={t(sourceHealthLabelKey(source))}
              />
            )}
          </div>
          <div className={styles['source-controls']}>
            <ComButton className={styles['source-choice']} onClick={() => setPicker(true)}>
              {source ? <SourceProtocolIcon small protocol={protocolIconId(source.document)} /> : <Plug />}
              <span className={styles['source-name']}>{value?.name || t('SourceStream.chooseSource')}</span>
              <ChevronDown size={16} />
            </ComButton>
            {source && (
              <ComButton auth={ButtonPermission['uns.sourceManage']} loading={enabling} onClick={probe}>
                {t('SourceStream.testConnection')}
              </ComButton>
            )}
          </div>
        </div>
      )}
      {!boundSource && source && canViewConfig && (
        <div className={styles['connection-properties']}>
          <span>{t('SourceStream.endpoint')}</span>
          <code>{source.document.endpoint}</code>
          {authentication && (
            <>
              <span>{t('SourceStream.authentication')}</span>
              <span>{t('SourceStream.' + authLabel[authentication])}</span>
            </>
          )}
        </div>
      )}
      {connections.some((item) => (event ? item.mode === 'source-event' : ['read', 'request'].includes(item.mode))) && (
        <Select
          aria-label={t('Workflow.reuseConnection')}
          placeholder={t('Workflow.reuseConnection')}
          value={undefined}
          options={connections
            .filter((item) => (event ? item.mode === 'source-event' : ['read', 'request'].includes(item.mode)))
            .map((item) => ({ value: item.alias, label: item.name + ' · ' + item.alias }))}
          onChange={(alias) => {
            const connection = connections.find((item) => item.alias === alias);
            if (!connection) return;
            onChange({ ...connection }, connection.mode === 'request' ? 'request' : 'read');
          }}
        />
      )}
      {creating && (
        <SourceCreateDialog
          open
          onClose={() => setCreating(false)}
          onCreated={(item) => {
            onChange(workflowSource(item), isHTTP(item) ? 'request' : 'read');
            setCreating(false);
          }}
        />
      )}
      {picker && (
        <SourcePicker
          onClose={() => setPicker(false)}
          onCreate={() => {
            setPicker(false);
            setCreating(true);
          }}
          disabledReason={(item) => (!eligible(item) ? t('Workflow.unsupportedSource') : undefined)}
          onSelect={(item) => {
            onChange(workflowSource(item), isHTTP(item) ? 'request' : 'read');
            setPicker(false);
          }}
        />
      )}
      {loading && <Spin />}
      {failed && (
        <Alert
          type="error"
          message={t('SourceStream.loadFailed')}
          action={<ComButton onClick={() => setRetry((value) => value + 1)}>{t('SourceStream.refresh')}</ComButton>}
        />
      )}
      {source && (
        <>
          {!event && canViewConfig && isOdbc(source.document) && !isOdbcWriter(source.document) && (
            <OdbcSchemaBrowser key={source.id + ':' + source.revision} source={source} />
          )}
          {streamSQL && value && (
            <div className={styles.field}>
              <span className={styles['inline-row']}>
                SQL{isOdbc(source.document) && <HelpTooltip title={t('SourceStream.odbc.queryHint')} />}
              </span>
              <ProCodemirror
                value={value.statement ?? ''}
                placeholder="SELECT ..."
                height="120px"
                showHint={false}
                editable={canViewConfig}
                readOnly={!canViewConfig}
                theme={getStreamCodemirrorTheme(theme)}
                extensions={[sqlLang(), EditorView.lineWrapping]}
                wrapperStyle={{ border: '1px solid var(--ui-line-color)', borderRadius: 4, padding: 0 }}
                onChange={(statement) => onChange({ ...workflowSource(source, 'sql:' + stepId), statement })}
              />
            </div>
          )}
          {event &&
          value &&
          ((source.protocol === 'mqtt' && resources.size > 0) || resources.size > 1 || value.additionalResources) ? (
            <WorkflowEventResources
              key={source.id}
              label={t(resourceLabel(source))}
              source={source}
              value={value}
              resources={resources}
              onChange={([first, ...rest]) => selectResource(first ?? '', rest)}
            />
          ) : (
            !streamSQL &&
            (event || operation === 'read') && (
              <label className={styles.field}>
                <span>{t(resourceLabel(source))}</span>
                {boundSource?.protocol === 'opcua' && !event && source.document.role !== 'server' ? (
                  <AutoComplete
                    aria-label={t(resourceLabel(source))}
                    value={value?.resource.replace(/^opcua:/, '') || ''}
                    placeholder="ns=2;s=Temperature"
                    options={Array.from(resources, ([ref, name]) => ({
                      value: ref.replace(/^opcua:/, ''),
                      label: name || ref,
                    }))}
                    onChange={(nodeId: string) =>
                      selectResource(nodeId ? 'opcua:' + nodeId.replace(/^opcua:/, '') : '')
                    }
                  />
                ) : event &&
                  source.protocol === 'mqtt' &&
                  source.document.role !== 'server' &&
                  !loading &&
                  !failed &&
                  !resources.size ? (
                  <Input
                    aria-label={t(resourceLabel(source))}
                    placeholder="factory/line/temperature"
                    value={value?.resource.replace(/^mqtt:/, '') || ''}
                    onChange={(e) => selectResource(e.target.value ? 'mqtt:' + e.target.value : '')}
                  />
                ) : (
                  <Select
                    showSearch
                    optionFilterProp="label"
                    aria-label={t(resourceLabel(source))}
                    placeholder={t(resourceLabel(source))}
                    value={value?.resource || undefined}
                    onChange={(resource: string) => selectResource(resource)}
                    options={Array.from(resources, ([value, name]) => ({ value, label: name || value }))}
                  />
                )}
              </label>
            )
          )}
          {event && source.protocol === 'mqtt' && value && (
            <label className={styles.field}>
              <span>{t('SourceStream.qos')}</span>
              <Select
                aria-label={t('SourceStream.qos')}
                value={value.qos ?? source.document.mqtt?.qos ?? 0}
                options={[0, 1, 2].map((level) => ({ value: level, label: String(level) }))}
                onChange={(qos) => onChange({ ...value, qos })}
              />
            </label>
          )}
          {canViewConfig && selectedQuery && (
            <div className={styles.field}>
              <div className={styles['inline-row']}>
                <span>SQL</span>
                <Tag bordered={false} style={{ marginInlineEnd: 0, fontSize: 11 }}>
                  {t('Workbench.sqlReadOnly')}
                </Tag>
              </div>
              <ProCodemirror
                value={selectedQuery}
                height="96px"
                showHint={false}
                editable={false}
                readOnly
                theme={getStreamCodemirrorTheme(theme)}
                extensions={[sqlLang(), EditorView.lineWrapping]}
                wrapperStyle={{ border: '1px solid var(--ui-line-color)', borderRadius: 4, padding: 0 }}
              />
            </div>
          )}
          {canDiscover(source) && !resources.size && !loading && !failed && (
            <ComButton
              auth={ButtonPermission['uns.sourceManage']}
              onClick={async () => {
                await sourceStreamApi.discover(source.id, source.revision);
                setRetry((count) => count + 1);
              }}
            >
              {t('SourceStream.discover')}
            </ComButton>
          )}
          {!eligible(source) && <Alert type="warning" message={t('Workflow.unsupportedSource')} />}
        </>
      )}
    </div>
  );
}
