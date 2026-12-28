import { useState } from 'react';
import { ChevronDown, ChevronLeft, ChevronRight } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import styles from './stream-readme.module.scss';

export default function ResourceRefs({ label, refs, query = '' }: { label: string; refs: string[]; query?: string }) {
  const hits = query ? refs.filter((ref) => ref.toLowerCase().includes(query)) : [];
  const [open, setOpen] = useState(hits.length > 0);
  const [page, setPage] = useState(1);
  const t = useTranslate('common');
  const size = 8;
  const [search, setSearch] = useState('');
  const term = search.trim().toLowerCase();
  const matches = hits.length ? hits : term ? refs.filter((ref) => ref.toLowerCase().includes(term)) : refs;
  const pages = Math.ceil(matches.length / size);
  const current = Math.min(page, pages || 1);
  return (
    <>
      <button type="button" className={styles.disclosure} aria-expanded={open} onClick={() => setOpen(!open)}>
        {label}
        <b>{hits.length || refs.length}</b>
        <ChevronDown aria-hidden />
      </button>
      {open && (
        <div className={styles.refs}>
          {!hits.length && refs.length > size && (
            <input
              type="search"
              placeholder={t('search')}
              aria-label={t('search')}
              value={search}
              onChange={(event) => {
                setSearch(event.target.value);
                setPage(1);
              }}
            />
          )}
          <div>
            {!matches.length && t('noData')}
            {matches.slice((current - 1) * size, current * size).map((ref, index) => (
              <code key={index}>{ref}</code>
            ))}
          </div>
          {pages > 1 && (
            <nav className={styles.tools} aria-label={label}>
              <button
                type="button"
                aria-label={t('prev_page')}
                disabled={current === 1}
                onClick={() => setPage(current - 1)}
              >
                <ChevronLeft aria-hidden />
              </button>
              {current} / {pages}
              <button
                type="button"
                aria-label={t('next_page')}
                disabled={current === pages}
                onClick={() => setPage(current + 1)}
              >
                <ChevronRight aria-hidden />
              </button>
            </nav>
          )}
        </div>
      )}
    </>
  );
}
