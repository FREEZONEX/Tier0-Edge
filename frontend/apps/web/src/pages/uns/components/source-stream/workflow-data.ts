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

/** Only active bindings supply input. Table and filter modes may retain hidden fields. */
export function workflowInputs(action: WorkflowAction) {
  const values = () => {
    switch (action.kind) {
      case 'script':
      case 'source':
        return [action.input];
      case 'device-write':
        return [action.topic, action.payload];
      case 'map':
        return action.fields.map((field) => field.value);
      case 'filter':
        return action.operator === 'exists' ? [action.left] : [action.left, action.right];
      case 'write':
        if (action.each) return [action.each.records];
        return [
          action.recordId,
          ...(action.fields?.map((field) => field.value) ?? [action.record]),
          action.sample,
          action.time,
          action.quality,
        ];
    }
  };
  return values().filter((value): value is Extract<WorkflowValue, { kind: 'field' }> => value?.kind === 'field');
}

/** A saved binding tells us a field name, never the value a Function would return. */
export function referencedFunctionPaths(actions: WorkflowAction[]): Map<string, string[]> {
  const functions = new Set<string>();
  const paths = new Map<string, string[]>();
  const add = (value: Extract<WorkflowValue, { kind: 'field' }>) => {
    if (!functions.has(value.step) || !value.path) return;
    if (value.path.split('.').some((key) => !key || ['__proto__', 'prototype', 'constructor'].includes(key))) return;
    const used = paths.get(value.step) ?? [];
    if (!used.includes(value.path)) used.push(value.path);
    paths.set(value.step, used);
  };
  for (const action of actions) {
    workflowInputs(action).forEach(add);
    if (action.kind === 'script') functions.add(action.id);
  }
  return paths;
}

/** 只为新增动作选择默认输入。连续写表、发布时共享同一份上游数据，已有绑定由步骤 ID 决定。 */
export function previousWorkflowInput(
  actions: WorkflowAction[],
  position: number,
  kind: WorkflowAction['kind'] | 'mqtt'
): string {
  const writing = kind === 'write' || kind === 'device-write' || kind === 'mqtt';
  for (let i = position - 1; i >= 0; i--) {
    const action = actions[i];
    if (writing && (action.kind === 'write' || action.kind === 'device-write')) continue;
    return action.id;
  }
  return 'trigger';
}
