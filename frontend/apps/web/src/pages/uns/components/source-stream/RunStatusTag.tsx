import { Tag } from 'antd';
import { useTranslate } from '@/hooks';

const colors: Record<string, string> = {
  succeeded: 'success',
  failed: 'error',
  'acquisition-failed': 'error',
  'partial-failure': 'error',
  rejected: 'error',
  unknown: 'warning',
  'result-unknown': 'warning',
  localAccepted: 'warning',
  pending: 'processing',
  processing: 'processing',
  accepted: 'processing',
  computed: 'processing',
  partial: 'processing',
};

export function runStatusKey(status: string) {
  if (status === 'acquisition-failed') return 'SourceStream.diag.acquisitionIssue';
  if (status === 'localAccepted') return 'SourceStream.trace.localAccepted';
  return `SourceStream.status.${status === 'unknown' ? 'result-unknown' : status}`;
}

export default function RunStatusTag({ status }: { status?: string }) {
  const t = useTranslate();
  if (!status) return <>—</>;
  return <Tag color={colors[status]}>{t(runStatusKey(status), {}, status)}</Tag>;
}
