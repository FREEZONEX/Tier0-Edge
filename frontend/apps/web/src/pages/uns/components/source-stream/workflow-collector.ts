import type { ProgramDocument } from '@/apis/core-api/source-stream';
import { acquisitionProgram, type AcquisitionForm } from './opcua-collection.ts';
import { unpackAcquisition } from './opcua-saved-points.ts';
import { readPointOutput, supportsTagOutput } from './point-output.ts';
import { isTagTableSpec, tagTableProgram, type TagTableSpec } from './tag-table-acquisition.ts';

export type CollectorKind = 'opcua' | 'tags';

// 继续使用采集向导的点表和路由。Workflow 只记录采集类型及后续动作。
export function collectorAcquisition(doc: ProgramDocument): AcquisitionForm | undefined {
  const form = unpackAcquisition(doc);
  if (form) return { ...form, ...readPointOutput(doc) };
}

export function collectorTags(doc: ProgramDocument): TagTableSpec | undefined {
  const spec = doc.extensions?.tagTable;
  if (!isTagTableSpec(spec) || !supportsTagOutput(spec.protocol)) return;
  // 下游每次处理一个解码后的工程值，包括未单独设置输出策略的点表。
  return { ...spec, pointOutput: readPointOutput(doc).pointOutput ?? { policy: { mode: 'every' } } };
}

export function collectorProgram(
  doc: ProgramDocument,
  kind: CollectorKind,
  compact = false
): ProgramDocument | undefined {
  if (kind === 'opcua') {
    const form = collectorAcquisition(doc);
    if (form) return acquisitionProgram(doc, form, compact);
  } else if (kind === 'tags') {
    const spec = collectorTags(doc);
    if (spec) return tagTableProgram(doc, spec, compact);
  }
}

// 仅拼接上面重新生成的向导模板。保留 collect 入口、原有写入与路由，向后续动作传原采集上下文。
export function appendCollectorActions(base: ProgramDocument, setup: string, handler: string, direct?: string) {
  const start = base.script.indexOf('\n  api.stream.onMessage(');
  const end = '\n  });\n};';
  if (start < 0 || !base.script.endsWith(end)) throw new Error('Invalid collection template');
  const context = base.sources?.[0].alias === 'points' && base.sources.length === 1 ? 'context' : 'ctx';
  return [
    base.script.slice(0, start),
    setup,
    ...(direct ? [] : [`  const runWorkflow = ${handler};`]),
    base.script.slice(start + 1, -end.length),
    direct ?? `    return runWorkflow(${context});`,
    '  });',
    '};',
  ].join('\n');
}
