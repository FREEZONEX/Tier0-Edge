import { CustomAxiosConfigEnum } from '@/utils/request';
import { coreApi } from './core-adapter';

const quiet = { [CustomAxiosConfigEnum.NoMessage]: true };

export type UnsTemplateSummary = {
  directories: number;
  topics: number;
  collections: number;
  records: number;
  truncated: number;
};

export type UnsTemplateNode = {
  id: string;
  kind: 'directory' | 'topic';
  name: string;
  parentId?: string;
  path: string;
};

export type UnsTemplateCollection = {
  id: string;
  name: string;
  parentId?: string;
  path: string;
  records: number;
};

export type UnsTemplateExportable = {
  summary: UnsTemplateSummary;
  nodes: UnsTemplateNode[];
  collections: UnsTemplateCollection[];
};

export type UnsTemplatePlanNode = {
  id: string;
  kind: string;
  name: string;
  path: string;
  action: 'create' | 'reuse' | 'conflict';
};

export type UnsTemplatePlanCollection = {
  collectionId: string;
  name: string;
  path: string;
  action: 'create' | 'reuse' | 'conflict';
  records: number;
  truncated: boolean;
};

export type UnsTemplatePreview = {
  meta: {
    templateId: string;
    name: string;
    description?: string;
    version: number;
    exportedAt: string;
  };
  summary: UnsTemplateSummary;
  nodes: UnsTemplatePlanNode[];
  collections: UnsTemplatePlanCollection[];
  conflicts?: string[];
};

export type UnsTemplateImportResult = {
  directories: number;
  topics: number;
  collections: number;
  records: number;
  reused: number;
  conflicts: number;
};

export const getUnsTemplateExportable = () =>
  coreApi.get('/uns/templates/exportable', quiet) as Promise<UnsTemplateExportable>;

export const exportUnsTemplate = (data: {
  includeRecords?: boolean;
  all?: boolean;
  nodeIds?: string[];
  collectionIds?: string[];
  name?: string;
}) =>
  coreApi.post('/uns/templates/export', data, {
    ...quiet,
    responseType: 'blob',
    timeout: 0,
    [CustomAxiosConfigEnum.NoCode]: true,
  }) as Promise<Blob>;

export const uploadUnsTemplate = async (file: File) => {
  const result = (await coreApi.uploads('/assets', [{ name: 'file', value: file, fileName: file.name }], {
    ...quiet,
    method: 'post',
    timeout: 0,
  })) as { list: { filePath: string }[] };
  return result.list[0];
};

export const previewUnsTemplate = (data: { fileId: string; targetRootId?: string }) =>
  coreApi.post('/uns/templates/preview', data, quiet) as Promise<UnsTemplatePreview>;

export const importUnsTemplate = (data: {
  fileId: string;
  targetRootId?: string;
  idempotencyKey: string;
  nodeIds?: string[];
  collectionIds?: string[];
}) =>
  coreApi.post('/uns/templates/import', data, {
    ...quiet,
    timeout: 0,
  }) as Promise<UnsTemplateImportResult>;
