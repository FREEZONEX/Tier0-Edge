import { hasRuntimeID, positiveRuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { Collapse, Typography } from 'antd';
import type { StreamRun, RunCodeExcerpt } from '@/apis/core-api/source-stream';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { formatTimestamp } from '@/utils/format';
import { useIntegrationRoute } from './IntegrationTabs';
import { executionLogs } from './configuration-error';
import DetailFacts, { type DetailFact } from './DetailFacts';
import RunStatusTag from './RunStatusTag';
import { extractRunHostDetail, genericRunFailure, runFailureTitle, runSummaryError } from './stream-monitor-errors';
import styles from './index.module.scss';

function CodeLocation({ label, line, excerpt }: { label: string; line: number; excerpt?: RunCodeExcerpt }) {
  return (
    <div className={styles['run-code-location']}>
      <span>{label}</span>
      {excerpt && (
        <pre>
          {excerpt.lines.map((code, i) => {
            const n = excerpt.start + i;
            return (
              <span key={n} data-active={n === line}>
                <span aria-hidden="true">{n}</span>
                <code>{code || ' '}</code>
              </span>
            );
          })}
        </pre>
      )}
    </div>
  );
}

export function formatRunDuration(run: StreamRun) {
  const ms = run.durationMs;
  if (!Number.isFinite(ms) || ms < 0 || (ms === 0 && run.error)) return '—';
  return ms === 0 ? '< 1 ms' : `${ms} ms`;
}

export default function RunDetail({
  run,
  onClose,
  onEditStream,
}: {
  run: StreamRun;
  onClose: () => void;
  onEditStream?: () => void;
}) {
  const t = useTranslate();
  const { go, topicId } = useIntegrationRoute();
  const error = run.error;
  const code = error?.code || run.diagnosticCode;
  const host = extractRunHostDetail(run);
  const hostError = run.diagnostics?.hostError;
  const call = hostError && typeof hostError === 'object' ? hostError : undefined;
  const sourceId = positiveRuntimeInt64(call?.sourceId) ?? run.sourceId;
  const summaryError = runSummaryError(run);
  const logs = executionLogs(run.summary?.logs);
  const fault = run.summary?.scriptFailure;
  const line = fault && typeof fault === 'object' && 'line' in fault && typeof fault.line === 'number' ? fault.line : 0;
  const column =
    fault && typeof fault === 'object' && 'column' in fault && typeof fault.column === 'number' ? fault.column : 0;
  const terminalCode = typeof run.summary?.errorCode === 'string' ? run.summary.errorCode : undefined;
  const related =
    code === 'RESULT_UNKNOWN' && terminalCode && terminalCode !== code
      ? runFailureTitle(terminalCode, undefined, run.entryId, t)
      : undefined;
  const targets = Array.isArray(run.summary?.targets) ? run.summary.targets : [];
  const failedTargets = targets.filter(
    (target) => target && (target.status === 'failed' || target.status === 'deliveryFailed' || target.errorCode)
  );
  const generic = genericRunFailure(code, error?.message);
  const headline = (generic && summaryError) || runFailureTitle(code, error?.message, run.entryId, t) || summaryError;
  const showMissingCause = generic && !summaryError && !host && !line;
  const repair = generic
    ? t('SourceStream.runDetail.checkLogs')
    : code && ['SCRIPT_EXCEPTION', 'SCRIPT_REJECTION', 'SCRIPT_UNHANDLED_REJECTION'].includes(code)
      ? t('SourceStream.runDetail.checkScript')
      : code &&
          ['RUNTIME_UNAVAILABLE', 'EXECUTION_FORBIDDEN', 'SOURCE_READ_FAILED', 'NATIVE_OPERATION_FAILED'].includes(code)
        ? t(`SourceStream.runDetail.repair.${code}`)
        : error?.repair;
  const sourceFailure =
    !!host ||
    code?.startsWith('SOURCE_') ||
    code === 'NATIVE_OPERATION_FAILED' ||
    code === 'EDGE_SOURCE_REFERENCE_REJECTED';
  const scriptFailure = code?.startsWith('SCRIPT_') || (!!fault && !sourceFailure);
  const showSource = hasRuntimeID(sourceId) && sourceFailure && !scriptFailure;
  const editStream = scriptFailure ? onEditStream : undefined;
  const facts: DetailFact[] = [
    [t('SourceStream.entryId'), run.entryId],
    [
      t('SourceStream.runDetail.stage'),
      error?.stage || (typeof run.summary?.phase === 'string' ? run.summary.phase : undefined),
    ],
    [t('SourceStream.version'), run.release ? `v${run.release}` : undefined],
    [t('SourceStream.duration'), formatRunDuration(run)],
    [t('SourceStream.diag.errorCode'), code],
    [t('SourceStream.runDetail.writes'), targets.length || undefined],
  ];

  return (
    <div className={styles['run-detail-root']}>
      <div className={styles['run-detail-head']}>
        <RunStatusTag status={run.status} />
        <span>{formatTimestamp(run.createdAt)}</span>
      </div>
      {(headline || host || repair || failedTargets.length > 0) && (
        <section className={styles['run-detail-diagnosis']}>
          {headline && <h3>{headline}</h3>}
          {line > 0 && (
            <CodeLocation
              line={line}
              excerpt={run.failureExcerpt}
              label={t(
                run.summary?.scriptPart === 'response'
                  ? 'SourceStream.runDetail.responseLocation'
                  : 'SourceStream.runDetail.location',
                { line, column }
              )}
            />
          )}
          {summaryError && summaryError !== headline && (
            <pre className={styles['run-detail-host-pre']}>{summaryError}</pre>
          )}
          {related && <p>{t('SourceStream.runDetail.underlying', { cause: related })}</p>}
          {showMissingCause && <p>{t('SourceStream.runDetail.noCause')}</p>}
          {host && host !== headline && (
            <div className={styles['run-detail-observation']}>
              <span className={styles['run-detail-section-label']}>{t('SourceStream.runDetail.observed')}</span>
              {hasRuntimeID(sourceId) && (
                <strong>{run.diagnostics?.sourceName || t('SourceStream.runDetail.sourceId', { id: sourceId })}</strong>
              )}
              <pre className={styles['run-detail-host-pre']}>{host}</pre>
              {!!call?.callLine && (
                <CodeLocation
                  line={call.callLine}
                  excerpt={run.callExcerpt}
                  label={t('SourceStream.runDetail.callLocation', { line: call.callLine, column: call.callColumn })}
                />
              )}
            </div>
          )}
          {failedTargets.length > 0 && (
            <div className={styles['run-detail-observation']}>
              <span className={styles['run-detail-section-label']}>{t('SourceStream.runDetail.failedTargets')}</span>
              <ul className={styles['run-detail-targets']}>
                {failedTargets.map((target, index) => (
                  <li key={index}>
                    {[
                      target.collectionId || target.topicId || `#${target.ordinal ?? index}`,
                      target.errorCode || target.status,
                    ].join(' · ')}
                  </li>
                ))}
              </ul>
            </div>
          )}
          {repair && <p>{repair}</p>}
        </section>
      )}
      {(editStream || showSource || (headline && hasRuntimeID(run.versionId))) && (
        <div className={styles['run-detail-actions']}>
          {editStream && (
            <ComButton
              type="primary"
              onClick={() => {
                onClose();
                editStream();
              }}
            >
              {t('SourceStream.configureStream')}
            </ComButton>
          )}
          {showSource && (
            <ComButton
              onClick={() => {
                onClose();
                go({ view: 'source', sourceId });
              }}
            >
              {t('SourceStream.openSource')}
            </ComButton>
          )}
          {headline && hasRuntimeID(run.versionId) && (
            <ComButton
              onClick={() => {
                onClose();
                go({ view: 'stream', streamId: run.streamId, tab: 'versions', topicId: topicId || undefined });
              }}
            >
              {t('SourceStream.runDetail.viewVersions')}
            </ComButton>
          )}
        </div>
      )}
      {logs && (
        <section>
          <strong>{t('SourceStream.logs')}</strong>
          <pre className={styles['run-detail-host-pre']}>{logs}</pre>
        </section>
      )}
      <DetailFacts
        facts={[
          ...facts,
          [
            t('SourceStream.runId'),
            <Typography.Text copyable className={styles['run-detail-id-code']}>
              {run.id}
            </Typography.Text>,
          ],
        ]}
      />
      <Collapse
        ghost
        size="small"
        className={styles['run-detail-tech']}
        items={[
          {
            key: 'tech',
            label: t('SourceStream.runDetail.technicalDetails'),
            children: (
              <div className={styles['run-detail-tech-body']}>
                <div className={styles['run-detail-tech-ids']}>
                  {hasRuntimeID(run.versionId) && (
                    <div>
                      <span className={styles['run-detail-section-label']}>{t('SourceStream.version')}</span>
                      <Typography.Text copyable code className={styles['run-detail-id-code']}>
                        {String(run.versionId)}
                      </Typography.Text>
                    </div>
                  )}
                </div>
                <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                  {t('SourceStream.redactedRunHint')}
                </Typography.Text>
                <pre className={styles.code}>{JSON.stringify(run, null, 2)}</pre>
              </div>
            ),
          },
        ]}
      />
    </div>
  );
}
