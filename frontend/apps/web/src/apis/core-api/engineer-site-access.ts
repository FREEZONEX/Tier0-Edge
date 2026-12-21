import { type RuntimeInt64 } from './runtime-int64.ts';

type EngineerAction = 'read' | 'edit' | 'deploy' | 'execute';
export type EngineerSite = {
  nodeId: string;
  name: string;
  actions: Partial<Record<EngineerAction, { all: boolean; streamIds: string[] }>>;
};

export function permitsStream(site: EngineerSite, action: EngineerAction, id?: RuntimeInt64) {
  const scope = site.actions[action];
  return !!scope && (scope.all || (id !== undefined && scope.streamIds.includes(String(id))));
}
