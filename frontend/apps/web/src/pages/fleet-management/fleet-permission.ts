import { useBaseStore } from '@/stores/base';

export function useFleetConnectionAccess() {
  const user = useBaseStore((state) => state.currentUserInfo);
  const authEnable = useBaseStore((state) => state.systemInfo?.authEnable);
  const allowed =
    authEnable === false || user?.superAdmin === true || !!user?.resourceKeys?.includes('fleet.connection.manage');
  return { allowed };
}
