import { type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import type { FC } from 'react';
import { TopicLink } from './resource-links';
import styles from './index.module.scss';

const TopicLinks: FC<{ ids: RuntimeInt64[]; metadataId?: string }> = ({ ids, metadataId }) => (
  <div className={styles['topic-links']}>
    {metadataId && <TopicLink id={metadataId} space="metadata" kind="topic" />}
    {[...new Set(ids)].map((id) => (
      <TopicLink key={id} id={id} space="legacy" />
    ))}
  </div>
);
export default TopicLinks;
