import { coreApi } from './core-adapter';
export interface CollectionStorage {
  definitions: { total: number; synced: number; pending: number; failed: number };
  deliveryCenterId: string;
  historicalDelivery: { pending: number; failed: number; centers: number };
  delivery: { received: number; pending: number; committed: number; failed: number };
}
export function getFleetCollectionStorage(): Promise<CollectionStorage> {
  return coreApi.post('/v2/fleet/connection/storage/get', {}, { _noMessage: true });
}
