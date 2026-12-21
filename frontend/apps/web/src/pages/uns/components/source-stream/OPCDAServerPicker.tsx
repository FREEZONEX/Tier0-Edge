import { useState } from 'react';
import { Alert, Input, Modal, Select, Space } from 'antd';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import type { RuntimeInt64 } from '@/apis/core-api/runtime-int64';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';

type OPCDAServer = { clsid: string; progId?: string; userType?: string };

export default function OPCDAServerPicker({
  sourceId,
  endpoint,
  disabled,
  onPick,
}: {
  sourceId?: RuntimeInt64;
  endpoint: string;
  disabled?: boolean;
  onPick: (clsid: string) => void;
}) {
  const api = useSourceStreamApi();
  const t = useTranslate();
  const [open, setOpen] = useState(false);
  const [username, setUsername] = useState('');
  const [secret, setSecret] = useState('');
  const [servers, setServers] = useState<OPCDAServer[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const endpointReady = /^opcda:\/\/[^/]+$/i.test(endpoint.trim());

  const close = () => {
    setOpen(false);
    setUsername('');
    setSecret('');
    setServers([]);
    setError('');
    setLoading(false);
  };

  const discover = async () => {
    if (!sourceId && (!endpointReady || !username.trim() || !secret)) return;
    setLoading(true);
    setError('');
    try {
      const result = sourceId
        ? await api.opcdaServersForSource(sourceId, 5000)
        : await api.opcdaServers(endpoint.trim(), username.trim(), secret, 5000);
      setServers(result.servers ?? []);
    } catch {
      setServers([]);
      setError(t('SourceStream.loadFailed'));
    } finally {
      setLoading(false);
    }
  };

  const openPicker = () => {
    setOpen(true);
    if (sourceId) void discover();
  };

  return (
    <>
      <ComButton
        disabled={disabled || (!endpointReady && !sourceId)}
        title={endpointReady || sourceId ? undefined : t('SourceStream.opcdaServersEndpointHint')}
        onClick={openPicker}
      >
        {t('SourceStream.opcdaDiscoverServers')}
      </ComButton>
      <Modal
        open={open}
        title={t('SourceStream.opcdaDiscoverServers')}
        onCancel={close}
        footer={null}
        destroyOnHidden
      >
        <Space direction="vertical" style={{ width: '100%' }} size="middle">
          <span>{endpoint}</span>
          {!sourceId && (
            <>
              <Input
                aria-label={t('SourceStream.opcdaUsername')}
                placeholder={t('SourceStream.opcdaUsername')}
                value={username}
                onChange={(event) => setUsername(event.target.value)}
                autoComplete="off"
              />
              <Input.Password
                aria-label={t('SourceStream.opcdaPassword')}
                placeholder={t('SourceStream.opcdaPassword')}
                value={secret}
                onChange={(event) => setSecret(event.target.value)}
                autoComplete="new-password"
              />
            </>
          )}
          <ComButton
            type="primary"
            loading={loading}
            disabled={!sourceId && (!endpointReady || !username.trim() || !secret)}
            onClick={() => void discover()}
          >
            {t('SourceStream.opcdaEnumerate')}
          </ComButton>
          {error && <Alert type="error" showIcon message={error} />}
          {!loading && !error && servers.length === 0 && <Alert type="info" showIcon message={t('SourceStream.opcdaNoServers')} />}
          {servers.length > 0 && (
            <Select
              style={{ width: '100%' }}
              placeholder={t('SourceStream.opcdaSelectServer')}
              options={servers.map((server) => ({
                value: server.clsid,
                label: `${server.progId || server.userType || t('SourceStream.opcdaServer')} (${server.clsid})`,
              }))}
              onChange={(clsid) => {
                onPick(clsid);
                close();
              }}
            />
          )}
        </Space>
      </Modal>
    </>
  );
}
