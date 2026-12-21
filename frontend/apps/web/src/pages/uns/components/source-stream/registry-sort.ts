import { type RuntimeInt64, compareRuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
export type RegistrySort = { key: string; desc: boolean };

type RegistryPage<T> = { list: T[]; total: number };

export async function readRegistryPage<T extends { id: RuntimeInt64; updatedAt: number }>(
  fetchPage: (page: number, size: number) => Promise<RegistryPage<T>>,
  page: number,
  size: number,
  sort: RegistrySort | undefined,
  label: (row: T, key: string) => string
): Promise<RegistryPage<T>> {
  if (!sort) return fetchPage(page, size);

  // The registry API paginates by creation time. Sort the matching set before slicing.
  const batchSize = 200;
  const first = await fetchPage(1, batchSize);
  const rows = new Map(first.list.map((row) => [row.id, row]));
  for (let next = 2; (next - 1) * batchSize < first.total; next++) {
    const batch = await fetchPage(next, batchSize);
    for (const row of batch.list) rows.set(row.id, row);
    if (batch.list.length < batchSize) break;
  }
  const ordered = [...rows.values()];
  const collator = new Intl.Collator(undefined, { numeric: true });
  const stamp = (value: number) => (value < 1e12 ? value * 1000 : value);
  ordered.sort((a, b) => {
    const comparison =
      sort.key === 'updatedAt'
        ? stamp(a.updatedAt) - stamp(b.updatedAt)
        : collator.compare(label(a, sort.key), label(b, sort.key));
    return (sort.desc ? -comparison : comparison) || compareRuntimeInt64(a.id, b.id);
  });
  return { list: ordered.slice((page - 1) * size, page * size), total: ordered.length };
}
