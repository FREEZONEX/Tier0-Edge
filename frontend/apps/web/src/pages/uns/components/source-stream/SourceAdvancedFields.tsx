import { ChevronDown, ChevronRight } from 'lucide-react';
import { Collapse, InputNumber, Select } from 'antd';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { useTranslate } from '@/hooks';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';
import advanced from './source-advanced-fields.module.scss';

interface Props {
  doc: SourceDocument;
  readOnly?: boolean;
  change: (patch: Partial<SourceDocument>) => void;
}

export default function SourceAdvancedFields({ doc, readOnly, change }: Props) {
  const t = useTranslate();
  const { mqtt, http, kafka, industrial, opcua, sql, file } = doc;
  const client = doc.role !== 'server';
  const numberField = (
    key: string,
    value: number | undefined,
    onChange: (next: number | undefined) => void,
    min: number,
    max: number,
    placeholder?: string,
    showHint = false
  ) => {
    const label = t('SourceStream.' + key);
    const hint = showHint && t('SourceStream.' + key + 'Hint');
    return (
      <label key={key} className={styles.field}>
        {hint ? <ProtocolFieldHelp label={label} hint={hint} /> : <span>{label}</span>}
        <InputNumber
          aria-label={label}
          min={min}
          max={max}
          precision={0}
          disabled={readOnly}
          placeholder={placeholder}
          value={value}
          onChange={(n) => onChange(n ?? undefined)}
        />
      </label>
    );
  };
  return (
    <Collapse
      expandIcon={({ isActive }) => (
        <ChevronRight size={16} aria-hidden style={{ transform: isActive ? 'rotate(90deg)' : undefined }} />
      )}
      ghost
      className={styles['config-advanced']}
      items={[
        {
          key: 'advanced',
          label: t('SourceStream.advanced'),
          children: (
            <div className={styles.editor}>
              {client &&
                opcua &&
                (
                  [
                    ['requestTimeoutMs', 'opcuaRequestTimeout', '6000'],
                    ['sessionTimeoutMs', 'opcuaSessionTimeout', '600000'],
                    ['readBatchSize', 'opcuaReadBatchSize', t('SourceStream.opcuaAutoBatch')],
                  ] as const
                ).map(([key, label, placeholder]) =>
                  numberField(
                    label,
                    opcua[key] || undefined,
                    (value) => change({ opcua: { ...opcua, [key]: value } }),
                    1,
                    0xffffffff,
                    placeholder,
                    true
                  )
                )}
              {client && mqtt && (
                <label className={styles.field}>
                  <ProtocolFieldHelp label={t('SourceStream.mqttDefaultQos')} hint={t('SourceStream.fieldHelp.qos')} />
                  <Select
                    suffixIcon={<ChevronDown size={16} aria-hidden />}
                    aria-label={t('SourceStream.mqttDefaultQos')}
                    value={mqtt.qos ?? 0}
                    disabled={readOnly}
                    options={[0, 1, 2].map((value) => ({ value, label: value }))}
                    onChange={(qos) =>
                      change({ mqtt: { ...mqtt, qos, asyncPublish: qos === 0 ? mqtt.asyncPublish : undefined } })
                    }
                  />
                </label>
              )}
              {client && mqtt && !mqtt.deviceIdentity && mqtt.payloadFormat !== 'sparkplug-b' && (
                <div className={advanced['mqtt-async-publish']}>
                  <label>
                    <input
                      type="checkbox"
                      checked={!!mqtt.asyncPublish}
                      disabled={readOnly || (mqtt.qos ?? 0) !== 0}
                      onChange={(event) =>
                        change({ mqtt: { ...mqtt, asyncPublish: event.currentTarget.checked || undefined } })
                      }
                    />
                    {t('SourceStream.mqttAsyncPublish')}
                  </label>
                  <ProtocolFieldHelp
                    showLabel={false}
                    label={t('SourceStream.mqttAsyncPublish')}
                    hint={t('SourceStream.fieldHelp.mqttAsyncPublish')}
                  />
                </div>
              )}
              {client &&
                mqtt &&
                numberField(
                  'mqttKeepAlive',
                  mqtt.keepAliveSeconds,
                  (keepAliveSeconds) => change({ mqtt: { ...mqtt, keepAliveSeconds } }),
                  0,
                  65535,
                  '30',
                  true
                )}
              {client &&
                http &&
                numberField(
                  'httpResponseHeaderTimeout',
                  http.responseHeaderTimeoutMs || undefined,
                  (responseHeaderTimeoutMs) => change({ http: { ...http, responseHeaderTimeoutMs } }),
                  1,
                  45000,
                  '45000'
                )}
              {kafka &&
                numberField(
                  'kafkaFetchWait',
                  kafka.fetchMaxWaitMs || undefined,
                  (fetchMaxWaitMs) => change({ kafka: { ...kafka, fetchMaxWaitMs } }),
                  10,
                  30000,
                  '200',
                  true
                )}
              {industrial &&
                doc.protocol !== 'dlt645' &&
                numberField(
                  'deviceOperationTimeout',
                  industrial.operationTimeoutMs || undefined,
                  (operationTimeoutMs) => change({ industrial: { ...industrial, operationTimeoutMs } }),
                  1,
                  10000,
                  '10000'
                )}
              {(doc.modbus || doc.s7 || doc.knx || doc.bacnet || doc.snmp) &&
                numberField(
                  doc.knx ? 'groupReadTimeout' : 'deviceOperationTimeout',
                  doc.fieldbusTimeoutMs || undefined,
                  (fieldbusTimeoutMs) => change({ fieldbusTimeoutMs }),
                  1,
                  10000,
                  doc.snmp ? '3000' : '5000',
                  true
                )}
              {sql &&
                numberField(
                  'sqlReadTimeout',
                  sql.queryTimeoutMs || undefined,
                  (queryTimeoutMs) => change({ sql: { ...sql, queryTimeoutMs } }),
                  1,
                  45000
                )}
              {file &&
                numberField(
                  'fileConnectTimeout',
                  file.connectTimeoutMs || undefined,
                  (connectTimeoutMs) => change({ file: { ...file, connectTimeoutMs } }),
                  1,
                  45000
                )}
              {numberField(
                'connectionCheckTimeout',
                doc.connectionCheckTimeoutMs || undefined,
                (connectionCheckTimeoutMs) => change({ connectionCheckTimeoutMs }),
                100,
                10000,
                undefined,
                true
              )}
            </div>
          ),
        },
      ]}
    />
  );
}
