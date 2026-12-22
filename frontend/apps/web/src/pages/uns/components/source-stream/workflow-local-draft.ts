import { hasRuntimeID, sameRuntimeInt64, type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { readProgramDocument } from './program-document.ts';
import type { StreamIntent } from './protocol-adapters';
import { documentedWorkflow } from './stream-readme.ts';
import type { PlannedTagTable } from './tag-table-acquisition';

export type WorkflowLocalDraft = {
  revision: RuntimeInt64;
  raw: string;
  plannedTagTables: PlannedTagTable[];
  sourceId?: RuntimeInt64;
  createIntent?: StreamIntent;
};

export function workflowDraftKey(userId: string | undefined, nodeId?: string, streamId?: RuntimeInt64) {
  if (!userId) return;
  const scope = [userId, nodeId, streamId === undefined ? 'new' : String(streamId)];
  return `workflow-draft:v1:${JSON.stringify(scope)}`;
}

export function readWorkflowDraft(key: string | undefined, revision: RuntimeInt64): WorkflowLocalDraft | null {
  if (!key) return null;
  try {
    const draft: WorkflowLocalDraft | null = JSON.parse(sessionStorage.getItem(key) ?? 'null');
    if (!draft || !sameRuntimeInt64(draft.revision, revision) || typeof draft.raw !== 'string') return null;
    const document = readProgramDocument(draft.raw);
    if (
      !document ||
      !documentedWorkflow(document) ||
      (draft.sourceId !== undefined && !hasRuntimeID(draft.sourceId)) ||
      (draft.createIntent !== undefined && !['collect', 'workflow', 'writeback'].includes(draft.createIntent)) ||
      !Array.isArray(draft.plannedTagTables) ||
      !draft.plannedTagTables.every(
        (table) =>
          typeof table?.slotKey === 'string' &&
          typeof table.name === 'string' &&
          typeof table.parentId === 'string' &&
          (table.mode === 'sample' || table.mode === 'record')
      )
    )
      return null;
    return draft;
  } catch {
    return null;
  }
}

export function writeWorkflowDraft(key: string | undefined, draft: WorkflowLocalDraft): boolean {
  if (!key) return false;
  try {
    sessionStorage.setItem(key, JSON.stringify(draft));
    return true;
  } catch {
    return false;
  }
}

export function clearWorkflowDraft(key: string | undefined) {
  if (!key) return;
  try {
    sessionStorage.removeItem(key);
  } catch {
    // 浏览器禁用存储时，仍允许完成服务端保存。
  }
}
