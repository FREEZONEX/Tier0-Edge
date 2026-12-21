import { legacyRuntimeInt64, type RuntimeInt64 } from './runtime-int64.ts';
import { coreApi, pageData } from './core-adapter';

export type MqttAuthClient = {
  id: number;
  name?: string;
  clientId: string;
  username: string;
  password: string;
  type: 'device' | 'flow' | 'edge' | 'system';
  typeCode?: number;
  description?: string;
  authStatus?: number;
  connectStatus?: number;
  ip?: string;
  connectedTime?: number;
  clientIdRandomSuffixEnabled?: boolean;
  createdTime?: number;
  updatedTime?: number;
};

export const listMqttAuthClients = async (params?: { type?: string; keyword?: string }, signal?: AbortSignal) => {
  const resp = await coreApi.get('/mqtt/auth-clients', { params, signal });
  return pageData((resp?.list || resp?.data || []) as MqttAuthClient[]);
};

export const createMqttAuthClient = (payload: {
  name?: string;
  type?: 'device' | 'system';
  description?: string;
  clientIdRandomSuffixEnabled?: boolean;
}) => coreApi.post('/mqtt/auth-clients', payload);

export const resetMqttAuthPassword = (id: number | string) => coreApi.post(`/mqtt/auth-clients/${id}/reset-password`);

export const enableMqttAuthClient = (id: number | string) => coreApi.post(`/mqtt/auth-clients/${id}/enable`);

export const disableMqttAuthClient = (id: number | string) => coreApi.post(`/mqtt/auth-clients/${id}/disable`);

export const deleteMqttAuthClient = (id: number | string) => coreApi.delete(`/mqtt/auth-clients/${id}`);

export type MqttSession = { clientId: string; username: string; ip: string; connectedAt: string };
export const listMqttSessions = (
  params: {
    page: number;
    size: number;
    keyword?: string;
  },
  signal?: AbortSignal
): Promise<{ list: MqttSession[]; total?: number; hasNext: boolean }> =>
  coreApi.get('/mqtt/sessions', { params, signal });
export const disconnectMqttSession = (clientID: string) => coreApi.post('/mqtt/sessions/disconnect', { clientID });

export type MqttTopicObserver = {
  username?: string;
  password?: string;
  clientId: string;
  expiresAt: number;
  sources: { sourceID: string; prefix: string; filters: string[]; revision: number }[];
};
export const createMqttTopicObserver = (sourceIds: RuntimeInt64[], signal?: AbortSignal): Promise<MqttTopicObserver> =>
  coreApi.post('/mqtt/topic-observer', { sourceIds: sourceIds.map(legacyRuntimeInt64) }, { signal });
