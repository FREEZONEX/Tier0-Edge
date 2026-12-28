import { useId, useRef, useState, type FC, type FormEvent } from 'react';
import { App, Button, Dropdown, Input, Modal, type InputRef } from 'antd';
import { ChevronRight, Ellipsis, Folder, Pencil, Trash2 } from 'lucide-react';
import type { NativeLaunchpadFolder } from '@/apis/core-api/native-launchpad';
import { openConfirmModal } from '@/components/confirm-modal';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import styles from './NativeFolderDialogs.module.scss';

interface FolderDialogProps {
  folders: NativeLaunchpadFolder[];
  onClose: () => void;
}

interface FolderNameProps extends FolderDialogProps {
  onSubmit: (name: string) => Promise<boolean>;
}

const FolderNameDialog: FC<FolderNameProps & { folder?: NativeLaunchpadFolder }> = ({
  folders,
  folder,
  onClose,
  onSubmit,
}) => {
  const t = useTranslate();
  const id = useId();
  const input = useRef<InputRef>(null);
  const [name, setName] = useState(folder?.name ?? '');
  const [errorKey, setErrorKey] = useState('');
  const [saving, setSaving] = useState(false);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (saving) return;
    const trimmed = name.trim();
    if (!trimmed) return setErrorKey('NativeLaunchpad.folderNameRequired');
    if ([...trimmed].length > MAX_LENGTHS.launchpadFolderName) return setErrorKey('NativeLaunchpad.folderNameTooLong');
    const lower = trimmed.toLowerCase();
    if (folders.some((item) => item.id !== folder?.id && item.name.trim().toLowerCase() === lower)) {
      return setErrorKey('NativeLaunchpad.folderNameTaken');
    }
    setSaving(true);
    try {
      if (await onSubmit(trimmed)) onClose();
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal
      open
      centered
      className={styles.dialog}
      width={480}
      title={t(folder ? 'NativeLaunchpad.renameFolder' : 'common.newFolder')}
      footer={null}
      closable={!saving}
      keyboard={!saving}
      maskClosable={!saving}
      onCancel={onClose}
      afterOpenChange={(open) => open && input.current?.focus({ cursor: 'all' })}
    >
      <form className={styles.form} onSubmit={submit}>
        <label htmlFor={id}>{t('NativeLaunchpad.folderName')}</label>
        <Input
          id={id}
          ref={input}
          autoComplete="off"
          value={name}
          disabled={saving}
          status={errorKey ? 'error' : undefined}
          aria-invalid={!!errorKey}
          aria-describedby={errorKey ? `${id}-error` : undefined}
          onChange={(event) => {
            setName(event.target.value);
            setErrorKey('');
          }}
        />
        {errorKey && (
          <span role="alert" id={`${id}-error`} className={styles.error}>
            {t(errorKey, { length: MAX_LENGTHS.launchpadFolderName })}
          </span>
        )}
        <Button type="primary" htmlType="submit" block loading={saving}>
          {t(folder ? 'common.save' : 'common.create')}
        </Button>
      </form>
    </Modal>
  );
};

export const NativeFolderNameDialog: FC<FolderNameProps> = (props) => <FolderNameDialog {...props} />;

interface MoveToFolderProps extends FolderDialogProps {
  count: number;
  onPick: (id: string) => void;
}

export const NativeMoveToFolderDialog: FC<MoveToFolderProps> = ({ folders, count, onClose, onPick }) => {
  const t = useTranslate('NativeLaunchpad');
  return (
    <Modal
      open
      centered
      className={styles.dialog}
      width={440}
      title={t('moveToFolder')}
      footer={null}
      onCancel={onClose}
    >
      <p className={styles.hint}>{t('moveToFolderHint', { count })}</p>
      <ul className={styles.folders}>
        {folders.map((folder) => (
          <li key={folder.id}>
            <Button block onClick={() => onPick(folder.id)}>
              <span className={styles.icon}>
                <Folder size={18} />
              </span>
              <span className={styles.name}>{folder.name}</span>
              <span className={styles.count}>{t('folderAppCount', { count: folder.appIds.length })}</span>
              <ChevronRight size={18} />
            </Button>
          </li>
        ))}
      </ul>
    </Modal>
  );
};

interface FolderMenuProps {
  folders: NativeLaunchpadFolder[];
  folder: NativeLaunchpadFolder;
  onRename: (name: string) => Promise<boolean>;
  onDelete: () => Promise<boolean>;
}

export const NativeFolderMenu: FC<FolderMenuProps> = ({ folders, folder, onRename, onDelete }) => {
  const t = useTranslate();
  const { modal } = App.useApp();
  const [renaming, setRenaming] = useState(false);
  const confirmDelete = () =>
    openConfirmModal(modal, {
      danger: true,
      title: t('NativeLaunchpad.deleteFolderTitle', { name: folder.name }),
      content: t('NativeLaunchpad.deleteFolderDesc', { count: folder.appIds.length }),
      okText: t('common.delete'),
      cancelText: t('common.cancel'),
      onOk: onDelete,
    });

  return (
    <>
      <Dropdown
        trigger={['click']}
        placement="bottomRight"
        menu={{
          className: styles.menu,
          items: [
            {
              key: 'rename',
              icon: <Pencil size={16} />,
              label: t('NativeLaunchpad.rename'),
              onClick: () => setRenaming(true),
            },
            { type: 'divider' },
            {
              key: 'delete',
              danger: true,
              icon: <Trash2 size={16} />,
              label: t('NativeLaunchpad.deleteFolder'),
              onClick: confirmDelete,
            },
          ],
        }}
      >
        <Button
          type="text"
          aria-label={t('NativeLaunchpad.folderActions')}
          className={styles.trigger}
          icon={<Ellipsis size={16} strokeWidth={1.5} />}
        />
      </Dropdown>
      {renaming && (
        <FolderNameDialog
          key={folder.id}
          folders={folders}
          folder={folder}
          onSubmit={onRename}
          onClose={() => setRenaming(false)}
        />
      )}
    </>
  );
};
