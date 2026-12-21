import type { ConnectRelation } from '../../source-stream/connect-model';

type Point = { x: number; y: number };
type Anchor = Point & { id: string; offscreen?: 'above' | 'below' };
type Segment = { key: string; path: string; input?: string; read?: boolean; write?: boolean };

function curve(start: Point, end: Point) {
  const bend = (start.x + end.x) / 2;
  return `M ${start.x} ${start.y} C ${bend} ${start.y}, ${bend} ${end.y}, ${end.x} ${end.y}`;
}

export function connectionPaths(
  relations: ConnectRelation[],
  stream: { left: Point; right: Point },
  sources: Record<string, Anchor>,
  targets: Record<string, Anchor>,
  showOffscreen: boolean
) {
  const segments = new Map<string, Segment>();
  for (const relation of relations) {
    if (relation.kind === 'dependency') {
      const source = sources[relation.from];
      if (!source) continue;
      const key = 'input:' + source.id;
      if (!segments.has(key)) segments.set(key, { key, input: source.id, path: curve(source, stream.left) });
      continue;
    }
    const target = targets[relation.kind === 'write' ? relation.to : relation.from];
    if (!target || (target.offscreen && !showOffscreen)) continue;
    // 折叠目录或双向读写可能共用一个锚点。只画一条线，并保留每个方向的箭头。
    const key = target.offscreen ? 'overflow:' + target.offscreen : 'target:' + target.id;
    const segment: Segment = segments.get(key) ?? { key, path: curve(stream.right, target) };
    segment[relation.kind] = true;
    segments.set(key, segment);
  }
  return [...segments.values()];
}
