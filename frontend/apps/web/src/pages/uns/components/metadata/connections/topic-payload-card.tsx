import { useMemo } from 'react';
import { Button, Typography } from 'antd';
import { Close } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import { formatStructuredJSON } from '@/utils/json-tokens';
import type { NamespaceTopicMessage } from './namespace-topic-subscription';
import styles from './mqtt-topics.module.scss';

export function numericSamples(messages: readonly NamespaceTopicMessage[]): number[] {
  const samples: number[] = [];
  for (const message of messages) {
    const raw = message.payload.trim();
    if (
      message.truncated ||
      message.sourceID !== messages[0]?.sourceID ||
      !/^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$/.test(raw)
    )
      break;
    const value = Number(raw);
    if (!Number.isFinite(value) || (Number.isInteger(value) && !Number.isSafeInteger(value))) break;
    samples.push(value);
  }
  return samples.reverse();
}
function SampleLine({ samples }: { samples: number[] }) {
  if (samples.length < 2) return null;
  const low = Math.min(...samples),
    range = Math.max(...samples) - low;
  const y = (value: number) => (range ? 28 - ((value - low) / range) * 24 : 16);
  return (
    <svg viewBox="0 0 100 32" aria-hidden="true" className={styles.sparkline}>
      <polyline
        points={samples.map((value, i) => `${3 + (i / (samples.length - 1)) * 94},${y(value)}`).join(' ')}
        fill="none"
        stroke="currentColor"
        strokeWidth="1.75"
        strokeLinejoin="round"
        strokeLinecap="round"
      />
      <circle cx="97" cy={y(samples[samples.length - 1])} r="2.5" fill="currentColor" />
    </svg>
  );
}
export function TopicPayloadCard({
  path,
  messages,
  sourceNames,
  onClose,
}: {
  path: string;
  messages: readonly NamespaceTopicMessage[];
  sourceNames: ReadonlyMap<string, string>;
  onClose: () => void;
}) {
  const t = useTranslate();
  const latest = messages[0];
  const payload = useMemo(
    () => (latest && !latest.truncated ? formatStructuredJSON(latest.payload) : latest?.payload),
    [latest]
  );
  const samples = useMemo(() => numericSamples(messages), [messages]);
  if (!latest) return null;
  const last = path.lastIndexOf('/') + 1;
  return (
    <div className={styles.card}>
      <header>
        <h3>
          <span>{path.slice(0, last)}</span>
          <strong>{path.slice(last)}</strong>
        </h3>
        <Typography.Text copyable={{ text: path, tooltips: [t('UnsTopics.copyTopic'), t('common.copySuccess')] }} />
        <Button
          type="text"
          size="small"
          icon={<Close size={14} />}
          aria-label={t('UnsTopics.closeTopic')}
          onClick={onClose}
        />
      </header>
      <section className={styles.payload}>
        <header>
          <span>{t('UnsTopics.latestPayload')}</span>
          {!latest.truncated && (
            <Typography.Text
              copyable={{ text: latest.payload, tooltips: [t('UnsTopics.copyPayload'), t('common.copySuccess')] }}
            />
          )}
        </header>
        <div className={styles['payload-body']}>
          <pre className={samples.length ? styles.numeric : undefined}>{payload}</pre>
          <SampleLine samples={samples} />
        </div>
        {latest.truncated && <p>{t('UnsTopics.payloadPreviewLimit')}</p>}
      </section>
      <div className={styles.meta}>
        <span>{t('UnsTopics.messageSource', { source: sourceNames.get(latest.sourceID) ?? latest.sourceID })}</span>
        <time>{new Date(latest.receivedAt).toLocaleTimeString()}</time>
      </div>
      {messages.length > 1 && (
        <section className={styles.history}>
          <h4>{t('UnsTopics.recentMessages')}</h4>
          <ul>
            {messages.slice(1).map((message, i) => (
              <li key={i}>
                <time>{new Date(message.receivedAt).toLocaleTimeString()}</time>
                <span title={sourceNames.get(message.sourceID) ?? message.sourceID}>
                  {sourceNames.get(message.sourceID) ?? message.sourceID}
                </span>
                <code title={message.payload}>{message.payload}</code>
              </li>
            ))}
          </ul>
        </section>
      )}
    </div>
  );
}
