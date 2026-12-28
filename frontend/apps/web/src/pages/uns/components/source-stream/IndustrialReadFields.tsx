import AdsPoints from './AdsPoints';
import { adsTypes, adsWidth, adsPointLimit, validAddress, validAdsWidth } from './ads-points.ts';
import { dpRates } from './monitor-fields.ts';
import { streamPointsOnly } from './scalar-fields.ts';
import { ChevronDown, Plus, Trash2 } from 'lucide-react';
import { Button, Checkbox, Input, InputNumber, Select } from 'antd';
import { useTranslate } from '@/hooks';
import type { IndustrialOptions, IndustrialPoint, ProtocolDefinition } from '@/apis/core-api/source-stream';
import SourceValidatedField from './SourceValidatedField';
import styles from './index.module.scss';

const integerKeys = [
  'slot',
  'sourceNode',
  'destinationNode',
  'destinationUnit',
  'sourcePort',
  'targetPort',
  'unitId',
  'commonAddress',
] as const;
const netKeys = ['sourceNetId', 'targetNetId', 'securityName'] as const;

export default function IndustrialReadFields({
  value,
  readOnly,
  protocol,
  localSerial,
  optionsSchema,
  fieldIssues,
  onChange,
}: {
  protocol: string;
  localSerial: boolean;
  fieldIssues: Record<string, string>;
  optionsSchema?: ProtocolDefinition['optionsSchema'];
  value: IndustrialOptions;
  readOnly?: boolean;
  onChange: (value: IndustrialOptions) => void;
}) {
  const t = useTranslate();
  const points = value.points ?? [];
  const errorFor = (field: string) => (fieldIssues[field] ? t('SourceStream.' + fieldIssues[field]) : undefined);
  const properties = optionsSchema?.properties;
  const pointSchema = properties?.points?.items?.properties;
  const update = (index: number, patch: Partial<IndustrialPoint>) =>
    onChange({
      ...value,
      points: points.map((point, i) => (i === index ? { ...point, ...patch } : point)),
    });
  if (protocol === 'profinet-io' || protocol === 'profibus-dp') {
    const pn = protocol === 'profinet-io';
    const fields = pn
      ? (['frameIdentifier', 'inputBytes'] as const)
      : (['masterAddress', 'slaveAddress', 'inputBytes'] as const);
    return (
      <>
        {pn &&
          (['deviceMac', 'controllerMac'] as const).map((key) => (
            <SourceValidatedField
              key={key}
              label={t('Fieldbus.' + key)}
              required
              error={errorFor(key)}
              control={
                <Input
                  readOnly={readOnly}
                  value={value[key]}
                  onChange={(e) => onChange({ ...value, [key]: e.target.value })}
                />
              }
            />
          ))}
        {fields.map((key) => (
          <SourceValidatedField
            key={key}
            label={t('Fieldbus.' + key)}
            required
            error={errorFor(key)}
            control={
              <InputNumber
                disabled={readOnly}
                precision={0}
                min={properties?.[key]?.minimum}
                max={properties?.[key]?.maximum}
                value={value[key]}
                onChange={(n) => onChange({ ...value, [key]: n ?? undefined })}
              />
            }
          />
        ))}
        {!pn && (
          <SourceValidatedField
            required
            label={t('Fieldbus.baudRate')}
            error={errorFor('baudRate')}
            control={
              <Select
                disabled={readOnly}
                value={value.baudRate}
                options={dpRates.map((n) => ({ label: n, value: n }))}
                onChange={(baudRate) => onChange({ ...value, baudRate })}
              />
            }
          />
        )}
      </>
    );
  }
  const connection = (
    <>
      {integerKeys
        .filter((key) => properties?.[key] || key in value || (key === 'unitId' && protocol === 'modbus-rtu'))
        .map((key) => (
          <label key={key} className={styles.field}>
            <span>{t(`Fieldbus.${key}`)}</span>
            <InputNumber
              value={value[key]}
              disabled={readOnly}
              precision={0}
              min={properties?.[key]?.minimum ?? 0}
              max={properties?.[key]?.maximum}
              onChange={(n) => onChange({ ...value, [key]: n ?? undefined })}
            />
          </label>
        ))}
      {localSerial && (
        <>
          {(
            [
              ['baudRate', 9600, [1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200]],
              ['dataBits', 8, [7, 8]],
              ['stopBits', 1, [1, 2]],
            ] as const
          ).map(([key, defaultValue, values]) => (
            <label key={key} className={styles.field}>
              <span>{t('Fieldbus.' + key)}</span>
              <Select
                suffixIcon={<ChevronDown size={16} aria-hidden />}
                value={value[key] ?? defaultValue}
                disabled={readOnly}
                options={Array.from(values as readonly number[], (n) => ({ value: n, label: n }))}
                onChange={(n) => onChange({ ...value, [key]: n })}
              />
            </label>
          ))}
          <label className={styles.field}>
            <span>{t('Fieldbus.parity')}</span>
            <Select
              suffixIcon={<ChevronDown size={16} aria-hidden />}
              value={value.parity || 'none'}
              disabled={readOnly}
              options={(['none', 'even', 'odd'] as const).map((v) => ({ value: v, label: t('Fieldbus.parity.' + v) }))}
              onChange={(parity) => onChange({ ...value, parity })}
            />
          </label>
        </>
      )}
      {protocol === 'modbus-rtu' && (
        <label className={styles.field}>
          <span>{t('Fieldbus.framing')}</span>
          <Select
            suffixIcon={<ChevronDown size={16} aria-hidden />}
            value={value.framing || 'rtu'}
            disabled={readOnly}
            options={[
              { value: 'rtu', label: 'RTU' },
              { value: 'ascii', label: 'ASCII' },
            ]}
            onChange={(framing) => onChange({ ...value, framing })}
          />
        </label>
      )}
      {protocol === 'dlt645' && (
        <SourceValidatedField
          label={t('Fieldbus.meterAddress')}
          required
          error={errorFor('meterAddress')}
          control={
            <Input
              inputMode="numeric"
              maxLength={12}
              value={value.meterAddress ?? ''}
              readOnly={readOnly}
              onChange={(e) => onChange({ ...value, meterAddress: e.target.value })}
            />
          }
        />
      )}
      {netKeys
        .filter((key) => (properties && key in properties) || key in value)
        .map((key) => (
          <label key={key} className={styles.field}>
            <span>{t(`Fieldbus.${key}`)}</span>
            {protocol === 'ads' &&
              key !== 'securityName' &&
              (!/^\d{1,3}(\.\d{1,3}){5}$/.test(value[key] ?? '') ||
                value[key]?.split('.').some((n) => Number(n) > 255)) && (
                <span role="alert">{t('Fieldbus.ads.netId')}</span>
              )}
            <Input
              value={value[key]}
              readOnly={readOnly}
              onChange={(e) => onChange({ ...value, [key]: e.target.value })}
            />
          </label>
        ))}
    </>
  );
  if (protocol === 'ads') {
    const targets = value.writePoints ?? [];
    const save = (writePoints: typeof targets) => onChange({ ...value, writePoints });
    const patch = (index: number, fields: Partial<(typeof targets)[number]>) =>
      save(targets.map((p, i) => (i === index ? { ...p, ...fields } : p)));
    return (
      <>
        {connection}
        <div className={styles.repeatFields}>
          <div className={styles.repeatFieldsHeading}>
            <strong>{t('Fieldbus.ads.writePoints')}</strong>
            {!readOnly && (
              <AdsPoints
                points={targets}
                onChange={(rows) =>
                  save([
                    ...targets,
                    ...rows
                      .filter((row) => row.engineering?.enabled !== false)
                      .map(({ id, address, dataType, count }) => ({ id, address, dataType, count })),
                  ])
                }
                renderActions={({ importCsv }) => (
                  <Button size="small" onClick={importCsv}>
                    {t('Fieldbus.ads.import')}
                  </Button>
                )}
              />
            )}
          </div>
          <div className={styles.configGroupList}>
            {targets.map((p, i) => (
              <div key={i} className={styles.industrialPointFields}>
                <label className={styles.field}>
                  {t('Fieldbus.pointId')}
                  <Input readOnly={readOnly} value={p.id} onChange={(e) => patch(i, { id: e.target.value })} />
                </label>
                <label className={styles.field}>
                  {t('Fieldbus.pointAddress')}
                  <Input
                    readOnly={readOnly}
                    value={p.address}
                    placeholder="symbol:.speed"
                    status={p.address && !validAddress(p.address) ? 'error' : undefined}
                    onChange={(e) => patch(i, { address: e.target.value })}
                  />
                </label>
                <label className={styles.field}>
                  {t('Fieldbus.pointCount')} (B)
                  <InputNumber
                    min={1}
                    max={1024}
                    precision={0}
                    disabled={readOnly || !!adsWidth(p.dataType)}
                    value={p.count}
                    status={validAdsWidth(p.dataType, p.count) ? undefined : 'error'}
                    onChange={(count) => patch(i, { count: count ?? 0 })}
                  />
                </label>
                <label className={styles.field}>
                  {t('Fieldbus.dataType')}
                  <Select
                    disabled={readOnly}
                    value={p.dataType}
                    options={adsTypes.map((value) => ({ value, label: value }))}
                    onChange={(dataType) => patch(i, { dataType, count: adsWidth(dataType) ?? p.count })}
                  />
                </label>
                {!readOnly && (
                  <Button
                    aria-label={t('Fieldbus.removePoint')}
                    icon={<Trash2 size={16} />}
                    onClick={() => save(targets.filter((_, j) => i !== j))}
                  />
                )}
              </div>
            ))}
            {!readOnly && (
              <Button
                className={styles.formAddButton}
                icon={<Plus size={16} />}
                disabled={targets.length >= adsPointLimit}
                onClick={() => save([...targets, { id: '', address: '', dataType: 'INT', count: 2 }])}
              >
                {t('Writeback.addFieldbusPoint')}
              </Button>
            )}
          </div>
        </div>
      </>
    );
  }
  if (streamPointsOnly(protocol)) return connection;
  return (
    <>
      {connection}
      <div className={styles.repeatFields}>
        <div className={styles.repeatFieldsHeading}>
          <strong>{t('Fieldbus.industrialPoints')}</strong>
        </div>
        <div className={styles.configGroupList}>
          {points.map((p, index) => (
            <div key={index} className={styles.industrialPointFields}>
              <label className={styles.field}>
                {t('Fieldbus.pointId')}
                <Input value={p.id} readOnly={readOnly} onChange={(e) => update(index, { id: e.target.value })} />
              </label>
              <SourceValidatedField
                label={t('Fieldbus.pointAddress')}
                error={errorFor(`point.${index}.address`)}
                control={
                  <Input
                    value={p.address}
                    readOnly={readOnly}
                    onChange={(e) => update(index, { address: e.target.value })}
                  />
                }
              />
              <label className={styles.field}>
                {t('Fieldbus.pointCount')}
                <InputNumber
                  min={pointSchema?.count?.minimum ?? 1}
                  max={pointSchema?.count?.maximum}
                  precision={0}
                  value={p.count ?? 1}
                  disabled={readOnly}
                  onChange={(n) => n !== null && update(index, { count: n })}
                />
              </label>
              {!!pointSchema?.writable && (
                <Checkbox
                  disabled={readOnly}
                  checked={p.writable === true}
                  onChange={(e) =>
                    update(index, {
                      writable: e.target.checked || undefined,
                      writeType: e.target.checked ? pointSchema.writeType?.enum?.[0] : undefined,
                    })
                  }
                >
                  {t('Fieldbus.writable')}
                </Checkbox>
              )}
              {p.writable && pointSchema?.writeType?.enum && (
                <label className={styles.field}>
                  {t('Fieldbus.writeType')}
                  <Select
                    suffixIcon={<ChevronDown size={16} aria-hidden />}
                    disabled={readOnly}
                    value={p.writeType}
                    options={pointSchema.writeType.enum.map((value) => ({ value, label: value }))}
                    onChange={(writeType) => update(index, { writeType })}
                  />
                </label>
              )}
              {!readOnly && (
                <Button
                  icon={<Trash2 size={16} aria-hidden />}
                  aria-label={t('Fieldbus.removePoint')}
                  onClick={() => onChange({ ...value, points: points.filter((_, i) => index !== i) })}
                />
              )}
            </div>
          ))}
          {!readOnly && (
            <Button
              className={styles.formAddButton}
              icon={<Plus size={16} aria-hidden />}
              disabled={points.length >= 128}
              onClick={() => onChange({ ...value, points: [...points, { id: '', address: '', count: 1 }] })}
            >
              {t('Fieldbus.addPoint')}
            </Button>
          )}
        </div>
      </div>
    </>
  );
}
