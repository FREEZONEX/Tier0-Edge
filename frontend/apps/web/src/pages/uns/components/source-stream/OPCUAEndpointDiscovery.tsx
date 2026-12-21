import ProtocolFieldHelp from './ProtocolFieldHelp';
import { useEffect, useRef, useState } from 'react';
import { Button } from 'antd';
import { useTranslate } from '@/hooks';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';

export default function OPCUAEndpointDiscovery({
  endpoint,
  disabled,
  onChange,
}: {
  endpoint: string;
  disabled: boolean;
  onChange: (value: { securityMode: 'SignAndEncrypt'; securityPolicy: 'Basic256Sha256' }) => void;
}) {
  const api = useSourceStreamApi();
  const t = useTranslate();
  const active = useRef<AbortController>();
  const applyResult = useRef(onChange);
  const [loading, setLoading] = useState(false);
  useEffect(() => {
    applyResult.current = onChange;
  }, [onChange]);
  useEffect(() => {
    active.current?.abort();
    setLoading(false);
    return () => active.current?.abort();
  }, [endpoint, api, disabled]);
  const discover = async () => {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    setLoading(true);
    try {
      const result = await api.opcuaEndpoints(endpoint, controller.signal);
      if (!controller.signal.aborted && result.endpoint === endpoint) {
        applyResult.current({ securityMode: result.securityMode, securityPolicy: result.securityPolicy });
      }
    } catch {
      // 请求层统一展示错误；发现失败时保留当前配置。
    } finally {
      if (active.current === controller) setLoading(false);
    }
  };
  return (
    <>
      <Button disabled={disabled || !endpoint.trim()} loading={loading} onClick={discover}>
        {t('SourceStream.discoverSecurity')}
      </Button>
      <ProtocolFieldHelp
        label={t('SourceStream.discoverSecurity')}
        hint={t('SourceStream.discoverSecurityHint')}
        showLabel={false}
      />
    </>
  );
}
