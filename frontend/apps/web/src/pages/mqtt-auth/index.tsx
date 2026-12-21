import { Alert, Tabs } from 'antd';
import { Connect, Network_3 } from '@carbon/icons-react';
import { useSearchParams } from 'react-router';
import ComLayout from '@/components/com-layout';
import { useTranslate } from '@/hooks';
import { useMqttAccess } from './mqtt-permission';
import FleetCenterConnection from '@/pages/fleet-management/FleetCenterConnection';
import { useFleetConnectionAccess } from '@/pages/fleet-management/fleet-permission';
import navigationStyles from '@/pages/uns/components/source-stream/integration-navigation.module.scss';
import MqttConnections from './MqttConnections';
import MqttBroker from './MqttBroker';
import styles from './index.module.scss';

export default function EdgeConnectionPage() {
  const t = useTranslate();
  const { allowed: nodesAllowed } = useFleetConnectionAccess();
  const mqttAllowed = useMqttAccess();
  const [params, setParams] = useSearchParams();
  const requestedTab = params.get('tab');
  const active = nodesAllowed && (requestedTab === 'edgeNode' || !mqttAllowed) ? 'edgeNode' : 'mqtt';
  const items = [
    ...(mqttAllowed
      ? [
          {
            key: 'mqtt',
            label: (
              <>
                <Connect size={14} />
                {t('mqttAuth.mqttAccess')}
              </>
            ),
          },
        ]
      : []),
    ...(nodesAllowed
      ? [
          {
            key: 'edgeNode',
            label: (
              <>
                <Network_3 size={14} />
                {t('fleet.sync.title')}
              </>
            ),
          },
        ]
      : []),
  ];
  return (
    <ComLayout className={styles.page}>
      <header className={navigationStyles.navigation}>
        <div className={navigationStyles.heading}>
          <h1>{t('menu.mqttAuth')}</h1>
        </div>
        <Tabs
          activeKey={active}
          items={items}
          onChange={(key) => {
            const next = new URLSearchParams(params);
            next.set('tab', key);
            setParams(next);
          }}
        />
      </header>
      <div className={active === 'edgeNode' ? `${styles.content} ${styles.edgeContent}` : styles.content}>
        {!mqttAllowed && !nodesAllowed ? (
          <Alert type="error" showIcon message={t('SourceStream.forbidden')} />
        ) : active === 'mqtt' ? (
          <div className={styles['mqtt-content']}>
            <MqttBroker />
            <MqttConnections key={params.get('clientId') || ''} initialClientId={params.get('clientId') || ''} />
          </div>
        ) : (
          <FleetCenterConnection />
        )}
      </div>
    </ComLayout>
  );
}
