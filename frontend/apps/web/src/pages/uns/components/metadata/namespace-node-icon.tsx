import { Folder, FolderOpen, Link, Table2 } from 'lucide-react';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import type { UnsTreeNode } from '../../types';
import { UnsTreeNodeIcon } from '../uns-tree/tree-icons';

export default function NamespaceNodeIcon({
  node,
  items,
  expanded = false,
}: {
  node: UnsTreeNode;
  items: UnsMetadata[];
  expanded?: boolean;
}) {
  const item = items.find((value) => value.id === String(node.key));
  if (item?.kind === 'folder') return expanded ? <FolderOpen size={14} /> : <Folder size={14} />;
  if (item?.kind === 'collection') return <Table2 size={14} />;
  if (item?.kind === 'topic') return <Link size={14} />;
  return <UnsTreeNodeIcon dataNode={node} />;
}
