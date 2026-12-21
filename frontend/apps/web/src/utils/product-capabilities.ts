import type { SystemInfoProps } from '@/stores/types';

// Support/policy comes from Backend, independently of transient runtime health.
export const capabilityEnabled = (info: SystemInfoProps, capability: string) =>
  info.capabilities?.[capability]?.enabled === true;

// K3s has a workload provider for Local Runtime without exposing Docker's console.
export const localRuntimeEnabled = (info: SystemInfoProps) =>
  capabilityEnabled(info, 'runtime') && (capabilityEnabled(info, 'containerConsole') || info.runtimeMode === 'k3s');

export const capabilityAllowsPath = (info: SystemInfoProps, path?: string) => {
  if (!path?.startsWith('/') || path.startsWith('//')) return true;
  const pathname = path.split(/[?#]/, 1)[0].replace(/\/+$/, '').toLowerCase();
  return !Object.entries(info.capabilities || {}).some(
    ([name, capability]) =>
      !capability.enabled &&
      !(
        name === 'containerConsole' &&
        pathname === '/runtime' &&
        info.runtimeMode === 'k3s' &&
        localRuntimeEnabled(info)
      ) &&
      capability.pages.some((page) => pathname === `/${page}` || pathname.startsWith(`/${page}/`))
  );
};
