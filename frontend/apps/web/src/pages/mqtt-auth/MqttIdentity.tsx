import { Typography } from 'antd';
import { useTranslate } from '@/hooks';
import styles from './index.module.scss';

export function IdentityValue({ label, value }: { label?: string; value: string }) {
  const characters = Array.from(value);
  const split = Math.ceil(characters.length / 2);
  return (
    <div className={styles['identity-row']}>
      {label && <span className={styles['identity-label']}>{label}</span>}
      <Typography.Text className={styles['identity-value']} copyable={{ text: value }} title={value}>
        <span className={styles['identity-text']}>
          <span>{characters.slice(0, split).join('')}</span>
          <span>
            <span>{characters.slice(split).join('')}</span>
          </span>
        </span>
      </Typography.Text>
    </div>
  );
}
export default function MqttIdentity({ username = '', clientId = '' }: { username?: string; clientId?: string }) {
  const t = useTranslate();
  if (!username && !clientId) return <>—</>;
  if (username === clientId) return <IdentityValue value={username} />;
  return (
    <div className={styles.identity}>
      {username && <IdentityValue label={t('mqttAuth.username')} value={username} />}
      {clientId && <IdentityValue label={t('mqttAuth.clientId')} value={clientId} />}
    </div>
  );
}
