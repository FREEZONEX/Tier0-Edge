import { useCallback, useRef, useState, type CSSProperties, type KeyboardEvent, type PointerEvent } from 'react';
import type { NotificationItem } from '@/apis/core-api/notifications';
import { Button, Tooltip } from 'antd';
import { Notification, Search } from '@carbon/icons-react';
import classNames from 'classnames';
import { PageTitleIcon } from '@/components/lucide-icon';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import NativeLaunchpadPage, { openNativeLaunchpadSearch } from './native';
import LaunchpadMessages from './components/LaunchpadMessages';
import styles from './NativeLaunchpadWorkspace.module.scss';

const MIN_APPS_RATIO = 0.3;
const MAX_APPS_RATIO = 0.6;
const DEFAULT_APPS_RATIO = 0.5;
const clampRatio = (value: number) => Math.min(MAX_APPS_RATIO, Math.max(MIN_APPS_RATIO, value));

/** 只替换当前 Launchpad 的内容区域，不改变主站导航、登录或应用安全入口。 */
export default function NativeLaunchpadWorkspace() {
  const t = useTranslate();
  const userId = useBaseStore((state) => state.currentUserInfo?.sub);
  const [messagesOpen, setMessagesOpen] = useState(() => window.matchMedia('(min-width: 1024px)').matches);
  const [messageSelection, setMessageSelection] = useState<{
    item: NotificationItem;
    userId: typeof userId;
    sequence: number;
  }>();
  const selectionSequence = useRef(0);
  const consumeMessageSelection = useCallback((sequence: number) => {
    setMessageSelection((current) => (current?.sequence === sequence ? undefined : current));
  }, []);
  const [appsRatio, setAppsRatio] = useState(DEFAULT_APPS_RATIO);
  const [resizing, setResizing] = useState(false);
  const body = useRef<HTMLDivElement>(null);
  const pointerId = useRef<number>();

  const resize = (event: PointerEvent<HTMLDivElement>) => {
    if (pointerId.current !== event.pointerId) return;
    const rect = body.current?.getBoundingClientRect();
    if (rect?.width) setAppsRatio(clampRatio((event.clientX - rect.left) / rect.width));
  };
  const endResize = (event: PointerEvent<HTMLDivElement>) => {
    if (pointerId.current !== event.pointerId) return;
    pointerId.current = undefined;
    setResizing(false);
  };
  const resizeWithKeyboard = (event: KeyboardEvent<HTMLDivElement>) => {
    if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
    event.preventDefault();
    const step = event.shiftKey ? 0.1 : 0.02;
    setAppsRatio((current) =>
      event.key === 'Home'
        ? MIN_APPS_RATIO
        : event.key === 'End'
          ? MAX_APPS_RATIO
          : clampRatio(current + (event.key === 'ArrowLeft' ? -step : step))
    );
  };

  return (
    <div className={styles.workspace}>
      <header className={styles.header}>
        <div className={styles.title}>
          <PageTitleIcon resourceKey="launchpad.view" />
          <h1>{t('Launchpad.title')}</h1>
        </div>
        <div className={styles.actions}>
          <Button
            className={styles.search}
            icon={<Search size={16} />}
            aria-label={t('NativeLaunchpad.searchAllTitle')}
            onClick={openNativeLaunchpadSearch}
          >
            <span className={styles['search-label']}>{t('NativeLaunchpad.searchAllTitle')}</span>
          </Button>
          <Tooltip title={t(messagesOpen ? 'NativeLaunchpad.hideMessages' : 'NativeLaunchpad.showMessages')}>
            <Button
              type={messagesOpen ? 'primary' : 'text'}
              icon={<Notification size={18} />}
              aria-label={t(messagesOpen ? 'NativeLaunchpad.hideMessages' : 'NativeLaunchpad.showMessages')}
              aria-expanded={messagesOpen}
              aria-controls="launchpad-messages-pane"
              onClick={() => setMessagesOpen((value) => !value)}
            />
          </Tooltip>
        </div>
      </header>
      <div
        ref={body}
        className={classNames(styles.body, { [styles.split]: messagesOpen, [styles.resizing]: resizing })}
        style={{ '--launchpad-apps-ratio': `${appsRatio * 100}%` } as CSSProperties}
      >
        <div id="launchpad-apps-pane" className={styles.apps}>
          <NativeLaunchpadPage
            key={userId}
            hideToolbar
            onOpenMessage={(item) => {
              setMessageSelection({ item, userId, sequence: ++selectionSequence.current });
              setMessagesOpen(true);
            }}
          />
        </div>
        {messagesOpen && (
          <>
            <div
              role="separator"
              tabIndex={0}
              aria-label={t('NativeLaunchpad.resizePanels')}
              aria-orientation="vertical"
              aria-controls="launchpad-apps-pane launchpad-messages-pane"
              aria-valuemin={MIN_APPS_RATIO * 100}
              aria-valuemax={MAX_APPS_RATIO * 100}
              aria-valuenow={Math.round(appsRatio * 100)}
              className={styles.separator}
              onPointerDown={(event) => {
                if (event.button !== 0) return;
                event.preventDefault();
                pointerId.current = event.pointerId;
                event.currentTarget.setPointerCapture(event.pointerId);
                setResizing(true);
              }}
              onPointerMove={resize}
              onPointerUp={endResize}
              onPointerCancel={endResize}
              onLostPointerCapture={endResize}
              onKeyDown={resizeWithKeyboard}
              onDoubleClick={() => setAppsRatio(DEFAULT_APPS_RATIO)}
            />
            <aside id="launchpad-messages-pane" className={styles.messages}>
              <LaunchpadMessages
                key={userId}
                selection={messageSelection?.userId === userId ? messageSelection : undefined}
                onSelectionConsumed={consumeMessageSelection}
              />
            </aside>
          </>
        )}
      </div>
    </div>
  );
}
