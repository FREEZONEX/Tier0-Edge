import { useCallback, useEffect, useRef, useState, type MouseEvent } from 'react';
import { Alert, App, Button, Dropdown, Space, Spin } from 'antd';
import { AppWindow, ChevronLeft, ChevronRight, Ellipsis, History, Star } from 'lucide-react';
import { Link, useNavigate } from 'react-router';
import dayjs from 'dayjs';
import relativeTime from 'dayjs/plugin/relativeTime';
import {
  getAppWork,
  updateAppWork,
  type AppWorkAction,
  type AppWorkItem,
  type AppWorkPage,
  type AppWorkView,
} from '@/apis/core-api/home';
import ComEmpty from '@/components/com-empty';
import { useActivate } from '@/contexts/tabs-lifecycle-context';
import { useTranslate } from '@/hooks';
import styles from './index.module.scss';

dayjs.extend(relativeTime);
const appPath = (id: string) => `/app?appId=${encodeURIComponent(id)}`;

export default function RecentWork() {
  const t = useTranslate();
  const { message } = App.useApp();
  const navigate = useNavigate();
  const [view, setView] = useState<AppWorkView>('recent');
  const [page, setPage] = useState(1);
  const [response, setResponse] = useState<{ key: string; data?: AppWorkPage }>();
  const [revision, setRevision] = useState(0);
  const key = `${view}:${page}:${revision}`;
  const result = response?.key === key ? response.data : undefined;
  const failed = response?.key === key && !response.data;
  const refresh = useCallback(() => setRevision((value) => value + 1), []);
  const pending = useRef(new Set<string>());
  useActivate(refresh);
  useEffect(() => {
    let active = true;
    getAppWork(view, page)
      .then((data) => {
        if (!active) return;
        const lastPage = Math.max(1, Math.ceil(data.total / data.size));
        if (page > lastPage) setPage(lastPage);
        else setResponse({ key, data });
      })
      .catch(() => {
        if (active) setResponse({ key });
      });
    return () => {
      active = false;
    };
  }, [view, page, key]);

  const changeView = (next: AppWorkView) => {
    setView(next);
    setPage(1);
  };
  const change = async (id: string, action: AppWorkAction) => {
    if (pending.current.has(id)) return;
    pending.current.add(id);
    try {
      await updateAppWork(id, action);
      refresh();
    } catch {
      void message.error(t('home.workUpdateFailed'));
    } finally {
      pending.current.delete(id);
    }
  };
  const open = async (event: MouseEvent<HTMLAnchorElement>, item: AppWorkItem) => {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    try {
      await updateAppWork(item.appId, 'visit');
    } catch (error) {
      if ([403, 404].includes(Number((error as { code?: number })?.code))) {
        void message.info(t('home.workUnavailable'));
        refresh();
        return;
      }
    }
    navigate(appPath(item.appId));
  };
  return (
    <section className={styles['recent-panel']} aria-label={t('home.recentWork')}>
      <div className={styles['work-toolbar']}>
        <Space>
          <Button aria-pressed={view === 'recent'} icon={<History size={16} />} onClick={() => changeView('recent')}>
            {t('home.recentWork')}
          </Button>
          <Button aria-pressed={view === 'favorite'} icon={<Star size={16} />} onClick={() => changeView('favorite')}>
            {t('home.workFavorites')}
          </Button>
        </Space>
        {!!result?.items.length && (
          <Space>
            <Button
              aria-label={t('home.workPrevious')}
              icon={<ChevronLeft size={16} />}
              disabled={page === 1}
              onClick={() => setPage(page - 1)}
            />
            <Button
              aria-label={t('home.workNext')}
              icon={<ChevronRight size={16} />}
              disabled={page * result.size >= result.total}
              onClick={() => setPage(page + 1)}
            />
          </Space>
        )}
      </div>
      {failed ? (
        <Alert
          type="error"
          message={t('home.workLoadFailed')}
          action={<Button onClick={refresh}>{t('UnsMeta.retry')}</Button>}
        />
      ) : !result ? (
        <div className={styles['empty-state']}>
          <Spin />
        </div>
      ) : result.items.length === 0 ? (
        <div className={styles['empty-state']}>
          <ComEmpty description={t(view === 'recent' ? 'home.noRecentWork' : 'home.noWorkFavorites')} />
        </div>
      ) : (
        <ul className={styles['recent-list']}>
          {result.items.map((item) => (
            <li className={styles['work-item']} key={item.appId}>
              <Link
                className={styles['recent-row']}
                to={appPath(item.appId)}
                onClick={(event) => void open(event, item)}
              >
                <span className={styles['recent-icon']}>
                  <AppWindow size={14} />
                </span>
                <span className={styles['recent-name']}>
                  <strong>{item.name}</strong>
                </span>
                <span className={styles['recent-type']}>{t('nativeApp.title')}</span>
                <time className={styles['recent-time']} dateTime={new Date(item.recordedAt).toISOString()}>
                  {dayjs(item.recordedAt).fromNow()}
                </time>
              </Link>
              <Button
                type="text"
                aria-label={t(item.favorite ? 'home.workUnstar' : 'home.workStar')}
                aria-pressed={item.favorite}
                icon={<Star size={16} fill={item.favorite ? 'currentColor' : 'none'} />}
                onClick={() => void change(item.appId, item.favorite ? 'unfavorite' : 'favorite')}
              />
              {view === 'recent' && (
                <Dropdown
                  trigger={['click']}
                  menu={{
                    items: [{ key: 'remove', label: t('home.workRemove') }],
                    onClick: () => void change(item.appId, 'remove'),
                  }}
                >
                  <Button type="text" aria-label={t('common.more')} icon={<Ellipsis size={16} />} />
                </Dropdown>
              )}
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}
