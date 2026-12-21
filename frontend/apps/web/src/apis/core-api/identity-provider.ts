import { coreApi, iamApi } from './core-adapter';

export type IdentityProvider = {
  id: string;
  name: string;
  iconFileId: number;
  defaultUserGroupId: number;
  issuer: string;
  clientId: string;
  authMethod: 'client_secret_basic' | 'client_secret_post' | 'none';
  scopes: string[];
  enabled: boolean;
  allowRegistration: boolean;
  revision: number;
  hasSecret: boolean;
  redirectUri: string;
};
export type IdentityProviderInput = Omit<IdentityProvider, 'id' | 'hasSecret' | 'redirectUri'> & {
  clientSecret?: string;
};
const path = '/identity-providers';
export const listIdentityProviders = async (): Promise<{ list: IdentityProvider[]; enabled: boolean }> =>
  iamApi.get(path);
export const saveIdentityProvider = async (
  id: string | undefined,
  data: IdentityProviderInput
): Promise<{ provider: IdentityProvider }> => (id ? iamApi.put(`${path}/${id}`, data) : iamApi.post(path, data));
export const deleteIdentityProvider = async (id: string) => iamApi.delete(`${path}/${id}`);
export const testIdentityProvider = async (id: string) => iamApi.post(`${path}/${id}/test`);

export const identityProviderIconPreview = (fileId: number) => `/api/core/assets/${fileId}/download`;
export const uploadIdentityProviderIcon = async (file: File): Promise<number> => {
  const response = await coreApi.uploads('/assets', [{ name: 'files', value: file, fileName: file.name }], {
    method: 'post',
  });
  const list = response?.list ?? response?.data?.list;
  const id = Number(list?.[0]?.fileId);
  if (!id) throw new Error('identityProvider.iconInvalid');
  return id;
};

export const getIdentityProviderGroups = async (): Promise<{ value: number; label: string }[]> => {
  const groups: { value: number; label: string }[] = [];
  for (let page = 1; ; page++) {
    const response = await iamApi.get('/user-groups', { params: { page, size: 100 } });
    const list = response.list || [];
    groups.push(
      ...list.map((g: { groupId: number; groupName: string }) => ({ value: Number(g.groupId), label: g.groupName }))
    );
    if (!list.length || groups.length >= response.total) return groups;
  }
};
