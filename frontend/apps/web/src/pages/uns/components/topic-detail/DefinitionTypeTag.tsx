import type { FC } from 'react';
import { Tag } from 'antd';
import classNames from 'classnames';
import styles from './Definition.module.scss';

const TYPE_CLASS_MAP: Record<string, string> = {
  STRING: 'string',
  BOOLEAN: 'boolean',
};

const DefinitionTypeTag: FC<{ type?: string }> = ({ type }) => {
  const label = type?.trim();
  const kind = TYPE_CLASS_MAP[label?.toUpperCase() || ''] || 'default';

  return (
    <Tag bordered={false} className={classNames(styles.typePill, styles[`typePill--${kind}`])}>
      {label || '-'}
    </Tag>
  );
};

export default DefinitionTypeTag;
