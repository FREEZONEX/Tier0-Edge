import { createContext, useContext } from 'react';
import { localWorkspaceMetadata } from './connect-workspace';
import { unsV2Api } from './uns-v2';
import { sourceStreamApi } from './source-stream';
import { loadMetadata, metadataApi } from './uns-metadata';
import type { EngineerSite } from './engineer-site-access';

export const localSourceScope = {
  readOnly: false,
  engineerSite: undefined as EngineerSite | undefined,
  api: sourceStreamApi,
  workspaceMetadata: localWorkspaceMetadata,
  dataAction: unsV2Api.dataAction,
  nodeId: undefined as string | undefined,
  loadMetadata,
  saveMetadata: metadataApi.save,
  findMetadata: metadataApi.find,
};
export const SourceStreamScopeContext = createContext(localSourceScope);
export const useSourceStreamScope = () => useContext(SourceStreamScopeContext);
export const useSourceStreamApi = () => useSourceStreamScope().api;
