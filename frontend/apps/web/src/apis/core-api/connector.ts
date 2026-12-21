import { coreApi } from './core-adapter';
import type { TBaseStore } from '@/stores/base/type';

export const canSendToConnector = ({ currentUserInfo }: TBaseStore) =>
  currentUserInfo?.resourceKeys?.includes('system.connector.send') === true;

export type ChatKind = 'teams' | 'feishu' | 'wecom' | 'slack' | 'discord';
export type ConnectorKind = ChatKind | 'webhook' | 'smtp';
export type ConnectorOption = { id: string; revision: number; name: string; kind: ConnectorKind };

type SMTPSettings = {
  host?: string;
  port?: number;
  username?: string;
  from?: string;
  to?: string;
};

export type WebhookHeader = { name: string; value?: string };
type WebhookSettings = {
  method?: 'POST' | 'PUT';
  authType?: 'none' | 'bearer' | 'basic';
  headers?: WebhookHeader[];
  bodyTemplate?: string;
};

export type ChatSettings = {
  titleTemplate?: string;
  messageTemplate?: string;
  messageFormat?: 'text' | 'card' | 'markdown';
  detailUrl?: string;
  senderName?: string;
  mentionUsers?: string[];
  mentionMobiles?: string[];
};

export type Connector = ConnectorOption & {
  enabled: boolean;
  config: SMTPSettings & WebhookSettings & ChatSettings;
  insecureHttp?: boolean;
  hasSigningSecret: boolean;
  hasPassword: boolean;
};

type Target = Pick<ConnectorOption, 'id' | 'revision'>;
export type ConnectorInput = Partial<Target> &
  Pick<Connector, 'kind' | 'name' | 'enabled'> & {
    config: Connector['config'] & { url?: string; signingSecret?: string; password?: string; token?: string };
    clearSigningSecret?: boolean;
    clearPassword?: boolean;
  };

export type ConnectorDelivery = {
  id: string;
  connectorId: string;
  name: string;
  kind: ConnectorKind;
  source: 'test' | 'manual' | 'api' | 'alarm';
  status: 'pending' | 'retrying' | 'sent' | 'failed' | 'canceled';
  attempts: number;
  error: string;
  createdAt: number;
  updatedAt: number;
};

type SendRequest = Target & { title: string; content: string; idempotencyKey: string };
type Queued = { deliveryId: string };

export const listConnectorsApi = (): Promise<Connector[]> => coreApi.get('/connectors/list');
export const getConnectorOptionsApi = (): Promise<ConnectorOption[]> => coreApi.get('/connectors/options');
export const getConnectorHistoryApi = (): Promise<ConnectorDelivery[]> => coreApi.get('/connectors/history');
export const saveConnectorApi = (data: ConnectorInput) => coreApi.post('/connectors/save', data);
export const deleteConnectorApi = ({ id, revision }: Target) => coreApi.post('/connectors/delete', { id, revision });
export const testConnectorApi = ({ id, revision }: Target): Promise<Queued> =>
  coreApi.post('/connectors/test', { id, revision });
export const testConnectorDraftApi = (draft: ConnectorInput): Promise<{ success: boolean }> =>
  coreApi.post('/connectors/test', { draft }, { _noMessage: true });
export const sendConnectorApi = (data: SendRequest): Promise<Queued> => coreApi.post('/connectors/send', data);
