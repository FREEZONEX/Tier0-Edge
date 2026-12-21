import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { useMemo, useState, type FC } from 'react';
import { Alert, App, Space } from 'antd';
import { editorProgramDocument, isProgramDocument } from '@/apis/core-api/source-stream-program-codec';
import { type Stream, type StreamVersion } from '@/apis/core-api/source-stream';
import { ButtonPermission } from '@/common-types/button-permission';
import { usePagination, useTranslate } from '@/hooks';
import ComButton from '@/components/com-button';
import ProTable from '@/components/pro-table';
import ProModal from '@/components/pro-modal';
import StreamReadme from './StreamReadme';
import { programPreview } from './program-preview';
import { openConfirmModal } from '@/components/confirm-modal';
import styles from './index.module.scss';

const ProgramVersions: FC<{ stream: Stream; readOnly?: boolean; onChanged: (stream: Stream) => void }> = ({
  stream,
  readOnly,
  onChanged,
}) => {
  const sourceStreamApi = useSourceStreamApi();
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const [failed, setFailed] = useState(false);
  const [selected, setSelected] = useState<StreamVersion>();
  const document = useMemo(() => selected && editorProgramDocument(selected.document), [selected]);
  const preview = useMemo(() => (isProgramDocument(document) ? programPreview(document) : undefined), [document]);
  const { data, loading, pagination } = usePagination<StreamVersion>({
    fetchApi: async ({ pageNo }: { pageNo: number }) => {
      try {
        const r = await sourceStreamApi.versions(stream.id, pageNo);
        setFailed(false);
        return { data: r.list, total: r.total, pageNo };
      } catch (error) {
        setFailed(true);
        throw error;
      }
    },
  });
  const rollback = (version: StreamVersion) =>
    openConfirmModal(modal, {
      title: t('SourceStream.rollback'),
      content: t('SourceStream.rollbackHint'),
      okText: t('common.confirm'),
      cancelText: t('common.cancel'),
      onOk: async () => {
        const result = await sourceStreamApi.rollback(stream.id, version.id, stream.revision, 0);
        onChanged(result);
        setSelected(undefined);
        message.info(t(result.pendingVersion ? 'SourceStream.deployPending' : 'SourceStream.deployed'));
      },
    });
  return (
    <div className={styles.section}>
      {failed && <Alert type="error" showIcon message={t('SourceStream.loadFailed')} />}
      <ProTable
        rowKey="id"
        dataSource={data}
        loading={loading}
        pagination={pagination}
        onRow={(version: StreamVersion) => ({ onClick: () => setSelected(version) })}
        columns={[
          { title: t('SourceStream.version'), dataIndex: 'id', width: 180 },
          {
            title: t('SourceStream.activatedAt'),
            dataIndex: 'activatedAt',
            width: 180,
            render: (time?: number) => (time ? new Date(time).toLocaleString() : t('SourceStream.notActivated')),
          },
          {
            title: t('SourceStream.createdAt'),
            dataIndex: 'createdAt',
            width: 180,
            render: (time: number) => new Date(time).toLocaleString(),
          },
          ...(!readOnly
            ? [
                {
                  title: t('common.operation'),
                  key: 'actions',
                  width: 120,
                  render: (_: unknown, version: StreamVersion) => (
                    <ComButton
                      type="link"
                      size="small"
                      auth={ButtonPermission['uns.streamDeploy']}
                      disabled={!version.activatedAt || !!stream.pendingVersion}
                      onClick={(event) => {
                        event.stopPropagation();
                        rollback(version);
                      }}
                    >
                      {t('SourceStream.rollback')}
                    </ComButton>
                  ),
                },
              ]
            : []),
        ]}
      />
      <ProModal
        open={!!selected}
        title={[t('SourceStream.version'), selected?.id].join(' ')}
        width={preview ? 1080 : 760}
        onCancel={() => setSelected(undefined)}
        footer={
          <Space>
            <ComButton onClick={() => setSelected(undefined)}>{t('common.close')}</ComButton>
            {!readOnly && selected && (
              <ComButton
                className={styles['manage-button']}
                auth={ButtonPermission['uns.streamDeploy']}
                disabled={!selected.activatedAt || !!stream.pendingVersion}
                onClick={() => rollback(selected)}
              >
                {t('SourceStream.rollback')}
              </ComButton>
            )}
          </Space>
        }
      >
        {selected &&
          (isProgramDocument(document) ? (
            <StreamReadme
              key={selected.id}
              document={document}
              preview={preview}
              manifest={selected.manifest}
              canManage={false}
            />
          ) : (
            <pre className={styles.code}>{JSON.stringify(selected.document, null, 2)}</pre>
          ))}
      </ProModal>
    </div>
  );
};
export default ProgramVersions;
