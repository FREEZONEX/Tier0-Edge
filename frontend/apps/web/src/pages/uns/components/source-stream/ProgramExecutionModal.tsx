import { sourceRequestErrorMessage } from './configuration-error';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { useCallback, useEffect, useMemo, useRef, useState, type FC } from 'react';
import { Alert, App, AutoComplete, Checkbox, Input, Segmented, Select, Space, Tag } from 'antd';
import { Renew, Undo } from '@carbon/icons-react';
import { json } from '@codemirror/lang-json';
import { v4 as uuid } from 'uuid';
import {
  type ProgramDocument,
  type ProgramManifest,
  type Stream,
  type StreamTestResult,
} from '@/apis/core-api/source-stream';
import { useTranslate } from '@/hooks';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import ProCodemirror from '@/components/pro-codemirror';
import HelpTooltip from '@/components/help-tooltip';
import { openConfirmModal } from '@/components/confirm-modal';
import StreamTestResultView from './StreamTestResultView';
import { streamCanRunEntry } from './stream-registry-view';
import { sampleInput } from './program-document';
import { protocolSupportsLiveReadback } from './protocol-adapters';
import {
  makeDefaultValuesMap,
  savedWriteback,
  validateWritebackValue,
  compileWritebackScript,
  prepareWritebackInput,
  type WritebackSpec,
} from './writeback-program';
import WritebackValueField from './WritebackValueField';
import styles from './index.module.scss';
import wbStyles from './writeback.module.scss';

type WritebackResultRow = {
  id: string;
  label: string;
  resourceRef: string;
  before?: unknown;
  target: unknown;
  after?: unknown;
  verified?: boolean;
  ok: boolean;
  statusCode?: string | number;
  receipt?: string;
  error?: string;
};

type WritebackReceiptPayload = {
  mode?: string;
  protocol?: string;
  reason?: string;
  ok?: boolean;
  succeeded?: number;
  failed?: number;
  results?: WritebackResultRow[];
};

type PreviewSnapshotEntry = {
  ok: boolean;
  value?: unknown;
  statusCode?: string;
  error?: string;
};

function formatDisplayValue(value: unknown): string {
  if (value === undefined) return '—';
  if (typeof value === 'string') return value;
  try {
    return JSON.stringify(value);
  } catch {
    return String(value);
  }
}

function extractInvokeData(invocation: unknown): unknown {
  if (!invocation || typeof invocation !== 'object') return undefined;
  const obj = invocation as Record<string, unknown>;
  if (obj.result && typeof obj.result === 'object') {
    return (obj.result as Record<string, unknown>).data;
  }
  return obj.data;
}

const ProgramExecutionModal: FC<{
  mode?: 'test' | 'sample' | 'invoke';
  document?: ProgramDocument;
  stream?: Stream;
  manifest?: ProgramManifest;
  focusResourceRef?: string;
  onClose: () => void;
}> = ({ mode, document, stream, manifest, focusResourceRef, onClose }) => {
  const sourceStreamApi = useSourceStreamApi();
  const t = useTranslate();
  const { modal } = App.useApp();
  const writeback = useMemo<WritebackSpec | undefined>(() => savedWriteback(document), [document]);
  const supportsWritebackForm = mode === 'invoke' && !!writeback;

  const [viewMode, setViewMode] = useState<'form' | 'json'>('form');
  const [entryId, setEntryId] = useState<string>();
  const [input, setInput] = useState('{}');
  const [result, setResult] = useState<StreamTestResult>();
  const [testedInput, setTestedInput] = useState<unknown>();
  const [invocation, setInvocation] = useState<unknown>();
  const [failure, setFailure] = useState('');
  const failed = !!failure;
  const [running, setRunning] = useState(false);
  const [key, setKey] = useState(uuid());

  // Writeback form state
  const [formValues, setFormValues] = useState<Record<string, unknown>>({});
  const [reason, setReason] = useState('');
  const [snapshot, setSnapshot] = useState<Record<string, PreviewSnapshotEntry>>({});
  const [readingCurrent, setReadingCurrent] = useState(false);
  const [readCurrentError, setReadCurrentError] = useState(false);
  const [selectedTargetIds, setSelectedTargetIds] = useState<string[]>([]);
  const [showAllTargets, setShowAllTargets] = useState(true);
  const publishedTargetCount = stream?.activeDocument === document ? writeback?.targets.length : undefined;
  const supportsSelection = useMemo(
    () => !!writeback && stream?.activeDocument?.script === compileWritebackScript(writeback),
    [stream?.activeDocument?.script, writeback]
  );

  const generation = useRef(0);
  const current = useRef({ document, mode, stream });
  current.current = { document, mode, stream };
  const entries = useMemo(
    () =>
      (manifest?.entries ?? []).filter((entry) =>
        mode === 'invoke'
          ? streamCanRunEntry(stream, entry)
          : mode === 'sample'
            ? !streamCanRunEntry(stream, entry) && entry.kind !== 'interval'
            : true
      ),
    [manifest, mode, stream]
  );
  const automatic = mode === 'invoke' && entries.find((e) => e.id === entryId)?.kind !== 'request';
  const sampleFile = useRef<HTMLInputElement>(null);

  const focusedTarget = useMemo(
    () =>
      focusResourceRef && writeback ? writeback.targets.find((t) => t.resourceRef === focusResourceRef) : undefined,
    [focusResourceRef, writeback]
  );

  useEffect(() => {
    generation.current++;
    const available = entries;
    const resolvedEntry =
      writeback && available.some((e) => e.id === writeback.entryId)
        ? writeback.entryId
        : available.length === 1
          ? available[0].id
          : undefined;
    setEntryId(resolvedEntry);
    setViewMode(mode === 'invoke' && writeback ? 'form' : 'json');
    setResult(undefined);
    setInvocation(undefined);
    setFailure('');
    setRunning(false);
    setKey(uuid());
    setSnapshot({});
    setReadCurrentError(false);
    setReason('');
    if (writeback) {
      const defaults = makeDefaultValuesMap(writeback);
      setFormValues(defaults);
      if (mode !== 'invoke') setInput(JSON.stringify({ mode: 'execute', values: defaults }, null, 2));
      const initialFocus = focusResourceRef
        ? writeback.targets.find((t) => t.resourceRef === focusResourceRef)
        : undefined;
      const singleDefault = !!initialFocus && writeback.targets.length > 1;
      setShowAllTargets(!singleDefault);
      const initialIds = singleDefault && initialFocus ? [initialFocus.id] : writeback.targets.map((t) => t.id);
      setSelectedTargetIds(initialIds);
    } else {
      setFormValues({});
      setSelectedTargetIds([]);
      setShowAllTargets(true);
      setInput(
        mode !== 'invoke' && manifest
          ? sampleInput(manifest, available.length === 1 ? available[0].id : undefined)
          : '{}'
      );
    }
    return () => {
      generation.current++;
    };
  }, [entries, mode, document, stream, stream?.id, stream?.activeVersion, manifest, writeback, focusResourceRef]);

  const usingWritebackForm = supportsWritebackForm && viewMode === 'form' && !!writeback;

  const visibleTargets = useMemo(() => {
    if (!writeback) return [];
    if (!showAllTargets && focusedTarget) return [focusedTarget];
    return writeback.targets;
  }, [writeback, showAllTargets, focusedTarget]);

  const selectedTargets = useMemo(() => {
    if (!writeback) return [];
    if (!showAllTargets && focusedTarget) return [focusedTarget];
    const selectedSet = new Set(selectedTargetIds);
    return writeback.targets.filter((target) => selectedSet.has(target.id));
  }, [writeback, showAllTargets, focusedTarget, selectedTargetIds]);

  const formInput = {
    mode: 'execute',
    targetIds: selectedTargets.map((target) => target.id),
    values: Object.fromEntries(
      selectedTargets.map((target) => [target.id, target.allowOverride ? formValues[target.id] : target.defaultValue])
    ),
    ...(reason.trim() ? { reason: reason.trim() } : {}),
  };

  let jsonInput: unknown;
  try {
    jsonInput = JSON.parse(input);
  } catch {
    /* Preserve invalid sample text. */
  }
  const validInput = jsonInput !== undefined;
  const sampleEntry = mode === 'sample' ? entries.find((entry) => entry.id === entryId) : undefined;
  const sampleRefs = sampleEntry?.kind === 'source-event' ? (sampleEntry.resourceRefs ?? []) : [];
  const envelope =
    jsonInput && typeof jsonInput === 'object' && !Array.isArray(jsonInput)
      ? (jsonInput as { event?: { resourceRef?: string } })
      : undefined;
  const sampleRef = typeof envelope?.event?.resourceRef === 'string' ? envelope.event.resourceRef : '';
  const wildcard = sampleRefs.some((ref) => ref.startsWith('mqtt:') && /[+#]/.test(ref));
  const needsSampleRef =
    sampleRefs.length > 0 && (!sampleRef || (sampleRef.startsWith('mqtt:') && /[+#]/.test(sampleRef)));
  const prepared =
    supportsWritebackForm && (usingWritebackForm || validInput)
      ? prepareWritebackInput(
          usingWritebackForm ? formInput : jsonInput,
          formInput.targetIds,
          publishedTargetCount,
          supportsSelection
        )
      : undefined;

  const formIssues = useMemo(() => {
    if (!writeback) return {};
    const issues: Record<string, string> = {};
    for (const target of selectedTargets) {
      const val = target.allowOverride ? formValues[target.id] : target.defaultValue;
      const issue = validateWritebackValue(target, val);
      if (issue) issues[target.id] = issue;
    }
    return issues;
  }, [writeback, selectedTargets, formValues]);

  const writebackFormValid =
    !!writeback &&
    selectedTargets.length > 0 &&
    Object.keys(formIssues).length === 0 &&
    (!writeback.requireReason || !!reason.trim());

  const changeTestInput = (value: string) => {
    generation.current++;
    setInput(value);
    setResult(undefined);
    setTestedInput(undefined);
    setFailure('');
  };

  const resetForNextRun = () => {
    generation.current++;
    setInvocation(undefined);
    setFailure('');
    setKey(uuid());
    if (usingWritebackForm && writeback && protocolSupportsLiveReadback(writeback.protocol)) void readCurrentValues();
  };

  const readCurrentValues = useCallback(async () => {
    if (!stream || !writeback || !entryId) return;
    const requestGeneration = generation.current;
    setReadingCurrent(true);
    setReadCurrentError(false);
    try {
      const response = await sourceStreamApi.invoke(
        stream.id,
        stream.activeVersion,
        { mode: 'preview' },
        uuid(),
        entryId
      );
      if (generation.current !== requestGeneration) return;
      const data = extractInvokeData(response) as { snapshot?: Record<string, PreviewSnapshotEntry> } | undefined;
      if (data?.snapshot && typeof data.snapshot === 'object') {
        setSnapshot(data.snapshot);
      } else {
        setReadCurrentError(true);
      }
    } catch {
      if (generation.current === requestGeneration) setReadCurrentError(true);
    } finally {
      if (generation.current === requestGeneration) setReadingCurrent(false);
    }
  }, [entryId, sourceStreamApi, stream, writeback]);

  // Auto-read current device values once when opening writeback modal
  useEffect(() => {
    if (!usingWritebackForm || !writeback || !entryId || !protocolSupportsLiveReadback(writeback.protocol)) return;
    const timer = window.setTimeout(() => {
      void readCurrentValues();
    }, 0);
    return () => window.clearTimeout(timer);
  }, [usingWritebackForm, writeback, entryId, readCurrentValues]);

  const dispatchInvoke = async (payload: unknown, idempotencyKey = key) => {
    if (!mode || !entryId || !document) return;
    const requestGeneration = generation.current;
    const requestDocument = document;
    setRunning(true);
    setFailure('');
    setResult(undefined);
    try {
      if (mode !== 'invoke') {
        const value = await sourceStreamApi.test(document, payload, 0, 'input', entryId);
        if (generation.current === requestGeneration && current.current.document === requestDocument) {
          setResult(value);
          setTestedInput(payload);
        }
      } else if (stream) {
        const value = await sourceStreamApi.invoke(stream.id, stream.activeVersion, payload, idempotencyKey, entryId);
        if (generation.current === requestGeneration && current.current.document === requestDocument) {
          setInvocation(value);
        }
      }
    } catch (error) {
      if (generation.current === requestGeneration)
        setFailure(
          sourceRequestErrorMessage(
            error,
            t,
            mode === 'invoke' ? 'SourceStream.invokeFailed' : 'SourceStream.testFailed'
          )
        );
    } finally {
      if (generation.current === requestGeneration) setRunning(false);
    }
  };

  const receipt = useMemo<WritebackReceiptPayload | undefined>(() => {
    if (!writeback || invocation === undefined) return undefined;
    const data = extractInvokeData(invocation);
    if (data && typeof data === 'object' && Array.isArray((data as WritebackReceiptPayload).results)) {
      return data as WritebackReceiptPayload;
    }
    return undefined;
  }, [writeback, invocation]);

  const rollbackValues = useMemo(() => {
    if (!receipt?.results) return undefined;
    const map: Record<string, unknown> = {};
    let count = 0;
    for (const row of receipt.results) {
      if (row.ok && row.before !== undefined) {
        map[row.id] = row.before;
        count++;
      }
    }
    return count > 0 ? map : undefined;
  }, [receipt]);

  const handleOk = () => {
    if (mode !== 'invoke') {
      dispatchInvoke(jsonInput);
      return;
    }
    if (automatic) {
      void dispatchInvoke({});
      return;
    }
    if (supportsWritebackForm && !prepared?.payload) return;
    const payload = automatic ? {} : (prepared?.payload ?? jsonInput);
    if (usingWritebackForm && writeback) {
      if (!writeback.requireConfirm) {
        void dispatchInvoke(payload);
        return;
      }
      openConfirmModal(modal, {
        title: t('Writeback.confirmTitle'),
        okText: t('Writeback.confirmExecute'),
        cancelText: t('common.cancel'),
        content: (
          <div>
            <p>{t('Writeback.confirmSummary', { protocol: writeback.protocol, count: selectedTargets.length })}</p>
            {reason.trim() && (
              <p>
                <strong>{t('Writeback.reasonLabel')}:</strong> {reason.trim()}
              </p>
            )}
            <table className={wbStyles['confirm-table']}>
              <thead>
                <tr>
                  <th>{t('Writeback.colTarget')}</th>
                  <th>{t('Writeback.colCurrent')}</th>
                  <th>{t('Writeback.colTargetValue')}</th>
                </tr>
              </thead>
              <tbody>
                {selectedTargets.map((target) => (
                  <tr key={target.id}>
                    <td>{target.label}</td>
                    <td>{snapshot[target.id]?.ok ? formatDisplayValue(snapshot[target.id].value) : '—'}</td>
                    <td>
                      <strong>{formatDisplayValue(formInput.values[target.id])}</strong>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ),
        onOk: () => dispatchInvoke(payload),
      });
      return;
    }
    openConfirmModal(modal, {
      title: t('SourceStream.invoke'),
      content: t('SourceStream.invokeWarning'),
      okText: t('common.confirm'),
      cancelText: t('common.cancel'),
      onOk: () => dispatchInvoke(payload),
    });
  };

  const handleRollback = () => {
    if (!rollbackValues || !writeback) return;
    const rollback = prepareWritebackInput(
      { mode: 'rollback', reason: 'Rollback to previous snapshot', values: rollbackValues },
      formInput.targetIds,
      publishedTargetCount,
      supportsSelection
    );
    if (!rollback.payload) {
      modal.warning({ content: t(rollback.issue) });
      return;
    }
    openConfirmModal(modal, {
      title: t('Writeback.rollbackTitle'),
      content: t('Writeback.rollbackConfirm', { count: Object.keys(rollbackValues).length }),
      okText: t('Writeback.rollbackAction'),
      cancelText: t('common.cancel'),
      onOk: () => dispatchInvoke(rollback.payload, uuid()),
    });
  };

  const supportsReadback = writeback ? protocolSupportsLiveReadback(writeback.protocol) : false;
  const showReadback = supportsReadback || receipt?.results?.some((row) => row.after !== undefined);
  const singleTagView = usingWritebackForm && !!focusedTarget && !showAllTargets;
  const singleReceiptRow = receipt?.results?.length === 1 ? receipt.results[0] : undefined;

  return (
    <ProModal
      className={styles['editor-modal']}
      open={!!mode}
      maskClosable={false}
      fullScreenable={!singleTagView}
      title={
        singleTagView && focusedTarget
          ? `${t('FlowTagTable.writeAction')} · ${focusedTarget.label}`
          : t(
              usingWritebackForm
                ? 'Writeback.runModalTitle'
                : mode === 'invoke'
                  ? 'SourceStream.invoke'
                  : mode === 'sample'
                    ? 'SourceStream.testWithSample'
                    : 'SourceStream.testRun'
            )
      }
      width={singleTagView ? 540 : 680}
      footer={undefined}
      onCancel={onClose}
      confirmLoading={running}
      okText={t(
        usingWritebackForm
          ? 'Writeback.executeAction'
          : mode === 'invoke'
            ? 'SourceStream.invoke'
            : 'SourceStream.testRun'
      )}
      cancelText={t('common.close')}
      okButtonProps={{
        className: styles['manage-button'],
        disabled:
          !!prepared?.issue ||
          !entryId ||
          running ||
          invocation !== undefined ||
          (mode === 'invoke' && failed) ||
          (usingWritebackForm ? !writebackFormValid : !automatic && (!validInput || needsSampleRef)),
      }}
      onOk={handleOk}
    >
      <div className={styles.section}>
        {prepared?.issue && <Alert type="warning" showIcon message={t(prepared.issue)} />}
        {supportsWritebackForm && !singleTagView && (
          <div className={wbStyles['multi-toolbar']}>
            <div className={wbStyles['multi-toolbar-left']}>
              <span className={wbStyles['mono-pill']}>{writeback.protocol}</span>
              <span className={wbStyles['intent-hint']}>
                {t('Writeback.targetCountTag', {
                  count: viewMode === 'json' ? (prepared?.payload?.targetIds.length ?? 0) : selectedTargets.length,
                })}
              </span>
              {focusedTarget && writeback.targets.length > 1 && viewMode === 'form' && (
                <ComButton
                  size="small"
                  type="link"
                  disabled={running || invocation !== undefined}
                  onClick={() => {
                    setShowAllTargets(false);
                    setSelectedTargetIds([focusedTarget.id]);
                  }}
                >
                  {t('Writeback.singleTargetOnly')}
                </ComButton>
              )}
            </div>
            <Space size={6}>
              {(invocation !== undefined || failed) && (
                <ComButton size="small" onClick={resetForNextRun} disabled={running}>
                  {t('Writeback.runAgain')}
                </ComButton>
              )}
              <Segmented<'form' | 'json'>
                size="small"
                value={viewMode}
                disabled={running}
                onChange={(next) => {
                  setViewMode(next);
                  if (next === 'json') {
                    setInput(JSON.stringify(formInput, null, 2));
                  }
                }}
                options={[
                  { value: 'form', label: t('Writeback.formMode') },
                  { value: 'json', label: 'JSON' },
                ]}
              />
            </Space>
          </div>
        )}

        {usingWritebackForm && writeback ? (
          <>
            {readCurrentError && <Alert type="warning" showIcon message={t('Writeback.readCurrentFailed')} />}
            {singleTagView && focusedTarget ? (
              <div className={wbStyles['single-target-card']}>
                <div className={wbStyles['single-target-header']}>
                  <div className={wbStyles['single-target-meta']}>
                    <span className={wbStyles['mono-pill']}>{writeback.protocol}</span>
                    <span className={wbStyles['candidate-ref']}>{focusedTarget.resourceRef}</span>
                  </div>
                  <Space size={4}>
                    {writeback.targets.length > 1 && (
                      <ComButton
                        size="small"
                        type="link"
                        disabled={running || invocation !== undefined}
                        onClick={() => setShowAllTargets(true)}
                      >
                        {t('Writeback.showAllTargets', { count: writeback.targets.length })}
                      </ComButton>
                    )}
                    {(invocation !== undefined || failed) && (
                      <ComButton size="small" onClick={resetForNextRun} disabled={running}>
                        {t('Writeback.runAgain')}
                      </ComButton>
                    )}
                  </Space>
                </div>

                <div className={wbStyles['single-target-grid']}>
                  <div className={wbStyles['single-current-box']}>
                    <span className={wbStyles['field-label']}>{t('Writeback.colCurrent')}</span>
                    <div className={wbStyles['single-current-row']}>
                      <span className={wbStyles['single-current-val']}>
                        {snapshot[focusedTarget.id]
                          ? snapshot[focusedTarget.id].ok
                            ? formatDisplayValue(snapshot[focusedTarget.id].value)
                            : t('Writeback.readError')
                          : '—'}
                      </span>
                      {supportsReadback && (
                        <ComButton
                          size="small"
                          type="text"
                          aria-label={t('Writeback.readCurrentValues')}
                          icon={<Renew />}
                          loading={readingCurrent}
                          disabled={running}
                          onClick={() => void readCurrentValues()}
                        />
                      )}
                    </div>
                  </div>

                  <div className={wbStyles.field}>
                    <div className={wbStyles['single-value-label']}>
                      <span className={wbStyles['field-label']}>{t('Writeback.colTargetValue')}</span>
                      {(typeof focusedTarget.min === 'number' || typeof focusedTarget.max === 'number') && (
                        <span className={wbStyles['intent-hint']}>
                          {t('Writeback.rangeHint', {
                            min: typeof focusedTarget.min === 'number' ? String(focusedTarget.min) : '-∞',
                            max: typeof focusedTarget.max === 'number' ? String(focusedTarget.max) : '+∞',
                          })}
                        </span>
                      )}
                    </div>
                    <WritebackValueField
                      target={focusedTarget}
                      value={focusedTarget.allowOverride ? formValues[focusedTarget.id] : focusedTarget.defaultValue}
                      disabled={running || invocation !== undefined || !focusedTarget.allowOverride}
                      onChange={(nextVal) => setFormValues((prev) => ({ ...prev, [focusedTarget.id]: nextVal }))}
                    />
                    {formIssues[focusedTarget.id] && (
                      <span className={wbStyles['field-error']}>
                        {t(`Writeback.issue.${formIssues[focusedTarget.id]}`)}
                      </span>
                    )}
                  </div>
                </div>
              </div>
            ) : (
              <div className={wbStyles['multi-table-card']}>
                <div className={wbStyles['multi-table-head']}>
                  <div className={wbStyles['multi-head-target']}>
                    {writeback.targets.length > 1 && (
                      <Checkbox
                        checked={selectedTargetIds.length === writeback.targets.length}
                        indeterminate={
                          selectedTargetIds.length > 0 && selectedTargetIds.length < writeback.targets.length
                        }
                        disabled={running || invocation !== undefined}
                        onChange={(e) =>
                          setSelectedTargetIds(e.target.checked ? writeback.targets.map((item) => item.id) : [])
                        }
                      />
                    )}
                    <span>{t('Writeback.colTarget')}</span>
                  </div>
                  <div className={wbStyles['multi-head-current']}>
                    <span>{t('Writeback.colCurrent')}</span>
                    {supportsReadback && (
                      <ComButton
                        size="small"
                        type="text"
                        aria-label={t('Writeback.readCurrentValues')}
                        icon={<Renew />}
                        loading={readingCurrent}
                        disabled={running}
                        onClick={() => void readCurrentValues()}
                      />
                    )}
                  </div>
                  <span>{t('Writeback.colTargetValue')}</span>
                </div>
                <div className={wbStyles['multi-table-body']}>
                  {visibleTargets.map((target) => {
                    const snap = snapshot[target.id];
                    const issue = formIssues[target.id];
                    const effectiveVal = target.allowOverride ? formValues[target.id] : target.defaultValue;
                    const isSelected = !showAllTargets || selectedTargetIds.includes(target.id);
                    const showCheckbox = showAllTargets && writeback.targets.length > 1;
                    return (
                      <div key={target.id} className={wbStyles['multi-table-row']} data-selected={isSelected}>
                        <div className={wbStyles['multi-row-target']}>
                          {showCheckbox && (
                            <Checkbox
                              checked={isSelected}
                              disabled={running || invocation !== undefined}
                              onChange={(e) =>
                                setSelectedTargetIds((prev) =>
                                  e.target.checked
                                    ? [...new Set([...prev, target.id])]
                                    : prev.filter((id) => id !== target.id)
                                )
                              }
                            />
                          )}
                          <div className={wbStyles['candidate-meta']}>
                            <Space size={6} wrap>
                              <strong className={wbStyles['multi-target-name']}>{target.label}</strong>
                              {!target.allowOverride && <Tag>{t('Writeback.presetLockedTag')}</Tag>}
                            </Space>
                            <span className={wbStyles['candidate-ref']}>{target.resourceRef}</span>
                            {(typeof target.min === 'number' || typeof target.max === 'number') && (
                              <span className={wbStyles['intent-hint']}>
                                {t('Writeback.rangeHint', {
                                  min: typeof target.min === 'number' ? String(target.min) : '-∞',
                                  max: typeof target.max === 'number' ? String(target.max) : '+∞',
                                })}
                              </span>
                            )}
                          </div>
                        </div>

                        <div className={wbStyles['multi-row-current']}>
                          {snap ? (snap.ok ? formatDisplayValue(snap.value) : t('Writeback.readError')) : '—'}
                        </div>

                        <div className={wbStyles.field}>
                          <WritebackValueField
                            target={target}
                            value={effectiveVal}
                            disabled={!isSelected || running || invocation !== undefined || !target.allowOverride}
                            onChange={(nextVal) => setFormValues((prev) => ({ ...prev, [target.id]: nextVal }))}
                          />
                          {isSelected && issue && (
                            <span className={wbStyles['field-error']}>{t(`Writeback.issue.${issue}`)}</span>
                          )}
                        </div>
                      </div>
                    );
                  })}
                </div>
              </div>
            )}

            <label className={wbStyles.field}>
              <span className={wbStyles['field-label']}>
                {t('Writeback.reasonLabel')}
                {writeback.requireReason && <Tag color="red">{t('Writeback.requiredTag')}</Tag>}
              </span>
              <Input
                disabled={running || invocation !== undefined}
                placeholder={t('Writeback.reasonPlaceholder')}
                value={reason}
                onChange={(e) => setReason(e.target.value)}
              />
            </label>

            {failed && (
              <Alert type="error" showIcon message={<pre className={styles['run-detail-host-pre']}>{failure}</pre>} />
            )}

            {receipt &&
              (singleTagView && singleReceiptRow ? (
                <div className={wbStyles['single-receipt']}>
                  <div className={wbStyles['single-receipt-main']}>
                    <Tag color={singleReceiptRow.ok ? 'green' : 'red'} style={{ marginInlineEnd: 0 }}>
                      {t(singleReceiptRow.ok ? 'Writeback.receiptSuccess' : 'Writeback.receiptPartialFailed')}
                    </Tag>
                    {singleReceiptRow.ok ? (
                      <span className={wbStyles['single-receipt-flow']}>
                        <code>{formatDisplayValue(singleReceiptRow.before)}</code>
                        <span>→</span>
                        <strong>{formatDisplayValue(singleReceiptRow.target)}</strong>
                        {showReadback && singleReceiptRow.after !== undefined && (
                          <>
                            <span>·</span>
                            <span>
                              {t('Writeback.colAfter')}: <code>{formatDisplayValue(singleReceiptRow.after)}</code>
                            </span>
                            {singleReceiptRow.verified === true && (
                              <Tag color="green" style={{ marginInlineEnd: 0 }}>
                                OK
                              </Tag>
                            )}
                          </>
                        )}
                      </span>
                    ) : (
                      <span className={wbStyles['field-error']}>{singleReceiptRow.error || 'Failed'}</span>
                    )}
                  </div>
                  {rollbackValues && receipt.mode !== 'rollback' && (
                    <ComButton size="small" icon={<Undo />} disabled={running} onClick={handleRollback}>
                      {t('Writeback.rollbackAction')}
                    </ComButton>
                  )}
                </div>
              ) : (
                <div className={wbStyles['section-card']}>
                  <div className={wbStyles['section-header']}>
                    <Space wrap>
                      <Tag color={receipt.ok ? 'green' : 'red'}>
                        {t(receipt.ok ? 'Writeback.receiptSuccess' : 'Writeback.receiptPartialFailed')}
                      </Tag>
                      <span>
                        {t('Writeback.receiptCounts', {
                          succeeded: receipt.succeeded ?? 0,
                          failed: receipt.failed ?? 0,
                        })}
                      </span>
                    </Space>
                    {rollbackValues && receipt.mode !== 'rollback' && (
                      <ComButton size="small" icon={<Undo />} disabled={running} onClick={handleRollback}>
                        {t('Writeback.rollbackAction')}
                      </ComButton>
                    )}
                  </div>
                  <table className={wbStyles['receipt-table']}>
                    <thead>
                      <tr>
                        <th>{t('Writeback.colTarget')}</th>
                        <th>{t('Writeback.colBefore')}</th>
                        <th>{t('Writeback.colTargetValue')}</th>
                        {showReadback && <th>{t('Writeback.colAfter')}</th>}
                        <th>{t('Writeback.colStatus')}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {(receipt.results ?? []).map((row) => (
                        <tr key={row.id}>
                          <td>
                            <div>{row.label}</div>
                            <span className={wbStyles['candidate-ref']}>{row.resourceRef}</span>
                          </td>
                          <td>{formatDisplayValue(row.before)}</td>
                          <td>
                            <strong>{formatDisplayValue(row.target)}</strong>
                          </td>
                          {showReadback && (
                            <td>
                              {formatDisplayValue(row.after)}
                              {row.verified === true && <Tag color="green">OK</Tag>}
                            </td>
                          )}
                          <td>
                            {row.ok ? (
                              <Tag color="green">{String(row.statusCode || row.receipt || 'OK')}</Tag>
                            ) : (
                              <Tag color="red">{row.error || 'Failed'}</Tag>
                            )}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              ))}
          </>
        ) : (
          <>
            {mode === 'invoke' ? (
              <Alert
                type="warning"
                showIcon
                message={t(automatic ? 'SourceStream.runRound' : 'SourceStream.invokeWarning')}
              />
            ) : (
              <div className={styles.row}>
                <span>{t('SourceStream.manualSample')}</span>
                <HelpTooltip title={t('SourceStream.fullProgramSampleHint')} />
              </div>
            )}
            {entries.length > 1 && (
              <Select
                aria-label={t('SourceStream.entryId')}
                placeholder={t('SourceStream.selectEntry')}
                value={entryId}
                disabled={running || invocation !== undefined || (mode === 'invoke' && failed)}
                onChange={(value) => {
                  generation.current++;
                  if (
                    mode !== 'invoke' &&
                    manifest &&
                    (mode === 'sample' || input === sampleInput(manifest, entryId))
                  ) {
                    setInput(sampleInput(manifest, value));
                  }
                  setEntryId(value);
                  setResult(undefined);
                  setFailure('');
                }}
                options={entries.map((entry) => ({
                  value: entry.id,
                  label: `${entry.id} · ${t(`SourceStream.entry.${entry.kind}`)}`,
                }))}
              />
            )}
            {!entries.length && <Alert type="warning" showIcon message={t('SourceStream.noTestEntries')} />}
            {mode === 'sample' && (
              <>
                {(sampleRefs.length > 1 || wildcard) && (
                  <AutoComplete
                    aria-label={t('SourceStream.sampleResource')}
                    placeholder={t('SourceStream.sampleResource')}
                    disabled={!envelope || running}
                    value={sampleRef}
                    options={sampleRefs
                      .filter((ref) => !ref.startsWith('mqtt:') || !/[+#]/.test(ref))
                      .map((value) => ({ value }))}
                    onChange={(resourceRef) =>
                      changeTestInput(JSON.stringify({ ...envelope, event: { resourceRef } }, null, 2))
                    }
                  />
                )}
                <ComButton
                  size="small"
                  disabled={!entryId || running || !envelope}
                  onClick={() => sampleFile.current?.click()}
                >
                  {t('SourceStream.chooseSample')}
                </ComButton>
                <input
                  hidden
                  type="file"
                  ref={sampleFile}
                  accept=".json,application/json"
                  onChange={async (event) => {
                    const file = event.currentTarget.files?.[0];
                    event.currentTarget.value = '';
                    if (!file || !manifest || !entryId) return;
                    const request = generation.current;
                    try {
                      if (file.size > 1024 * 1024) throw new Error();
                      const data = JSON.parse(await file.text());
                      if (request !== generation.current) return;
                      changeTestInput(JSON.stringify({ ...envelope, data }, null, 2));
                    } catch {
                      if (request === generation.current) modal.error({ content: t('SourceStream.invalidJson') });
                    }
                  }}
                />
              </>
            )}
            {!automatic && (
              <ProCodemirror
                value={input}
                editable={!running && invocation === undefined && !(mode === 'invoke' && failed)}
                onChange={changeTestInput}
                extensions={[json()]}
                height="220px"
                showHint={false}
              />
            )}
            {!automatic && !validInput && <Alert type="error" showIcon message={t('SourceStream.invalidJson')} />}
            {failed && (
              <Alert type="error" showIcon message={<pre className={styles['run-detail-host-pre']}>{failure}</pre>} />
            )}
            {result && <StreamTestResultView result={result} input={testedInput} />}
            {invocation !== undefined &&
              (automatic ? (
                <Alert type="success" showIcon message={t('SourceStream.roundCompleted')} />
              ) : (
                <pre className={styles.code}>{JSON.stringify(invocation, null, 2)}</pre>
              ))}
          </>
        )}
      </div>
    </ProModal>
  );
};
export default ProgramExecutionModal;
