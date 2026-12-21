import { useTranslate } from '@/hooks';
import styles from './index.module.scss';

export default function RunErrorLabel({ code, message }: { code?: string; message?: string }) {
  const t = useTranslate();
  if (!code) return <>{message || '—'}</>;
  const httpStatus = /^SOURCE_HTTP_([345]\d\d)$/.exec(code);
  const label = httpStatus
    ? t('SourceStream.runError.http', { status: httpStatus[1] })
    : t(`SourceStream.runError.${code}`, {}, message || code);
  return (
    <span className={styles['run-error-label']}>
      {label !== code && <span>{label}</span>}
      <code>{code}</code>
    </span>
  );
}
