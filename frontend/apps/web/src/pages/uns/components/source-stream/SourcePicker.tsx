import { sourceHealthLabelKey } from './source-check-message';
import { type RuntimeInt64, sameRuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import SourceProtocolIcon, { protocolIconId } from './SourceProtocolIcon';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { useState } from 'react';
import { Alert, Empty, Input, Pagination, Spin } from 'antd';
import { Add, Checkmark, Search } from '@carbon/icons-react';
import { useDebounce, useRequest } from 'ahooks';
import { type Source } from '@/apis/core-api/source-stream';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import styles from './index.module.scss';
import { sourceIntegrationLabelKey, sourceTypeLabelKey } from './source-types';
import { ButtonPermission } from '@/common-types/button-permission';

type SourcePickerOptions = {
  onSelect: (source: Source) => void;
  selectedIds?: RuntimeInt64[];
  currentId?: RuntimeInt64;
  disabledReason?: (source: Source) => string | undefined;
  onCreate?: () => void;
  mqttBroker?: boolean;
};

export default function SourcePicker({ onClose, ...options }: SourcePickerOptions & { onClose: () => void }) {
  const t = useTranslate();
  return (
    <ProModal
      open
      title={t(options.mqttBroker ? 'MqttBroker' : 'SourceStream.chooseSource')}
      onCancel={onClose}
      footer={null}
      width={760}
    >
      <SourcePickerList {...options} />
    </ProModal>
  );
}

export function SourcePickerList({
  onSelect,
  selectedIds = [],
  currentId,
  disabledReason,
  onCreate,
  mqttBroker,
}: SourcePickerOptions) {
  const { api: sourceStreamApi, nodeId } = useSourceStreamScope();
  const t = useTranslate();
  const [search, setSearch] = useState('');
  const [page, setPage] = useState(1);
  const query = useDebounce(search.trim(), { wait: 250 });
  const { data, loading, error, refresh } = useRequest(
    () => sourceStreamApi.sources({ page, size: 20, search: query, protocol: mqttBroker ? 'mqtt' : undefined }),
    { refreshDeps: [page, query, mqttBroker] }
  );
  const pending = loading || query !== search.trim();
  const protocols = [...new Set((data?.list ?? []).map((source) => sourceTypeLabelKey(source.document ?? source)))];
  return (
    <div className={styles.section}>
      <Input
        autoFocus
        allowClear
        size="large"
        prefix={<Search />}
        value={search}
        placeholder={t('SourceStream.search')}
        aria-label={t('SourceStream.search')}
        onChange={(event) => {
          setSearch(event.target.value);
          setPage(1);
        }}
      />
      {error && (
        <Alert
          type="error"
          message={t('SourceStream.loadFailed')}
          action={<ComButton onClick={refresh}>{t('SourceStream.refresh')}</ComButton>}
        />
      )}
      <Spin spinning={pending}>
        <div className={styles['source-picker-results']} aria-busy={pending}>
          {!error &&
            protocols.map((protocol) => (
              <section key={protocol} className={styles['source-picker-group']}>
                <h4>{t(protocol)}</h4>
                {data?.list
                  .filter((source) => sourceTypeLabelKey(source.document ?? source) === protocol)
                  .map((source) => {
                    const selected = selectedIds.some((id) => sameRuntimeInt64(id, source.id));
                    const current = currentId !== undefined && sameRuntimeInt64(source.id, currentId);
                    const reason =
                      source.document && !(nodeId && source.protocol === 'rtsp')
                        ? disabledReason?.(source)
                        : t('SourceStream.forbidden');
                    return (
                      <button
                        key={source.id}
                        type="button"
                        className={styles['source-choice']}
                        aria-current={current || undefined}
                        disabled={pending || selected || !!reason}
                        onClick={() => onSelect(source)}
                      >
                        <SourceProtocolIcon protocol={protocolIconId(source.document ?? source)} />
                        <span className={styles['list-copy']}>
                          <strong>{source.name}</strong>
                          <span>{t(sourceIntegrationLabelKey(source.document ?? source))}</span>
                          {!source.builtin && (
                            <span className={styles['source-endpoint']}>{source.document?.endpoint}</span>
                          )}
                          {reason && <span className={styles.muted}>{reason}</span>}
                        </span>
                        <span className={styles['source-choice-status']}>
                          {t(selected ? 'SourceStream.alreadyAdded' : sourceHealthLabelKey(source))}
                        </span>
                        {selected || current ? <Checkmark /> : <Add />}
                      </button>
                    );
                  })}
              </section>
            ))}
          {!pending && !error && !data?.list.length && <Empty description={t('SourceStream.noObjects')} />}
        </div>
      </Spin>
      <Pagination
        current={page}
        pageSize={20}
        total={data?.total ?? 0}
        onChange={setPage}
        hideOnSinglePage
        showSizeChanger={false}
        disabled={pending}
      />
      {onCreate && (
        <ComButton auth={ButtonPermission['uns.sourceManage']} icon={<Add />} onClick={onCreate}>
          {t(mqttBroker ? 'Workflow.addMqttConnection' : 'SourceStream.addSource')}
        </ComButton>
      )}
    </div>
  );
}
