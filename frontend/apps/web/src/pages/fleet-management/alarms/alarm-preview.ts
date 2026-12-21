import type { AlarmRule } from '@/apis/core-api/fleet-alarms';
import type { UnsSample } from '@/apis/core-api/uns-metadata';

type Translate = (key: string, values?: Record<string, unknown>) => string;
const seconds = (ms = 0) => ms / 1000;
export function preferredField<T extends { type?: string }>(fields: [string, T][], selected?: string) {
  if (selected) return fields.find(([key]) => key === selected);
  return (
    fields.find(([key]) => key === 'value') ??
    fields.find(([, field]) => field.type === 'number' || field.type === 'integer') ??
    fields[0]
  );
}

// Record units are a display fallback only. The server binds rules to schema units.
export function measurementUnit(key: string, schemaUnit: string | undefined, recordUnit: unknown) {
  return schemaUnit?.trim() || (key === 'value' && typeof recordUnit === 'string' ? recordUnit.trim() : '');
}

export function timeoutTooShort(timeoutMs: number, intervalMs?: number) {
  return intervalMs !== undefined && intervalMs > 0 && timeoutMs <= intervalMs;
}

function limits(rule: AlarmRule, t: Translate, recover = false, unit = rule.binding.unit) {
  const offset = recover ? (rule.hysteresis ?? 0) : 0;
  const format = (n: number) =>
    [offset ? Number(n.toPrecision(15)) : n, unit].filter((v) => v !== undefined && v !== '').join(' ');
  if (recover && rule.low != null && rule.high != null) {
    return t('recoverEach', { low: format(rule.low + offset), high: format(rule.high - offset) });
  }
  const parts = [];
  if (rule.low != null) parts.push(t(recover ? 'atLeast' : 'below', { value: format(rule.low + offset) }));
  if (rule.high != null) parts.push(t(recover ? 'atMost' : 'above', { value: format(rule.high - offset) }));
  return parts.join(t('or'));
}
export function alarmCondition(rule: AlarmRule, t: Translate, unit?: string) {
  const duration = seconds(rule.delayMs);
  const condition = () => {
    switch (rule.kind) {
      case 'threshold':
        return limits(rule, t, false, unit);
      case 'quality':
        return t('qualityCondition');
      case 'state':
        return rule.stateValue === undefined ? '' : t('equals', { value: JSON.stringify(rule.stateValue) });
      case 'rate':
        return rule.rateLimit === undefined
          ? ''
          : t('rateAbove', { value: rule.rateLimit, unit: unit ?? rule.binding.unit ?? '' }).trim();
      default:
        return t(rule.kind);
    }
  };
  switch (rule.kind) {
    case 'missing':
      return t('missingAfter', { duration: duration || seconds(rule.expectedIntervalMs) * 3 });
    case 'flat':
      return duration ? t('flatAfter', { duration }) : t('unconfigured');
    case 'stale':
      return duration ? t('staleAfter', { duration }) : t('unconfigured');
    case 'frequency':
      return rule.frequencyTolerancePercent === undefined
        ? t('unconfigured')
        : t('frequencyAbove', { value: rule.frequencyTolerancePercent });
    case 'streamExecution':
    case 'streamWrite':
      return t('failAfter', { count: rule.failCount || 1 });
    default: {
      const text = condition();
      return text ? t(duration ? 'afterDelay' : 'rightAway', { condition: text, duration }) : t('unconfigured');
    }
  }
}
export function recoveryCondition(rule: AlarmRule, t: Translate, unit = rule.binding.unit) {
  const condition = rule.kind === 'threshold' ? limits(rule, t, true, unit) : t('recover.' + rule.kind);
  if (!rule.recoveryMs) return condition;
  return t(rule.kind === 'threshold' && rule.low != null && rule.high != null ? 'recoverEachDelay' : 'afterDelay', {
    condition,
    duration: seconds(rule.recoveryMs),
  });
}

export function thresholdSeries(samples: UnsSample[], rule: AlarmRule) {
  const { field, streamId } = rule.binding;
  if (!field) return [];
  return samples
    .filter((s) => !streamId || String(s.streamId) === streamId)
    .map((s) => {
      const value = s.data?.[field];
      return {
        time: s.receivedAt || s.time,
        value: typeof value === 'number' && Number.isFinite(value) && /^good/i.test(s.quality) ? value : null,
      };
    })
    .sort((a, b) => a.time - b.time);
}

// 仅试算返回的样本窗口。上下限分别计时，坏质量打断连续判断。
export function previewThreshold(points: ReturnType<typeof thresholdSeries>, rule: AlarmRule) {
  const events: { time: number; open: boolean; value: number }[] = [];
  for (const side of ['low', 'high'] as const) {
    const limit = rule[side];
    if (limit === undefined) continue;
    let open = false,
      since: number | undefined,
      previous: number | undefined;
    for (const { value, time } of points) {
      if (previous !== undefined && time <= previous) continue;
      if (
        previous !== undefined &&
        rule.expectedIntervalMs &&
        time - previous > rule.expectedIntervalMs + (rule.graceMs ?? 0)
      )
        since = undefined;
      previous = time;
      const band = rule.hysteresis ?? 0;
      const matches =
        value !== null &&
        (side === 'low'
          ? open
            ? value >= limit + band
            : value < limit
          : open
            ? value <= limit - band
            : value > limit);
      if (!matches) {
        since = undefined;
        continue;
      }
      since ??= time;
      if (time - since < ((open ? rule.recoveryMs : rule.delayMs) ?? 0)) continue;
      open = !open;
      events.push({ time, open, value });
      since = undefined;
    }
  }
  return events.sort((a, b) => a.time - b.time);
}

// Each limit has its own recovery timer. A low alarm can start while a high alarm is still recovering.
export function thresholdPeriods(points: ReturnType<typeof thresholdSeries>, rule: AlarmRule) {
  const periods: { start: number; end?: number; side: 'low' | 'high'; extreme: number }[] = [];
  for (const side of ['low', 'high'] as const) {
    if (rule[side] == null) continue;
    const events = previewThreshold(points, { ...rule, [side === 'high' ? 'low' : 'high']: undefined });
    let cursor = 0;
    for (let i = 0; i < events.length; i += 2) {
      const start = events[i].time,
        end = events[i + 1]?.time;
      let extreme = events[i].value;
      for (; cursor < points.length && (end === undefined || points[cursor].time < end); cursor++) {
        const { value, time } = points[cursor];
        if (time <= start || value === null || (cursor > 0 && points[cursor - 1].time === time)) continue;
        extreme = side === 'high' ? Math.max(extreme, value) : Math.min(extreme, value);
      }
      periods.push({ start, end, side, extreme });
    }
  }
  return periods.sort((a, b) => a.start - b.start);
}
