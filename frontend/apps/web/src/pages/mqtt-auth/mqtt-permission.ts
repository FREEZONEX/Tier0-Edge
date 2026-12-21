import { useBaseStore } from '@/stores/base';

export function useMqttAccess() {
  return useBaseStore(
    (state) =>
      state.systemInfo?.managedMqttEnabled === true &&
      (state.systemInfo?.authEnable === false ||
        state.currentUserInfo?.superAdmin === true ||
        !!state.currentUserInfo?.resourceKeys?.includes('mqtt.auth.manage'))
  );
}
