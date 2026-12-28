import { useState } from 'react';
import { App, Button } from 'antd';
import { FolderCheck, FolderInput, FolderOutput } from 'lucide-react';
import { v4 as uuid } from 'uuid';
import type { NativeLaunchpadFolder, NativeLaunchpadItem } from '@/apis/core-api/native-launchpad';
import { useTranslate } from '@/hooks';
import { type LaunchpadEntry, MAX_LAUNCHPAD_FOLDERS, moveApps } from './launchpad-folders';
import { NativeFolderNameDialog, NativeMoveToFolderDialog } from './NativeFolderDialogs';
import styles from './NativeLaunchpadPage.module.scss';

interface Props {
  root: LaunchpadEntry[];
  folder?: NativeLaunchpadFolder;
  folders: NativeLaunchpadFolder[];
  selected: NativeLaunchpadItem[];
  busy: boolean;
  revision: number;
  saveLayout: (root: LaunchpadEntry[], revision: number) => Promise<boolean>;
  clearSelection: () => void;
  returnHome: () => void;
}

export default function NativeFolderActions({
  root,
  folder,
  folders,
  selected,
  busy,
  revision,
  saveLayout,
  clearSelection,
  returnHome,
}: Props) {
  const t = useTranslate('NativeLaunchpad');
  const { message } = App.useApp();
  const [dialog, setDialog] = useState<'create' | 'move'>();
  const count = selected.length;
  const disabled = !count || busy;

  const moveInto = async (target: NativeLaunchpadFolder) => {
    if (disabled || !(await saveLayout(moveApps(root, selected, target), revision))) return false;
    clearSelection();
    void message.success(t(target.appIds.length ? 'movedToFolder' : 'folderCreatedWithApps'));
    return true;
  };

  const moveHome = async () => {
    if (!folder || disabled || !(await saveLayout(moveApps(root, selected), revision))) return;
    clearSelection();
    if (count === folder.appIds.length) returnHome();
    const key = 'launchpad-move-home';
    const undo = async () => {
      message.destroy(key);
      if (await saveLayout(root, revision + 1)) void message.success(t('moveHomeUndone'));
    };
    void message.open({
      key,
      duration: 5,
      content: (
        <>
          {t('movedHome', { count })}
          <Button type="link" onClick={undo}>
            {t('moveHomeUndo')}
          </Button>
        </>
      ),
    });
  };

  return (
    <div className={styles.batch} data-in-folder={!!folder}>
      <span aria-live="polite">{count ? t('selectedCount', { count }) : t('selectApps')}</span>
      {count > 0 && (
        <Button type="text" disabled={busy} onClick={clearSelection}>
          {t('clearSelection')}
        </Button>
      )}
      <div>
        {folder ? (
          <Button icon={<FolderOutput size={18} />} disabled={disabled} onClick={moveHome}>
            {t('moveHome')}
          </Button>
        ) : (
          <>
            <Button
              icon={<FolderCheck size={18} />}
              disabled={disabled}
              onClick={() => {
                if (folders.length >= MAX_LAUNCHPAD_FOLDERS) void message.error(t('folderLimit'));
                else setDialog('create');
              }}
            >
              {t('folderFromSelection')}
            </Button>
            <Button
              icon={<FolderInput size={18} />}
              disabled={disabled || !folders.length}
              onClick={() => setDialog('move')}
            >
              {t('moveToFolder')}
            </Button>
          </>
        )}
      </div>
      {dialog === 'create' && (
        <NativeFolderNameDialog
          folders={folders}
          onClose={() => setDialog(undefined)}
          onSubmit={(name) => moveInto({ id: uuid(), name, appIds: [] })}
        />
      )}
      {dialog === 'move' && (
        <NativeMoveToFolderDialog
          folders={folders}
          count={count}
          onClose={() => setDialog(undefined)}
          onPick={(id) => {
            const target = folders.find((item) => item.id === id);
            setDialog(undefined);
            if (target) void moveInto(target);
          }}
        />
      )}
    </div>
  );
}
