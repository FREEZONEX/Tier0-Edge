import assert from 'node:assert/strict';
import { test } from 'node:test';
import { initialProgram } from './program-document.ts';
import { newWorkflow, newWorkflowAction, withWorkflow } from './program-workflow.ts';
import { clearWorkflowDraft, readWorkflowDraft, workflowDraftKey, writeWorkflowDraft } from './workflow-local-draft.ts';

function useSession(t) {
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'sessionStorage');
  const entries = new Map();
  Object.defineProperty(globalThis, 'sessionStorage', {
    configurable: true,
    value: {
      getItem: (key) => entries.get(key) ?? null,
      setItem: (key, value) => entries.set(key, value),
      removeItem: (key) => entries.delete(key),
    },
  });
  t.after(() => {
    if (previous) Object.defineProperty(globalThis, 'sessionStorage', previous);
    else delete globalThis.sessionStorage;
  });
}

const flow = newWorkflow();
flow.actions.push(newWorkflowAction('write', 'store', 'trigger'));
const raw = JSON.stringify(withWorkflow({ ...initialProgram(), name: 'MC1-309' }, flow));

test('new workflow restores an unfinished action, source selection and pending table until cleared', (t) => {
  useSession(t);
  const key = workflowDraftKey('user', 'site');
  const draft = {
    revision: 0,
    raw,
    sourceId: '9007199254740993',
    createIntent: 'workflow',
    plannedTagTables: [{ slotKey: 'a', name: 'signals', mode: 'record', parentId: '' }],
  };
  assert.equal(writeWorkflowDraft(key, draft), true);
  assert.deepEqual(readWorkflowDraft(key, '0'), draft);
  clearWorkflowDraft(key);
  assert.equal(readWorkflowDraft(key, 0), null);
});

test('drafts stay scoped to the user, site, stream and exact server revision', (t) => {
  useSession(t);
  const draft = { raw, revision: '9007199254740993', plannedTagTables: [] };
  const key = workflowDraftKey('user', 'site', 7);
  assert.equal(writeWorkflowDraft(key, draft), true);
  assert.equal(readWorkflowDraft(key, '9007199254740992'), null);
  assert.deepEqual(readWorkflowDraft(workflowDraftKey('user', 'site', '7'), draft.revision), draft);
  for (const other of [
    workflowDraftKey('other', 'site', 7),
    workflowDraftKey('user', undefined, 7),
    workflowDraftKey('user', 'site', 8),
    workflowDraftKey('user', 'site'),
  ])
    assert.equal(readWorkflowDraft(other, draft.revision), null);
  assert.equal(writeWorkflowDraft(workflowDraftKey(undefined, 'site', 7), draft), false);
});

test('corrupt entries and storage failures do not break editing or claim the draft was saved', (t) => {
  useSession(t);
  const key = workflowDraftKey('user');
  const draft = { raw, revision: 0, plannedTagTables: [] };
  sessionStorage.setItem(key, '{');
  assert.equal(readWorkflowDraft(key, 0), null);
  sessionStorage.setItem(key, JSON.stringify({ ...draft, raw: JSON.stringify(initialProgram()) }));
  assert.equal(readWorkflowDraft(key, 0), null);
  sessionStorage.setItem(key, JSON.stringify({ ...draft, plannedTagTables: [null] }));
  assert.equal(readWorkflowDraft(key, 0), null);
  Object.defineProperty(globalThis, 'sessionStorage', {
    get() {
      throw new Error('storage denied');
    },
  });
  assert.equal(readWorkflowDraft(key, 0), null);
  assert.equal(writeWorkflowDraft(key, draft), false);
  assert.doesNotThrow(() => clearWorkflowDraft(key));
});
