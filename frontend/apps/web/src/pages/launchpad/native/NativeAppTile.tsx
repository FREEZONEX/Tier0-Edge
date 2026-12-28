import { type FC, useRef } from 'react';
import { useLongPress } from 'ahooks';
import { Check } from 'lucide-react';
import { Pin, PinFilled } from '@carbon/icons-react';
import { useSortable } from '@dnd-kit/sortable';
import { CSS } from '@dnd-kit/utilities';
import classNames from 'classnames';
import { Tooltip } from 'antd';
import type { NativeLaunchpadItem } from '@/apis/core-api/native-launchpad';
import { nativeAppAssetUrl } from '@/apis/core-api/native-app';
import { useTranslate } from '@/hooks';
import AppIcon from '../components/AppIcon';
import { entryKey, type LaunchpadEntry } from './launchpad-folders';
import styles from './NativeLaunchpadPage.module.scss';

interface NativeAppTileProps {
  entry: LaunchpadEntry;
  appsById: ReadonlyMap<string, NativeLaunchpadItem>;
  selected: boolean;
  pinned: boolean;
  organizing: boolean;
  busy: boolean;
  onOpen: () => void;
  onOrganize?: () => void;
  onSelect: () => void;
  onPin: (appId: string) => void;
}

const appIcon = (app: NativeLaunchpadItem, size: number) => (
  <AppIcon iconUrl={app.iconUrl || nativeAppAssetUrl(app.iconAssetId)} size={size} />
);

const NativeAppTile: FC<NativeAppTileProps> = ({
  entry,
  appsById,
  selected,
  pinned,
  organizing,
  busy,
  onOpen,
  onOrganize,
  onSelect,
  onPin,
}) => {
  const t = useTranslate('NativeLaunchpad');
  const tile = useRef<HTMLButtonElement>(null);
  const held = useRef(false);
  const folder = 'appIds' in entry;
  const selectable = organizing && !folder;
  useLongPress(
    (event) => {
      if (!organizing && !busy && onOrganize && (!('button' in event) || event.button === 0)) {
        held.current = true;
        onOrganize();
      }
    },
    tile,
    { delay: 500, moveThreshold: { x: 8, y: 8 } }
  );
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } = useSortable({
    id: entryKey(entry),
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
        ref={tile}
        className={styles['app-tile']}
        disabled={busy}
        {...(organizing ? { ...attributes, ...listeners } : {})}
        role={selectable ? 'checkbox' : 'button'}
        aria-checked={selectable ? selected : undefined}
        aria-pressed={undefined}
        aria-label={t(selectable ? 'selectApp' : folder ? 'openFolder' : 'openApp', { name: entry.name })}
        onPointerDownCapture={() => {
          held.current = false;
        }}
        onContextMenu={(event) => event.preventDefault()}
        onClick={(event) => {
          if (held.current && event.detail) return;
          if (selectable) onSelect();
          else if (!organizing) onOpen();
        }}
      >
        {folder ? (
          <span className={styles['folder-icon']}>
            {entry.appIds.slice(0, 4).map((id) => {
              const app = appsById.get(id);
              return app && <span key={id}>{appIcon(app, 14)}</span>;
            })}
          </span>
        ) : (
          <span className={styles['app-icon']}>{appIcon(entry, 40)}</span>
        )}
        <span className={styles['app-name']} title={entry.name}>
          {entry.name}
        </span>
        {selectable && (
          <span className={styles.check} aria-hidden>
            {selected && <Check size={14} />}
          </span>
        )}
      </button>
      {!folder && !organizing && (
        <Tooltip title={t(pinned ? 'unpin' : 'pin')}>
          <button
            type="button"
            className={classNames(styles['pin-button'], { [styles.pinned]: pinned })}
            aria-label={t(pinned ? 'unpinApp' : 'pinApp', { name: entry.name })}
            aria-pressed={pinned}
            disabled={busy}
            onClick={() => onPin(entry.appId)}
          >
            {pinned ? <PinFilled size={16} /> : <Pin size={16} />}
          </button>
        </Tooltip>
      )}
    </div>
  );
};
export default NativeAppTile;
