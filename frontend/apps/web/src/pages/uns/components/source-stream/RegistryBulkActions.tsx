import { type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useEffect, useRef, useState } from 'react';
import { Alert, Button, Modal, Space, Spin, Typography } from 'antd';
import { useTranslate } from '@/hooks';
import { sourceRequestErrorMessage } from './configuration-error';
import type { LifecycleAction, PreparedLifecycleAction } from './registry-lifecycle';
import styles from './registry.module.scss';

type Row = { id: RuntimeInt64; name: string; revision: RuntimeInt64 };
type Outcome = 'succeeded' | 'pending' | 'skipped' | 'failed';
type Result<T> = { row: T; outcome: Outcome; message?: string };
type Plan<T> = {
  label: string;
  hint?: string;
  total: number;
  ready: { row: T; prepared: PreparedLifecycleAction }[];
  excluded: Result<T>[];
};

const prefix = 'fleet.resourceBulk';

export function useRegistrySelection<T extends Row>(rows: T[], disabled: boolean) {
  const [selectedIds, setSelectedIds] = useState<RuntimeInt64[]>([]);
  const selected = rows.filter((row) => selectedIds.includes(row.id));
  return {
    selected,
    clear: () => setSelectedIds([]),
    checkboxes: {
      ids: selectedIds,
      disabled,
      onChange: setSelectedIds,
    },
  };
}

export default function RegistryBulkActions<T extends Row>({
  actions,
  selected,
  disabled,
  onClear,
  onRefresh,
}: {
  actions: LifecycleAction<T>[];
  selected: T[];
  disabled: boolean;
  onClear: () => void;
  onRefresh: () => void;
}) {
  const t = useTranslate();
  const bulkText = useTranslate(prefix);
  const [plan, setPlan] = useState<Plan<T>>();
  const [preparing, setPreparing] = useState(false);
  const [applying, setApplying] = useState(false);
  const [results, setResults] = useState<Result<T>[]>([]);
  const preview = useRef<AbortController>();
  const requestInFlight = useRef(false);
  const currentSelection = useRef(selected);
  useEffect(() => {
    currentSelection.current = selected;
  }, [selected]);
  useEffect(
    () => () => {
      preview.current?.abort();
      currentSelection.current = [];
    },
    []
  );

  const errorMessage = (error: unknown) => {
    if (error && typeof error === 'object') {
      const fault = 'error' in error && error.error;
      if (
        ('code' in error && error.code === 409) ||
        (fault && typeof fault === 'object' && 'code' in fault && fault.code === 'VERSION_CONFLICT')
      )
        return bulkText('changed');
    }
    return sourceRequestErrorMessage(error, t, `${prefix}.failed`);
  };

  const prepare = async (action: LifecycleAction<T>) => {
    if (requestInFlight.current || preview.current || disabled || selected.length === 0) return;
    const controller = new AbortController();
    preview.current = controller;
    setPreparing(true);
    const next: Plan<T> = { label: action.label, hint: action.hint, total: selected.length, ready: [], excluded: [] };
    setPlan(next);
    const entries = await Promise.all(
      selected.map(async (row) => {
        const skip = action.skip(row);
        if (skip) return { row, outcome: 'skipped' as const, message: t(skip) };
        try {
          return { row, prepared: await action.prepare(row, controller.signal) };
        } catch (error) {
          return { row, outcome: 'failed' as const, message: errorMessage(error) };
        }
      })
    );
    if (controller.signal.aborted) return;
    setPlan({
      ...next,
      ready: entries.flatMap((entry) => (entry.prepared ? [{ row: entry.row, prepared: entry.prepared }] : [])),
      excluded: entries.flatMap((entry) =>
        entry.outcome ? [{ row: entry.row, outcome: entry.outcome, message: entry.message }] : []
      ),
    });
    preview.current = undefined;
    setPreparing(false);
  };

  const close = () => {
    if (requestInFlight.current) return;
    preview.current?.abort();
    preview.current = undefined;
    setPreparing(false);
    setPlan(undefined);
  };

  const apply = async () => {
    if (requestInFlight.current || preparing || disabled || !plan?.ready.length) return;
    requestInFlight.current = true;
    setApplying(true);
    const next = [...plan.excluded];
    for (const { row, prepared } of plan.ready) {
      if (!currentSelection.current.some((current) => current.id === row.id && current.revision === row.revision)) {
        next.push({ row, outcome: 'skipped', message: bulkText('changed') });
        continue;
      }
      try {
        next.push({ row, outcome: await prepared.apply() });
      } catch (error) {
        next.push({ row, outcome: 'failed', message: errorMessage(error) });
      }
    }
    requestInFlight.current = false;
    setApplying(false);
    setPlan(undefined);
    setResults(next);
    onClear();
    onRefresh();
  };

  const counts = { succeeded: 0, pending: 0, skipped: 0, failed: 0 };
  results.forEach(({ outcome }) => counts[outcome]++);
  const details = results.filter(({ message }) => message);
  const resultDetails = (entries: Result<T>[]) => (
    <ul className={styles.bulkDetails}>
      {entries.map(({ row, outcome, message }) => (
        <li key={row.id}>
          <strong>{row.name}</strong> · {outcome === 'skipped' ? bulkText('skip') : t('common.failed')} · {message}
        </li>
      ))}
    </ul>
  );

  if (!selected.length && !results.length && !plan) return null;

  return (
    <div className={styles.bulkActions}>
      {!!selected.length && (
        <Space wrap>
          <span aria-live="polite">{bulkText('selected', { count: selected.length })}</span>
          {actions.map((action) => (
            <Button
              key={action.label}
              disabled={disabled || !!plan || !selected.length}
              onClick={() => void prepare(action)}
            >
              {t(action.label)}
            </Button>
          ))}
          {selected.length > 0 && (
            <Button type="link" disabled={!!plan} onClick={onClear}>
              {t('common.clear')}
            </Button>
          )}
        </Space>
      )}
      {results.length > 0 && (
        <Alert
          showIcon
          closable
          onClose={() => setResults([])}
          type={counts.failed || counts.skipped ? 'warning' : counts.pending ? 'info' : 'success'}
          message={bulkText('result', counts)}
          description={details.length > 0 ? resultDetails(details) : undefined}
        />
      )}
      <Modal
        open={!!plan}
        centered
        width={560}
        title={plan && t(plan.label)}
        onCancel={close}
        onOk={() => void apply()}
        okText={t('common.confirm')}
        cancelText={t('common.cancel')}
        confirmLoading={applying}
        closable={!applying}
        maskClosable={false}
        cancelButtonProps={{ disabled: applying }}
        okButtonProps={{ disabled: preparing || disabled || !plan?.ready.length }}
      >
        {preparing ? (
          <Spin />
        ) : plan ? (
          <>
            <Typography.Paragraph>
              {bulkText('confirm', { ready: plan.ready.length, selected: plan.total })}
            </Typography.Paragraph>
            {plan.hint && <Typography.Paragraph>{t(plan.hint)}</Typography.Paragraph>}
            <div className={styles.bulkPlan}>
              {plan.ready.length > 0 && (
                <ul className={styles.bulkDetails}>
                  {plan.ready.map(({ row, prepared }) => (
                    <li key={row.id}>
                      <strong>{row.name}</strong>
                      {prepared.details && ` · ${bulkText('sourceImpact', prepared.details)}`}
                    </li>
                  ))}
                </ul>
              )}
              {plan.excluded.length > 0 && resultDetails(plan.excluded)}
            </div>
          </>
        ) : null}
      </Modal>
    </div>
  );
}
