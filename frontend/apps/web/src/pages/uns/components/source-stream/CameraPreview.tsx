import { useEffect, useState, type FC } from 'react';
import { Alert, Spin } from 'antd';
import { Camera, Renew } from '@carbon/icons-react';
import { previewSourceCamera, type Source } from '@/apis/core-api/source-stream';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import { formatRegistryTime } from './registry-time';
import styles from './camera.module.scss';

const CameraPreview: FC<{ source: Source; disabled: boolean }> = ({ source, disabled }) => {
  const t = useTranslate();
  const [attempt, setAttempt] = useState(0);
  const [frame, setFrame] = useState<{ url: string; captureMs: number }>();
  const [resolution, setResolution] = useState<string>();
  const [error, setError] = useState<string>();
  const loading = !!attempt && !resolution && !error;
  const refresh = () => {
    setFrame(undefined);
    setResolution(undefined);
    setError(undefined);
    setAttempt((n) => n + 1);
  };

  useEffect(() => {
    if (!attempt) return;
    const request = new AbortController();
    let url: string | undefined;
    previewSourceCamera(source.id, source.configRevision, request.signal)
      .then((result) => {
        if (request.signal.aborted) return;
        if ('error' in result) {
          setError(result.error);
          return;
        }
        url = URL.createObjectURL(result.image);
        setFrame({ url, captureMs: result.captureMs });
      })
      .catch(() => {
        if (!request.signal.aborted) setError('SourceStream.camera.previewFailed');
      });
    return () => {
      request.abort();
      if (url) URL.revokeObjectURL(url);
    };
  }, [source.id, source.configRevision, attempt]);

  return (
    <>
      <ComButton auth={ButtonPermission['uns.sourceManage']} disabled={disabled} icon={<Camera />} onClick={refresh}>
        {t('SourceStream.camera.preview')}
      </ComButton>
      {!!attempt && (
        <ProModal
          open
          title={source.name}
          onCancel={() => setAttempt(0)}
          footer={
            <div className={styles.actions}>
              <span>{frame && resolution && `${resolution} · ${formatRegistryTime(frame.captureMs)}`}</span>
              <ComButton icon={<Renew />} loading={loading} disabled={disabled} onClick={refresh}>
                {t('SourceStream.refresh')}
              </ComButton>
            </div>
          }
        >
          <div className={styles.frame} aria-busy={loading}>
            {loading && <Spin />}
            {error ? (
              <Alert type="error" showIcon message={t(error)} />
            ) : (
              frame && (
                <img
                  src={frame.url}
                  alt={source.name}
                  onLoad={({ currentTarget }) =>
                    setResolution(`${currentTarget.naturalWidth} × ${currentTarget.naturalHeight}`)
                  }
                  onError={() => setError('SourceStream.camera.previewFailed')}
                />
              )
            )}
          </div>
        </ProModal>
      )}
    </>
  );
};

export default CameraPreview;
