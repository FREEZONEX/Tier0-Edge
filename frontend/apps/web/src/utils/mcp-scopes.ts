export type McpAccessPreset = 'read' | 'write' | 'all';

export const MCP_APP_DEPLOY_SCOPE = 'uns.app.deploy';
const deployScopes = ['uns.read', 'uns.app.manage', MCP_APP_DEPLOY_SCOPE];
const readScopes = ['uns.read', 'uns.source', 'uns.stream', 'uns.app.read'];
const writeScopes = [
  'uns.model.manage',
  'uns.write',
  'uns.source.manage',
  'uns.source.credentials',
  'uns.stream.manage',
  'uns.app.manage',
];

export const mcpCanRequestAppDeploy = (requested: string[], available: string[]) =>
  deployScopes.every((scope) => requested.includes(scope) && available.includes(scope));

// Deployment is separate from every preset, including "all".
export const mcpPresetScopes = (preset: McpAccessPreset, requested: string[], available: string[], deploy = false) => {
  const scopes = preset === 'read' ? readScopes : [...readScopes, ...writeScopes];
  const allowed = preset === 'all' ? [...scopes, 'uns.delete'] : scopes;
  const selected = allowed.filter((scope) => requested.includes(scope) && available.includes(scope));
  if (!deploy || !mcpCanRequestAppDeploy(requested, available)) return selected;
  return [...new Set([...selected, ...deployScopes])];
};

export const mcpGrantPreset = (scopes: string[]): McpAccessPreset => {
  if (scopes.includes('uns.delete')) return 'all';
  const hasDeploy = scopes.includes(MCP_APP_DEPLOY_SCOPE);
  return scopes.some((scope) => writeScopes.includes(scope) && !(hasDeploy && scope === 'uns.app.manage'))
    ? 'write'
    : 'read';
};
