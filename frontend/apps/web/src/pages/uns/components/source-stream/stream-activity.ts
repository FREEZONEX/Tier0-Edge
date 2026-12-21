import type { StreamObservation } from '@/apis/core-api/source-stream';

export type Activity = NonNullable<StreamObservation['activity']>;
const minuteMs = 60_000;

export function activityTimeline(activity: Activity) {
  const samples = new Map(activity.minutes.map((minute) => [minute.bucketStart, minute]));
  const lastBucket = Math.floor(activity.to / minuteMs) * minuteMs;
  const firstBucket = Math.max(Math.floor(activity.from / minuteMs) * minuteMs, lastBucket - 59 * minuteMs);
  const bucketCount = Math.min(60, Math.max(0, (lastBucket - firstBucket) / minuteMs + 1));
  const rows: Activity['minutes'] = [];
  const series = Array.from({ length: bucketCount }, (_, index) => {
    const at = firstBucket + index * minuteMs;
    const sample = samples.get(at);
    // Zero-fill the chart only. A missing minute has no diagnostic group to open.
    if (sample) rows.push(sample);
    return sample ?? { bucketStart: at, inputs: 0, committedWrites: 0 };
  });
  return { series, rows: rows.reverse() };
}
