import { recordPage, latestSamples, unsV2Api } from '@/apis/core-api/uns-v2';
import { tagDataMode, type FlowTagRow } from './flow-tag-table';
import {
  matchCollectionRecordsToTags,
  applyLatestTagSamples,
  opcuaRecordId,
  type TagLiveValue,
} from './flow-tag-values';

/** 先解析可见点位的 Record 身份，再按 Record 批量取最新 Sample。 */
export async function loadTagValues(
  collectionId: string,
  targetRows: FlowTagRow[],
  signal?: AbortSignal,
  dataAction = unsV2Api.dataAction,
  knownSamples?: Map<string, TagLiveValue>,
  recordsOnly = false
) {
  const known: Record<string, TagLiveValue> = {};
  const rows = targetRows.filter((row) => {
    if (!tagDataMode(row)) return false;
    const sample = knownSamples?.get(row.key);
    if (row.sampled !== true || !sample) return true;
    known[row.key] = sample;
    return false;
  });
  const stableIds = new Map<string, string>();
  await Promise.all(
    rows.map(async (row) => {
      if (row.recordId) {
        stableIds.set(row.key, row.recordId);
        return;
      }
      if (!row.sourceId || !row.opcuaPointKey) return;
      const id = await opcuaRecordId(row.sourceId, row.opcuaPointKey);
      if (id) stableIds.set(row.key, id);
    })
  );
  const ids = new Set(stableIds.values());
  for (const row of rows) {
    if (stableIds.has(row.key)) continue;
    if (row.tagCode) ids.add(row.tagCode);
    const address = row.address.replace(/^ns=\d+;[sibg]=/i, '').trim();
    if (address) ids.add(address);
    if (ids.size >= 180) break;
  }
  const found = ids.size
    ? await recordPage(
        collectionId,
        { recordIds: [...ids], page: 1, size: Math.min(200, Math.max(ids.size, 20)) },
        signal,
        dataAction
      )
    : { list: [] };
  let matched = matchCollectionRecordsToTags(rows, collectionId, found.list, stableIds);
  const remaining = rows.filter((row) => !matched[row.key]);
  if (remaining.length && rows.length <= 40) {
    const page = await recordPage(collectionId, { page: 1, size: 200 }, signal, dataAction);
    matched = { ...matchCollectionRecordsToTags(remaining, collectionId, page.list, stableIds), ...matched };
  }
  Object.assign(matched, known);
  if (recordsOnly) return matched;
  const sampledIds = [
    ...new Set(
      Object.values(matched).flatMap((tag) => (tag.source === 'sample' && tag.recordId ? [tag.recordId] : []))
    ),
  ];
  const values = applyLatestTagSamples(matched, await latestSamples(collectionId, sampledIds, signal, dataAction));
  if (knownSamples && !signal?.aborted) {
    for (const row of targetRows) {
      const value = values[row.key];
      if (value?.source === 'sample' && value.recordId && value.updatedAt !== undefined)
        knownSamples.set(row.key, value);
      else knownSamples.delete(row.key);
    }
  }
  return values;
}
