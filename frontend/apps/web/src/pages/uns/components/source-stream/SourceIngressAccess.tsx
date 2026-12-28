import { type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { Alert, Space, Typography } from 'antd';
import type { Source } from '@/apis/core-api/source-stream';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import styles from './source-detail.module.scss';
import { modeOfPermissionTopics } from './mqtt-permission';

type Props = {
  source: Source;
  onRefresh: () => Promise<void>;
  onCredentials?: () => void;
  onStream?: (id: RuntimeInt64) => void;
  onCreate?: () => void;
};

export default function SourceIngressAccess({ source, onRefresh, onCredentials, onStream, onCreate }: Props) {
  const t = useTranslate();
  const refresh = (
    <ComButton type="text" onClick={onRefresh}>
      {t('SourceStream.refresh')}
    </ComButton>
  );
  const credentials = onCredentials && (
    <ComButton type="link" onClick={onCredentials}>
      {t('ingress.credentials')}
    </ComButton>
  );
  const value = (text: string, copy = true, label?: string) => (
    <Typography.Text
      className={styles.ingressValue}
      copyable={copy ? { text, tooltips: label ? [label, t('common.copySuccess')] : undefined } : false}
    >
      {text}
    </Typography.Text>
  );
  if (source.protocol === 'mqtt') {
    const mqtt = source.mqttServer;
    const config = source.document.mqtt;
    const groups = [
      {
        title: 'ingress.publish',
        topics: config?.topicFilters ?? [],
        extraTopics: [{ label: 'ingress.replyTopic', topic: config?.replyTopic }],
      },
      {
        title: 'ingress.subscribe',
        topics: config?.serverSubscribeTopics ?? [],
        extraTopics: [{ label: 'ingress.requestTopic', topic: config?.requestTopic }],
      },
    ];
    return (
      <section>
        <div className={styles.ingressHeading}>
          <h3>{t('SourceStream.deviceAccess')}</h3>
          {refresh}
        </div>
        {mqtt ? (
          <>
            <dl className={styles.ingressFields}>
              <dt>Broker</dt>
              <dd>{mqtt.endpoint ? value(mqtt.endpoint) : t('ingress.brokerMissing')}</dd>
              <dt>{t('ingress.usernamePrefix')}</dt>
              <dd>{value(mqtt.usernamePrefix)}</dd>
              <dt>{t('ingress.clientPrefix')}</dt>
              <dd>{value(mqtt.clientIdPrefix)}</dd>
            </dl>
            <p>{t('ingress.mqttIdentity')}</p>
            {groups.map(({ title, topics, extraTopics }) => {
              const mode = modeOfPermissionTopics(topics);
              const filters = [...new Set(topics)];
              const entries = extraTopics.filter((entry): entry is { label: string; topic: string } =>
                Boolean(entry.topic)
              );
              return (
                <div key={title} className={styles.ingressGroup}>
                  <h3>{t(title)}</h3>
                  {mode === 'all' ? (
                    <div>{t('SourceStream.mqttPermission.all')}</div>
                  ) : mode === 'none' ? (
                    <div>{t('SourceStream.mqttPermission.none')}</div>
                  ) : (
                    <>
                      <div>{t('SourceStream.mqttPermission.specified')}</div>
                      {filters.map((topic) => {
                        const pattern = /[+#{}]/.test(topic);
                        return (
                          <div key={topic}>
                            {value(mqtt.topicPrefix + topic, !pattern)} {pattern && t('ingress.topicPattern')}
                          </div>
                        );
                      })}
                    </>
                  )}
                  {entries.map(({ label, topic }) => (
                    <div key={label}>
                      {t(label)}: {value(mqtt.topicPrefix + topic)}
                    </div>
                  ))}
                </div>
              );
            })}
          </>
        ) : (
          <p>{t('ingress.mqttPending')}</p>
        )}
        {credentials}
      </section>
    );
  }
  const listener = source.httpServer;
  const routes = listener?.routes;
  return (
    <section>
      <div className={styles.ingressHeading}>
        <h3>
          {t('ingress.routes')}
          {routes && ' · ' + routes.length}
        </h3>
        {refresh}
      </div>
      <Space wrap>
        {listener && t('SourceStream.httpState.' + listener.state)}
        {t(source.document.http?.anonymous ? 'SourceStream.authNone' : 'SourceStream.authBearer')}
        {credentials}
      </Space>
      {source.document.http?.anonymous && (
        <Alert showIcon type="warning" message={t('SourceStream.httpAnonymousRisk')} />
      )}
      {listener?.message && <Alert type="warning" message={t(listener.message)} />}
      {!listener?.url && <p>{t('SourceStream.httpURLUnconfigured')}</p>}
      {routes === undefined ? (
        <p>{t('ingress.unavailable')}</p>
      ) : routes.length === 0 && listener?.state === 'listening' ? (
        <p>
          {t('ingress.empty')}{' '}
          {onCreate && (
            <ComButton type="link" onClick={onCreate}>
              {t('SourceStream.addStream')}
            </ComButton>
          )}
        </p>
      ) : (
        routes.map((route) => {
          const streamId = route.streamId;
          const address = (listener?.url || '') + route.path;
          const parameterized = /\/:\w+/.test(route.path);
          const shellURL = address.replace(/\/:\w+/g, '/EXAMPLE').replace(/'/g, "'\\''");
          const command =
            'curl -X ' +
            route.method +
            " '" +
            shellURL +
            "'" +
            (source.document.http?.anonymous ? '' : ' -H "Authorization: Bearer ${TIER0_TOKEN}"');
          return (
            <div className={styles.ingressGroup} key={route.method + ' ' + route.path}>
              <div className={styles.ingressAddress}>
                <strong>{route.method}</strong>
                {value(address, true, parameterized ? t('ingress.copyTemplate') : undefined)}
                {parameterized && <small>{t('ingress.template')}</small>}
              </div>
              {onStream && streamId && route.streamName && (
                <ComButton type="link" onClick={() => onStream(streamId)}>
                  {route.streamName}
                </ComButton>
              )}
              {listener?.url && (
                <details>
                  <summary>{t('ingress.example')}</summary>
                  <pre>{value(command)}</pre>
                  {['POST', 'PUT', 'PATCH'].includes(route.method) && <small>{t('ingress.bodyHint')}</small>}
                </details>
              )}
            </div>
          );
        })
      )}
      <details className={styles.ingressGroup}>
        <summary>{t('SourceStream.connection')}</summary>
        <dl className={styles.ingressFields}>
          <dt>{t('SourceStream.httpPort')}</dt>
          <dd>{listener?.port || '—'}</dd>
          <dt>{t('SourceStream.httpPublicURL')}</dt>
          <dd>{listener?.url ? value(listener.url) : '—'}</dd>
        </dl>
      </details>
    </section>
  );
}
