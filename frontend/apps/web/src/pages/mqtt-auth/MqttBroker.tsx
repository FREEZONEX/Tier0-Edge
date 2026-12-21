import { Typography } from 'antd';
import { useBaseStore } from '@/stores/base';
import { useTranslate } from '@/hooks';
import { resolveMqttWebsocketUrl, resolveMqttWebsocketPort } from '@/utils/mqtt';
import styles from './index.module.scss';

export function MqttBrokerFields() {
  const t = useTranslate();
  const info = useBaseStore((state) => state.systemInfo);
  if (!info?.managedMqttEnabled) return null;
  const url = resolveMqttWebsocketUrl(info);
  const endpoint = new URL(url);
  const items = [
    { label: t('mqttAuth.brokerAddress'), value: endpoint.hostname },
    { label: t('mqttAuth.tcpPort'), value: info?.mqttTcpPort },
    {
      label: endpoint.protocol === 'wss:' ? t('mqttAuth.wssPort') : t('mqttAuth.wsPort'),
      value: resolveMqttWebsocketPort(url),
    },
  ];
  return (
    <>
      {items.map((item) => (
        <div key={item.label}>
          <dt>{item.label}</dt>
          <dd>
            {item.value ? (
              <Typography.Text copyable={{ text: String(item.value) }}>
                <span title={String(item.value)}>{item.value}</span>
              </Typography.Text>
            ) : (
              '—'
            )}
          </dd>
        </div>
      ))}
    </>
  );
}

export default function MqttBroker() {
  return (
    <dl className={styles.broker}>
      <MqttBrokerFields />
    </dl>
  );
}
