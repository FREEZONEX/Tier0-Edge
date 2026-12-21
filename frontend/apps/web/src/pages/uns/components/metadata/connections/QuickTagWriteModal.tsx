import { useEffect, useMemo, useState, type FC } from 'react';
import { Alert, Descriptions, Input, Space, Tag } from 'antd';
import { v4 as uuid } from 'uuid';
import type { Protocol } from '@/apis/core-api/source-stream';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import {
  defaultValueForKind,
  protocolSupportsLiveReadback,
  resolveProtocolAdapter,
  type WritebackValueKind,
} from '../../source-stream/protocol-adapters';
import { initialProgram } from '../../source-stream/program-document';
import {
  sanitizeTargetId,
  validateWritebackValue,
  writebackProgram,
  type WritebackSpec,
  type WritebackTarget,
} from '../../source-stream/writeback-program';
import WritebackValueField from '../../source-stream/WritebackValueField';
import type { FlowTagRow } from './flow-tag-table';
import wbStyles from '../../source-stream/writeback.module.scss';

function valueKindForTag(row: FlowTagRow): WritebackValueKind {
  if (row.protocol === 'modbus-tcp') return row.dataType === 'boolean' ? 'boolean-array' : 'uint16-array';
  if (row.protocol === 'mqtt') return 'json';
  if (row.dataType === 'boolean') return 'boolean';
  if (row.dataType === 'integer') return 'integer';
  if (row.dataType === 'string') return 'string';
  return 'number';
}

type QuickReceipt = {
  ok: boolean;
  before?: unknown;
  target: unknown;
  after?: unknown;
  verified?: boolean;
  statusCode?: string | number;
  error?: string;
};

function formatVal(v: unknown): string {
  if (v === undefined) return '—';
  if (typeof v === 'string') return v;
  try {
    return JSON.stringify(v);
  } catch {
    return String(v);
  }
}

const QuickTagWriteModal: FC<{
  row?: FlowTagRow;
  onClose: () => void;
  onCompleted: () => void;
}> = ({ row, onClose, onCompleted }) => {
  const sourceStreamApi = useSourceStreamApi();
  const t = useTranslate();
  const valueKind = useMemo(() => (row ? valueKindForTag(row) : 'number'), [row]);
  const [value, setValue] = useState<unknown>(0);
  const [reason, setReason] = useState('');
  const [running, setRunning] = useState(false);
  const [errorMsg, setErrorMsg] = useState('');
  const [receipt, setReceipt] = useState<QuickReceipt>();

  useEffect(() => {
    if (!row) return;
    setValue(defaultValueForKind(valueKind, 1));
    setReason('');
    setRunning(false);
    setErrorMsg('');
    setReceipt(undefined);
  }, [row, valueKind]);

  const target = useMemo<WritebackTarget | undefined>(() => {
    if (!row) return undefined;
    return {
      id: sanitizeTargetId(row.tagCode || 'target', new Set()),
      label: row.name || row.tagCode,
      resourceRef: row.resourceRef,
      valueKind,
      defaultValue: value,
      allowOverride: true,
      dataType: row.dataType,
      ...(row.unit ? { unit: row.unit } : {}),
      ...(valueKind === 'uint16-array' || valueKind === 'boolean-array' ? { quantity: 1 } : {}),
    };
  }, [row, valueKind, value]);

  const validationIssue = useMemo(() => (target ? validateWritebackValue(target, value) : 'required'), [target, value]);

  const handleExecute = async () => {
    if (!row || !row.sourceId || !target || validationIssue || running) return;
    setRunning(true);
    setErrorMsg('');
    setReceipt(undefined);
    try {
      const source = await sourceStreamApi.source(row.sourceId);
      const adapter = resolveProtocolAdapter(source);
      const transport = adapter.capabilities.writebackTransport;
      if (!transport) {
        setErrorMsg(t('FlowTagTable.writeUnsupported'));
        return;
      }
      const spec: WritebackSpec = {
        version: 1,
        sourceId: source.id,
        revision: source.configRevision,
        protocol: source.protocol as Protocol,
        transport,
        entryId: 'writeback',
        verifyReadback: protocolSupportsLiveReadback(source.protocol),
        requireConfirm: false,
        requireReason: false,
        targets: [target],
        ...(row.pointAcquisition ? { acquisition: row.pointAcquisition } : {}),
      };
      const baseName = `${row.tagCode} Writeback`.slice(0, 50);
      const uniqueName = `${baseName} ${Date.now().toString(36).slice(-4)}`;
      const program = writebackProgram({ ...initialProgram(), name: uniqueName }, spec);
      const created = await sourceStreamApi.createStream(program);
      const deployed = await sourceStreamApi.deploy(created.id, created.revision, 0);
      const invokeResp = (await sourceStreamApi.invoke(
        deployed.id,
        deployed.activeVersion,
        {
          mode: 'execute',
          ...(reason.trim() ? { reason: reason.trim() } : {}),
          values: { [target.id]: value },
        },
        uuid(),
        spec.entryId
      )) as { result?: { data?: { results?: QuickReceipt[] } }; data?: { results?: QuickReceipt[] } };
      const payload = invokeResp?.result?.data ?? invokeResp?.data;
      const first = payload?.results?.[0];
      if (first) {
        setReceipt(first);
      } else {
        setReceipt({ ok: true, target: value });
      }
      onCompleted();
    } catch (err) {
      const msg =
        err && typeof err === 'object' && 'msg' in err && typeof err.msg === 'string'
          ? err.msg
          : err instanceof Error
            ? err.message
            : t('FlowTagTable.writeFailed');
      setErrorMsg(msg);
    } finally {
      setRunning(false);
    }
  };

  return (
    <ProModal
      open={!!row}
      title={t('FlowTagTable.quickWriteTitle')}
      width={540}
      maskClosable={false}
      fullScreenable={false}
      onCancel={onClose}
      confirmLoading={running}
      okText={t('Writeback.executeAction')}
      cancelText={t('common.close')}
      okButtonProps={{ disabled: !!validationIssue || running || !!receipt?.ok }}
      onOk={handleExecute}
    >
      {row && target && (
        <div className={wbStyles['writeback-root']}>
          <Alert type="info" showIcon message={t('FlowTagTable.quickWriteHint')} />

          <Descriptions size="small" column={2} bordered>
            <Descriptions.Item label={t('TagTable.colCode')}>
              <code>{row.tagCode}</code>
            </Descriptions.Item>
            <Descriptions.Item label={t('SourceStream.source')}>
              <Space size={6}>
                <Tag color="blue" style={{ marginInlineEnd: 0 }}>
                  {row.protocol}
                </Tag>
                <span>{row.sourceName}</span>
              </Space>
            </Descriptions.Item>
            <Descriptions.Item label={t('TagTable.colAddress')} span={2}>
              <code>{row.address}</code>
            </Descriptions.Item>
          </Descriptions>

          <div className={wbStyles['section-card']}>
            <div className={wbStyles.field}>
              <span className={wbStyles['field-label']}>
                {t('Writeback.colTargetValue')}
                {row.unit && <Tag style={{ marginInlineStart: 4 }}>{row.unit}</Tag>}
              </span>
              <WritebackValueField target={target} value={value} disabled={running} onChange={setValue} />
              {validationIssue && (
                <span className={wbStyles['field-error']}>{t(`Writeback.issue.${validationIssue}`)}</span>
              )}
            </div>
            <label className={wbStyles.field}>
              <span className={wbStyles['field-label']}>{t('Writeback.reasonLabel')}</span>
              <Input
                value={reason}
                disabled={running}
                maxLength={256}
                placeholder={t('Writeback.reasonPlaceholder')}
                onChange={(e) => setReason(e.target.value)}
              />
            </label>
          </div>

          {errorMsg && <Alert type="error" showIcon message={t('FlowTagTable.writeFailed')} description={errorMsg} />}

          {receipt && (
            <Alert
              type={receipt.ok ? 'success' : 'error'}
              showIcon
              message={t(receipt.ok ? 'Writeback.receiptSuccess' : 'Writeback.receiptPartialFailed', {
                succeeded: receipt.ok ? 1 : 0,
                failed: receipt.ok ? 0 : 1,
              })}
              description={
                receipt.ok ? (
                  <Space wrap>
                    <span>
                      {t('Writeback.colBefore')}: <code>{formatVal(receipt.before)}</code>
                    </span>
                    <span>→</span>
                    <span>
                      {t('Writeback.colTargetValue')}: <strong>{formatVal(receipt.target)}</strong>
                    </span>
                    {receipt.after !== undefined && (
                      <>
                        <span>→</span>
                        <span>
                          {t('Writeback.colAfter')}: <code>{formatVal(receipt.after)}</code>
                        </span>
                      </>
                    )}
                    {receipt.verified && <Tag color="green">{t('Writeback.verified')}</Tag>}
                  </Space>
                ) : (
                  receipt.error || t('FlowTagTable.writeFailed')
                )
              }
            />
          )}
        </div>
      )}
    </ProModal>
  );
};

export default QuickTagWriteModal;
