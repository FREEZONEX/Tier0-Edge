import { Empty, Space } from 'antd';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import NamespaceNodeIcon from './namespace-node-icon';
import styles from './index.module.scss';

export default function NamespaceFolder({
  items,
  onSelect,
  onCreateCollection,
  onCreateFolder,
}: {
  items: UnsMetadata[];
  onSelect: (id: string) => void;
  onCreateCollection?: () => void;
  onCreateFolder?: () => void;
}) {
  const t = useTranslate();
  return (
    <div className={styles['folder-content']}>
      <div className={styles['folder-grid']}>
        {items.map((item) => (
          <ComButton key={item.id} onClick={() => onSelect(item.id)}>
            <NamespaceNodeIcon
              node={{ key: item.id, title: item.data.name, pathType: item.kind === 'folder' ? 0 : 2 }}
              items={items}
            />
            <span>{item.data.name}</span>
          </ComButton>
        ))}
      </div>
      {!items.length && (
        <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('NamespaceView.folderEmpty')}>
          {(onCreateCollection || onCreateFolder) && (
            <Space>
              {onCreateCollection && (
                <ComButton onClick={onCreateCollection}>{t('NamespaceGuide.newDataset')}</ComButton>
              )}
              {onCreateFolder && <ComButton onClick={onCreateFolder}>{t('UnsUi.createFolder')}</ComButton>}
            </Space>
          )}
        </Empty>
      )}
    </div>
  );
}
