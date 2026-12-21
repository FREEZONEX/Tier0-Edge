import { ChevronRight } from 'lucide-react';
import type { FC } from 'react';
import { Collapse, Input, InputNumber } from 'antd';
import { useTranslate } from '@/hooks';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';

function parseTcpEndpoint(endpoint: string): { host: string; port: number } {
  try {
    const url = new URL(endpoint);
    if (url.protocol === 'tcp:') {
      return { host: url.hostname, port: url.port ? Number(url.port) : 4545 };
    }
  } catch {
    /* Fall back to empty host + standard Open Protocol port. */
  }
  return { host: '', port: 4545 };
}

function formatTcpEndpoint(host: string, port: number): string {
  const cleanHost = host.trim();
  const safePort = Number.isInteger(port) && port >= 1 && port <= 65535 ? port : 4545;
  if (!cleanHost) return `tcp://:${safePort}`;
  const formattedHost = cleanHost.includes(':') && !cleanHost.startsWith('[') ? `[${cleanHost}]` : cleanHost;
  return `tcp://${formattedHost}:${safePort}`;
}

function isValidAsciiControllerName(name: string): boolean {
  if (!name || name.length > 25 || name.trim() !== name) return false;
  for (let i = 0; i < name.length; i += 1) {
    const code = name.charCodeAt(i);
    if (code < 32 || code > 126) return false;
  }
  return true;
}

export function validOpenProtocolConfig(document: SourceDocument): boolean {
  const op = document.openProtocol;
  if (!op) return false;
  const { host, port } = parseTcpEndpoint(document.endpoint);
  if (!host || !Number.isInteger(port) || port < 1 || port > 65535) return false;
  if (!isValidAsciiControllerName(op.controllerName ?? '')) return false;
  if (!Number.isInteger(op.cellId) || op.cellId < 0 || op.cellId > 9999) return false;
  if (!Number.isInteger(op.channelId) || op.channelId < 0 || op.channelId > 99) return false;
  if (op.bufferLimit !== undefined && op.bufferLimit !== 0 && (op.bufferLimit < 64 || op.bufferLimit > 2048))
    return false;
  const start = op.historyStartId ?? 0;
  const end = op.historyEndId ?? 0;
  if (start < 0 || end < 0 || end > 9999999999 || start > end || (start === 0) !== (end === 0)) return false;
  if (start > 0 && end - start >= 10000) return false;
  return true;
}

const OpenProtocolSourceFields: FC<{
  document: SourceDocument;
  readOnly?: boolean;
  change: (patch: Partial<SourceDocument>) => void;
}> = ({ document, readOnly = false, change }) => {
  const t = useTranslate();
  const op = document.openProtocol ?? { controllerName: '', cellId: 1, channelId: 1 };
  const { host, port } = parseTcpEndpoint(document.endpoint);

  const updateOp = (patch: Partial<NonNullable<SourceDocument['openProtocol']>>) =>
    change({ openProtocol: { ...op, ...patch } });

  return (
    <>
      <label className={styles.field}>
        <span>{t('SourceStream.openProtocol.host')}</span>
        <Input
          value={host}
          placeholder="192.168.1.50"
          readOnly={readOnly}
          onChange={(event) => change({ endpoint: formatTcpEndpoint(event.target.value, port) })}
        />
      </label>
      <label className={styles.field}>
        <span>{t('SourceStream.openProtocol.port')}</span>
        <InputNumber
          min={1}
          max={65535}
          precision={0}
          value={port}
          disabled={readOnly}
          onChange={(nextPort) => nextPort !== null && change({ endpoint: formatTcpEndpoint(host, nextPort) })}
        />
      </label>
      <label className={styles.field}>
        <span>{t('SourceStream.openProtocol.controllerName')}</span>
        <Input
          value={op.controllerName ?? ''}
          placeholder="PF6000-Line1"
          maxLength={25}
          readOnly={readOnly}
          onChange={(event) => updateOp({ controllerName: event.target.value })}
        />
      </label>
      <label className={styles.field}>
        <span>{t('SourceStream.openProtocol.cellId')}</span>
        <InputNumber
          min={0}
          max={9999}
          precision={0}
          value={op.cellId ?? 1}
          disabled={readOnly}
          onChange={(cellId) => cellId !== null && updateOp({ cellId })}
        />
      </label>
      <label className={styles.field}>
        <span>{t('SourceStream.openProtocol.channelId')}</span>
        <InputNumber
          min={0}
          max={99}
          precision={0}
          value={op.channelId ?? 1}
          disabled={readOnly}
          onChange={(channelId) => channelId !== null && updateOp({ channelId })}
        />
      </label>
      <div className={styles['full-width']}>
        <Collapse
          expandIcon={({ isActive }) => (
            <ChevronRight size={16} aria-hidden style={{ transform: isActive ? 'rotate(90deg)' : undefined }} />
          )}
          ghost
          className={styles['config-advanced']}
          items={[
            {
              key: 'history',
              label: t('SourceStream.openProtocol.historyAndBuffer'),
              children: (
                <div className={styles.editor}>
                  <label className={styles.field}>
                    <span>{t('SourceStream.openProtocol.bufferLimit')}</span>
                    <InputNumber
                      min={64}
                      max={2048}
                      precision={0}
                      placeholder="512"
                      value={op.bufferLimit || null}
                      disabled={readOnly}
                      onChange={(bufferLimit) => updateOp({ bufferLimit: bufferLimit ?? undefined })}
                    />
                  </label>
                  <label className={styles.field}>
                    <span>{t('SourceStream.openProtocol.historyStartId')}</span>
                    <InputNumber
                      min={0}
                      max={9999999999}
                      precision={0}
                      placeholder="0"
                      value={op.historyStartId ?? null}
                      disabled={readOnly}
                      onChange={(historyStartId) =>
                        updateOp({ historyStartId: historyStartId && historyStartId > 0 ? historyStartId : undefined })
                      }
                    />
                  </label>
                  <label className={styles.field}>
                    <span>{t('SourceStream.openProtocol.historyEndId')}</span>
                    <InputNumber
                      min={0}
                      max={9999999999}
                      precision={0}
                      placeholder="0"
                      value={op.historyEndId ?? null}
                      disabled={readOnly}
                      onChange={(historyEndId) =>
                        updateOp({ historyEndId: historyEndId && historyEndId > 0 ? historyEndId : undefined })
                      }
                    />
                  </label>
                </div>
              ),
            },
          ]}
        />
      </div>
    </>
  );
};

export default OpenProtocolSourceFields;
