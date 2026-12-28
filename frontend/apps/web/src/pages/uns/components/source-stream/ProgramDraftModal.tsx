import { sameRuntimeInt64, type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type FC } from 'react';
import { useRequest } from 'ahooks';
import { Alert, App, Input, Segmented, Select, Space } from 'antd';
import { Checkmark, Edit, Play } from '@carbon/icons-react';
import { Database, GitBranch, Send, SquareCode, Undo2 } from 'lucide-react';
import { v4 as uuid } from 'uuid';
import { type ProgramDocument, type ProgramManifest, type Source, type Stream } from '@/apis/core-api/source-stream';
import { MetadataWriteRejected, type UnsMetadata } from '@/apis/core-api/uns-metadata';
import { ButtonPermission } from '@/common-types/button-permission';
import { hasPermission } from '@/utils/auth';
import { permitsStream } from '@/apis/core-api/engineer-site-access';
import { MAX_LENGTHS } from '@/utils/limits';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import ComButton from '@/components/com-button';
import { openConfirmModal } from '@/components/confirm-modal';
import ProModal from '@/components/pro-modal';
import ProgramWorkflowEditor, { type WorkflowTestHandle } from './ProgramWorkflowEditor';
import { clearWorkflowDraft, readWorkflowDraft, workflowDraftKey, writeWorkflowDraft } from './workflow-local-draft';
import WorkflowMore from './WorkflowMore';
import { formatProgramScript } from './program-format';
import useWorkflowMetadata from './use-workflow-metadata';
import { collectorAcquisition, collectorTags } from './workflow-collector';
import outputStyles from './point-output.module.scss';
import {
  collectionWorkflow,
  withWorkflow,
  workflowCodeDraft,
  workflowIssues,
  workflowJSON,
  workflowResourceRefs,
} from './program-workflow';
import {
  initialCollectionWorkflow,
  initialOpcuaWorkflow,
  initialTagWorkflow,
  isOpcuaClient,
  isTagWorkflowSource,
} from './workflow-initial';
import OpcuaCollectionEditor from './OpcuaCollectionEditor';
import {
  acquisitionProgram,
  acquisitionReady,
  initialAcquisition,
  recordTableSchemas,
  savedAcquisition,
} from './opcua-collection';
import { resolveProtocolAdapter, type StreamIntent } from './protocol-adapters';
import { initialWritebackSpec, savedWriteback, writebackProgram, writebackReady } from './writeback-program';
import WritebackEditor from './WritebackEditor';
import {
  applyPlannedTagTableIds,
  enabledTags,
  initialTagTableSpec,
  savedTagTable,
  tagTableProgram,
  tagTableReady,
  uniqueTagResources,
  type PlannedTagTable,
} from './tag-table-acquisition';
import TagTableAcquisitionEditor from './TagTableAcquisitionEditor';
import pageStyles from './stream-authoring-page.module.scss';
import { acquisitionLimit, MAX_SOURCE_RESOURCES } from './program-limits';
import { supportsTagOutput } from './point-output';
import { opcuaPointLimit } from './opcua-points';
import { activeMappingGroups } from './opcua-table-groups';
import { activeTableDrafts } from './opcua-table-plan';
import { applyTableWrites, plannedTableWrites, type PlannedTableWrite } from './opcua-table-writes';
import ProgramConfigEditor from './ProgramConfigEditor';
import WorkflowTestModal from './WorkflowTestModal';
import ProgramExecutionModal from './ProgramExecutionModal';
import ProgramManifestView from './ProgramManifestView';
import { initialProgram, readProgramDocument } from './program-document';
import { documentedWorkflow, readmeManifest } from './stream-readme';
import { savedPublishErrorMessage, sourceRequestErrorMessage } from './configuration-error';
import { isOdbcWriter } from './odbc';
import { sourceTypeLabelKey } from './source-types';
import { availableStreamName, streamNameBase } from './stream-name';
import { useIntegrationDirty } from './IntegrationTabs';
import StreamAuthoringPage from './StreamAuthoringPage';
import StreamDraftSourceField from './StreamDraftSourceField';
import styles from './index.module.scss';

type DraftMode = 'code' | 'json' | 'guided';

function initialDraftProgram(source?: Source, topic?: string, intent: StreamIntent = 'collect') {
  if (!source) return initialProgram();
  const adapter = resolveProtocolAdapter(source);
  if (
    (intent === 'writeback' || (intent === 'collect' && isOdbcWriter(source.document))) &&
    adapter.capabilities.writeback
  ) {
    const spec = initialWritebackSpec(source);
    if (spec) return writebackProgram(initialProgram(), spec);
  }
  if (intent === 'workflow') {
    if (isTagWorkflowSource(source)) return initialTagWorkflow(source);
    return isOpcuaClient(source) ? initialOpcuaWorkflow(source) : initialCollectionWorkflow(source, topic, 'create');
  }
  if (adapter.capabilities.collectionStyle === 'tag-table-wizard' && (!topic || topic.startsWith('collection:'))) {
    const targetCollectionId = topic?.startsWith('collection:') ? topic.slice('collection:'.length) : '';
    return tagTableProgram(initialProgram(), initialTagTableSpec(source, targetCollectionId));
  }
  // A Topic target uses a workflow. The OPC UA point collector writes to a Collection.
  if (adapter.capabilities.collectionStyle !== 'opcua-point-wizard' || (topic && !topic.startsWith('collection:')))
    return initialCollectionWorkflow(source, topic);
  return acquisitionProgram(initialProgram(), {
    ...initialAcquisition,
    sourceId: source.id,
    revision: source.configRevision,
    ...(topic?.startsWith('collection:') ? { target: topic.slice('collection:'.length) } : {}),
  });
}

const ProgramDraftModal: FC<{
  stream?: Stream;
  fullPage?: boolean;
  initialSource?: Source;
  initialTopic?: string;
  initialName?: string;
  initialDocument?: ProgramDocument;
  confirmDocument?: (document: ProgramDocument) => Promise<Stream>;
  canManage: boolean;
  onSaved: (stream: Stream) => void;
  onClose: () => void;
}> = ({
  stream,
  fullPage = !stream,
  initialSource,
  initialTopic,
  initialName,
  initialDocument,
  confirmDocument,
  canManage,
  onSaved,
  onClose,
}) => {
  const { api: sourceStreamApi, saveMetadata, engineerSite, nodeId } = useSourceStreamScope();
  const userId = useBaseStore((state) => state.currentUserInfo?.sub || state.currentUserInfo?.preferredUsername);
  const t = useTranslate();
  const { message, modal } = App.useApp();
  // 冻结打开时的版本；后台刷新不能使旧草稿悄悄获得新 revision 的覆盖权。
  const [baseline] = useState(() => {
    const initial = stream?.document ?? initialDocument ?? initialDraftProgram(initialSource, initialTopic);
    if (!stream && initialName)
      return { id: undefined, revision: 0, raw: JSON.stringify({ ...initial, name: initialName }, null, 2) };
    return { id: stream?.id, revision: stream?.revision ?? 0, raw: JSON.stringify(initial, null, 2) };
  });
  const [raw, setRaw] = useState(baseline.raw);
  const [templateSource, setTemplateSource] = useState(initialSource);
  const [createIntent, setCreateIntent] = useState<StreamIntent>(() =>
    initialSource ? (resolveProtocolAdapter(initialSource).availableIntents(initialSource)[0] ?? 'workflow') : 'collect'
  );
  const creating = !stream;
  const [nameEdited, setNameEdited] = useState(Boolean(initialName || initialDocument));
  const [lookupRevision, refreshName] = useState(0);
  const [suggestion, setSuggestion] = useState<{ base: string; name: string; revision: RuntimeInt64 }>();
  const base =
    creating && templateSource && !nameEdited
      ? streamNameBase(t(sourceTypeLabelKey(templateSource.document)), templateSource.name)
      : '';
  useEffect(() => {
    if (!base) return;
    const controller = new AbortController();
    const apply = (name: string) => {
      if (!controller.signal.aborted) setSuggestion({ base, name, revision: lookupRevision });
    };
    availableStreamName(base, (search, page, size) =>
      sourceStreamApi.streams({ search, page, size }, controller.signal)
    ).then(apply, () => apply(base));
    return () => controller.abort();
  }, [base, lookupRevision, sourceStreamApi]);
  const nameReady = !base || (suggestion?.base === base && suggestion.revision === lookupRevision);
  const suggestedName = base && (nameReady ? suggestion?.name : base);
  const document = useMemo(() => {
    const draft = readProgramDocument(raw);
    return draft && suggestedName ? { ...draft, name: suggestedName } : draft;
  }, [raw, suggestedName]);
  const workflow = useMemo(() => document && documentedWorkflow(document), [document]);
  // Older visual drafts only stored Source IDs. Pin their revisions when a SQL step adds explicit bindings.
  const missingRevisions = (workflow ? (document?.sourceBindings ?? []) : [])
    .filter((binding) => binding.configRevision === 0)
    .map((binding) => binding.sourceId)
    .join(',');
  useEffect(() => {
    if (!missingRevisions) return;
    let active = true;
    Promise.all(missingRevisions.split(',').map((id) => sourceStreamApi.source(id)))
      .then((sources) => {
        if (!active) return;
        const revisions = new Map(sources.map((source) => [String(source.id), source.configRevision]));
        setRaw((raw) => {
          const draft = readProgramDocument(raw);
          if (!draft?.sourceBindings) return raw;
          const sourceBindings = draft.sourceBindings.map((binding) => ({
            ...binding,
            configRevision: binding.configRevision || revisions.get(binding.sourceId) || 0,
          }));
          return JSON.stringify({ ...draft, sourceBindings }, null, 2);
        });
      })
      .catch(() => {
        /* The shared request layer reports unavailable Sources. */
      });
    return () => {
      active = false;
    };
  }, [missingRevisions, sourceStreamApi]);
  const collector = workflow?.trigger.collector;
  const [editingCollector, setEditingCollector] = useState(false);
  const form = useMemo(
    () =>
      document && collector === 'opcua'
        ? collectorAcquisition(document)
        : !workflow
          ? savedAcquisition(document)
          : undefined,
    [document, collector, workflow]
  );
  const writeback = useMemo(() => savedWriteback(document), [document]);
  const tagTable = useMemo(
    () =>
      document && collector === 'tags' ? collectorTags(document) : !workflow ? savedTagTable(document) : undefined,
    [document, collector, workflow]
  );
  const adapter = useMemo(() => resolveProtocolAdapter(templateSource), [templateSource]);
  const availableIntents = useMemo(
    () => (templateSource ? adapter.availableIntents(templateSource) : []),
    [adapter, templateSource]
  );
  const planned = useMemo(() => {
    const mapping = form?.mapping;
    return mapping ? activeTableDrafts(activeMappingGroups(form), mapping.drafts, mapping.targets) : [];
  }, [form]);
  const supportsGuided = !!workflow || !!form || !!writeback || !!tagTable;
  const [mode, setMode] = useState<DraftMode>(supportsGuided ? 'guided' : document ? 'code' : 'json');
  const guided = creating || mode === 'guided';
  const workflowWizard = guided && !!workflow && !editingCollector;
  const workflowMetadata = useWorkflowMetadata(
    !!collector || !!workflow?.actions.some((action) => action.kind === 'write')
  );
  const [openedAsFlow] = useState(!!stream && !!document && (!!workflow || !supportsGuided));
  const [conversion, setConversion] = useState<{ original: string; generated: string }>();
  const flowPage = fullPage && (workflowWizard || !!conversion || (openedAsFlow && !editingCollector));
  const [openedAsAcquisition] = useState(!!stream && !!form);
  const acquisitionPage = fullPage && (guided ? !!form && !workflowWizard : openedAsAcquisition && !collector);
  const pointWizard = guided && !!form && !workflowWizard;
  const pointSource = useRequest(async () => (form?.sourceId ? sourceStreamApi.source(form.sourceId) : undefined), {
    ready: pointWizard,
    refreshDeps: [form?.sourceId, form?.revision, sourceStreamApi],
  });
  const writebackWizard = guided && !!writeback;
  const tagTableWizard = guided && !!tagTable && !workflowWizard;
  const [step, setStep] = useState(0);
  const [stepReady, setStepReady] = useState(false);
  const [submitting, setBusy] = useState(false);
  const [creatingTarget, setCreatingTarget] = useState(false);
  const [createdTables, setCreatedTables] = useState<UnsMetadata[]>([]);
  const [uncertainWrite, setUncertainWrite] = useState<PlannedTableWrite>();
  const [plannedTagTables, setPlannedTagTables] = useState<PlannedTagTable[]>([]);
  const busy = submitting || creatingTarget;
  const [failure, setFailure] = useState<{ kind: 'save' | 'validate' | 'conflict'; detail?: string }>();
  const [validated, setValidated] = useState<{ raw: string; manifest: ProgramManifest }>();
  const [tagSample, setTagSample] = useState<{ source: string; data: string }>();
  const [testing, setTesting] = useState<false | 'flow' | 'sample'>(false);
  const workflowTestRef = useRef<WorkflowTestHandle>(null);
  const draftKey =
    fullPage && !confirmDocument ? workflowDraftKey(userId, nodeId ?? engineerSite?.nodeId, baseline.id) : undefined;
  const [checkpoint, setCheckpoint] = useState<{ raw: string; tables: PlannedTagTable[] }>();
  const [dismissed, setDismissed] = useState(false);
  const pendingDraft = useMemo(
    () => (!dismissed && !checkpoint ? readWorkflowDraft(draftKey, baseline.revision) : null),
    [draftKey, baseline.revision, dismissed, checkpoint]
  );
  const dirty =
    creatingTarget ||
    (checkpoint ? raw !== checkpoint.raw || plannedTagTables !== checkpoint.tables : raw !== baseline.raw);
  const lastStep = pointWizard || writebackWizard || tagTableWizard ? 1 : 0;
  const currentStep = Math.min(step, lastStep);
  const allowed =
    canManage &&
    (engineerSite
      ? permitsStream(engineerSite, 'edit', stream?.id)
      : hasPermission(ButtonPermission['uns.streamManage']) &&
        (!creating || hasPermission(ButtonPermission['uns.sources'])));
  // A host confirmation saves a draft only; deployment belongs to the native editor.
  const canDeploy =
    !confirmDocument &&
    (engineerSite
      ? permitsStream(engineerSite, 'deploy', stream?.id)
      : hasPermission(ButtonPermission['uns.streamDeploy']));
  const configuring = !creating || (!!templateSource && allowed);
  const markSaved = useIntegrationDirty(`program-draft-${baseline.id ?? 'new'}`, dirty);
  const manifest = validated?.raw === raw ? validated.manifest : undefined;
  const live = useRef({ raw, allowed, mounted: true, running: false });
  useLayoutEffect(() => {
    live.current.raw = raw;
    live.current.allowed = allowed;
  }, [raw, allowed]);
  useEffect(() => {
    const state = live.current;
    state.mounted = true;
    return () => {
      state.mounted = false;
    };
  }, []);
  useEffect(() => {
    if (!dirty) return;
    const guard = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = '';
    };
    window.addEventListener('beforeunload', guard);
    return () => window.removeEventListener('beforeunload', guard);
  }, [dirty]);
  const writes = useMemo(() => plannedTableWrites(planned, uncertainWrite, uuid), [planned, uncertainWrite]);
  const resolved = useMemo(() => form && applyTableWrites(form, writes), [form, writes]);
  const keepActions = (next: ProgramDocument) => (collector && workflow ? withWorkflow(next, workflow) : next);
  const output = useMemo(() => {
    if (document && collector && workflow) {
      if (resolved && (writes.length || resolved.mapping))
        return withWorkflow(acquisitionProgram(document, resolved), workflow);
      return document;
    }
    if (document && pointWizard && resolved) return acquisitionProgram(document, resolved);
    if (document && tagTableWizard && tagTable) return tagTableProgram(document, tagTable);
    if (document && writebackWizard && writeback) return writebackProgram(document, writeback);
    return document;
  }, [
    document,
    collector,
    workflow,
    writes,
    pointWizard,
    resolved,
    tagTableWizard,
    tagTable,
    writebackWizard,
    writeback,
  ]);
  const pointLimit = useMemo(() => {
    if (!output) return;
    if (resolved) return opcuaPointLimit(resolved, output);
    const trigger = workflowWizard ? workflow?.trigger : undefined;
    const tags = tagTableWizard || collector === 'tags' ? tagTable : trigger?.tags;
    if (tags && supportsTagOutput(tags.protocol)) {
      const resources =
        workflow && !collector && trigger?.source
          ? (workflowResourceRefs(workflow).sourceRefs.get(trigger.source.id)?.size ?? 0)
          : uniqueTagResources(tags).length;
      if (resources > MAX_SOURCE_RESOURCES) return 'TagTable.sourceLimit';
      return acquisitionLimit(output);
    }
    if (
      workflow &&
      trigger?.source?.additionalResources &&
      (workflowResourceRefs(workflow).sourceRefs.get(trigger.source.id)?.size ?? 0) > MAX_SOURCE_RESOURCES
    )
      return 'Workflow.issue.resourceLimit';
    if (trigger?.opcua || trigger?.source?.additionalResources) return acquisitionLimit(output);
  }, [collector, resolved, output, tagTableWizard, tagTable, workflowWizard, workflow]);
  const pendingTableCount = planned.length + (tagTable ? plannedTagTables.length : 0);
  const valid =
    configuring &&
    !pointLimit &&
    (!resolved || acquisitionReady(resolved)) &&
    (!writeback || writebackReady(writeback)) &&
    (!tagTable ||
      (plannedTagTables.length > 0
        ? hasPermission(ButtonPermission['uns.metadataWrite']) && tagTableReady(tagTable, true)
        : tagTableReady(tagTable))) &&
    (!planned.length || ((pointWizard || !!collector) && hasPermission(ButtonPermission['uns.metadataWrite']))) &&
    (!workflow || !workflowIssues(workflow, true, workflowMetadata.schemaForTarget).length) &&
    !!document &&
    !!document.name.trim() &&
    Array.from(document.name.trim()).length <= MAX_LENGTHS.name &&
    Array.from(document.description ?? '').length <= MAX_LENGTHS.description;
  // Incomplete workflows compile to a placeholder. Never send that script to the server.
  const localOnly = workflowWizard && !valid && !!draftKey && !uncertainWrite;
  const pendingName = pendingDraft && readProgramDocument(pendingDraft.raw)?.name;
  const saveInTab = (confirmed = false) => {
    if (
      !localOnly ||
      !document ||
      !live.current.allowed ||
      !live.current.mounted ||
      live.current.raw !== raw ||
      busy ||
      !nameReady
    )
      return;
    if (pendingDraft && !confirmed) {
      openConfirmModal(modal, {
        title: t('Workflow.stash'),
        content: t('Workflow.replaceStash', { name: pendingName || title }),
        okText: t('common.confirm'),
        cancelText: t('common.cancel'),
        onOk: () => saveInTab(true),
      });
      return;
    }
    const snapshot = suggestedName ? JSON.stringify(document) : raw;
    if (
      !writeWorkflowDraft(draftKey, {
        revision: baseline.revision,
        raw: snapshot,
        plannedTagTables,
        ...(creating ? { sourceId: templateSource?.id, createIntent } : {}),
      })
    ) {
      message.error(t('Workflow.stashFailed'));
      return;
    }
    setCheckpoint({ raw, tables: plannedTagTables });
    setFailure(undefined);
    message.success(t('Workflow.stashed'));
  };
  const resumeDraft = async () => {
    if (!pendingDraft || dirty || busy || !allowed || live.current.running) return;
    live.current.running = true;
    setBusy(true);
    try {
      const source =
        creating && pendingDraft.sourceId ? await sourceStreamApi.source(pendingDraft.sourceId) : undefined;
      if (!live.current.mounted || !live.current.allowed || live.current.raw !== raw) return;
      if (creating) {
        setTemplateSource(source);
        setCreateIntent(pendingDraft.createIntent ?? 'workflow');
      }
      setNameEdited(true);
      setRaw(pendingDraft.raw);
      setPlannedTagTables(pendingDraft.plannedTagTables);
      setCheckpoint({ raw: pendingDraft.raw, tables: pendingDraft.plannedTagTables });
      setMode('guided');
      setStep(0);
      setFailure(undefined);
      setValidated(undefined);
    } catch (error) {
      if (live.current.mounted) message.error(sourceRequestErrorMessage(error, t));
    } finally {
      live.current.running = false;
      if (live.current.mounted) setBusy(false);
    }
  };
  const perform = async (action: 'save' | 'save-and-publish' | 'validate' | 'test') => {
    const saving = action === 'save' || action === 'save-and-publish';
    if (
      !document ||
      !output ||
      !valid ||
      (saving && !nameReady) ||
      ((pointWizard || writebackWizard || tagTableWizard) && (!stepReady || currentStep !== lastStep)) ||
      busy ||
      !live.current.allowed ||
      live.current.running ||
      (action === 'save-and-publish' && !canDeploy)
    )
      return;
    const snapshot = raw;
    live.current.running = true;
    setBusy(true);
    setFailure(undefined);
    const confirmed: { write: PlannedTableWrite; table: UnsMetadata }[] = [];
    let writing: PlannedTableWrite | undefined;
    let savedDraft = false;
    const createdTagTables: { slotKey: string; table: UnsMetadata }[] = [];
    let savingCollectionTableName: string | undefined;
    try {
      if (saving) {
        let value = { ...output, name: document.name.trim() };
        if (value.sources?.length || value.sourceBindings?.length) {
          async function refresh<T extends { sourceId: string; configRevision: RuntimeInt64 }>(
            bindings: T[]
          ): Promise<T[]> {
            return Promise.all(
              bindings.map(async (binding) => ({
                ...binding,
                configRevision: (await sourceStreamApi.source(binding.sourceId)).configRevision,
              }))
            ) as Promise<T[]>;
          }
          value = {
            ...value,
            ...(value.sources ? { sources: await refresh(value.sources) } : {}),
            ...(value.sourceBindings ? { sourceBindings: await refresh(value.sourceBindings) } : {}),
          };
        }
        for (const write of writes) {
          if (!live.current.mounted || !live.current.allowed || live.current.raw !== snapshot) return;
          writing = write;
          if (!hasPermission(ButtonPermission['uns.metadataWrite'])) {
            setFailure({ kind: 'save', detail: t('common.noPermission') });
            return;
          }
          const table = await saveMetadata(write.request);
          confirmed.push({ write, table });
          writing = undefined;
          if (write === uncertainWrite && live.current.mounted) setUncertainWrite(undefined);
        }
        if (tagTable && plannedTagTables.length > 0) {
          if (!hasPermission(ButtonPermission['uns.metadataWrite'])) {
            setFailure({ kind: 'save', detail: t('common.noPermission') });
            return;
          }
          const createdBySlot: Record<string, string> = {};
          for (const slot of plannedTagTables) {
            if (!live.current.mounted || !live.current.allowed || live.current.raw !== snapshot) return;
            savingCollectionTableName = slot.name.trim();
            const tableDoc =
              slot.mode === 'record'
                ? {
                    name: savingCollectionTableName,
                    parentId: slot.parentId || undefined,
                    recordSchema: slot.recordSchema ?? {
                      type: 'object',
                      properties: {},
                      additionalProperties: true,
                    },
                  }
                : {
                    name: savingCollectionTableName,
                    parentId: slot.parentId || undefined,
                    ...recordTableSchemas,
                  };
            const created = await saveMetadata({
              id: uuid(),
              idempotencyKey: uuid(),
              expectedRevision: 0,
              kind: 'collection' as const,
              document: tableDoc,
            });
            savingCollectionTableName = undefined;
            createdTagTables.push({ slotKey: slot.slotKey, table: created });
            createdBySlot[slot.slotKey] = created.id;
          }
          if (!live.current.mounted || !live.current.allowed || live.current.raw !== snapshot) return;
          const resolvedSpec = applyPlannedTagTableIds(tagTable, createdBySlot, plannedTagTables);
          value = keepActions(tagTableProgram(value, resolvedSpec));
        }
        if (!live.current.mounted || !live.current.allowed || live.current.raw !== snapshot) return;
        const saved = baseline.id
          ? await sourceStreamApi.updateStream(baseline.id, value, { expectedRevision: baseline.revision })
          : confirmDocument
            ? await confirmDocument(value)
            : await sourceStreamApi.createStream(value);
        if (!live.current.mounted || !live.current.allowed || live.current.raw !== snapshot) return;
        savedDraft = true;
        if (checkpoint || baseline.id) clearWorkflowDraft(draftKey);
        markSaved();
        if (action === 'save-and-publish') {
          try {
            const deployed = await sourceStreamApi.deploy(saved.id, saved.revision, 0, { _noMessage: true });
            if (!live.current.mounted) return;
            message.success(t(deployed.pendingVersion ? 'SourceStream.deployPending' : 'SourceStream.deployed'));
            onSaved(deployed);
          } catch (error) {
            if (!live.current.mounted) return;
            const warning = await savedPublishErrorMessage(
              error,
              saved,
              !engineerSite && hasPermission(ButtonPermission['uns.sources'])
                ? (id) => sourceStreamApi.source(id, { _noMessage: true })
                : undefined,
              t
            );
            if (!live.current.mounted) return;
            message.warning(warning);
            onSaved(saved);
          }
        } else {
          message.success(t('SourceStream.saved'));
          onSaved(saved);
        }
      } else {
        const result = await sourceStreamApi.validate(document, 0);
        if (!live.current.mounted || !live.current.allowed || live.current.raw !== snapshot) return;
        const registered = readmeManifest(result.manifest);
        if (!registered) {
          message.warning(t('SourceStream.manifestUnavailable'));
          return;
        }
        setValidated({ raw: snapshot, manifest: registered });
        if (action === 'test') setTesting(workflow ? 'flow' : 'sample');
        else message.success(t('SourceStream.validationPassed'));
      }
    } catch (error) {
      if (live.current.mounted && live.current.allowed && live.current.raw === snapshot) {
        const partialNote =
          confirmed.length > 0 ? ' ' + t('Acquisition.partialTablesCreated', { count: confirmed.length }) : '';
        if (writing || savingCollectionTableName) {
          const rejected = error instanceof MetadataWriteRejected;
          const reason = rejected
            ? t(error.fault.code === 'DUPLICATE' ? 'UnsMeta.nameTaken' : 'Acquisition.saveTableFailed')
            : t('UnsMeta.createUncertain');
          const tableName = writing ? writing.request.document.name : savingCollectionTableName!;
          setFailure({
            kind: 'save',
            detail: t('Acquisition.tableSaveError', { name: tableName, reason }) + partialNote,
          });
          if (writing) setUncertainWrite(rejected ? undefined : writing);
        } else {
          const conflict = typeof error === 'object' && error !== null && 'code' in error && error.code === 409;
          const duplicate = conflict && 'msg' in error && error.msg === 'common.duplicateResource';
          if (base && saving && duplicate) refreshName((previous) => previous + 1);
          setFailure({
            kind: saving ? (conflict && !duplicate ? 'conflict' : 'save') : 'validate',
            detail: sourceRequestErrorMessage(error, t) + partialNote,
          });
        }
      }
    } finally {
      if (!savedDraft && createdTagTables.length && tagTable && live.current.mounted && live.current.raw === snapshot) {
        setCreatedTables((items) => [...items, ...createdTagTables.map(({ table }) => table)]);
        const createdBySlot = Object.fromEntries(createdTagTables.map(({ slotKey, table }) => [slotKey, table.id]));
        const partialSpec = applyPlannedTagTableIds(tagTable, createdBySlot, plannedTagTables);
        setPlannedTagTables((prev) => prev.filter((slot) => !createdBySlot[slot.slotKey]));
        setRaw(JSON.stringify(keepActions(tagTableProgram(document, partialSpec))));
      }
      if (!savedDraft && form && confirmed.length && live.current.mounted && live.current.raw === snapshot) {
        setCreatedTables((items) => [...items, ...confirmed.map(({ table }) => table)]);
        const partial = applyTableWrites(
          form,
          confirmed.map(({ write }) => write)
        );
        setRaw(JSON.stringify(keepActions(acquisitionProgram(document, partial))));
      }
      live.current.running = false;
      if (live.current.mounted) setBusy(false);
    }
  };
  const replaceSetup = (
    nextSource: Source,
    nextIntent: StreamIntent,
    nextDocument: ProgramDocument,
    prompt: string
  ) => {
    if (!document) return;
    const common = { name: document.name, description: document.description, timeoutMs: document.timeoutMs };
    const apply = () => {
      setEditingCollector(false);
      setTemplateSource(nextSource);
      setCreateIntent(nextIntent);
      setPlannedTagTables([]);
      setRaw(JSON.stringify({ ...nextDocument, ...common }, null, 2));
      setStep(0);
      setStepReady(false);
      setFailure(undefined);
      setValidated(undefined);
    };
    if (creating && templateSource) {
      const initial = { ...initialDraftProgram(templateSource, initialTopic, createIntent), ...common };
      if (workflowJSON(document) !== workflowJSON(initial)) {
        openConfirmModal(modal, {
          title: t('SourceStream.unsaved'),
          content: t(prompt),
          okText: t('common.confirm'),
          cancelText: t('common.cancel'),
          onOk: apply,
        });
        return;
      }
    }
    apply();
  };
  const changeSource = (next: Source) => {
    if (!allowed || busy || !next.document || !document) return;
    if (!creating && form && !isOpcuaClient(next)) return;
    if (form && sameRuntimeInt64(form.sourceId, next.id) && sameRuntimeInt64(form.revision, next.configRevision)) {
      if (pointSource.error || !pointSource.data) pointSource.refresh();
      return;
    }
    if (creating && templateSource?.id === next.id && templateSource.configRevision === next.configRevision) return;
    const nextAdapter = resolveProtocolAdapter(next);
    const nextIntents = nextAdapter.availableIntents(next);
    const nextIntent: StreamIntent = nextIntents.includes(createIntent) ? createIntent : (nextIntents[0] ?? 'workflow');
    const nextTemplate = creating ? initialDraftProgram(next, initialTopic, nextIntent) : document;
    let nextDocument = nextTemplate;
    if (form && (!creating || savedAcquisition(nextTemplate))) {
      const mode = next.document.opcua?.nodeIds?.length ? 'manual' : form.mode;
      nextDocument = acquisitionProgram(nextTemplate, {
        ...form,
        sourceId: next.id,
        revision: next.configRevision,
        points: [],
        root: initialAcquisition.root,
        rootPath: undefined,
        mapping: undefined,
        namespaceUri: initialAcquisition.namespaceUri,
        mode,
        type: mode === 'rule' || form.field || form.sample ? form.type : '',
      });
    }
    replaceSetup(next, nextIntent, nextDocument, 'SourceStream.replaceSetup');
  };
  const canConvert =
    currentStep === 1 && (pointWizard || (tagTableWizard && tagTable && supportsTagOutput(tagTable.protocol)));
  const showWorkflow = () => {
    const binding = document?.sources?.[0];
    if (!document || !binding || !canConvert || !allowed || busy || !stepReady || uncertainWrite || pointLimit) return;
    if (!collector) {
      const flow = collectionWorkflow(
        binding,
        form ? 'opcua' : 'tags',
        (form && pointSource.data?.name) || templateSource?.name || tagTable?.protocol || 'OPC UA'
      );
      setRaw(JSON.stringify(withWorkflow(document, flow)));
      setCreateIntent('workflow');
    }
    setEditingCollector(false);
    setStep(0);
    setFailure(undefined);
    setValidated(undefined);
  };
  const changeIntent = (nextIntent: StreamIntent) => {
    if (!allowed || busy || !templateSource || !document || nextIntent === createIntent) return;
    if (canConvert && nextIntent === 'workflow') return showWorkflow();
    const nextTemplate = initialDraftProgram(templateSource, initialTopic, nextIntent);
    replaceSetup(templateSource, nextIntent, nextTemplate, 'Workflow.replaceSteps');
  };
  const title = t(
    !baseline.id ? 'SourceStream.addStream' : workflowWizard ? 'Workflow.editFlow' : 'SourceStream.editProgram'
  );
  const checkActions = (!guided || workflowWizard) && (!engineerSite || permitsStream(engineerSite, 'edit')) && (
    <>
      {pendingTableCount > 0 && allowed && (
        <span className={pageStyles['authoring-bar-hint']}>{t('Acquisition.saveBeforeTest')}</span>
      )}
      <ComButton
        type={flowPage ? 'text' : 'default'}
        icon={flowPage ? <Checkmark size={16} /> : undefined}
        disabled={!allowed || !valid || busy || !!pendingTableCount}
        onClick={() => perform('validate')}
      >
        {t('SourceStream.validate')}
      </ComButton>
      {!engineerSite && (
        <ComButton
          type={flowPage ? 'text' : 'default'}
          icon={flowPage ? <Play size={16} /> : undefined}
          disabled={!allowed || !valid || busy || !!pendingTableCount}
          onClick={() => perform('test')}
        >
          {t(workflowWizard && flowPage ? 'Workflow.testFlow' : 'SourceStream.testRun')}
        </ComButton>
      )}
    </>
  );
  const saveActions = !editingCollector && configuring && (!guided || currentStep === lastStep) && (
    <>
      <ComButton
        type={(pointWizard || writebackWizard || tagTableWizard || workflowWizard) && canDeploy ? 'default' : 'primary'}
        disabled={
          !allowed ||
          (!valid && !localOnly) ||
          !nameReady ||
          busy ||
          ((pointWizard || writebackWizard || tagTableWizard) && !stepReady)
        }
        onClick={() => (localOnly ? saveInTab() : perform('save'))}
      >
        {localOnly
          ? t('Workflow.stash')
          : pendingTableCount
            ? t('Acquisition.createTablesAndSave', { count: pendingTableCount })
            : t('SourceStream.saveDraft')}
      </ComButton>
      {(pointWizard || writebackWizard || tagTableWizard || workflowWizard) && canDeploy && (
        <ComButton
          type="primary"
          disabled={
            !allowed ||
            !valid ||
            !nameReady ||
            busy ||
            ((pointWizard || writebackWizard || tagTableWizard) && !stepReady)
          }
          onClick={() => perform('save-and-publish')}
        >
          {pendingTableCount
            ? t('Acquisition.createTablesAndPublish', { count: pendingTableCount })
            : t('Acquisition.saveAndPublish')}
        </ComButton>
      )}
    </>
  );
  const cancel = (
    <ComButton type={acquisitionPage ? 'text' : 'default'} disabled={busy} onClick={onClose}>
      {t('common.cancel')}
    </ComButton>
  );
  const footerActions = (
    <Space wrap>
      {!acquisitionPage && cancel}
      {guided && currentStep > 0 && (
        <ComButton disabled={busy || !!uncertainWrite} onClick={() => setStep(currentStep - 1)}>
          {t('common.back')}
        </ComButton>
      )}
      {configuring && guided && (!pointWizard || !!form?.sourceId) && currentStep < lastStep && (
        <ComButton type="primary" disabled={!allowed || busy || !stepReady} onClick={() => setStep(currentStep + 1)}>
          {t('common.next')}
        </ComButton>
      )}
      {canConvert && (
        <button
          type="button"
          className={outputStyles.action}
          disabled={!allowed || busy || !stepReady || !!uncertainWrite || !!pointLimit}
          onClick={showWorkflow}
        >
          <GitBranch size={14} aria-hidden />
          {t(collector ? 'Workflow.backToFlow' : 'Workflow.toWorkflow')}
        </button>
      )}
      {checkActions}
      {saveActions}
    </Space>
  );
  const footer = acquisitionPage ? (
    <>
      {cancel}
      {footerActions}
    </>
  ) : (
    footerActions
  );
  const editingPointSource = !creating && pointWizard;
  const inlineSourceHeader = fullPage && (editingPointSource || (creating && allowed && !!templateSource));
  const nameInHeader =
    fullPage &&
    configuring &&
    (pointWizard || tagTableWizard || writebackWizard || flowPage) &&
    Boolean(document) &&
    (!creating || Boolean(templateSource));
  const inlineNameNode =
    nameInHeader && document ? (
      <Input
        size="small"
        variant={acquisitionPage ? 'borderless' : 'outlined'}
        className={pageStyles['inline-name-input']}
        data-empty={!document.name.trim() || undefined}
        value={document.name}
        disabled={!allowed || busy}
        placeholder={t('SourceStream.name')}
        aria-label={t('SourceStream.name')}
        suffix={<Edit size={13} />}
        onChange={(event) => {
          const nextName = event.target.value;
          if (Array.from(nextName).length <= MAX_LENGTHS.name) {
            setNameEdited(true);
            setRaw(JSON.stringify({ ...document, name: nextName }, null, 2));
          }
        }}
      />
    ) : undefined;
  const boundSource =
    pointSource.data?.document && sameRuntimeInt64(pointSource.data.id, form?.sourceId) ? pointSource.data : undefined;
  const sourceHeaderNode =
    (creating && allowed) || editingPointSource ? (
      <StreamDraftSourceField
        source={editingPointSource ? boundSource : templateSource}
        inline={inlineSourceHeader}
        disabled={!allowed || busy || !!uncertainWrite || !!collector}
        disabledReason={
          editingPointSource ? (source) => (isOpcuaClient(source) ? undefined : t('Acquisition.clientOnly')) : undefined
        }
        onChange={changeSource}
        extra={
          !collector && creating && templateSource && availableIntents.length > 1 ? (
            <Segmented<StreamIntent>
              size={inlineSourceHeader ? 'small' : 'middle'}
              aria-label={t('Writeback.intentLabel')}
              disabled={busy || !!uncertainWrite}
              value={createIntent}
              onChange={changeIntent}
              options={availableIntents.map((intent) => ({
                value: intent,
                label: (
                  <span className={pageStyles['intent-option']}>
                    {intent === 'collect' ? (
                      <Database size={13} />
                    ) : intent === 'writeback' ? (
                      <Send size={13} />
                    ) : (
                      <GitBranch size={13} />
                    )}
                    {t(`Writeback.intent.${intent}`)}
                  </span>
                ),
              }))}
            />
          ) : undefined
        }
      />
    ) : undefined;
  const modeOptions: { value: DraftMode; label: string; disabled: boolean; title?: string }[] = [
    {
      value: 'guided',
      label: t(workflow ? 'Workflow.workflow' : 'Acquisition.configure'),
      disabled: !supportsGuided,
      title: document && !supportsGuided ? t('Workflow.customCodeHint') : undefined,
    },
    { value: 'code', label: t('Workflow.javascript'), disabled: !document || !!pendingTableCount },
    { value: 'json', label: 'JSON', disabled: !!pendingTableCount },
  ];
  const changeMode = (next: DraftMode) => {
    if (!collector && form?.mapping?.drafts && document && !planned.length)
      setRaw(JSON.stringify(acquisitionProgram(document, applyTableWrites(form, [])), null, 2));
    setMode(next);
    setFailure(undefined);
    setTesting(false);
  };
  const codeDraft = workflowWizard && document && !creating ? workflowCodeDraft(document) : undefined;
  const convertToCode = () => {
    if (!codeDraft || !allowed || busy || pendingTableCount) return;
    openConfirmModal(modal, {
      title: t('Workflow.toCode'),
      content: t('Workflow.toCodeConfirm'),
      okText: t('Workflow.toCode'),
      cancelText: t('common.cancel'),
      onOk: () => {
        if (!live.current.allowed || live.current.running || live.current.raw !== raw) return;
        const formatted = { ...codeDraft, script: formatProgramScript(codeDraft.script).code };
        // Pretty-printing a compact point table can exceed the script size limit.
        const generated = JSON.stringify(acquisitionLimit(formatted) ? codeDraft : formatted, null, 2);
        setConversion({ original: raw, generated });
        setRaw(generated);
        changeMode('code');
      },
    });
  };
  const undoConversion = () => {
    if (!conversion || busy || !allowed) return;
    const restore = () => {
      setRaw(conversion.original);
      setConversion(undefined);
      changeMode('guided');
    };
    if (conversion.generated === raw) return restore();
    openConfirmModal(modal, {
      title: t('Workflow.undoCode'),
      content: t('Workflow.undoCodeConfirm'),
      okText: t('Workflow.undoCode'),
      cancelText: t('common.cancel'),
      onOk: restore,
    });
  };
  const modeSwitch =
    !creating &&
    !editingCollector &&
    (acquisitionPage ? (
      <Select<DraftMode>
        className={pageStyles['mode-select']}
        aria-label={t('Workflow.editorMode')}
        prefix={<SquareCode size={16} aria-hidden />}
        popupMatchSelectWidth={false}
        disabled={busy}
        value={mode}
        options={modeOptions}
        onChange={changeMode}
      />
    ) : (
      <Segmented<DraftMode>
        aria-label={t('Workflow.editorMode')}
        disabled={busy}
        value={mode}
        options={modeOptions}
        onChange={changeMode}
      />
    ));
  const collectorSetup = useMemo(() => {
    if (!collector) return;
    const tags = tagTable && enabledTags(tagTable);
    const ids = form?.mapping
      ? activeMappingGroups(form).map((group) => form.mapping?.targets[group.key])
      : form
        ? [form.target]
        : (tags ?? []).map((tag) => tag.targetCollectionId || tagTable?.targetCollectionId);
    const names = new Map(workflowMetadata.items.map((item) => [item.id, item.data.name]));
    const targets = [...new Set(ids)].flatMap((id) => (id ? [names.get(id) ?? id] : []));
    if (form?.influx) targets.splice(0, targets.length, form.influx.name);
    targets.push(...planned.map((item) => item.name), ...plannedTagTables.map((item) => item.name));
    return {
      kind: collector,
      automatic: form?.mode === 'rule' && form.policy === 'auto',
      pending: !!pendingTableCount,
      points: form?.points.length ?? tags?.length ?? 0,
      output: form?.pointOutput ?? tagTable?.pointOutput,
      targets,
    };
  }, [collector, form, tagTable, planned, plannedTagTables, pendingTableCount, workflowMetadata.items]);
  const content = (
    <div className={flowPage && workflowWizard ? pageStyles['flow-stage'] : styles.section}>
      {stream && !guided && !flowPage && <Alert type="info" showIcon message={t('SourceStream.deployHint')} />}
      {!allowed && <Alert type="warning" showIcon message={t('SourceStream.forbidden')} />}
      {allowed && pendingDraft && !dirty && (
        <Alert
          type="info"
          showIcon
          message={t('Workflow.stashFound', { name: pendingName || title })}
          action={
            <Space>
              <ComButton size="small" type="link" disabled={busy} onClick={resumeDraft}>
                {t('Workflow.resume')}
              </ComButton>
              <ComButton
                size="small"
                type="text"
                disabled={busy}
                onClick={() => {
                  clearWorkflowDraft(draftKey);
                  setDismissed(true);
                }}
              >
                {t('Workflow.discardStash')}
              </ComButton>
            </Space>
          }
        />
      )}
      {pointLimit && <Alert type="error" showIcon message={t(pointLimit, { limit: MAX_SOURCE_RESOURCES })} />}
      {failure && (
        <Alert
          type="error"
          showIcon
          message={t(
            failure.kind === 'conflict'
              ? 'SourceStream.versionConflict'
              : failure.kind === 'save'
                ? 'SourceStream.programSaveFailed'
                : 'SourceStream.programCheckFailed'
          )}
          description={failure.detail}
        />
      )}
      {!inlineSourceHeader && sourceHeaderNode}
      {!flowPage && !creating && !acquisitionPage && <div className={styles.row}>{modeSwitch}</div>}
      {configuring && writebackWizard && writeback && document && (
        <WritebackEditor
          key={`${writeback.sourceId}:${writeback.revision}:${writeback.transport}`}
          source={templateSource}
          spec={writeback}
          name={document.name}
          hideNameField={nameInHeader}
          step={currentStep}
          setStep={setStep}
          onStepReady={setStepReady}
          onName={(name) => {
            setNameEdited(true);
            setRaw(JSON.stringify({ ...document, name }, null, 2));
          }}
          onChange={(next) => setRaw(JSON.stringify(writebackProgram(document, next), null, 2))}
          disabled={!allowed || busy}
        />
      )}
      {configuring && tagTableWizard && tagTable && document && (
        <TagTableAcquisitionEditor
          key={`${tagTable.sourceId}:${tagTable.revision}:${tagTable.protocol}`}
          source={templateSource}
          spec={tagTable}
          name={document.name}
          hideNameField={nameInHeader}
          step={currentStep}
          setStep={setStep}
          onStepReady={setStepReady}
          initialPlannedTable={plannedTagTables[0]}
          onPlannedTablesChange={setPlannedTagTables}
          onName={(name) => {
            setNameEdited(true);
            setRaw(JSON.stringify({ ...document, name }, null, 2));
          }}
          onChange={(next) => setRaw(JSON.stringify(keepActions(tagTableProgram(document, next))))}
          disabled={!allowed || busy}
        />
      )}
      {workflowWizard && (
        <ProgramWorkflowEditor
          testRef={workflowTestRef}
          onTestSample={setTagSample}
          metadata={workflowMetadata}
          collector={collectorSetup}
          onEditCollector={(step) => {
            setStepReady(false);
            setStep(step);
            setEditingCollector(true);
          }}
          value={suggestedName ? JSON.stringify(document) : raw}
          onChange={setRaw}
          readOnly={!allowed || busy}
        />
      )}
      {configuring && pointWizard && document && (
        <OpcuaCollectionEditor
          key={`${form.sourceId}:${form.revision}`}
          source={pointSource.data}
          sourceError={pointSource.error}
          loadingSource={pointSource.loading}
          refreshSource={pointSource.refresh}
          hideNameField={nameInHeader}
          step={currentStep}
          setStep={setStep}
          onStepReady={setStepReady}
          onTargetBusy={setCreatingTarget}
          createdTables={createdTables}
          form={form}
          timeoutMs={document.timeoutMs}
          onTimeoutChange={(timeoutMs) => setRaw(JSON.stringify({ ...document, timeoutMs }, null, 2))}
          name={document.name}
          onName={(name) => {
            setNameEdited(true);
            setRaw(JSON.stringify({ ...document, name }, null, 2));
          }}
          change={(next) => setRaw(JSON.stringify(keepActions(acquisitionProgram(document, next))))}
          disabled={!allowed || busy || !!uncertainWrite}
        />
      )}
      {!guided && (
        <ProgramConfigEditor
          hideHeader={flowPage && nameInHeader}
          editorMode={mode === 'code' ? 'code' : 'json'}
          value={raw}
          onChange={(value) => {
            if (live.current.running || !live.current.allowed) return;
            setRaw(value);
            setFailure(undefined);
            setTesting(false);
          }}
          readOnly={!allowed || busy}
        />
      )}
      {manifest && !guided && (
        <ProgramManifestView manifest={manifest} label={t('SourceStream.draftManifest')} compact />
      )}
    </div>
  );
  return (
    <>
      {fullPage ? (
        <StreamAuthoringPage
          title={acquisitionPage && document?.name ? document.name : title}
          acquisition={acquisitionPage}
          onBack={() => !busy && onClose()}
          backLabel={t(creating ? 'StreamRegistry.allStreams' : 'common.back')}
          nameInput={inlineNameNode}
          headerContent={inlineSourceHeader && !flowPage ? sourceHeaderNode : undefined}
          headerActions={
            flowPage ? (
              <Space wrap>
                {saveActions}
                {document && (
                  <WorkflowMore
                    document={document}
                    onConvert={workflowWizard && !creating ? convertToCode : undefined}
                    disabled={!codeDraft || !allowed || busy || !!pendingTableCount}
                  />
                )}
              </Space>
            ) : acquisitionPage ? (
              modeSwitch
            ) : undefined
          }
          toolbar={
            flowPage && (
              <>
                {creating ? (
                  sourceHeaderNode
                ) : (
                  <span className={pageStyles['editor-kind']}>
                    {workflowWizard ? <GitBranch size={16} /> : <SquareCode size={16} />}
                    {t(workflowWizard ? 'Workflow.workflow' : 'Workflow.codeMode')}
                  </span>
                )}
                {conversion && (
                  <ComButton
                    type="link"
                    size="small"
                    disabled={busy || !allowed}
                    icon={<Undo2 size={14} />}
                    onClick={undoConversion}
                  >
                    {t('Workflow.undoCode')}
                  </ComButton>
                )}
                <div className={pageStyles['flow-checks']}>{checkActions}</div>
              </>
            )
          }
          footer={flowPage ? undefined : footer}
        >
          {content}
        </StreamAuthoringPage>
      ) : (
        <ProModal
          open
          className={styles['editor-modal']}
          size="lg"
          title={title}
          maskClosable={!busy}
          keyboard={!busy}
          closable={!busy}
          onCancel={() => !busy && onClose()}
          footer={footer}
        >
          {content}
        </ProModal>
      )}
      {testing === 'flow' && allowed && document && workflow && (
        <WorkflowTestModal
          onResult={(run) => workflowTestRef.current?.apply(run)}
          onEditStep={
            workflowWizard
              ? (id) => {
                  setTesting(false);
                  workflowTestRef.current?.edit(id);
                }
              : undefined
          }
          initialInput={tagSample?.source === workflowJSON(workflow.trigger) ? tagSample.data : undefined}
          document={document}
          workflow={workflow}
          onClose={() => setTesting(false)}
          onAdvanced={() => setTesting('sample')}
        />
      )}
      <ProgramExecutionModal
        mode={testing === 'sample' && allowed ? 'test' : undefined}
        document={document}
        manifest={manifest}
        onClose={() => setTesting(false)}
      />
    </>
  );
};

export default ProgramDraftModal;

export function CreateStreamEditor({
  fullPage = true,
  ...props
}: Pick<
  React.ComponentProps<typeof ProgramDraftModal>,
  | 'fullPage'
  | 'initialSource'
  | 'initialTopic'
  | 'initialName'
  | 'initialDocument'
  | 'confirmDocument'
  | 'onClose'
  | 'onSaved'
>) {
  return <ProgramDraftModal {...props} fullPage={fullPage} canManage />;
}
