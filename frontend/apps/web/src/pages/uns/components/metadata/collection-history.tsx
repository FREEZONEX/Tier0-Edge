import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  App,
  Button,
  Empty,
  Input,
  Modal,
  Pagination,
  Segmented,
  Select,
  Space,
  Spin,
  Table,
  Tag,
  type TableColumnsType,
} from 'antd';
import { Renew, Reset } from '@carbon/icons-react';
import {
  unsV2Api,
  type MetadataDiff,
  type MetadataRevisionDiffResp,
  type MetadataRevisionItem,
  type SchemaFieldChange,
} from '@/apis/core-api/uns-v2';
import { getAuditLogPage, type AuditLogItem } from '@/apis/core-api/audit-log';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { AuditChanges } from '@/pages/audit-log/AuditChanges';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import { displayTime, displayValue } from './data-values';
import styles from './collection-detail.module.scss';

const ACTION_COLOR: Record<string, string> = {
  create: 'success',
  update: 'processing',
  schema_replace: 'blue',
  rollback: 'warning',
  archive: 'error',
  restore: 'cyan',
  backfill: 'default',
};

const ACTION_LABEL_KEY: Record<string, string> = {
  create: 'NamespaceView.actionCreate',
  update: 'NamespaceView.actionUpdate',
  schema_replace: 'NamespaceView.actionSchemaReplace',
  rollback: 'NamespaceView.actionRollback',
  archive: 'NamespaceView.actionArchive',
  restore: 'NamespaceView.actionRestore',
  backfill: 'NamespaceView.actionBackfill',
};

const AUDIT_BIZ_COLOR: Record<string, string> = {
  Create: 'success',
  Update: 'processing',
  Replace: 'blue',
  Rollback: 'warning',
  MoveToRecycleBin: 'error',
  Delete: 'error',
  Restore: 'cyan',
};

function SchemaDiffTable({ title, changes }: { title: string; changes: SchemaFieldChange[] }) {
  const t = useTranslate();
  if (!changes.length) return null;
  const changeColor = (c: SchemaFieldChange['change']) =>
    c === 'added' ? 'success' : c === 'removed' ? 'error' : 'warning';
  const changeLabel = (c: SchemaFieldChange['change']) =>
    t(
      c === 'added'
        ? 'NamespaceView.schemaAdded'
        : c === 'removed'
          ? 'NamespaceView.schemaRemoved'
          : 'NamespaceView.schemaModified'
    );
  const describe = (type?: string, required?: boolean, unit?: string, titleText?: string) => {
    if (!type && !unit && !titleText) return '—';
    const parts = [type || ''];
    if (required) parts.push('required');
    if (unit) parts.push(`unit=${unit}`);
    if (titleText) parts.push(`title=${titleText}`);
    return parts.filter(Boolean).join(' · ');
  };
  return (
    <div style={{ marginTop: 12 }}>
      <div style={{ fontWeight: 600, marginBottom: 6 }}>{title}</div>
      <Table<SchemaFieldChange>
        size="small"
        rowKey={(row) => `${row.change}:${row.field}`}
        pagination={false}
        dataSource={changes}
        columns={[
          { title: t('UnsMeta.field'), dataIndex: 'field', width: 160 },
          {
            title: t('NamespaceView.action'),
            dataIndex: 'change',
            width: 90,
            render: (c: SchemaFieldChange['change']) => <Tag color={changeColor(c)}>{changeLabel(c)}</Tag>,
          },
          {
            title: t('auditLog.before'),
            render: (_, r) => describe(r.beforeType, r.beforeRequired, r.beforeUnit, r.beforeTitle),
          },
          {
            title: t('auditLog.after'),
            render: (_, r) => describe(r.afterType, r.afterRequired, r.afterUnit, r.afterTitle),
          },
        ]}
      />
    </div>
  );
}

function RevisionDiffContent({ diff }: { diff: MetadataDiff }) {
  const t = useTranslate();
  const hasAny =
    (diff.fieldChanges?.length ?? 0) > 0 ||
    (diff.recordSchemaChanges?.length ?? 0) > 0 ||
    (diff.sampleSchemaChanges?.length ?? 0) > 0 ||
    (diff.indexChanges?.length ?? 0) > 0 ||
    diff.semanticsChanged ||
    diff.fieldsChanged;
  if (!hasAny) {
    return <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('NamespaceView.noChanges')} />;
  }
  return (
    <div>
      {(diff.fieldChanges?.length ?? 0) > 0 && (
        <div style={{ marginTop: 8 }}>
          <div style={{ fontWeight: 600, marginBottom: 6 }}>{t('NamespaceView.basicChanges')}</div>
          <Table
            size="small"
            rowKey="field"
            pagination={false}
            dataSource={diff.fieldChanges}
            columns={[
              { title: t('UnsMeta.field'), dataIndex: 'field', width: 160 },
              { title: t('auditLog.before'), dataIndex: 'before', render: displayValue },
              { title: t('auditLog.after'), dataIndex: 'after', render: displayValue },
            ]}
          />
        </div>
      )}
      <SchemaDiffTable title={t('NamespaceView.recordSchemaChanges')} changes={diff.recordSchemaChanges ?? []} />
      <SchemaDiffTable title={t('NamespaceView.sampleSchemaChanges')} changes={diff.sampleSchemaChanges ?? []} />
      {(diff.indexChanges?.length ?? 0) > 0 && (
        <div style={{ marginTop: 12 }}>
          <div style={{ fontWeight: 600, marginBottom: 6 }}>{t('NamespaceView.indexChanges')}</div>
          <Space wrap>
            {diff.indexChanges!.map((item, idx) => (
              <Tag key={`${item.change}-${idx}`} color={item.change === 'added' ? 'success' : 'error'}>
                {item.change === 'added' ? '+' : '-'} {item.spec}
              </Tag>
            ))}
          </Space>
        </div>
      )}
    </div>
  );
}

export default function CollectionHistory({
  collection,
  canEdit,
  onRolledBack,
}: {
  collection: UnsMetadata;
  canEdit: boolean;
  onRolledBack: () => void;
}) {
  const t = useTranslate();
  const { message } = App.useApp();
  const [section, setSection] = useState<'revisions' | 'audit'>('revisions');

  // Revision history state
  const [revPage, setRevPage] = useState(1);
  const [revSize, setRevSize] = useState(20);
  const [revRefresh, setRevRefresh] = useState(0);
  const [revState, setRevState] = useState<{
    key: string;
    items: MetadataRevisionItem[];
    total: number;
    error: boolean;
  }>();
  const revKey = `${collection.id}:${revPage}:${revSize}:${revRefresh}`;
  const revLoading = section === 'revisions' && revState?.key !== revKey;
  const revisions = revState?.key === revKey ? revState.items : [];
  const revTotal = revState?.key === revKey ? revState.total : 0;
  const revError = revState?.key === revKey ? revState.error : false;

  // Diff modal state
  const [diffTarget, setDiffTarget] = useState<{ from: number; to: number }>();
  const [diffState, setDiffState] = useState<{
    key: string;
    data?: MetadataRevisionDiffResp;
    error?: boolean;
  }>();
  const diffKey = diffTarget ? `${collection.id}:${diffTarget.from}:${diffTarget.to}` : '';
  const diffLoading = !!diffTarget && diffState?.key !== diffKey;
  const diffData = diffTarget && diffState?.key === diffKey ? diffState.data : undefined;
  const diffError = !!diffTarget && diffState?.key === diffKey && !!diffState.error;

  // Rollback modal state
  const [rollbackItem, setRollbackItem] = useState<MetadataRevisionItem>();
  const [rollbackReason, setRollbackReason] = useState('');
  const [rollingBack, setRollingBack] = useState(false);

  // Audit logs state
  const [auditPage, setAuditPage] = useState(1);
  const [auditSize, setAuditSize] = useState(20);
  const [auditRefresh, setAuditRefresh] = useState(0);
  const [auditState, setAuditState] = useState<{
    key: string;
    items: AuditLogItem[];
    total: number;
    denied: boolean;
  }>();
  const auditKey = `${collection.id}:${auditPage}:${auditSize}:${auditRefresh}`;
  const auditLoading = section === 'audit' && auditState?.key !== auditKey;
  const auditItems = auditState?.key === auditKey ? auditState.items : [];
  const auditTotal = auditState?.key === auditKey ? auditState.total : 0;
  const auditDenied = auditState?.key === auditKey ? auditState.denied : false;

  const reloadRevisions = useCallback((resetPage = false) => {
    if (resetPage) setRevPage(1);
    setRevRefresh((v) => v + 1);
  }, []);

  const reloadAuditLogs = useCallback(() => {
    setAuditRefresh((v) => v + 1);
  }, []);

  useEffect(() => {
    if (section !== 'revisions') return;
    const controller = new AbortController();
    unsV2Api
      .metadataRevisionsList({ kind: 'collection', id: collection.id, page: revPage, size: revSize }, controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setRevState({ key: revKey, items: res.items || [], total: res.total || 0, error: false });
        }
      })
      .catch(() => {
        if (!controller.signal.aborted) {
          setRevState({ key: revKey, items: [], total: 0, error: true });
        }
      });
    return () => controller.abort();
  }, [section, collection.id, revPage, revSize, revKey]);

  useEffect(() => {
    if (section !== 'audit') return;
    let active = true;
    getAuditLogPage({
      pageNo: auditPage,
      pageSize: auditSize,
      resType: 'UNS',
      resId: collection.id,
    })
      .then((res) => {
        if (active) {
          setAuditState({ key: auditKey, items: res?.data || [], total: res?.total || 0, denied: false });
        }
      })
      .catch(() => {
        if (active) {
          setAuditState({ key: auditKey, items: [], total: 0, denied: true });
        }
      });
    return () => {
      active = false;
    };
  }, [section, collection.id, auditPage, auditSize, auditKey]);

  useEffect(() => {
    if (!diffTarget) return;
    const controller = new AbortController();
    unsV2Api
      .metadataRevisionsDiff(
        { kind: 'collection', id: collection.id, fromRevision: diffTarget.from, toRevision: diffTarget.to },
        controller.signal
      )
      .then((res) => {
        if (!controller.signal.aborted) setDiffState({ key: diffKey, data: res });
      })
      .catch(() => {
        if (!controller.signal.aborted) setDiffState({ key: diffKey, error: true });
      });
    return () => controller.abort();
  }, [collection.id, diffTarget, diffKey]);

  const revisionOptions = revisions.map((item) => ({
    value: item.revision,
    label: `v${item.revision}`,
  }));

  const revisionColumns: TableColumnsType<MetadataRevisionItem> = [
    {
      key: 'revision',
      title: t('NamespaceView.revision'),
      width: 120,
      render: (_, row) => (
        <Space size={6}>
          <strong>v{row.revision}</strong>
          {row.revision === collection.revision && <Tag color="green">{t('NamespaceView.currentRevision')}</Tag>}
        </Space>
      ),
    },
    {
      key: 'action',
      title: t('NamespaceView.action'),
      width: 120,
      render: (_, row) => (
        <Tag color={ACTION_COLOR[row.action] || 'default'}>{t(ACTION_LABEL_KEY[row.action] || row.action)}</Tag>
      ),
    },
    {
      key: 'operator',
      title: t('NamespaceView.operator'),
      width: 140,
      render: (_, row) => row.operatorName || row.operatorId || '—',
    },
    {
      key: 'summary',
      title: t('NamespaceView.changeSummary'),
      render: (_, row) => {
        const fields = row.summary?.changedFields ?? [];
        return (
          <Space direction="vertical" size={2}>
            <Space size={4} wrap>
              {row.summary?.rolledBackFrom && row.summary?.rolledBackTo ? (
                <Tag color="warning">
                  {t('NamespaceView.rolledBackFromTo', {
                    from: row.summary.rolledBackFrom,
                    to: row.summary.rolledBackTo,
                  })}
                </Tag>
              ) : null}
              {fields.length > 0
                ? fields.map((f) => <Tag key={f}>{f}</Tag>)
                : row.action === 'create'
                  ? t('NamespaceView.actionCreate')
                  : row.action === 'backfill'
                    ? t('NamespaceView.actionBackfill')
                    : '—'}
            </Space>
            {row.changeReason && <small style={{ opacity: 0.72 }}>{row.changeReason}</small>}
          </Space>
        );
      },
    },
    {
      key: 'createdAt',
      title: t('UnsUi.createdAt'),
      width: 190,
      render: (_, row) => displayTime(row.createdAt),
    },
    {
      key: 'ops',
      title: t('common.operation'),
      width: 180,
      render: (_, row) => {
        const prev = revisions.find((item) => item.revision < row.revision);
        return (
          <Space size={4}>
            <Button
              type="link"
              size="small"
              onClick={() =>
                setDiffTarget({
                  from: prev ? prev.revision : row.revision,
                  to: row.revision,
                })
              }
            >
              {t('common.view')}
            </Button>
            {canEdit && row.revision !== collection.revision && !row.synthesized && (
              <Button
                type="link"
                size="small"
                icon={<Reset size={13} />}
                onClick={() => {
                  setRollbackItem(row);
                  setRollbackReason('');
                }}
              >
                {t('NamespaceView.rollback')}
              </Button>
            )}
          </Space>
        );
      },
    },
  ];

  const auditColumns: TableColumnsType<AuditLogItem> = [
    {
      key: 'createdAt',
      title: t('UnsUi.createdAt'),
      width: 190,
      render: (_, row) => displayTime(row.createdAt),
    },
    {
      key: 'operator',
      title: t('NamespaceView.operator'),
      width: 140,
      render: (_, row) => row.operatorName || row.operatorId || '—',
    },
    {
      key: 'businessType',
      title: t('NamespaceView.action'),
      width: 130,
      render: (_, row) => <Tag color={AUDIT_BIZ_COLOR[row.businessType] || 'default'}>{row.businessType}</Tag>,
    },
    {
      key: 'result',
      title: t('auditLog.result'),
      width: 100,
      render: (_, row) => (
        <Tag color={row.result === 'success' ? 'success' : row.result === 'failed' ? 'error' : 'processing'}>
          {row.result || row.code}
        </Tag>
      ),
    },
    {
      key: 'ip',
      title: 'IP',
      dataIndex: 'ip',
      width: 130,
      render: (ip?: string) => ip || '—',
    },
  ];

  return (
    <div className={styles.records}>
      <div className={styles.query}>
        <Segmented
          value={section}
          onChange={(val) => setSection(val as 'revisions' | 'audit')}
          options={[
            { label: t('NamespaceView.revisions'), value: 'revisions' },
            { label: t('NamespaceView.auditLogs'), value: 'audit' },
          ]}
        />
        <Button
          type="text"
          aria-label={t('common.refresh')}
          icon={<Renew size={16} />}
          onClick={() => (section === 'revisions' ? reloadRevisions() : reloadAuditLogs())}
        />
      </div>

      {section === 'revisions' ? (
        revError ? (
          <Alert
            type="error"
            message={t('UnsMeta.loadFailed')}
            action={<Button onClick={() => reloadRevisions()}>{t('UnsMeta.retry')}</Button>}
          />
        ) : (
          <>
            <div className={styles.table}>
              <Table<MetadataRevisionItem>
                size="small"
                rowKey="revision"
                loading={revLoading}
                dataSource={revisions}
                columns={revisionColumns}
                pagination={false}
                scroll={{ x: 860 }}
              />
            </div>
            {revTotal > revSize && (
              <Pagination
                size="small"
                align="end"
                current={revPage}
                pageSize={revSize}
                total={revTotal}
                onChange={(page, size) => {
                  setRevPage(page);
                  setRevSize(size);
                }}
              />
            )}
          </>
        )
      ) : auditDenied ? (
        <Alert type="info" showIcon message={t('NamespaceView.auditNoPermission')} />
      ) : (
        <>
          <div className={styles.table}>
            <Table<AuditLogItem>
              size="small"
              rowKey="id"
              loading={auditLoading}
              dataSource={auditItems}
              columns={auditColumns}
              pagination={false}
              scroll={{ x: 720 }}
              expandable={{
                expandedRowRender: (row) => (
                  <div>
                    <AuditChanges detail={row} />
                    <details style={{ marginTop: 8 }}>
                      <summary>{t('UnsMeta.rawData')}</summary>
                      <pre className={styles.json}>{row.detailJson || '{}'}</pre>
                    </details>
                  </div>
                ),
              }}
            />
          </div>
          {auditTotal > auditSize && (
            <Pagination
              size="small"
              align="end"
              current={auditPage}
              pageSize={auditSize}
              total={auditTotal}
              onChange={(page, size) => {
                setAuditPage(page);
                setAuditSize(size);
              }}
            />
          )}
        </>
      )}

      <Modal
        open={!!diffTarget}
        width={820}
        footer={null}
        title={
          diffTarget ? `${collection.data.name} · v${diffTarget.from} → v${diffTarget.to}` : t('NamespaceView.compare')
        }
        onCancel={() => setDiffTarget(undefined)}
      >
        {diffTarget && (
          <Space style={{ marginBottom: 12 }} wrap>
            <span>{t('NamespaceView.compareWith')}:</span>
            <Select
              size="small"
              style={{ width: 100 }}
              value={diffTarget.from}
              options={revisionOptions}
              onChange={(from) => setDiffTarget({ ...diffTarget, from })}
            />
            <span>→</span>
            <Select
              size="small"
              style={{ width: 100 }}
              value={diffTarget.to}
              options={revisionOptions}
              onChange={(to) => setDiffTarget({ ...diffTarget, to })}
            />
          </Space>
        )}
        <Spin spinning={diffLoading}>
          {diffError ? (
            <Alert type="error" message={t('UnsMeta.loadFailed')} />
          ) : diffData ? (
            <>
              <RevisionDiffContent diff={diffData.diff} />
              <details style={{ marginTop: 16 }}>
                <summary>{t('NamespaceView.rawSnapshot')}</summary>
                <pre className={styles.json}>
                  {JSON.stringify(
                    {
                      [`v${diffData.fromRevision}`]: diffData.fromDocument,
                      [`v${diffData.toRevision}`]: diffData.toDocument,
                    },
                    null,
                    2
                  )}
                </pre>
              </details>
            </>
          ) : null}
        </Spin>
      </Modal>

      <Modal
        open={!!rollbackItem}
        title={t('NamespaceView.rollbackConfirmTitle')}
        confirmLoading={rollingBack}
        onCancel={() => !rollingBack && setRollbackItem(undefined)}
        onOk={async () => {
          if (!rollbackItem || rollingBack) return;
          setRollingBack(true);
          try {
            const res = await unsV2Api.metadataRevisionsRollback({
              kind: 'collection',
              id: collection.id,
              targetRevision: rollbackItem.revision,
              expectedRevision: collection.revision,
              changeReason: rollbackReason.trim() || undefined,
            });
            message.success(
              t('NamespaceView.rollbackSuccess', {
                target: rollbackItem.revision,
                revision: res.meta?.revision ?? collection.revision + 1,
              })
            );
            setRollbackItem(undefined);
            setRollbackReason('');
            onRolledBack();
            reloadRevisions(true);
          } catch {
            // Request interceptor surfaces structured backend error message.
          } finally {
            setRollingBack(false);
          }
        }}
      >
        {rollbackItem && (
          <Space direction="vertical" style={{ width: '100%' }} size={12}>
            <Alert
              type="warning"
              showIcon
              message={t('NamespaceView.rollbackConfirmDesc', {
                from: collection.revision,
                to: rollbackItem.revision,
              })}
            />
            <div>
              <div style={{ marginBottom: 4 }}>{t('NamespaceView.changeReason')}</div>
              <Input.TextArea
                rows={3}
                maxLength={MAX_LENGTHS.description}
                showCount
                placeholder={t('NamespaceView.changeReasonPlaceholder')}
                value={rollbackReason}
                onChange={(e) => setRollbackReason(e.target.value)}
              />
            </div>
          </Space>
        )}
      </Modal>
    </div>
  );
}
