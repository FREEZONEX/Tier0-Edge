import { useEffect, useMemo, useState, type Key } from 'react';
import { Alert, App, Flex, Spin, Table, Tag, TreeSelect, Upload } from 'antd';
import type { UploadProps } from 'antd';
import { DataTable, Document, Folder } from '@carbon/icons-react';
import { Upload as UploadIcon } from '@/components/lucide-icon/carbon';
import { useTranslate } from '@/hooks';
import ComButton from '@/components/com-button';
import styles from '../template-dialog.module.scss';
import {
  getUnsTemplateExportable,
  importUnsTemplate,
  previewUnsTemplate,
  uploadUnsTemplate,
  type UnsTemplateExportable,
  type UnsTemplatePlanNode,
  type UnsTemplatePreview,
} from '@/apis/core-api/uns-template';

type RootOption = { title: string; value: string; children?: RootOption[] };

const buildRootOptions = (data?: UnsTemplateExportable): RootOption[] => {
  if (!data) return [];
  const dirs = data.nodes.filter((node) => node.kind === 'directory');
  const build = (parentId: string): RootOption[] =>
    dirs
      .filter((node) => (node.parentId || '') === parentId)
      .sort((a, b) => a.name.localeCompare(b.name))
      .map((node) => ({ title: node.name, value: node.id, children: build(node.id) }));
  return build('');
};

const previewRows = (preview?: UnsTemplatePreview) => [
  ...(preview?.nodes ?? []).map((node) => ({
    ...node,
    key: node.id ? `node:${node.id}` : `path:${node.path}`,
    selectable: !!node.id,
    type: node.kind,
    truncated: false,
  })),
  ...(preview?.collections ?? []).map((item) => ({
    ...item,
    key: `collection:${item.collectionId}`,
    selectable: true,
    type: 'collection',
  })),
];

const TemplateImportDom = ({ onClose, onImported }: { onClose: () => void; onImported?: () => void }) => {
  const t = useTranslate();
  const { message } = App.useApp();
  const [exportable, setExportable] = useState<UnsTemplateExportable>();
  const [fileId, setFileId] = useState('');
  const [fileName, setFileName] = useState('');
  const [targetRootId, setTargetRootId] = useState<string>();
  const [preview, setPreview] = useState<UnsTemplatePreview>();
  const [uploading, setUploading] = useState(false);
  const [previewing, setPreviewing] = useState(false);
  const [importing, setImporting] = useState(false);
  const busy = uploading || previewing || importing;
  const [selectedKeys, setSelectedKeys] = useState<Key[]>([]);

  useEffect(() => {
    getUnsTemplateExportable()
      .then(setExportable)
      .catch(() => undefined);
  }, []);

  const rootOptions = useMemo(() => buildRootOptions(exportable), [exportable]);

  const doPreview = async (id = fileId, root = targetRootId) => {
    if (!id) {
      message.warning(t('unsTemplate.zipRequired'));
      return;
    }
    setPreview(undefined);
    setPreviewing(true);
    try {
      const value = await previewUnsTemplate({ fileId: id, targetRootId: root });
      setPreview(value);

      setSelectedKeys(
        previewRows(value)
          .filter((row) => row.selectable)
          .map((row) => row.key)
      );
    } catch {
      message.error(t('unsTemplate.previewFailed'));
    } finally {
      setPreviewing(false);
    }
  };

  const beforeUpload: UploadProps['beforeUpload'] = async (file) => {
    if (!file.name.toLowerCase().endsWith('.zip')) {
      message.warning(t('unsTemplate.zipRequired'));
      return false;
    }
    setFileId('');
    setFileName('');
    setUploading(true);
    setPreview(undefined);

    try {
      const uploaded = await uploadUnsTemplate(file);
      setFileId(uploaded.filePath);
      setFileName(file.name);
      await doPreview(uploaded.filePath, targetRootId);
    } catch {
      message.error(t('unsTemplate.uploadFailed'));
    } finally {
      setUploading(false);
    }
    return false;
  };

  const rows = useMemo(() => previewRows(preview), [preview]);

  const repeatedNames = useMemo(() => {
    const seen = new Set<string>();
    const repeated = new Set<string>();
    for (const { name } of rows) {
      if (seen.has(name)) repeated.add(name);
      seen.add(name);
    }
    return repeated;
  }, [rows]);

  const selectedRecords = useMemo(() => {
    const keys = new Set(selectedKeys);
    return rows.reduce((count, row) => count + ('records' in row && keys.has(row.key) ? row.records : 0), 0);
  }, [rows, selectedKeys]);

  const onImport = async () => {
    if (!fileId || !preview) return;
    if (selectedKeys.length === 0) {
      message.warning(t('unsTemplate.selectAtLeastOne'));
      return;
    }
    if (preview.conflicts?.length) {
      message.error(t('unsTemplate.conflictBlocked'));
      return;
    }
    setImporting(true);
    try {
      const partial = selectedKeys.length < rows.filter((row) => row.selectable).length;
      const nodeIds = partial
        ? selectedKeys
            .map(String)
            .filter((key) => key.startsWith('node:'))
            .map((key) => key.slice(5))
        : undefined;
      const collectionIds = partial
        ? selectedKeys
            .map(String)
            .filter((key) => key.startsWith('collection:'))
            .map((key) => key.slice(11))
        : undefined;
      const result = await importUnsTemplate({
        fileId,
        targetRootId,
        idempotencyKey: crypto.randomUUID(),
        nodeIds,
        collectionIds,
      });
      message.success(
        t('unsTemplate.importSuccess', {
          directories: result.directories,
          topics: result.topics,
          collections: result.collections,
          records: result.records,
        })
      );
      onImported?.();
      onClose();
    } catch {
      message.error(t('unsTemplate.importFailed'));
    } finally {
      setImporting(false);
    }
  };

  type Row = (typeof rows)[number];
  const contains = (directory: Row, child: Row) =>
    directory.type === 'directory' &&
    (child.path.startsWith(directory.path + '/') || (child.type === 'collection' && child.path === directory.path));

  const selectRow = (row: Row, checked: boolean) => {
    const next = new Set(selectedKeys);
    for (const item of rows) {
      if (!item.selectable) continue;
      if (item.key === row.key || contains(row, item)) {
        if (checked) next.add(item.key);
        else next.delete(item.key);
      } else if (!checked && contains(item, row)) {
        // Sending a checked directory would also import its unchecked descendants.
        next.delete(item.key);
      }
    }
    setSelectedKeys([...next]);
  };

  return (
    <div className={styles.importDialog}>
      <Flex vertical gap={16} className={styles.importBody}>
        <Upload.Dragger accept=".zip" maxCount={1} showUploadList={false} beforeUpload={beforeUpload} disabled={busy}>
          <Flex vertical align="center" gap={6}>
            <UploadIcon size={28} />
            <span>{fileName || t('unsTemplate.uploadHint')}</span>
            {uploading && <Spin size="small" />}
          </Flex>
        </Upload.Dragger>

        <Flex align="center" gap={8} wrap>
          <TreeSelect
            allowClear
            style={{ flex: 1, minWidth: 0 }}
            disabled={busy}
            aria-label={t('unsTemplate.targetRoot')}
            value={targetRootId}
            treeData={rootOptions}
            placeholder={t('unsTemplate.targetRoot')}
            treeDefaultExpandAll
            onChange={(value) => {
              setTargetRootId(value);
              setPreview(undefined);
            }}
          />
          <ComButton loading={previewing} disabled={busy || !fileId} onClick={() => doPreview()}>
            {t('unsTemplate.preview')}
          </ComButton>
        </Flex>

        {preview?.conflicts?.length ? <Alert type="error" showIcon message={t('unsTemplate.conflictBlocked')} /> : null}

        {preview && (
          <Table
            size="small"
            rowKey="key"
            rowSelection={{
              selectedRowKeys: selectedKeys,
              onSelect: selectRow,
              onSelectAll: (checked) =>
                setSelectedKeys(checked ? rows.filter((row) => row.selectable).map((row) => row.key) : []),
              getCheckboxProps: (row) => ({ disabled: busy || !row.selectable }),
            }}
            pagination={false}
            dataSource={rows}
            columns={[
              {
                title: t('unsTemplate.name'),
                render: (_, row) => {
                  const icon =
                    row.type === 'collection' ? <DataTable /> : row.type === 'directory' ? <Folder /> : <Document />;
                  const kind = t(
                    row.type === 'collection'
                      ? 'UnsMeta.collection'
                      : row.type === 'directory'
                        ? 'UnsMeta.folder'
                        : 'UnsMeta.topic'
                  );
                  const path = row.type === 'collection' ? [row.path.replace(/\/$/, ''), row.name].join('/') : row.path;
                  return (
                    <Flex align="center" gap={8}>
                      <span role="img" aria-label={kind} title={kind} className={styles.kindIcon}>
                        {icon}
                      </span>
                      <span className={styles.nodeName} title={path}>
                        {repeatedNames.has(row.name) && path !== '/' ? path : row.name}
                      </span>
                      {row.truncated && <Tag color="warning">{t('unsTemplate.truncated')}</Tag>}
                    </Flex>
                  );
                },
              },
              {
                title: t('unsTemplate.action'),
                dataIndex: 'action',
                width: 96,
                render: (action: UnsTemplatePlanNode['action']) => (
                  <Tag color={action === 'conflict' ? 'error' : undefined}>
                    {t(action === 'create' ? 'common.create' : `unsTemplate.${action}`)}
                  </Tag>
                ),
              },
            ]}
          />
        )}
      </Flex>
      <Flex className={styles.footer} justify="end" align="center" gap={8}>
        {selectedRecords > 0 && (
          <span className={styles.recordCount}>{t('UnsMeta.recordCount', { count: selectedRecords })}</span>
        )}
        <ComButton variant="filled" color="default" onClick={onClose}>
          {t('common.cancel')}
        </ComButton>
        <ComButton
          type="primary"
          loading={importing}
          disabled={busy || !preview || !!preview?.conflicts?.length || selectedKeys.length === 0}
          onClick={onImport}
        >
          {t('common.import')}
        </ComButton>
      </Flex>
    </div>
  );
};

export default TemplateImportDom;
