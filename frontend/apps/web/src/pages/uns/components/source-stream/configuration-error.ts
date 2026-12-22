import type { Source, Stream } from '@/apis/core-api/source-stream';
import type { useTranslate } from '@/hooks';

export function configurationErrorMessage(error: unknown, t: ReturnType<typeof useTranslate>) {
  if (
    typeof error !== 'object' ||
    error === null ||
    !('msg' in error) ||
    error.msg !== 'SourceStream.invalidConfiguration' ||
    !('data' in error)
  )
    return;
  const data = error.data;
  if (
    typeof data !== 'object' ||
    data === null ||
    !('field' in data) ||
    typeof data.field !== 'string' ||
    !('code' in data) ||
    typeof data.code !== 'string'
  )
    return;
  if (
    data.code === 'missingOrUnsupported' &&
    'sourceId' in data &&
    typeof data.sourceId === 'string' &&
    'resourceRef' in data &&
    typeof data.resourceRef === 'string'
  )
    return t('SourceStream.resourceRefUnavailable', { sourceId: data.sourceId, resourceRef: data.resourceRef });
  if (
    data.field === 'script.sources.resources' &&
    (data.code === 'mqttDynamicSource' || data.code === 'mqttPublishTopicsRequired')
  )
    return t(`Workflow.issue.${data.code}`);
  if (data.field === 'document.resources' && data.code === 'readOnly') return t('SourceStream.resourcesReadOnly');
  const fallback = t('SourceStream.configurationError', { field: data.field, reason: data.code });
  return t(`SourceStream.validation.${data.field}.${data.code}`, {}, fallback);
}

export function executionLogs(logs: unknown) {
  if (!Array.isArray(logs)) return '';
  return logs
    .filter((log) => typeof log?.message === 'string')
    .map((log) => (typeof log.level === 'string' ? `[${log.level}] ${log.message}` : log.message))
    .join('\n');
}

function executionErrorMessage(data: unknown) {
  if (!data || typeof data !== 'object') return '';
  const { scriptFailure, hostError, logs } = data as Record<string, unknown>;
  const message = (detail: unknown) =>
    detail && typeof detail === 'object' && 'message' in detail && typeof detail.message === 'string'
      ? detail.message
      : '';
  return [message(scriptFailure), message(hostError), executionLogs(logs)].filter(Boolean).join('\n');
}

export function sourceRequestErrorMessage(
  error: unknown,
  t: ReturnType<typeof useTranslate>,
  fallbackKey?: string,
  saved = false
) {
  if (!error || typeof error !== 'object') return fallbackKey ? t(fallbackKey) : '';
  const detail = configurationErrorMessage(error, t);
  if (detail) return detail;
  const msg = 'msg' in error && typeof error.msg === 'string' ? error.msg : '';
  const diagnostics = executionErrorMessage('data' in error && error.data);
  if (diagnostics) {
    const title = /^(SourceStream|common|uns)\.[\w.]+$/.test(msg) ? t(msg) : fallbackKey && t(fallbackKey);
    return [title, diagnostics].filter(Boolean).join('\n');
  }
  const fault = 'error' in error && error.error;
  if (
    saved &&
    ((fault && typeof fault === 'object' && 'code' in fault && fault.code === 'VERSION_CONFLICT') ||
      ('code' in error && error.code === 409 && msg === 'conflict'))
  ) {
    return t('SourceStream.savedSourceChanged');
  }
  if (fault && typeof fault === 'object' && 'code' in fault && typeof fault.code === 'string') {
    if (
      fault.code === 'INVALID_REQUEST' &&
      'path' in fault &&
      typeof fault.path === 'string' &&
      'reason' in fault &&
      typeof fault.reason === 'string' &&
      /^[\w.[\]-]{1,160}$/.test(fault.path) &&
      /^[\w-]{1,80}$/.test(fault.reason)
    ) {
      const fallback = msg && msg !== fault.reason ? msg : t('SourceStream.fieldInvalid', { field: fault.path });
      return t(`SourceStream.validation.${fault.path}.${fault.reason}`, {}, fallback);
    }
    if (msg) return t(msg, {}, msg);
  }
  if (/^(SourceStream|common|uns)\.[\w.]+$/.test(msg)) return t(msg);
  if ('code' in error && error.code === 403) return t('common.noPermission');
  if (msg === 'Network Error') return t('common.networkFailed');
  if (/^timeout of \d+ms exceeded$/.test(msg)) return t('common.requestTimeout');
  return fallbackKey ? t(fallbackKey) : '';
}

export async function savedPublishErrorMessage(
  error: unknown,
  draft: Pick<Stream, 'draftManifest'>,
  readSource: ((id: number) => Promise<Pick<Source, 'name' | 'desiredState' | 'health'>>) | undefined,
  t: ReturnType<typeof useTranslate>
) {
  if (
    typeof error === 'object' &&
    error !== null &&
    'code' in error &&
    error.code === 409 &&
    'msg' in error &&
    error.msg === 'conflict'
  ) {
    const dependencies = draft.draftManifest?.sources ?? [];
    const statuses = readSource ? await Promise.allSettled(dependencies.map(({ id }) => readSource(Number(id)))) : [];
    const unavailable = statuses.flatMap((result) => {
      if (result.status !== 'fulfilled') return [];
      const source = result.value;
      if (source.desiredState === 'disabled') return [source.name + ' (' + t('SourceStream.status.disabled') + ')'];
      if (source.health === 'unhealthy' || source.health === 'unverified')
        return [source.name + ' (' + t(`SourceStream.health.${source.health}`) + ')'];
      return [];
    });
    return unavailable.length
      ? t('Acquisition.draftSourcesNotReady', { sources: unavailable.join(', ') })
      : t('Acquisition.draftPublishConflict');
  }
  const summary = t('Acquisition.savedDeployFailed');
  const reason = sourceRequestErrorMessage(error, t, 'Acquisition.savedDeployFailed');
  return reason === summary ? summary : `${summary} ${reason}`;
}
