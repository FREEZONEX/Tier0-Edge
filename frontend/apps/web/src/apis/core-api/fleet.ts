import { coreApi } from './core-adapter';

export interface FleetHostSummary {
  hostname: string;
  os: string;
  arch: string;
  logicalCPU: number;
  cpu?: {
    usagePercent: number;
    available: boolean;
    errorCode?: string;
  };
  memory?: {
    totalBytes: number;
    usedBytes: number;
    available: boolean;
    errorCode?: string;
  };
  disks?: Array<{
    name: string;
    mountPoint?: string;
    totalBytes: number;
    usedBytes: number;
    available: boolean;
    errorCode?: string;
  }>;
}

export type FleetAgentAvailability = 'available' | 'error' | 'notConfigured' | 'unavailable';

export interface FleetCurrentAgentStatus {
  availability: FleetAgentAvailability;
  errorCode?: string;
  service?: string;
  version?: string;
  protocolVersion?: string;
  startedAt?: number;
  configured?: boolean;
  connectionState?: 'connected' | 'disconnected' | 'unconfigured';
  fleetNodeID?: string;
  centerURL?: string;
  installationID?: string;
  composeProjectName?: string;
  host?: FleetHostSummary;
  capabilities?: string[];
}

export interface FleetCurrentNode {
  planCode: string;
  role: 'center' | 'edge';
  agent: FleetCurrentAgentStatus;
}

export interface FleetContainerPort {
  containerPort: number;
  protocol: string;
  hostIP?: string;
  hostPort?: string;
}

export interface FleetContainerSummary {
  containerName?: string;
  supersededBy?: string;
  containerID: string;
  serviceName: string;
  displayName: string;
  image: string;
  state: string;
  healthStatus: string;
  restartCount: number;
  startedAt: number;
  restartable: boolean;
  ports: FleetContainerPort[];
  composeService?: string;
  composeProject?: string;
  labels: Record<string, string>;
}

export interface FleetContainerHealthCheck {
  startedAt: number;
  finishedAt: number;
  exitCode: number;
}

export interface FleetContainerHealth {
  status: string;
  failingStreak: number;
  lastCheck?: FleetContainerHealthCheck;
}

export interface FleetContainerDetail extends FleetContainerSummary {
  imageID: string;
  createdAt: number;
  finishedAt: number;
  health: FleetContainerHealth;
}

export interface FleetContainerCollectionError {
  containerID?: string;
  code: string;
}

export interface FleetContainerSnapshot {
  snapshotID: string;
  observedAt: number;
  installationID: string;
  engine: {
    version: string;
    apiVersion: string;
    os: string;
    arch: string;
  };
  containers: FleetContainerSummary[];
  summary: {
    historical?: number;
    total: number;
    running: number;
    unhealthy: number;
  };
  partial: boolean;
  errors: FleetContainerCollectionError[];
}

export interface FleetContainerLogsReq {
  tail?: number;
  since?: number;
  timestamps?: boolean;
  limitBytes?: number;
}

export interface FleetContainerLogsResp {
  operationID?: string;
  containerID: string;
  logs: string;
  lineCount: number;
  bytes: number;
  truncated: boolean;
  observedAt: number;
}

export interface RestartFleetContainerReq {
  requestID?: string;
}

export interface RestartFleetContainerResp {
  operationID: string;
  containerID: string;
  status: 'failed' | 'succeeded';
  startedAt: number;
  finishedAt: number;
  container: FleetContainerSummary;
}

const currentContainerPath = (containerID: string) => `/fleet/current/containers/${encodeURIComponent(containerID)}`;

export const getCurrentFleetNode = async (): Promise<FleetCurrentNode> => coreApi.get('/fleet/current');

export const configureCurrentFleetConnection = async (data: {
  accessToken: string;
}): Promise<FleetCurrentAgentStatus> => coreApi.put('/fleet/current/connection', data, { _noMessage: true });

export const getCurrentFleetContainers = async (): Promise<FleetContainerSnapshot> =>
  coreApi.get('/fleet/current/containers');

export const getCurrentFleetContainer = async (containerID: string): Promise<FleetContainerDetail> =>
  coreApi.get(currentContainerPath(containerID));

export const getCurrentFleetContainerLogs = async (
  containerID: string,
  data: FleetContainerLogsReq
): Promise<FleetContainerLogsResp> => coreApi.post(`${currentContainerPath(containerID)}/logs`, data);

export const restartCurrentFleetContainer = async (
  containerID: string,
  data: RestartFleetContainerReq = {}
): Promise<RestartFleetContainerResp> => coreApi.post(`${currentContainerPath(containerID)}/restart`, data);
