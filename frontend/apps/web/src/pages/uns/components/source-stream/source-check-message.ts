import type { Protocol, Source, SourceCheckResult } from '@/apis/core-api/source-stream';
import type { useTranslate } from '@/hooks';

const sharedCheckCodes = new Set([
  'SOURCE_CONFIG_INVALID',
  'SOURCE_DNS_FAILED',
  'SOURCE_CONNECTION_REFUSED',
  'SOURCE_NETWORK_UNREACHABLE',
  'SOURCE_CONNECTION_RESET',
  'SOURCE_TIMEOUT',
  'SOURCE_TLS_FAILED',
  'SOURCE_CHECK_CANCELLED',
  'SOURCE_CHECK_FAILED',
  'SOURCE_ETHERCAT_UNAVAILABLE',
  'SOURCE_MONITOR_UNAVAILABLE',
  'SOURCE_MONITOR_FRAME',
  'SOURCE_POINT_READ_FAILED',
  'SOURCE_RUNTIME_UNAVAILABLE',
]);

export function sourceHealthLabelKey(source: Pick<Source, 'health' | 'connectionCheck'>) {
  const check = source.connectionCheck;
  if (source.health === 'healthy' && check?.health === 'healthy') {
    if (check.stage === 'udp') return 'SourceStream.health.localUdp';
    if (check.stage === 'connect') return 'SourceStream.health.tcpOnly';
    if (check.stage === 'tls') return 'SourceStream.health.tlsOnly';
  }
  return `SourceStream.health.${source.health}`;
}

export function sourceCheckSuccess(
  check: SourceCheckResult,
  source: Pick<Source, 'protocol' | 'document'>,
  t: ReturnType<typeof useTranslate>
) {
  if (check.mode === 'data') return t('SourceStream.dataVerified');
  if (source.protocol === 'mqtt' && check.stage === 'protocol')
    return t(source.document?.role === 'server' ? 'SourceStream.mqttBridgeOnly' : 'SourceStream.mqttHandshakeOnly');
  if (check.stage === 'udp') return t('SourceStream.udpReady');
  if (check.stage === 'tls') return t('SourceStream.tlsVerified');
  if (check.stage === 'connect') return t('SourceStream.portReached');
  return t('SourceStream.connectionVerified');
}

export function sourceCheckMessage(check: SourceCheckResult, protocol: Protocol, t: ReturnType<typeof useTranslate>) {
  if (protocol === 'rtsp') {
    if (check.errorCode === 'SOURCE_CAMERA_DECODER_MISSING') return t('SourceStream.cameraDecoderMissing');
    if (check.errorCode === 'SOURCE_CAMERA_CODEC_UNSUPPORTED') return t('SourceStream.cameraCodecUnsupported');
    if (check.errorCode === 'SOURCE_AUTH_FAILED') return t('SourceStream.credentialInvalid');
  }
  // OPC DA reports which configured points failed and their HRESULT; keep that
  // per-point detail instead of replacing it with the generic translation.
  if (protocol === 'opcda' && check.errorCode === 'SOURCE_POINT_READ_FAILED' && check.message) return check.message;
  if (check.errorCode === 'SOURCE_DATA_CHECK_UNSUPPORTED') {
    if (['mqtt', 'tcp', 'usb-hid', 'rtsp'].includes(protocol))
      return t('SourceStream.check.streamSample') + ' (' + check.errorCode + ')';
    if (['s7', 'bacnet-ip', 'knxnet-ip', 'snmp'].includes(protocol))
      return t('SourceStream.check.configurePoint') + ' (' + check.errorCode + ')';
  }
  let message = check.message || t('SourceStream.connectionTestFailed');
  // 运行时将标准协议或网络状态码作为消息末尾的括号后缀。
  const native = message.match(/ \((Bad[A-Za-z0-9]+|E[A-Z0-9_]+)\)$/);
  if (native) message = message.slice(0, -native[0].length);
  const mqttCheck =
    protocol === 'mqtt' &&
    (check.errorCode === 'SOURCE_PROTOCOL_MISMATCH' || check.errorCode === 'SOURCE_CONNECTION_UNAVAILABLE');
  if (check.errorCode && (protocol === 'opcua' || mqttCheck || sharedCheckCodes.has(check.errorCode))) {
    const key = `SourceStream.check.${check.errorCode}`;
    const translated = t(key, {}, message);
    if (translated !== key) message = translated;
  }
  const code = native?.[1] || check.errorCode || check.stage;
  return protocol !== 'opcua' && code && code !== message ? `${message} (${code})` : message;
}

export function sourceCheckCode(check: SourceCheckResult) {
  return check.message?.match(/ \((Bad[A-Za-z0-9]+|E[A-Z0-9_]+)\)$/)?.[1] || check.errorCode || check.stage;
}
