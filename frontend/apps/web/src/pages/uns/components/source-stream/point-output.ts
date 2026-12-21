import type { ProgramDocument, Protocol } from '@/apis/core-api/source-stream';

export const aggregations = ['last', 'avg', 'min', 'max', 'count'] as const;
export type OutputPolicy = {
  mode: 'every' | 'change' | 'window';
  deadband?: 'absolute' | 'percent';
  threshold?: number;
  low?: number;
  high?: number;
  maxSilenceMs?: number;
  windowMs?: number;
  aggregation?: (typeof aggregations)[number];
};
export type PointOutput = {
  policy: OutputPolicy;
  overrides?: Record<string, OutputPolicy>;
};
export type OutputPoint = { key: string; label: string; type: string; unit?: string; address?: string; group?: string };

export function supportsTagOutput(protocol: Protocol) {
  return (
    protocol === 'ads' ||
    protocol === 'knxnet-ip' ||
    protocol === 'snmp' ||
    protocol === 'ethercat' ||
    protocol === 'profinet-io' ||
    protocol === 'profibus-dp' ||
    protocol === 'io-link' ||
    protocol === 'keyence-iv2' ||
    protocol === 'modbus-tcp' ||
    protocol === 's7' ||
    protocol === 'bacnet-ip'
  );
}

export const maxOutputSeconds = 86400;
function validInterval(ms: number) {
  return Number.isSafeInteger(ms) && ms >= 1000 && ms <= maxOutputSeconds * 1000;
}

export function policyIssue(p: OutputPolicy) {
  if (p.mode === 'every') return;
  if (p.mode === 'window') {
    if (!validInterval(p.windowMs ?? 0) || !p.aggregation || !aggregations.includes(p.aggregation))
      return 'windowError';
    return;
  }
  if (p.mode !== 'change') return 'invalidPolicy';
  if (p.maxSilenceMs !== undefined && p.maxSilenceMs !== 0 && !validInterval(p.maxSilenceMs)) return 'silenceError';
  if (!p.deadband) return;
  if (p.threshold === undefined || !Number.isFinite(p.threshold) || p.threshold < 0) return 'thresholdError';
  if (p.deadband === 'absolute') return;
  if (p.deadband !== 'percent' || p.threshold > 100) return 'percentError';
  if (p.low === undefined || p.high === undefined || !Number.isFinite(p.high - p.low) || p.low >= p.high)
    return 'rangeError';
}

export function outputUnits(value: PointOutput, points: OutputPoint[]) {
  const units = new Set<string>();
  for (const point of points) {
    if (!value.overrides || !Object.hasOwn(value.overrides, point.key)) units.add(point.unit?.trim() ?? '');
  }
  return units;
}

export function effectiveThreshold(policy: OutputPolicy) {
  const { deadband, low, high, threshold } = policy;
  if (
    deadband !== 'percent' ||
    low === undefined ||
    high === undefined ||
    threshold === undefined ||
    policyIssue(policy)
  )
    return;
  return Number(((high - low) * (threshold / 100)).toPrecision(12));
}

export function pointPolicy(output: PointOutput, key: string) {
  return output.overrides && Object.hasOwn(output.overrides, key) ? output.overrides[key] : output.policy;
}

export type RuleSource = 'all' | 'inherited' | 'custom';

export function filterOutputPoints(
  points: OutputPoint[],
  output: PointOutput,
  search: string,
  type: string,
  source: RuleSource,
  group?: string
) {
  const terms = search.trim().toLowerCase().split(/\s+/).filter(Boolean);
  return points.filter((p) => {
    if ((type && p.type !== type) || (group && p.group !== group)) return false;
    const overridden = Object.hasOwn(output.overrides ?? {}, p.key);
    if ((source === 'custom' && !overridden) || (source === 'inherited' && overridden)) return false;
    if (!terms.length) return true;
    const text = [p.label, p.address, p.group, p.unit].join(' ').toLowerCase();
    return terms.every((term) => text.includes(term));
  });
}

// 批量操作始终按点位的稳定标识提交，筛选和翻页不改变规则归属。
export function applyPointRules(
  value: PointOutput,
  keys: Iterable<string>,
  policy?: OutputPolicy
): PointOutput | undefined {
  const overrides: Record<string, OutputPolicy> = Object.assign(Object.create(null), value.overrides);
  for (const key of keys) {
    if (policy) overrides[key] = policy;
    else delete overrides[key];
  }
  if (Object.keys(overrides).length) return { policy: value.policy, overrides };
  return value.policy.mode === 'every' ? undefined : { policy: value.policy };
}

// A deleted or disabled point must not leave a stale override in the acquisition manifest.
export function remapPointOutput(value: PointOutput, keys: Map<string, string>): PointOutput | undefined {
  const overrides = Object.fromEntries(
    Object.entries(value.overrides ?? {}).flatMap(([key, rule]) => {
      const next = keys.get(key);
      return next === undefined ? [] : [[next, rule]];
    })
  );
  if (Object.keys(overrides).length) return { policy: value.policy, overrides };
  return value.policy.mode === 'every' ? undefined : { policy: value.policy };
}

export function numericPolicy(policy?: OutputPolicy) {
  return !!policy?.deadband || (policy?.mode === 'window' && policy.aggregation !== 'last');
}

function typeIssue(policy: OutputPolicy, type: string) {
  if (!numericPolicy(policy) || type === 'unresolved') return;
  if (type !== 'number' && type !== 'integer') return 'numericError';
  if (policy.aggregation === 'avg' && type !== 'number') return 'averageError';
}

export function pointsWithTypeIssue(value: PointOutput, points: OutputPoint[], issue: 'numericError' | 'averageError') {
  return points.filter((point) => typeIssue(pointPolicy(value, point.key), point.type) === issue);
}

export function pointOutputIssue(value: PointOutput | undefined, points: OutputPoint[], discoveryType?: string) {
  if (!value) return;
  const issue = policyIssue(value.policy) ?? (discoveryType && typeIssue(value.policy, discoveryType));
  if (issue) return issue;
  const overrides = value.overrides ?? {};
  for (const policy of Object.values(overrides)) {
    const invalid = policyIssue(policy);
    if (invalid) return invalid;
  }
  for (const point of points) {
    const invalid = typeIssue(pointPolicy(value, point.key), point.type);
    if (invalid) return invalid;
  }
  if (value.policy.deadband && outputUnits(value, points).size > 1) return 'unitError';
}

// The top-level extension is authoritative. The editor derives the protocol tags from its own point table.
export function readPointOutput(doc: ProgramDocument): { pointOutput?: PointOutput } {
  const output = doc.extensions?.pointOutput as PointOutput | undefined;
  if (!output) return {};
  const { policy, overrides } = output;
  if (
    !policy ||
    typeof policy !== 'object' ||
    Object.values(overrides ?? {}).some((p) => !p || typeof p !== 'object')
  ) {
    throw new Error('Invalid point output');
  }
  return { pointOutput: { policy, ...(overrides && { overrides }) } };
}
