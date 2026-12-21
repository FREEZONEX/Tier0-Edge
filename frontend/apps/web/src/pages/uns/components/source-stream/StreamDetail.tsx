import { hasRuntimeID, positiveRuntimeInt64, type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { streamHasRunnableEntry, streamHasSampleEntry } from './stream-registry-view';
import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useEffect, useMemo, useRef, useState, type FC } from 'react';
import { Alert, App, Dropdown, Space, Tabs, Tag, type MenuProps } from 'antd';
import { ChevronDown, ArrowLeft, Edit, Renew } from '@carbon/icons-react';
import { isProgramDocument, type Source, type Stream, type ProgramManifest } from '@/apis/core-api/source-stream';
import { ButtonPermission } from '@/common-types/button-permission';
import { hasPermission } from '@/utils/auth';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import FleetAlarmPanel from '@/pages/fleet-management/alarms/FleetAlarmPanel';
import ComButton from '@/components/com-button';
import { openConfirmModal } from '@/components/confirm-modal';
import ProgramExecutionModal from './ProgramExecutionModal';
import ProgramDraftModal from './ProgramDraftModal';
import ProgramVersions from './ProgramVersions';
import RunsPanel from './RunsPanel';
import StreamReadme from './StreamReadme';
import StreamPoints from './StreamPoints';
import { activeSubscription, configuredPointCount } from './stream-points';
import { canReadUnsMetadata } from '../../metadata-permission';
import { permitsStream } from '@/apis/core-api/engineer-site-access';
import { programPreview } from './program-preview';
import StructureMapping from './StructureMapping';
import { useIntegrationRoute } from './IntegrationTabs';
import { useStreamRuntimeStatus } from './useStreamRuntimeStatus';
import { sourceRequestErrorMessage } from './configuration-error';
export { Versions } from './LegacyStreamDetail';
import styles from './index.module.scss';

const StreamDetail: FC<{
  source?: Source;
  stream?: Stream;
  initialTopicName?: string;
  onChanged: (stream?: Stream) => void;
}> = ({ source, stream, initialTopicName, onChanged }) => {
  const sourceStreamApi = useSourceStreamApi();
  const { readOnly: remoteReadOnly, nodeId, engineerSite } = useSourceStreamScope();
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const { tab, topicId, metaId, create, edit, alarmInstanceId, alarmRuleId, recordId, collectionId, go } =
    useIntegrationRoute();
  const document = stream && isProgramDocument(stream.document) ? stream.document : undefined;
  const legacy = !!stream && !document;
  const showAlarms = !engineerSite && !!document;
  const preview = useMemo(() => document && programPreview(document), [document]);
  const pointCount = configuredPointCount(preview);
  const canReadData = useBaseStore((state) => canReadUnsMetadata(state.currentUserInfo, state.systemInfo?.authEnable));
  const sampleVersion =
    document &&
    canReadData &&
    !engineerSite &&
    stream?.manifest?.topics?.some(
      (topic) => topic.location !== 'cloud' && (topic.access === 'write' || topic.access === 'read-write')
    )
      ? positiveRuntimeInt64(stream.activeVersion)
      : undefined;
  const subscription = !nodeId && !engineerSite ? activeSubscription(stream) : undefined;
  const showPoints = pointCount > 0 || !!sampleVersion || !!subscription;
  const activeTab =
    tab === 'points' && showPoints
      ? 'points'
      : showAlarms && (tab === 'tags' || tab === 'alarms')
        ? 'alarms'
        : tab === 'mapping' || tab === 'versions' || tab === 'runs'
          ? tab
          : 'overview';
  const fullPage = !stream || (edit === 'stream' && !!preview);
  const canManage =
    !remoteReadOnly &&
    !legacy &&
    (engineerSite
      ? permitsStream(engineerSite, 'edit', stream?.id)
      : hasPermission(ButtonPermission['uns.streamManage']));
  const canExecute =
    !remoteReadOnly &&
    !legacy &&
    (engineerSite
      ? permitsStream(engineerSite, 'execute', stream?.id)
      : hasPermission(ButtonPermission['uns.streamExecute']));
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<string>();
  const [validated, setValidated] = useState<{ revision: RuntimeInt64; manifest: ProgramManifest }>();
  const [execution, setExecution] = useState<'test' | 'sample' | 'invoke'>();
  const current = useRef({ id: stream?.id, revision: stream?.revision, canManage });
  current.current = { id: stream?.id, revision: stream?.revision, canManage };
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  useEffect(() => {
    setValidated(undefined);
    setExecution(undefined);
    setFailure(undefined);
  }, [stream?.id, stream?.revision, canManage, canExecute]);
  const runtime = useStreamRuntimeStatus(
    stream,
    edit !== 'stream' && (!!engineerSite || hasPermission(ButtonPermission['uns.streams'])) && !busy,
    onChanged
  );
  const canRunOnce = !!stream && canExecute && streamHasRunnableEntry(stream);
  const canSample = !!stream && !legacy && canManage && !engineerSite && streamHasSampleEntry(stream);
  const runOnceDisabled =
    busy || stream?.status !== 'enabled' || stream?.executionState !== 'ready' || !!runtime.problem;
  const manifest = validated?.revision === stream?.revision ? validated?.manifest : stream?.draftManifest;
  const refresh = async () => {
    if (!stream || busy) return;
    const id = stream.id;
    setBusy(true);
    setFailure(undefined);
    try {
      const latest = await sourceStreamApi.stream(id, { _noMessage: true });
      if (mounted.current && current.current.id === id) onChanged(latest);
    } catch (error) {
      if (mounted.current && current.current.id === id)
        setFailure(sourceRequestErrorMessage(error, t, 'SourceStream.loadFailed'));
    } finally {
      if (mounted.current) setBusy(false);
    }
  };
  const validate = async (test = false) => {
    if (!document || !stream || !canManage || busy) return;
    const snapshot = { id: stream.id, revision: stream.revision };
    setBusy(true);
    setFailure(undefined);
    try {
      // 使用保存的 JS；不从旧的可视化步骤重新编译并覆盖 Agent 的修改。
      const result = await sourceStreamApi.validate(document, 0, { _noMessage: true });
      if (
        !mounted.current ||
        current.current.id !== snapshot.id ||
        current.current.revision !== snapshot.revision ||
        !current.current.canManage
      )
        return;
      if (!result.manifest) {
        message.warning(t('SourceStream.manifestUnavailable'));
        return;
      }
      setValidated({ revision: snapshot.revision, manifest: result.manifest });
      if (test) setExecution('test');
      else message.success(t('SourceStream.validationPassed'));
    } catch (error) {
      if (mounted.current && current.current.id === snapshot.id && current.current.revision === snapshot.revision)
        setFailure(sourceRequestErrorMessage(error, t, 'SourceStream.programCheckFailed'));
    } finally {
      if (mounted.current) setBusy(false);
    }
  };
  const publishOrEnable = (action: 'publish' | 'enable') =>
    stream &&
    openConfirmModal(modal, {
      title: t(action === 'enable' ? 'StreamRegistry.enableStream' : 'SourceStream.publish'),
      content: t(action === 'enable' ? 'StreamRegistry.enableHint' : 'SourceStream.deployHint'),
      okText: t('common.confirm'),
      cancelText: t('common.cancel'),
      onOk: async () => {
        const result =
          action === 'enable'
            ? await sourceStreamApi.rollback(stream.id, stream.activeVersion, stream.revision, 0)
            : await sourceStreamApi.deploy(stream.id, stream.revision, 0);
        onChanged(result);
        message.info(t(result.pendingVersion ? 'SourceStream.deployPending' : 'SourceStream.deployed'));
      },
    });
  const disable = () =>
    stream &&
    openConfirmModal(modal, {
      title: t('SourceStream.disableStream'),
      content: t('SourceStream.disableHint'),
      okText: t('common.confirm'),
      cancelText: t('common.cancel'),
      onOk: async () =>
        onChanged(
          await sourceStreamApi.disable(stream.id, {
            expectedRevision: stream.revision,
            expectedActiveVersion: stream.activeVersion,
          })
        ),
    });
  const remove = () =>
    stream &&
    openConfirmModal(modal, {
      title: t('SourceStream.deleteStream'),
      content: t('SourceStream.deleteStreamHint'),
      danger: true,
      okText: t('common.confirm'),
      cancelText: t('common.cancel'),
      onOk: async () => {
        await sourceStreamApi.deleteStream(stream.id, { expectedRevision: stream.revision });
        onChanged();
      },
    });
  const state = stream?.executionState ?? stream?.status ?? 'draft';
  const canDeploy =
    !!stream &&
    !legacy &&
    !remoteReadOnly &&
    (engineerSite
      ? permitsStream(engineerSite, 'deploy', stream.id)
      : hasPermission(ButtonPermission['uns.streamDeploy']));
  const manageItems: MenuProps['items'] = [
    ...(stream
      ? [{ key: 'refresh', label: t('SourceStream.refresh'), icon: <Renew />, disabled: busy, onClick: refresh }]
      : []),
    ...(document && canManage && (!engineerSite || permitsStream(engineerSite, 'edit'))
      ? [
          {
            key: 'validate',
            label: t('SourceStream.validate'),
            disabled: busy,
            onClick: () => validate(),
          },
        ]
      : []),
    ...(document && canManage && !engineerSite
      ? [
          {
            key: 'test',
            label: t('SourceStream.testRun'),
            disabled: busy,
            onClick: () => validate(true),
          },
        ]
      : []),
    ...(canRunOnce && canSample
      ? [
          {
            key: 'sample',
            label: t('SourceStream.testWithSample'),
            disabled: busy,
            onClick: () => setExecution('sample'),
          },
        ]
      : []),
    ...(canDeploy
      ? [
          {
            key: 'deploy',
            label: t('SourceStream.publish'),
            disabled: busy || !!stream.pendingVersion,
            onClick: () => publishOrEnable('publish'),
          },
        ]
      : []),
    ...(canDeploy &&
    !engineerSite &&
    stream.status === 'disabled' &&
    hasRuntimeID(stream.activeVersion) &&
    !stream.pendingVersion
      ? [
          {
            key: 'enable',
            label: t('StreamRegistry.enableStream'),
            disabled: busy,
            onClick: () => publishOrEnable('enable'),
          },
        ]
      : []),
    ...(stream && (engineerSite ? canDeploy : canManage) && (stream.status === 'enabled' || !!stream.pendingVersion)
      ? [
          {
            key: 'disable',
            label: t('SourceStream.disableStream'),
            disabled: busy || (!nodeId && !canDeploy),
            onClick: disable,
          },
        ]
      : []),
    ...(stream && canManage && !engineerSite
      ? [
          {
            key: 'delete',
            label: t('SourceStream.deleteStream'),
            danger: true,
            disabled: busy,
            onClick: remove,
          },
        ]
      : []),
  ];
  const overview = legacy ? (
    <pre className={styles.code}>{JSON.stringify(stream?.document, null, 2)}</pre>
  ) : (
    <StreamReadme
      key={[stream?.id, stream?.revision].join(':')}
      preview={preview}
      stream={stream}
      document={document}
      manifest={manifest}
      canManage={canManage}
      initialSourceName={source?.name}
      initialTopicName={initialTopicName}
    />
  );
  const openEditor = () =>
    go({
      view: 'stream',
      streamId: stream?.id,
      sourceId: source?.id,
      create: stream ? undefined : 'stream',
      topicId: topicId || undefined,
      edit: 'stream',
    });
  const editing = canManage && (edit === 'stream' || (!stream && create === 'stream'));
  const sourceAllowed = hasPermission(ButtonPermission['uns.sources']);
  if (editing && !stream && source && (!sourceAllowed || !source.document)) {
    return <Alert type="error" message={t('SourceStream.forbidden')} showIcon />;
  }
  const draftEditor = editing && (
    <ProgramDraftModal
      key={stream?.id ?? source?.id ?? 'new'}
      fullPage={fullPage}
      stream={stream}
      initialSource={source}
      initialTopic={metaId ? `topic:${metaId}` : undefined}
      canManage={canManage}
      onClose={() => go({ view: 'stream', streamId: stream?.id, topicId: topicId || undefined, tab })}
      onSaved={(saved) => {
        onChanged(saved);
        go({ view: 'stream', streamId: saved.id, topicId: topicId || undefined, tab }, true);
      }}
    />
  );
  if (editing && fullPage) return draftEditor;
  return (
    <div className={styles['stream-editor']}>
      <div className={styles['stream-editor-actions']}>
        <Space wrap>
          <ComButton
            type="text"
            icon={<ArrowLeft />}
            onClick={() => go({ view: 'stream', topicId: topicId || undefined })}
          >
            {t('StreamRegistry.allStreams')}
          </ComButton>
          {stream && (
            <>
              <strong className={styles['stream-editor-name']}>{stream.name}</strong>
              <Tag>{t(stream.executionState ? 'SourceStream.execution.' + state : 'SourceStream.status.' + state)}</Tag>
            </>
          )}
        </Space>
        <Space wrap>
          {(canRunOnce || canSample) && (
            <ComButton
              type="primary"
              disabled={canRunOnce ? runOnceDisabled : busy}
              title={canRunOnce ? undefined : t('SourceStream.testWithSample')}
              onClick={() => setExecution(canRunOnce ? 'invoke' : 'sample')}
            >
              {t('SourceStream.invoke')}
            </ComButton>
          )}
          {canManage && (
            <ComButton icon={<Edit />} disabled={busy} onClick={openEditor}>
              {t(preview?.kind === 'workflow' ? 'Workflow.editFlow' : 'SourceStream.editProgram')}
            </ComButton>
          )}
          {manageItems.length > 0 && (
            <Dropdown menu={{ items: manageItems }} trigger={['click']} placement="bottomRight">
              <ComButton>
                {t('SourceStream.manage')} <ChevronDown size={16} />
              </ComButton>
            </Dropdown>
          )}
        </Space>
      </div>
      {legacy && <Alert type="info" showIcon message={t('SourceStream.legacyReadOnly')} />}
      {failure && <Alert type="error" showIcon message={failure} />}
      {stream ? (
        <Tabs
          className={styles['stream-editor-tabs']}
          activeKey={activeTab}
          onChange={(next) => go({ view: 'stream', streamId: stream.id, topicId: topicId || undefined, tab: next })}
          items={[
            { key: 'overview', label: t('common.detail'), children: overview },
            ...(showPoints
              ? [
                  {
                    key: 'points',
                    label:
                      pointCount && !subscription
                        ? `${t('SourceStream.tags')} (${pointCount.toLocaleString()})`
                        : t('SourceStream.tags'),
                    children: activeTab === 'points' && (
                      <StreamPoints
                        key={[
                          nodeId,
                          stream.id,
                          stream.revision,
                          sampleVersion,
                          stream.activeVersion,
                          subscription?.entryId,
                          canReadData,
                        ].join(':')}
                        stream={stream}
                        preview={preview}
                        sampleVersion={sampleVersion}
                        subscription={subscription}
                        canReadData={canReadData}
                      />
                    ),
                  },
                ]
              : []),
            ...(activeTab === 'mapping'
              ? [
                  {
                    key: 'mapping',
                    label: t('SourceStream.structureMapping'),
                    children: <StructureMapping stream={stream} />,
                  },
                ]
              : []),
            {
              key: 'versions',
              label: t('SourceStream.versions'),
              children: (
                <ProgramVersions
                  key={stream.revision}
                  stream={stream}
                  readOnly={!!engineerSite || !canDeploy || busy}
                  onChanged={onChanged}
                />
              ),
            },
            {
              key: 'runs',
              label: t('SourceStream.monitoring'),
              children: (
                <>
                  {!!stream.pendingVersion && state !== 'starting' && (
                    <Alert type="info" showIcon message={t('SourceStream.deployPending')} />
                  )}
                  {runtime.problem && (
                    <Alert
                      type="warning"
                      showIcon
                      message={t('SourceStream.runtimeRefresh.' + runtime.problem)}
                      action={
                        <ComButton onClick={refresh} disabled={busy}>
                          {t('SourceStream.refresh')}
                        </ComButton>
                      }
                    />
                  )}
                  <RunsPanel streamId={stream.id} onEditStream={canManage && !busy ? openEditor : undefined} />
                </>
              ),
            },
            ...(showAlarms
              ? [
                  {
                    key: 'alarms',
                    label: t('fleet.alarm.title'),
                    children: activeTab === 'alarms' && (
                      <FleetAlarmPanel
                        stream={stream}
                        nodeId={nodeId}
                        canWrite={canManage && !busy}
                        canWriteSources={!remoteReadOnly && !busy}
                        initialRuleId={alarmRuleId}
                        initialInstanceId={alarmInstanceId}
                        onGotoRule={(_, id) =>
                          go({ view: 'stream', streamId: stream.id, tab: 'alarms', alarmRuleId: id })
                        }
                        initialRecordId={recordId}
                        initialCollectionId={collectionId}
                      />
                    ),
                  },
                ]
              : []),
          ]}
        />
      ) : (
        overview
      )}
      {draftEditor}
      <ProgramExecutionModal
        mode={execution}
        document={
          execution !== 'test' && stream?.activeDocument && isProgramDocument(stream.activeDocument)
            ? stream.activeDocument
            : document
        }
        stream={stream}
        manifest={execution !== 'test' ? stream?.manifest : manifest}
        onClose={() => setExecution(undefined)}
      />
    </div>
  );
};
export default StreamDetail;
