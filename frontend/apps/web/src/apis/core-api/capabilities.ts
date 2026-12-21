import { message } from 'antd';
import { getIntl } from '@/stores/i18n-store';
import { operationUnavailableReason, readinessReasonKey } from './capability-operation';
import { ApiWrapper, CustomAxiosConfigEnum } from '@/utils/request';
import {
  validateCapabilityDiscovery,
  type CapabilityDiscoverResponse,
} from '../../../../../../packages/app-data-client/src/capabilities';
export type {
  CapabilityOperation,
  PublicCapability,
} from '../../../../../../packages/app-data-client/src/capabilities';
const api = new ApiWrapper('/api/core/v2/capabilities');
// Normal session bridge; the browser never creates or stores an API key.
type SessionCapabilityResponse = Omit<CapabilityDiscoverResponse, 'product'> & {
  product: CapabilityDiscoverResponse['product'] | 'edge';
};
export async function discoverCapabilities(signal?: AbortSignal): Promise<SessionCapabilityResponse> {
  const raw = await api.post(
    '/discover',
    {},
    { signal, [CustomAxiosConfigEnum.NoCode]: true, [CustomAxiosConfigEnum.NoMessage]: true }
  );
  // Native Edge has the Enterprise operation contract, with its own session product identity.
  if (raw?.product === 'edge') {
    return { ...validateCapabilityDiscovery({ ...raw, product: 'enterprise' }), product: 'edge' };
  }
  return validateCapabilityDiscovery(raw);
}

export async function checkStreamPublishReadiness(silent = false): Promise<void> {
  let reason: string | undefined;
  try {
    const { capabilities } = await discoverCapabilities();
    const stream = capabilities.find((item) => item.code === 'stream');
    reason = operationUnavailableReason(stream?.operations?.find((item) => item.operation === 'deploy'));
  } catch {
    reason = 'DEPENDENCIES_NOT_READY';
  }
  if (reason) {
    const msg = readinessReasonKey(reason);
    if (!silent) message.error(getIntl(msg));
    throw Object.assign(new Error(msg), { msg });
  }
}
