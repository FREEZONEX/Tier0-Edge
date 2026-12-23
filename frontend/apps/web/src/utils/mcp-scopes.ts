export type McpAccessPreset = 'read' | 'write' | 'all';

export const MCP_APP_DEPLOY_SCOPE = 'uns.app.deploy';
export const MCP_APP_ROLES_SCOPE = 'uns.app.roles';
export const MCP_MQTT_MANAGE_SCOPE = 'mqtt.manage';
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
const fullOnlyScopes = [
  'uns.stream.deploy',
  'uns.stream.execute',
  'stream.requests.read',
  'stream.requests.invoke',
  'stream.requests.write',
  'uns.delete',
];

export const mcpCanRequestAppDeploy = (requested: string[], available: string[]) =>
  deployScopes.every((scope) => requested.includes(scope) && available.includes(scope));

export const mcpCanRequestMQTT = (requested: string[], available: string[]) =>
  ['uns.read', MCP_MQTT_MANAGE_SCOPE].every((scope) => requested.includes(scope) && available.includes(scope));

// Lower presets require explicit consent for deployment and MQTT. Roles are Full Access only.
export const mcpPresetScopes = (
  preset: McpAccessPreset,
  requested: string[],
  available: string[],
  options: { deploy?: boolean; mqtt?: boolean } = {}
) => {
  const scopes = preset === 'read' ? readScopes : [...readScopes, ...writeScopes];
  const allowed = preset === 'all' ? [...scopes, ...fullOnlyScopes] : scopes;
  const selected = new Set(allowed.filter((scope) => requested.includes(scope) && available.includes(scope)));
  if ((preset === 'all' || options.deploy) && mcpCanRequestAppDeploy(requested, available)) {
    deployScopes.forEach((scope) => selected.add(scope));
    if (preset === 'all' && requested.includes(MCP_APP_ROLES_SCOPE) && available.includes(MCP_APP_ROLES_SCOPE)) {
      selected.add(MCP_APP_ROLES_SCOPE);
    }
  }
  if ((preset === 'all' || options.mqtt) && mcpCanRequestMQTT(requested, available)) {
    selected.add(MCP_MQTT_MANAGE_SCOPE);
  }
  return [...selected];
};

export const mcpGrantPreset = (scopes: string[]): McpAccessPreset => {
  if (scopes.includes(MCP_APP_ROLES_SCOPE) || fullOnlyScopes.some((scope) => scopes.includes(scope))) return 'all';
  const hasDeploy = scopes.includes(MCP_APP_DEPLOY_SCOPE);
  return scopes.some((scope) => writeScopes.includes(scope) && !(hasDeploy && scope === 'uns.app.manage'))
    ? 'write'
    : 'read';
};
