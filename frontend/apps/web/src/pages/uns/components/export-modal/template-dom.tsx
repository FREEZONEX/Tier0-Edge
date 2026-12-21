import { useEffect, useMemo, useState, type Key, type ReactNode } from 'react';
import { Alert, App, Checkbox, Empty, Flex, Input, Spin, Tree } from 'antd';
import type { DataNode } from 'antd/es/tree';
import { DataTable, Document, Folder, Search } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import { downloadFn } from '@/utils/blob';
import { exportUnsTemplate, getUnsTemplateExportable, type UnsTemplateExportable } from '@/apis/core-api/uns-template';
import ComButton from '@/components/com-button';
import HelpTooltip from '@/components/help-tooltip';
import styles from '../template-dialog.module.scss';

type TemplateTreeNode = DataNode & {
  name: string;
  kind: 'directory' | 'topic' | 'collection';
  children?: TemplateTreeNode[];
};

const buildTree = (data: UnsTemplateExportable): TemplateTreeNode[] => {
  const nodes = data.nodes || [];
  const collections = data.collections || [];
  const build = (parentId: string): TemplateTreeNode[] => {
    const dirs = nodes
      .filter((node) => (node.parentId || '') === parentId)
      .sort((a, b) => a.name.localeCompare(b.name))
      .map<TemplateTreeNode>((node) => ({
        key: node.id,
        name: node.name,
        kind: node.kind,
        children: node.kind === 'directory' ? build(node.id) : undefined,
      }));
    const leaves = collections
      .filter((collection) => (collection.parentId || '') === parentId)
      .sort((a, b) => a.name.localeCompare(b.name))
      .map<TemplateTreeNode>((collection) => ({
        key: `col:${collection.id}`,
        name: collection.name,
        kind: 'collection',
      }));
    return [...dirs, ...leaves];
  };
  return build('');
};

const flattenTree = (nodes: TemplateTreeNode[]): TemplateTreeNode[] =>
  nodes.flatMap((node) => [node, ...(node.children ? flattenTree(node.children) : [])]);

const filterTree = (nodes: TemplateTreeNode[], keyword: string): TemplateTreeNode[] =>
  nodes.flatMap((node) => {
    if (node.name.toLowerCase().includes(keyword)) return [node];
    const children = node.children && filterTree(node.children, keyword);
    return children?.length ? [{ ...node, children }] : [];
  });

// Derive parent checkboxes from the full tree, including children hidden by a search.
const treeSelection = (nodes: TemplateTreeNode[], leaves?: Set<Key>) => {
  const checked: Key[] = [];
  const halfChecked: Key[] = [];
  const visit = (node: TemplateTreeNode): boolean => {
    const before = checked.length;
    const full = node.children?.length ? node.children.map(visit).every(Boolean) : !leaves || leaves.has(node.key);
    if (full) checked.push(node.key);
    else if (checked.length > before) halfChecked.push(node.key);
    return full;
  };
  nodes.forEach(visit);
  return { checked, halfChecked };
};

const nodeIcon = (kind: TemplateTreeNode['kind']): ReactNode => {
  if (kind === 'directory') return <Folder size={16} />;
  if (kind === 'topic') return <Document size={16} />;
  return <DataTable size={16} />;
};

const TemplateExportDom = ({ onClose }: { onClose: () => void }) => {
  const t = useTranslate();
  const { message } = App.useApp();
  const [loading, setLoading] = useState(true);
  const [exporting, setExporting] = useState(false);
  const [data, setData] = useState<UnsTemplateExportable>();
  const [selectedLeaves, setSelectedLeaves] = useState<Set<Key>>();
  const [includeRecords, setIncludeRecords] = useState(true);
  const [name, setName] = useState('');
  const [search, setSearch] = useState('');

  useEffect(() => {
    let active = true;
    getUnsTemplateExportable()
      .then((value) => {
        if (active) setData(value);
      })
      .catch(() => {
        if (active) setData(undefined);
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, []);

  const treeData = useMemo(() => (data ? buildTree(data) : []), [data]);
  const visibleTree = useMemo(
    () => (search.trim() ? filterTree(treeData, search.trim().toLowerCase()) : treeData),
    [search, treeData]
  );
  const treeNodes = useMemo(() => new Map(flattenTree(treeData).map((node) => [node.key, node])), [treeData]);
  const allKeys = useMemo(() => [...treeNodes.keys()], [treeNodes]);
  const selection = useMemo(() => treeSelection(treeData, selectedLeaves), [treeData, selectedLeaves]);
  const checkedKeys = selection.checked;
  const all = checkedKeys.length > 0 && checkedKeys.length === allKeys.length;
  const [expandedKeys, setExpandedKeys] = useState<Key[]>();
  const onExport = async () => {
    if (!all && checkedKeys.length === 0) {
      message.warning(t('unsTemplate.selectAtLeastOne'));
      return;
    }
    const nodeIds: string[] = [];
    const collectionIds: string[] = [];
    for (const key of checkedKeys) {
      const text = String(key);
      if (text.startsWith('col:')) collectionIds.push(text.slice(4));
      else nodeIds.push(text);
    }
    setExporting(true);
    try {
      const blob = await exportUnsTemplate({
        all,
        nodeIds: all ? undefined : nodeIds,
        collectionIds: all ? undefined : collectionIds,
        includeRecords,
        name: name.trim() || undefined,
      });
      downloadFn({ data: blob, name: `${name.trim() || 'uns-template'}.zip` });
      message.success(t('unsTemplate.exportSuccess'));
      onClose();
    } catch {
      message.error(t('unsTemplate.exportFailed'));
    } finally {
      setExporting(false);
    }
  };

  return (
    <div className={styles.dialog}>
      <Flex vertical gap={12} className={styles.exportBody}>
        <Flex align="end" gap={16} wrap>
          <Flex vertical gap={4} className={styles.nameField}>
            <label htmlFor="template-export-name">{t('unsTemplate.namePlaceholder')}</label>
            <Input
              id="template-export-name"
              value={name}
              allowClear
              placeholder="uns-template"
              onChange={(event) => setName(event.target.value)}
            />
          </Flex>
          <Flex align="center" gap={4}>
            <Checkbox
              checked={includeRecords}
              disabled={!data?.summary.collections}
              onChange={(event) => setIncludeRecords(event.target.checked)}
            >
              {t('unsTemplate.includeRecords')}
            </Checkbox>
            <HelpTooltip title={t('unsTemplate.recordsNote')} />
          </Flex>
        </Flex>
        <div className={styles.treePanel}>
          <Input
            value={search}
            allowClear
            prefix={<Search size={16} />}
            aria-label={t('unsTemplate.searchNodes')}
            placeholder={t('unsTemplate.searchNodes')}
            onChange={(event) => setSearch(event.target.value)}
          />
          <Checkbox
            checked={all && allKeys.length > 0}
            indeterminate={!all && checkedKeys.length > 0}
            disabled={!allKeys.length}
            onChange={(event) => {
              setSelectedLeaves(event.target.checked ? undefined : new Set());
            }}
          >
            {t('common.selectAll')}
          </Checkbox>
          <div className={styles.treeBody}>
            {loading ? (
              <Spin />
            ) : !data ? (
              <Alert type="error" showIcon message={t('unsTemplate.loadFailed')} />
            ) : !visibleTree.length ? (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('unsTemplate.noNodes')} />
            ) : (
              <Tree<TemplateTreeNode>
                blockNode
                checkable
                selectable={false}
                treeData={visibleTree}
                expandedKeys={search.trim() ? allKeys : (expandedKeys ?? allKeys)}
                onExpand={setExpandedKeys}
                checkStrictly
                checkedKeys={selection}
                onCheck={(_, { checked, node }) => {
                  const original = treeNodes.get(node.key);
                  if (!original) return;
                  const next = new Set(checkedKeys);
                  for (const { key } of flattenTree([original])) {
                    if (checked) next.add(key);
                    else next.delete(key);
                  }
                  setSelectedLeaves(next);
                }}
                titleRender={(node) => (
                  <Flex align="center" gap={8} title={node.name}>
                    {nodeIcon(node.kind)}
                    <span className={styles.nodeName}>{node.name}</span>
                  </Flex>
                )}
              />
            )}
          </div>
        </div>
      </Flex>
      <Flex className={styles.footer} justify="end" gap={8}>
        <ComButton color="default" variant="filled" onClick={onClose}>
          {t('common.cancel')}
        </ComButton>
        <ComButton type="primary" loading={exporting} disabled={!checkedKeys.length || !data} onClick={onExport}>
          {t('common.export')}
        </ComButton>
      </Flex>
    </div>
  );
};

export default TemplateExportDom;
