import { useMemo, useState } from 'react';
import { Drawer } from 'antd';
import { jsonLanguage } from '@codemirror/lang-json';
import { useTranslate } from '@/hooks';
import styles from './graph.module.scss';

type JsonNode = ReturnType<typeof jsonLanguage.parser.parse>['topNode'];

function JsonBranch({
  node,
  raw,
  label,
  root = false,
}: {
  node: JsonNode;
  raw: string;
  label?: string;
  root?: boolean;
}) {
  const [open, setOpen] = useState(root);
  const [limit, setLimit] = useState(100);
  const t = useTranslate();
  const array = node.name === 'Array';
  if (!array && node.name !== 'Object') {
    return (
      <div>
        <code>
          {label}
          {raw.slice(node.from, node.to)}
        </code>
      </div>
    );
  }
  const first = node.firstChild?.nextSibling;
  if (first?.name === '}' || first?.name === ']') {
    return (
      <div>
        <code>
          {label}
          {array ? '[]' : '{}'}
        </code>
      </div>
    );
  }
  const children = [];
  let child = open ? first : undefined;
  while (child && child.name !== '}' && child.name !== ']' && children.length < limit) {
    const value = array ? child : child.lastChild;
    if (value) {
      const key = array ? `[${children.length}]` : raw.slice(child.from, child.firstChild!.to);
      children.push(<JsonBranch key={child.from} node={value} raw={raw} label={key + ': '} />);
    }
    child = child.nextSibling;
    if (child?.name === ',') child = child.nextSibling;
  }
  return (
    <details open={open} onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary>
        <code>
          {label}
          {array ? '[…]' : '{…}'}
        </code>
      </summary>
      {open && (
        <div className={styles.jsonChildren}>
          {children}
          {child && child.name !== '}' && child.name !== ']' && (
            <button type="button" onClick={() => setLimit(limit + 100)}>
              {t('uns.showMore')}
            </button>
          )}
        </div>
      )}
    </details>
  );
}

export default function MqttPayloadDrawer({
  topic,
  raw,
  onClose,
}: {
  topic: string;
  raw: string;
  onClose: () => void;
}) {
  // Slice leaves from the wire text so large integers and escaped strings stay exact.
  const node = useMemo(() => jsonLanguage.parser.parse(raw).topNode.firstChild, [raw]);
  return (
    <Drawer open title={topic} width="min(560px, 100vw)" onClose={onClose}>
      {node && (
        <div className={styles.jsonPayload}>
          <JsonBranch node={node} raw={raw} root />
        </div>
      )}
    </Drawer>
  );
}
