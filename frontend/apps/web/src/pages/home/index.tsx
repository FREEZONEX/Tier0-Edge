import { localRuntimeEnabled } from '@/utils/product-capabilities';
import { productName } from '@/utils/product-edition';
import { useCallback, useEffect, useRef, useState } from 'react';
import { AuthButton } from '@/components/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import styles from './index.module.scss';
import { useActivate } from '@/contexts/tabs-lifecycle-context.ts';
import ComLayout from '@/components/com-layout';
import ComContent from '@/components/com-layout/ComContent';
import { fetchBaseStore, useBaseStore } from '@/stores/base';
import { useTranslate } from '@/hooks';
import { getRuntimeMetrics, type RuntimeMetrics } from '@/apis/core-api/system-config';
import { useNavigate } from 'react-router';

import RecentWork from './RecentWork';
import { useNativeAppRoleAccess } from '@/hooks/use-native-app-roles';
import ComEmpty from '@/components/com-empty';
import { hostMetricErrorKey } from '@/pages/fleet-shared/host-metrics';

type MetricItem = {
  key: string;
  label: string;
  value: string;
  meta?: string;
  metaUsed?: string;
  metaTotal?: string;
  percent?: number;
};

const formatNumber = (value?: number) => new Intl.NumberFormat().format(Number(value || 0));

const formatBytes = (value?: number) => {
  const bytes = Number(value || 0);
  if (!bytes) return '-';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let size = bytes;
  let index = 0;
  while (size >= 1024 && index < units.length - 1) {
    size /= 1024;
    index += 1;
  }
  return `${size >= 10 || index === 0 ? size.toFixed(0) : size.toFixed(1)} ${units[index]}`;
};

const SectionHeader = ({ title, description }: { title: string; description?: string }) => (
  <div className={styles['section-header']}>
    <h2>{title}</h2>
    {description ? <p>{description}</p> : null}
  </div>
);

const NodeResourcesPanel = ({ metrics, onOpen }: { metrics?: RuntimeMetrics; onOpen: () => void }) => {
  const showRuntime = useBaseStore((state) => localRuntimeEnabled(state.systemInfo));
  const formatMessage = useTranslate();
  const cpuMetric = metrics?.hostCpu || metrics?.cpu;
  const memoryMetric = metrics?.hostMemory || metrics?.memory;
  const disk = metrics?.disk;
  const diskPercent =
    disk?.available !== false && Number(disk?.totalBytes) > 0 && Number.isFinite(disk?.usagePercent)
      ? disk?.usagePercent
      : undefined;
  const hasMetrics = Boolean(metrics?.collectedAt || cpuMetric || memoryMetric || metrics?.disk);
  const cpuAvailable = cpuMetric && cpuMetric.available !== false;
  const memoryAvailable = memoryMetric && memoryMetric.available !== false;
  const cpuError = hostMetricErrorKey(cpuMetric?.errorCode);
  const memoryError = hostMetricErrorKey(memoryMetric?.errorCode);
  const diskError = hostMetricErrorKey(disk?.errorCode || memoryMetric?.errorCode);
  const metricItems: MetricItem[] = [
    {
      key: 'cpu',
      label: formatMessage('home.nodeCpu'),
      value: cpuAvailable ? `${Number(cpuMetric.usagePercent || 0).toFixed(1)}%` : '-',
      meta:
        !cpuAvailable && cpuError
          ? formatMessage(cpuError)
          : cpuMetric?.logicalCores
            ? formatMessage('home.nodeCpuMeta', { count: formatNumber(cpuMetric.logicalCores) })
            : undefined,
      percent: cpuAvailable ? cpuMetric.usagePercent : undefined,
    },
    {
      key: 'memory',
      label: formatMessage('home.nodeMemory'),
      value: memoryAvailable ? `${Number(memoryMetric.usagePercent || 0).toFixed(1)}%` : '-',
      meta: !memoryAvailable && memoryError ? formatMessage(memoryError) : undefined,
      metaUsed: memoryAvailable ? formatBytes(memoryMetric.usedBytes) : undefined,
      metaTotal: memoryAvailable ? formatBytes(memoryMetric.totalBytes) : undefined,
      percent: memoryAvailable ? memoryMetric.usagePercent : undefined,
    },
    {
      key: 'disk',
      label: formatMessage('home.nodeDisk'),
      value: diskPercent === undefined ? '—' : `${diskPercent.toFixed(1)}%`,
      meta: formatMessage(diskError || 'home.diskUnavailable'),
      metaUsed: diskPercent === undefined ? undefined : disk?.usedBytes === 0 ? '0 B' : formatBytes(disk?.usedBytes),
      metaTotal: diskPercent === undefined ? undefined : formatBytes(disk?.totalBytes),
      percent: diskPercent,
    },
  ];

  return (
    <section className={styles['node-resource-panel']}>
      <div className={styles['resource-summary']}>
        <SectionHeader
          title={formatMessage('home.nodeResources')}
          description={formatMessage('home.nodeResourcesDesc')}
        />
        {showRuntime && (
          <AuthButton
            auth={ButtonPermission['FleetRuntime.view']}
            type="primary"
            className={styles['runtime-action']}
            onClick={onOpen}
          >
            {formatMessage('fleet.runtime.title')}
          </AuthButton>
        )}
      </div>
      {hasMetrics ? (
        <div className={styles['resource-metrics']}>
          {metricItems.map((item) => (
            <div className={styles['resource-card']} key={item.key}>
              <span className={styles['resource-label']}>{item.label}</span>
              <strong className={styles['resource-value']}>{item.value}</strong>
              {item.percent !== undefined && (
                <div className={styles['resource-meter']}>
                  <i style={{ width: `${Math.min(Math.max(item.percent, 0), 100)}%` }} />
                </div>
              )}
              {item.metaUsed || item.metaTotal ? (
                <em className={styles['resource-meta']}>
                  <span className={styles['resource-meta-used']}>{item.metaUsed || '-'}</span>
                  <span className={styles['resource-meta-total']}>{` / ${item.metaTotal || '-'}`}</span>
                </em>
              ) : (
                <em className={styles['resource-meta']}>{item.meta}</em>
              )}
            </div>
          ))}
        </div>
      ) : (
        <div className={styles['empty-state']}>
          <ComEmpty description={formatMessage('home.nodeResourcesEmpty')} />
        </div>
      )}
    </section>
  );
};

const Index = () => {
  const formatMessage = useTranslate();
  const canManageApps = useNativeAppRoleAccess();
  const userId = useBaseStore((state) => state.currentUserInfo?.sub);
  const navigate = useNavigate();
  const appTitle = useBaseStore((state) => state.systemInfo?.appTitle || productName(state.systemInfo));
  const isAdmin = useBaseStore((state) => state.currentUserInfo?.superAdmin === true);

  const [initialLoading, setInitialLoading] = useState(false);
  const [runtimeMetrics, setRuntimeMetrics] = useState<RuntimeMetrics>();
  const hasLoadedHomeRef = useRef(false);

  const loadHome = useCallback(
    async (options: { silent?: boolean } = {}) => {
      const showLoading = !options.silent && !hasLoadedHomeRef.current;
      if (showLoading) {
        setInitialLoading(true);
      }
      try {
        if (isAdmin) {
          try {
            setRuntimeMetrics(await getRuntimeMetrics());
          } catch {
            setRuntimeMetrics(undefined);
          }
        } else {
          setRuntimeMetrics(undefined);
        }
        hasLoadedHomeRef.current = true;
      } finally {
        if (showLoading) {
          setInitialLoading(false);
        }
      }
    },
    [isAdmin]
  );

  useEffect(() => {
    fetchBaseStore?.();
  }, []);

  useEffect(() => {
    void loadHome();
  }, [loadHome]);

  useEffect(() => {
    if (!isAdmin) return;
    let active = true;
    const timer = window.setInterval(() => {
      getRuntimeMetrics()
        .then((metrics) => {
          if (active) setRuntimeMetrics(metrics);
        })
        .catch(() => {
          // 临时刷新失败时保留上一次成功采样，避免卡片闪空。
        });
    }, 5000);
    return () => {
      active = false;
      window.clearInterval(timer);
    };
  }, [isAdmin]);

  useActivate(() => {
    fetchBaseStore?.();
    void loadHome({ silent: true });
  });

  return (
    <ComLayout className={styles['home-page']} loading={initialLoading}>
      <ComContent title={<div />} hasBack={false} mustShowTitle={false}>
        <div className={styles['home-shell']}>
          <header className={styles['welcome-block']}>
            <h1 className={styles['welcome-title']}>
              {formatMessage('common.welcome', { appTitle }, `Welcome to ${appTitle}!`)}
            </h1>
          </header>

          <div className={styles['home-content']}>
            {isAdmin ? <NodeResourcesPanel metrics={runtimeMetrics} onOpen={() => navigate('/runtime')} /> : null}

            {canManageApps && userId && <RecentWork key={userId} />}
          </div>
        </div>
      </ComContent>
    </ComLayout>
  );
};

export default Index;
