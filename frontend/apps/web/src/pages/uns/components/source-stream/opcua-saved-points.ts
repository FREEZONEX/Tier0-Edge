import type { ProgramDocument } from '@/apis/core-api/source-stream';
import type { AcquisitionForm, OpcuaFolderPathItem, Point } from './opcua-collection';

type StoredRow = Omit<Point, 'ref' | 'key' | 'path'> & { index: number; namespace?: string; folder?: number };
type SavedForm = Omit<AcquisitionForm, 'points'> & {
  pointRows: StoredRow[];
  pointNamespaces: Record<string, string>;
  pointFolders: OpcuaFolderPathItem[][];
};

// NodeIds are already persisted in the binding. Keep selection order and share repeated folder paths.
export function packAcquisition(form: AcquisitionForm, resources: string[], approved?: string[] | null) {
  if (!form.points.length || (form.mode === 'rule' && !approved)) return form;
  const { points, ...settings } = form;
  const refs = new Map((approved ?? resources).map((ref, i) => [ref, i]));
  const namespaceUris: Record<string, string> = {};
  const folders: OpcuaFolderPathItem[][] = [];
  const folderIds = new Map<string, number>();
  const rows: StoredRow[] = [];
  for (const { ref, key, path, ...fields } of points) {
    const index = refs.get(approved ? key : ref);
    const parsed = /^opcua:(ns=\d+;)?([isgb]=[\s\S]+)$/.exec(ref);
    if (index === undefined || !parsed) return form;
    const ns = parsed[1] ?? '';
    let identity: unknown;
    try {
      identity = JSON.parse(key);
    } catch {
      return form;
    }
    if (
      !Array.isArray(identity) ||
      typeof identity[0] !== 'string' ||
      identity[1] !== parsed[2] ||
      (namespaceUris[ns] !== undefined && namespaceUris[ns] !== identity[0])
    )
      return form;
    namespaceUris[ns] = identity[0];
    let folder: number | undefined;
    if (path) {
      const pathKey = JSON.stringify(path);
      folder = folderIds.get(pathKey);
      if (folder === undefined) {
        folder = folders.length;
        folderIds.set(pathKey, folder);
        folders.push(path);
      }
    }
    rows.push({
      ...fields,
      index,
      ...(approved && ns ? { namespace: ns } : {}),
      ...(folder !== undefined ? { folder } : {}),
    });
  }
  return { ...settings, pointRows: rows, pointNamespaces: namespaceUris, pointFolders: folders };
}

export function unpackAcquisition(doc?: ProgramDocument): AcquisitionForm | undefined {
  const ext = (doc?.extensions as { opcuaCollection?: AcquisitionForm | SavedForm } | undefined)?.opcuaCollection;
  if (!ext || typeof ext !== 'object') return;
  if ('points' in ext) return Array.isArray(ext.points) ? ext : undefined;
  if (!Array.isArray(ext.pointRows) || !Array.isArray(ext.pointFolders) || !ext.pointNamespaces) return;
  const { pointRows, pointFolders, pointNamespaces, ...settings } = ext;
  const binding = doc?.sources?.find((s) => s.alias === 'points');
  const discovery = binding?.acquisition?.discovery as { approved?: string[] } | undefined;
  const refs = settings.mode === 'rule' ? discovery?.approved : binding?.resources;
  if (!Array.isArray(refs)) return;
  const points: Point[] = [];
  for (const row of pointRows) {
    if (!row || typeof row !== 'object' || !Number.isInteger(row.index)) return;
    const { index, namespace = '', folder, ...fields } = row;
    const stored = refs[index];
    if (typeof stored !== 'string' || (folder !== undefined && !Array.isArray(pointFolders[folder]))) return;
    let ref: string, key: string;
    if (settings.mode === 'rule') {
      let identity: unknown;
      try {
        identity = JSON.parse(stored);
      } catch {
        return;
      }
      if (!Array.isArray(identity) || pointNamespaces[namespace] !== identity[0] || typeof identity[1] !== 'string')
        return;
      ref = 'opcua:' + namespace + identity[1];
      key = stored;
    } else {
      const parsed = /^opcua:(ns=\d+;)?([isgb]=[\s\S]+)$/.exec(stored);
      if (!parsed || !pointNamespaces[parsed[1] ?? '']) return;
      ref = stored;
      key = JSON.stringify([pointNamespaces[parsed[1] ?? ''], parsed[2]]);
    }
    points.push({ ...fields, key, ref, ...(folder !== undefined ? { path: pointFolders[folder] } : {}) });
  }
  return { ...settings, points };
}
