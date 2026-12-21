import type { ProgramWorkflow, WorkflowAction, WorkflowValue } from './program-workflow.ts';
import { workflowIssues, workflowThrough } from './program-workflow.ts';

export function workflowStages(
  workflow: ProgramWorkflow,
  selected: string,
  schemaForTarget?: Parameters<typeof workflowIssues>[2]
) {
  const action = workflow.actions.find((step) => step.id === selected);
  const issues = workflowIssues(workflowThrough(workflow, selected), false, schemaForTarget);
  return {
    configure: !!action,
    setupIssues: issues.filter(
      (issue) => issue.step === selected && ['source', 'resource', 'qos', 'target'].includes(issue.code)
    ),
    issues,
  };
}

export function outputAt(value: unknown, path: string): unknown {
  let current = value;
  for (const key of path ? path.split('.') : []) {
    if (
      !key ||
      ['__proto__', 'constructor', 'prototype'].includes(key) ||
      current === null ||
      typeof current !== 'object' ||
      !Object.prototype.hasOwnProperty.call(current, key)
    )
      return undefined;
    current = (current as Record<string, unknown>)[key];
  }
  return current;
}

export function displayValue(value: unknown): string {
  if (value === undefined) return '—';
  const text = typeof value === 'string' && value ? value : JSON.stringify(value);
  return text.length > 180 ? `${text.slice(0, 180)}…` : text;
}

/** A saved binding tells us a field name, never the value a Function would return. */
export function referencedFunctionPaths(actions: WorkflowAction[]): Map<string, string[]> {
  const functions = new Set<string>();
  const paths = new Map<string, string[]>();
  const add = (value?: WorkflowValue) => {
    if (value?.kind !== 'field' || !functions.has(value.step) || !value.path) return;
    if (value.path.split('.').some((key) => !key || ['__proto__', 'prototype', 'constructor'].includes(key))) return;
    const used = paths.get(value.step) ?? [];
    if (!used.includes(value.path)) used.push(value.path);
    paths.set(value.step, used);
  };
  for (const action of actions) {
    switch (action.kind) {
      case 'script':
      case 'source':
        add(action.input);
        if (action.kind === 'script') functions.add(action.id);
        break;
      case 'device-write':
        add(action.topic);
        add(action.payload);
        break;
      case 'map':
        action.fields.forEach((field) => add(field.value));
        break;
      case 'filter':
        add(action.left);
        if (action.operator !== 'exists') add(action.right);
        break;
      case 'write':
        if (action.each) add(action.each.records);
        else {
          add(action.recordId);
          if (action.fields) action.fields.forEach((field) => add(field.value));
          else add(action.record);
          [action.sample, action.time, action.quality].forEach(add);
        }
        break;
    }
  }
  return paths;
}

/** 编辑连线时，整条上游消息随前驱移动；显式选定的字段路径维持原绑定。 */
export function reconnectWorkflowActions(before: WorkflowAction[], after: WorkflowAction[]): WorkflowAction[] {
  const parents = new Map(before.map((step, i) => [step.id, before[i - 1]?.id ?? 'trigger']));
  return after.map((action, i) => {
    const original = parents.get(action.id);
    const previous = after[i - 1]?.id ?? 'trigger';
    if (!original || original === previous) return action;
    const bind = <T extends WorkflowValue>(value: T): T =>
      value.kind === 'field' && !value.path && value.step === original ? { ...value, step: previous } : value;
    switch (action.kind) {
      case 'source':
        return action.input ? { ...action, input: bind(action.input) } : action;
      case 'script':
        return { ...action, input: bind(action.input) };
      case 'filter':
        return { ...action, left: bind(action.left), right: bind(action.right) };
      case 'map':
        return { ...action, fields: action.fields.map((field) => ({ ...field, value: bind(field.value) })) };
      case 'device-write':
        return { ...action, payload: bind(action.payload), ...(action.topic && { topic: bind(action.topic) }) };
      case 'write':
        return {
          ...action,
          recordId: bind(action.recordId),
          record: bind(action.record),
          ...(action.fields && { fields: action.fields.map((field) => ({ ...field, value: bind(field.value) })) }),
          ...(action.sample && { sample: bind(action.sample) }),
          ...(action.time && { time: bind(action.time) }),
          ...(action.quality && { quality: bind(action.quality) }),
          ...(action.each && { each: { ...action.each, records: bind(action.each.records) } }),
        };
    }
  });
}
