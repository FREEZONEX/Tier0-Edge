// Legacy REST still returns safe numeric values. UNS v2 keeps decimal strings.
export type RuntimeInt64 = string | number;

const maxInt64 = '9223372036854775807';

export function runtimeInt64(value: unknown): string | undefined {
  if (typeof value === 'number') {
    if (!Number.isSafeInteger(value) || value < 0) return;
    return String(value);
  }
  if (typeof value !== 'string' || !/^(0|[1-9]\d*)$/.test(value)) return;
  if (value.length < maxInt64.length || (value.length === maxInt64.length && value <= maxInt64)) return value;
}

export function positiveRuntimeInt64(value: unknown): string | undefined {
  const text = runtimeInt64(value);
  return text !== '0' ? text : undefined;
}

export function requireRuntimeInt64(value: unknown): string {
  const text = runtimeInt64(value);
  if (text === undefined) throw new Error('Invalid runtime identity or revision');
  return text;
}

export function hasRuntimeID(value: unknown): boolean {
  return positiveRuntimeInt64(value) !== undefined;
}

export function compareRuntimeInt64(a: RuntimeInt64, b: RuntimeInt64): number {
  const left = requireRuntimeInt64(a);
  const right = requireRuntimeInt64(b);
  return left.length - right.length || (left < right ? -1 : left > right ? 1 : 0);
}

export function sameRuntimeInt64(a: unknown, b: unknown): boolean {
  const left = runtimeInt64(a);
  return left !== undefined && left === runtimeInt64(b);
}

// A legacy JSON body may require a number. Refuse an unrepresentable value
// before sending it to that endpoint.
export function legacyRuntimeInt64(value: RuntimeInt64): number {
  const number = Number(requireRuntimeInt64(value));
  if (!Number.isSafeInteger(number)) throw new Error('Runtime identity requires a UNS v2 endpoint');
  return number;
}
