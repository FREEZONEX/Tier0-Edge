import { App, Space } from 'antd';
import { useState } from 'react';
import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import type { Source, SourceCheckResult } from '@/apis/core-api/source-stream';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { downloadFn } from '@/utils/blob';
import { sourceCheckCode } from './source-check-message';

export default function OpcuaCheckDetails({ source, check }: { source: Source; check?: SourceCheckResult }) {
  const t = useTranslate();
  const { message } = App.useApp();
  const api = useSourceStreamApi();
  const { nodeId } = useSourceStreamScope();
  const [downloading, setDownloading] = useState(false);
  if (source.protocol !== 'opcua' || !check || check.health === 'healthy') return null;
  const code = sourceCheckCode(check);
  const clientMode = source.document.opcua?.securityMode;
  const canDownload =
    !nodeId &&
    source.document.role !== 'server' &&
    (clientMode === 'Sign' || clientMode === 'SignAndEncrypt') &&
    ['SOURCE_OPCUA_CLIENT_CERT_UNTRUSTED', 'SOURCE_SECURITY_NEGOTIATION_FAILED'].includes(check.errorCode || '');
  const download = async () => {
    setDownloading(true);
    try {
      const status = await api.certificateStatus(source.id, source.revision);
      if (!status.clientCertificatePem) throw new Error();
      downloadFn({ data: status.clientCertificatePem, name: `tier0-opcua-${source.id}.pem` });
    } catch {
      message.warning(t('SourceStream.clientCertificateUnavailable'));
    } finally {
      setDownloading(false);
    }
  };
  return (
    <Space direction="vertical" size="small">
      {canDownload && (
        <ComButton auth={ButtonPermission['uns.sourceManage']} size="small" loading={downloading} onClick={download}>
          {t('SourceStream.downloadClientCertificate')}
        </ComButton>
      )}
      {code && (
        <details>
          <summary>{t('SourceStream.runDetail.technicalDetails')}</summary>
          <code>{code}</code>
        </details>
      )}
    </Space>
  );
}
