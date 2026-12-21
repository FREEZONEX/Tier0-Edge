export interface FleetManagementLink {
  managementTransport?: 'wss' | 'mqtt5';
  managementStatus?: 'online' | 'offline';
  reportTransport?: 'wss' | 'mqtt5';
  reportCarrier?: 'wss' | 'tls';
  reportStatus?: 'pending' | 'sent' | 'failed' | 'received' | 'stale';
  dataTransport?: 'https' | 'wss';
}
