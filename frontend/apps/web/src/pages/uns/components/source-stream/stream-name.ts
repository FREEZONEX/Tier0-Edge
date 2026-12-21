import { MAX_LENGTHS } from '../../../../utils/limits.ts';

function shorten(value: string, suffix = '') {
  return (
    Array.from(value)
      .slice(0, MAX_LENGTHS.name - suffix.length)
      .join('')
      .trimEnd() + suffix
  );
}

export function streamNameBase(protocol: string, sourceName: string) {
  return shorten(`${protocol} · ${sourceName.trim()}`);
}

export async function availableStreamName(
  base: string,
  read: (search: string, page: number, size: number) => Promise<{ list: { name: string }[]; total: number }>
) {
  // A long source name is shortened before adding a sequence number. Both the
  // original name and every numbered candidate share this searchable prefix.
  const search = Array.from(base)
    .slice(0, MAX_LENGTHS.name - ` (${Number.MAX_SAFE_INTEGER})`.length)
    .join('');
  const names = new Set<string>();
  const size = 200;
  for (let page = 1; ; page++) {
    const { list, total } = await read(search, page, size);
    for (const row of list) names.add(row.name.toLowerCase());
    if (!list.length || page * size >= total) break;
  }
  let name = base;
  for (let index = 2; names.has(name.toLowerCase()); index++) {
    name = shorten(base, ` (${index})`);
  }
  return name;
}
