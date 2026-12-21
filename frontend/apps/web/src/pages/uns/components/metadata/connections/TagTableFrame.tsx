import type { ReactNode } from 'react';
import { Input, Pagination } from 'antd';
import { Search } from 'lucide-react';
import styles from './graph.module.scss';

export function TagTableSearch({
  label,
  value,
  onChange,
  maxLength,
}: {
  label: string;
  value: string;
  onChange: (value: string) => void;
  maxLength?: number;
}) {
  return (
    <Input
      allowClear
      className={styles.tagSearchInput}
      prefix={<Search size={14} />}
      aria-label={label}
      placeholder={label}
      value={value}
      maxLength={maxLength}
      onChange={(e) => onChange(e.target.value)}
    />
  );
}

export default function TagTableFrame({
  label,
  children,
  summary,
  page,
  pageSize,
  total,
  simple,
  onPageChange,
}: {
  label: string;
  children: ReactNode;
  summary: string;
  page: number;
  pageSize: number;
  total: number;
  simple?: boolean;
  onPageChange: (page: number, size: number) => void;
}) {
  return (
    <section className={styles.tagTableCard} aria-label={label}>
      {children}
      {total > 0 && (
        <div className={styles.tagTableFooter}>
          <span className={styles.tagFooterSummary}>{summary}</span>
          <Pagination
            size="small"
            simple={simple}
            current={page}
            pageSize={pageSize}
            total={total}
            showSizeChanger
            pageSizeOptions={[20, 50, 100]}
            onChange={onPageChange}
          />
        </div>
      )}
    </section>
  );
}
