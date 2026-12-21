import type { Source } from '@/apis/core-api/source-stream';
import { sourceInsertionModes } from './program-document';
import { workflowSource, type ProgramWorkflow, type WorkflowConnection, type WorkflowValue } from './program-workflow';

export const isHTTPConnection = (source: Source) =>
  !source.document.sourceType && ['http-api', 'oauth2'].includes(source.protocol) && source.document.role !== 'server';

export function connectionFromSource(
  source: Source,
  alias: string,
  resource = '',
  preferred?: WorkflowConnection['mode']
): WorkflowConnection | undefined {
  const choices = sourceInsertionModes(source, resource);
  const mode = preferred && choices.includes(preferred) ? preferred : choices[0];
  if (!mode || mode === 'http-server') return;
  return { ...workflowSource(source, resource), alias, mode };
}

export function workflowUsedSources(workflow: ProgramWorkflow) {
  const sources = [
    ...(workflow.trigger.kind === 'source-event' && workflow.trigger.source ? [workflow.trigger.source] : []),
    ...workflow.actions.flatMap((action) =>
      (action.kind === 'source' || action.kind === 'device-write') && action.source ? [action.source] : []
    ),
  ];
  return [...new Map(sources.map((source) => [source.id + '/' + source.resource, source])).values()];
}

export function sourceConnectionDeclaration(connection: WorkflowConnection) {
  return `const ${connection.alias} = api.sources.use(${JSON.stringify({
    id: connection.id,
    resources: connection.mode === 'request' ? [] : [connection.resource],
  })});`;
}

export function insertConnectionCall(code: string, connection: WorkflowConnection): string {
  if (connection.mode === 'source-event') return code;
  const handle = `connections.${connection.alias}`;
  const call =
    connection.mode === 'request'
      ? `${handle}.request({ method: 'GET', path: '/' })`
      : `${handle}.${connection.mode}(${JSON.stringify(connection.resource)}${connection.mode === 'read' ? '' : ', input'})`;
  let result = `${connection.alias}Result`;
  for (let suffix = 2; code.includes(result); suffix++) result = `${connection.alias}Result${suffix}`;
  const snippet = `const ${result} = await ${call};`;
  return `${snippet}\n${code.trim() === 'return input;' ? `return ${result};` : code}`;
}

// 脚本的实际调用只能由运行时确定；提供响应的入口不代表会自动请求该 Source。
export function workflowTestCalls(workflow: ProgramWorkflow) {
  const calls = workflow.actions.flatMap((step) =>
    step.kind === 'source' && step.source
      ? [
          {
            key: `${step.source.id}/${step.operation === 'request' ? 'request' : step.source.resource}`,
            source: step.source,
            operation: step.operation,
            optional: false,
            safeFetch:
              step.operation === 'request' ? ['GET', 'HEAD'].includes(step.method) : step.source.previewSQL === true,
          },
        ]
      : []
  );
  if (workflow.actions.some((step) => step.kind === 'script')) {
    for (const connection of workflow.connections ?? []) {
      if (connection.mode === 'source-event') continue;
      const key = `${connection.id}/${connection.mode === 'request' ? 'request' : connection.resource}`;
      if (!calls.some((call) => call.key === key))
        calls.push({
          key,
          source: connection,
          operation: connection.mode === 'request' ? 'request' : 'read',
          optional: true,
          safeFetch: false,
        });
    }
  }
  return calls;
}

export function testUsesTriggerInput(workflow: ProgramWorkflow) {
  if (!workflow.actions.length || workflow.actions[0].kind === 'filter') return true;
  const fromTrigger = (value?: WorkflowValue) => value?.kind === 'field' && value.step === 'trigger';
  return workflow.actions.some((step) => {
    switch (step.kind) {
      case 'source':
      case 'script':
        return fromTrigger(step.input);
      case 'map':
        return step.fields.some((field) => fromTrigger(field.value));
      case 'filter':
        return fromTrigger(step.left) || (step.operator !== 'exists' && fromTrigger(step.right));
      case 'write':
        if (step.each) return fromTrigger(step.each.records);
        return (
          [step.recordId, step.sample, step.time, step.quality].some(fromTrigger) ||
          (step.fields ? step.fields.some((field) => fromTrigger(field.value)) : fromTrigger(step.record))
        );
      case 'device-write':
        return fromTrigger(step.payload) || fromTrigger(step.topic);
    }
  });
}
