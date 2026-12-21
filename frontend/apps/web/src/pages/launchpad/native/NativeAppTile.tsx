import { type FC } from 'react';
import { Pin, PinFilled } from '@carbon/icons-react';
import { useSortable } from '@dnd-kit/sortable';
import { CSS } from '@dnd-kit/utilities';
import classNames from 'classnames';
import { Tooltip } from 'antd';
import type { NativeLaunchpadItem } from '@/apis/core-api/native-launchpad';
import { nativeAppAssetUrl } from '@/apis/core-api/native-app';
import { useTranslate } from '@/hooks';
import AppIcon from '../components/AppIcon';
import styles from './NativeLaunchpadPage.module.scss';

interface NativeAppTileProps {
  app: NativeLaunchpadItem;
  pinned: boolean;
  organizing: boolean;
  busy: boolean;
  onOpen: (app: NativeLaunchpadItem) => void;
  onPin: (appId: string) => void;
}

const NativeAppTile: FC<NativeAppTileProps> = ({ app, pinned, organizing, busy, onOpen, onPin }) => {
  const t = useTranslate('NativeLaunchpad');
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } = useSortable({
    id: app.appId,
    disabled: !organizing || busy,
  });
  return (
    <div
      ref={setNodeRef}
      style={{ transform: CSS.Transform.toString(transform), transition }}
      className={classNames(styles['tile-slot'], {
        [styles.organizing]: organizing,
        [styles.dragging]: isDragging,
      })}
    >
      <button
        type="button"
        className={styles['app-tile']}
        aria-label={t(organizing ? 'reorderApp' : 'openApp', { name: app.name })}
        disabled={busy}
        {...(organizing ? { ...attributes, ...listeners } : {})}
        onClick={() => !organizing && onOpen(app)}
      >
        <span className={styles['app-icon']}>
          <AppIcon iconUrl={app.iconUrl || nativeAppAssetUrl(app.iconAssetId)} size={40} />
        </span>
        <span className={styles['app-name']} title={app.name}>
          {app.name}
        </span>
      </button>
      <Tooltip title={t(pinned ? 'unpin' : 'pin')}>
        <button
          type="button"
          className={classNames(styles['pin-button'], { [styles.pinned]: pinned })}
          aria-label={t(pinned ? 'unpinApp' : 'pinApp', { name: app.name })}
          aria-pressed={pinned}
          disabled={busy}
          onClick={() => onPin(app.appId)}
        >
          {pinned ? <PinFilled size={16} /> : <Pin size={16} />}
        </button>
      </Tooltip>
    </div>
  );
};

export default NativeAppTile;
