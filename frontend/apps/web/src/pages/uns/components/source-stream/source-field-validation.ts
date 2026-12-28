import { validOdbcEndpoint } from './odbc.ts';
import { monitorFieldIssues } from './monitor-fields.ts';
import { ethercatFieldIssues } from './ethercat-fields.ts';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import { MAX_LENGTHS } from '../../../../utils/limits.ts';

export async function focusInvalidSourceField(container: HTMLElement | null) {
  if (!container) return false;
  // 提交后等待字段挂载错误提示，避免输入时反复抢焦点。
  await new Promise<number>((resolve) => window.requestAnimationFrame(resolve));
  const field = container.querySelector<HTMLElement>('[aria-invalid="true"]:not(:disabled, [hidden] *)');
  if (!field?.isConnected) return false;
  const details = field.closest('details');
  if (details) details.open = true;
  // Ant Select 同时给容器和内部输入框标错，容器本身不能接收焦点。
  const input = field.querySelector<HTMLInputElement>('input[aria-invalid="true"]:not(:disabled, [type="hidden"])');
  const control = input ?? field;
  control.focus({ preventScroll: true });
  field.scrollIntoView({ block: 'center', inline: 'nearest' });
  // 代码模式或控件无法获得焦点时，仍需在表单上显示错误。
  const descriptions = control.getAttribute('aria-describedby')?.split(' ') ?? [];
  return (
    document.activeElement === control &&
    descriptions.some((id) => document.getElementById(id)?.getClientRects().length)
  );
}

export const cameraFields = [
  { key: 'maxFps', min: 0.01, max: 5, step: 0.01 },
  { key: 'maxWidth', min: 64, max: 4096, step: 1 },
  { key: 'jpegQuality', min: 1, max: 100, step: 1 },
] as const;

function endpointSchemes(doc: SourceDocument): string[] {
  if (doc.protocol === 'rtsp') return ['rtsp:'];
  if (doc.protocol === 'io-link') return ['http:', 'https:'];
  return doc.http
    ? doc.protocol === 'http-api'
      ? ['http:', 'https:']
      : ['https:']
    : doc.protocol === 'mqtt'
      ? ['mqtt:', 'mqtts:']
      : doc.protocol === 'opcda'
        ? ['opcda:']
        : doc.protocol === 'opcua'
          ? ['opc.tcp:']
          : doc.protocol === 's7'
            ? ['s7:']
            : doc.protocol === 'knxnet-ip'
              ? ['knxnet-ip:']
              : doc.protocol === 'bacnet-ip'
                ? ['bacnet-ip:']
                : doc.protocol === 'edge-sql'
                  ? ['postgresql:', 'postgres:', 'mysql:', 'sqlserver:', 'oracle:']
                  : doc.protocol === 'file-read'
                    ? ['http:', 'https:', 'sftp:', 'smb:']
                    : doc.protocol === 'kafka'
                      ? ['kafka:', 'kafkas:']
                      : ['fins', 'snmp'].includes(doc.protocol)
                        ? ['udp:']
                        : ['mt-sics', 'modbus-rtu', 'serial-line'].includes(doc.protocol)
                          ? ['tcp:', 'serial:']
                          : ['tcp:'];
}

function urlIssue(endpoint: string, schemes: string[]) {
  if (!endpoint.trim()) return 'validation.endpointMissing';
  let url: URL;
  try {
    url = new URL(endpoint);
  } catch {
    return 'validation.endpointFormat';
  }
  if (!url.hostname) return 'validation.endpointFormat';
  if (!schemes.includes(url.protocol)) return 'validation.endpointScheme';
  if (url.username || url.password || url.search || url.hash) return 'validation.endpointParts';
  if (url.protocol === 'rtsp:' && (/[?#]/.test(endpoint) || /^rtsp:\/\/@/i.test(endpoint.trim())))
    return 'validation.endpointParts';
  if (url.port && (+url.port < 1 || +url.port > 65535)) return 'validation.endpointFormat';
  return undefined;
}

function tcpIssue(doc: SourceDocument): string | undefined {
  const options = doc.tcp;
  if (
    !options ||
    !Number.isInteger(options.maxFrameBytes) ||
    options.maxFrameBytes < 1 ||
    options.maxFrameBytes > 65536 ||
    (options.idleTimeoutMs !== undefined &&
      options.idleTimeoutMs !== 0 &&
      (!Number.isInteger(options.idleTimeoutMs) || options.idleTimeoutMs < 1000 || options.idleTimeoutMs > 3600000)) ||
    (options.framing === 'delimiter' && !/^(?:[0-9a-fA-F]{2}){1,64}$/.test(options.delimiterHex ?? '')) ||
    (options.framing === 'fixed' &&
      (!Number.isInteger(options.fixedSize) ||
        !options.fixedSize ||
        options.fixedSize < 1 ||
        options.fixedSize > options.maxFrameBytes))
  )
    return 'tcp.invalid';
  try {
    const endpoint = new URL(doc.endpoint);
    if (
      endpoint.protocol !== 'tcp:' ||
      !endpoint.hostname ||
      !endpoint.port ||
      endpoint.username ||
      endpoint.password ||
      endpoint.search ||
      endpoint.hash ||
      (endpoint.pathname && endpoint.pathname !== '/') ||
      (doc.role === 'server' && endpoint.hostname !== 'managed')
    )
      return 'endpointRequired';
  } catch {
    return 'endpointRequired';
  }
}

export function sourceFieldIssues(doc: SourceDocument | undefined): Record<string, string> {
  const issues: Record<string, string> = {};
  if (!doc) return issues;
  if (!doc.name.trim()) issues.name = 'nameRequired';
  else if (Array.from(doc.name).length > MAX_LENGTHS.name) issues.name = 'validation.nameTooLong';
  if (Array.from(doc.description).length > MAX_LENGTHS.description) issues.description = 'descriptionTooLong';

  if (doc.protocol === 'profibus-dp' || doc.protocol === 'profinet-io')
    return { ...issues, ...monitorFieldIssues(doc) };
  if (doc.protocol === 'ethercat') return { ...issues, ...ethercatFieldIssues(doc) };
  if (doc.protocol === 'edge-sql' && doc.endpoint.startsWith('odbc://')) {
    if (!validOdbcEndpoint(doc.endpoint)) issues.endpoint = 'validation.odbcDsn';
    return issues;
  }
  if (doc.protocol === 'usb-hid') {
    if (!doc.endpoint.startsWith('usb-hid://')) issues.device = 'hid.confirmRequired';
    return issues;
  }
  if (doc.protocol === 'tcp') {
    const issue = tcpIssue(doc);
    if (issue) issues[issue === 'tcp.invalid' ? 'tcp' : 'endpoint'] = issue;
    return issues;
  }
  if (doc.protocol === 'rtsp') {
    if (doc.role !== 'client' || doc.runtimeLocation !== 'local' || doc.camera?.sampling?.mode !== 'fixed')
      issues.camera = 'invalidConfiguration';
    for (const { key, min, max } of cameraFields) {
      const value = doc.camera?.[key];
      if (
        value === undefined ||
        !Number.isFinite(value) ||
        value < min ||
        value > max ||
        (key !== 'maxFps' && !Number.isInteger(value))
      ) {
        issues['camera.' + key] = 'validation.camera.' + key + '.outOfRange';
      }
    }
  }
  if (doc.opcda) {
    const { clsid, itemIds = [], writableItemIds = [], pollIntervalMs = 0 } = doc.opcda;
    if (
      pollIntervalMs !== 0 &&
      (!Number.isInteger(pollIntervalMs) || pollIntervalMs < 1000 || pollIntervalMs > 3600000)
    )
      issues.opcdaPollInterval = 'validation.opcda.pollIntervalMs';
    const declared = new Set(itemIds);
    const encoder = new TextEncoder();
    if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(clsid))
      issues.opcdaClsid = 'validation.opcda.clsid';
    if (
      itemIds.length > 1024 ||
      declared.size !== itemIds.length ||
      itemIds.some((item) => !item.trim() || encoder.encode(item).length > 1024)
    )
      issues.opcdaItemIds = 'validation.opcda.itemIds';
    if (new Set(writableItemIds).size !== writableItemIds.length || writableItemIds.some((item) => !declared.has(item)))
      issues.opcdaWritableItemIds = 'validation.opcda.writableItemIds';
  }

  if (doc.role === 'server') return issues;

  const endpointField = doc.http ? 'apiBaseUrl' : 'endpoint';
  const issue = urlIssue(doc.endpoint, endpointSchemes(doc));
  if (issue) {
    issues[endpointField] = issue;
  } else {
    const url = new URL(doc.endpoint);
    if (doc.protocol === 'opcda' && url.port) {
      issues[endpointField] = 'validation.endpointFormat';
    } else if (url.protocol === 'serial:') {
      if (url.hostname !== 'local' || !/^\/[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(url.pathname)) {
        issues[endpointField] = 'validation.serialPath';
      }
    } else if (
      !['rtsp', 'opcua', 'edge-sql', 'file-read'].includes(doc.protocol) &&
      !doc.http &&
      url.pathname &&
      url.pathname !== '/'
    ) {
      issues[endpointField] = 'validation.endpointPath';
    }
  }

  if (doc.protocol === 'dlt645' && !/^\d{12}$/.test(doc.industrial?.meterAddress ?? ''))
    issues.meterAddress = 'validation.meterAddress';

  if (doc.http?.oauth) {
    const { clientId, tokenUrl, authorizationUrl, grantType } = doc.http.oauth;
    if (!clientId.trim()) issues['oauth.clientId'] = 'validation.clientIdMissing';
    const tokenIssue = urlIssue(tokenUrl, ['https:']);
    if (tokenIssue) issues['oauth.tokenUrl'] = tokenIssue;
    if (grantType !== 'client_credentials') {
      const authorizationIssue = urlIssue(authorizationUrl, ['https:']);
      if (authorizationIssue) issues['oauth.authorizationUrl'] = authorizationIssue;
    }
  }

  if (doc.mqtt && !doc.mqtt.clientId.trim()) issues.clientId = 'clientIdRequired';
  return issues;
}
