export const HOST_CPU_WARMING_UP = 'FLEET_HOST_CPU_WARMING_UP';

const hostMetricErrorKeys: Record<string, string> = {
  FLEET_HOST_METRICS_NOT_CONFIGURED: 'fleet.host.metricsNotConfigured',
  FLEET_HOST_METRICS_UNAVAILABLE: 'fleet.host.metricsUnavailable',
  [HOST_CPU_WARMING_UP]: 'fleet.host.cpuWarmingUp',
};

export const hostMetricErrorKey = (code?: string) => (code ? hostMetricErrorKeys[code] : undefined);
