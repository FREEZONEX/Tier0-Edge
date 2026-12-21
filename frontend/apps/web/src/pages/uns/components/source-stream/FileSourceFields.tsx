import { ChevronDown } from 'lucide-react';
import type { FC } from 'react';
import { Input, Select } from 'antd';
import { Add, TrashCan } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import type { SourceDocument } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';

type FileScheme = 'https' | 'http' | 'sftp' | 'smb';
type FileResourceRow = { id: string; path: string; tables?: string[] };
type FileDirectoryRow = { id: string; path: string; extensions: string[]; format: 'bytes' | 'edifact' };

const QC2000_TABLES = ['T_JYD', 'T_JYD_MX', 'T_YHB'];
const COMMON_EXTENSIONS = ['.csv', '.json', '.xml', '.txt', '.edi'];
const RESOURCE_ID_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$/;
const MAX_FILE_ENTRIES = 128;

function parseFileEndpoint(endpoint: string): { scheme: FileScheme; rest: string } {
  const match = /^(https?|sftp|smb):\/\/(.*)$/i.exec(endpoint.trim());
  if (match) {
    const scheme = match[1].toLowerCase() as FileScheme;
    return { scheme, rest: match[2] };
  }
  return { scheme: 'https', rest: endpoint.trim() };
}

function validRelativePath(p: string, allowDot = false): boolean {
  if (!p) return false;
  if (allowDot && p === '.') return true;
  if (new TextEncoder().encode(p).length > 2048 || p.split('/').some((part) => !part || part === '.' || part === '..'))
    return false;
  return !/[\\:\0\r\n]/.test(p);
}

/** Keep malformed JSON in the editor until the rows can be rendered safely. */
export function readableFileConfig(file: NonNullable<SourceDocument['file']>): boolean {
  const rows = (items: unknown, list: 'extensions' | 'tables') =>
    items === undefined ||
    (Array.isArray(items) &&
      items.every(
        (item) =>
          item &&
          typeof item.id === 'string' &&
          typeof item.path === 'string' &&
          (list === 'tables' || typeof item.format === 'string') &&
          (item[list] === undefined ||
            (Array.isArray(item[list]) && item[list].every((value: unknown) => typeof value === 'string')))
      ));
  return (
    (file.sshHostKey === undefined || typeof file.sshHostKey === 'string') &&
    (file.caCertificate === undefined || typeof file.caCertificate === 'string') &&
    rows(file.resources, 'tables') &&
    rows(file.directories, 'extensions')
  );
}

export function validFileSourceConfig(document: SourceDocument): boolean {
  const file = document.file;
  if (!file) return false;
  const { scheme } = parseFileEndpoint(document.endpoint);
  try {
    const url = new URL(document.endpoint);
    if (!url.hostname) return false;
    if (scheme === 'smb' && !url.pathname.replace(/^\/+|\/+$/g, '')) return false;
  } catch {
    return false;
  }
  if (scheme === 'sftp' && !file.sshHostKey?.trim()) return false;
  const resources = file.resources ?? [];
  const directories = file.directories ?? [];
  if (resources.length + directories.length === 0 || resources.length + directories.length > MAX_FILE_ENTRIES)
    return false;
  const ids = new Set<string>();
  for (const res of resources) {
    if (!RESOURCE_ID_RE.test(res.id) || ids.has(res.id) || !validRelativePath(res.path)) return false;
    ids.add(res.id);
  }
  for (const dir of directories) {
    if (
      !RESOURCE_ID_RE.test(dir.id) ||
      ids.has(dir.id) ||
      !['bytes', 'edifact'].includes(dir.format) ||
      !validRelativePath(dir.path, true) ||
      !dir.extensions?.length ||
      dir.extensions.length > 16 ||
      !dir.extensions.every((ext) => /^\.[A-Za-z0-9]{1,15}$/.test(ext))
    )
      return false;
    if (dir.format === 'edifact' && (scheme !== 'sftp' || dir.extensions.length !== 1 || dir.extensions[0] !== '.edi'))
      return false;
    ids.add(dir.id);
  }
  return true;
}

const FileSourceFields: FC<{
  document: SourceDocument;
  readOnly?: boolean;
  change: (patch: Partial<SourceDocument>) => void;
}> = ({ document, readOnly = false, change }) => {
  const t = useTranslate();
  const file = document.file ?? { resources: [] };
  const resources: FileResourceRow[] = file.resources ?? [];
  const directories: FileDirectoryRow[] = file.directories ?? [];
  const { scheme, rest } = parseFileEndpoint(document.endpoint);
  const atLimit = resources.length + directories.length >= MAX_FILE_ENTRIES;
  const nextIndex = (prefix: 'file' | 'dir') => {
    const used = new Set([...resources, ...directories].map((entry) => entry.id));
    let index = 1;
    while (used.has(`${prefix}_${index}`)) index++;
    return index;
  };

  const updateFile = (patch: Partial<NonNullable<SourceDocument['file']>>) => change({ file: { ...file, ...patch } });

  const updateEndpoint = (nextScheme: FileScheme, nextRest: string) => {
    const cleanedFile = { ...file };
    if (nextScheme !== 'sftp') delete cleanedFile.sshHostKey;
    if (nextScheme !== 'https') delete cleanedFile.caCertificate;
    change({
      endpoint: `${nextScheme}://${nextRest}`,
      file: cleanedFile,
    });
  };

  const addResource = () => {
    const idx = nextIndex('file');
    updateFile({ resources: [...resources, { id: `file_${idx}`, path: `data_${idx}.csv` }] });
  };

  const updateResource = (index: number, patch: Partial<FileResourceRow>) => {
    updateFile({
      resources: resources.map((item, i) => {
        if (i !== index) return item;
        const next = { ...item, ...patch };
        if (!next.tables?.length) delete next.tables;
        return next;
      }),
    });
  };

  const removeResource = (index: number) => updateFile({ resources: resources.filter((_, i) => i !== index) });

  const addDirectory = () => {
    const idx = nextIndex('dir');
    updateFile({
      directories: [...directories, { id: `dir_${idx}`, path: '.', format: 'bytes', extensions: ['.csv'] }],
    });
  };

  const updateDirectory = (index: number, patch: Partial<FileDirectoryRow>) => {
    updateFile({
      directories: directories.map((item, i) => {
        if (i !== index) return item;
        const next = { ...item, ...patch };
        if (patch.format === 'edifact') next.extensions = ['.edi'];
        return next;
      }),
    });
  };

  const removeDirectory = (index: number) => updateFile({ directories: directories.filter((_, i) => i !== index) });

  return (
    <>
      <label className={`${styles.field} ${styles['full-width']}`}>
        <span>{t('SourceStream.endpoint')}</span>
        <Input
          value={rest}
          readOnly={readOnly}
          placeholder={
            scheme === 'smb'
              ? 'fileserver.local/share'
              : scheme === 'sftp'
                ? 'sftp.example.com:22/exports'
                : 'files.example.com/exports'
          }
          addonBefore={
            <Select<FileScheme>
              suffixIcon={<ChevronDown size={16} aria-hidden />}
              aria-label={t('SourceStream.file.protocol')}
              value={scheme}
              disabled={readOnly}
              style={{ width: 98 }}
              options={[
                { value: 'https', label: 'https://' },
                { value: 'http', label: 'http://' },
                { value: 'sftp', label: 'sftp://' },
                { value: 'smb', label: 'smb://' },
              ]}
              onChange={(nextScheme) => updateEndpoint(nextScheme, rest)}
            />
          }
          onChange={(event) => updateEndpoint(scheme, event.target.value)}
        />
      </label>

      {scheme === 'sftp' && (
        <label className={`${styles.field} ${styles['full-width']}`}>
          <span>{t('SourceStream.file.sshHostKey')}</span>
          <Input
            value={file.sshHostKey ?? ''}
            readOnly={readOnly}
            placeholder="ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA..."
            onChange={(event) => updateFile({ sshHostKey: event.target.value || undefined })}
          />
        </label>
      )}

      {scheme === 'https' && (
        <label className={`${styles.field} ${styles['full-width']}`}>
          <span>{t('SourceStream.caCertificate')}</span>
          <Input.TextArea
            rows={2}
            value={file.caCertificate ?? ''}
            readOnly={readOnly}
            placeholder="-----BEGIN CERTIFICATE-----"
            onChange={(event) => updateFile({ caCertificate: event.target.value || undefined })}
          />
        </label>
      )}

      <div className={`${styles.field} ${styles['full-width']}`}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
          <span>{t('SourceStream.file.resources')}</span>
        </div>
        <div className={styles.configGroupList}>
          {resources.map((item, index) => (
            <div key={`res-${index}`} className={styles.fileGroupRow}>
              <Input
                size="small"
                readOnly={readOnly}
                placeholder={t('SourceStream.file.resourceId')}
                value={item.id}
                onChange={(event) => updateResource(index, { id: event.target.value })}
              />
              <Input
                size="small"
                readOnly={readOnly}
                placeholder={t('SourceStream.file.relativePath')}
                value={item.path}
                onChange={(event) => updateResource(index, { path: event.target.value })}
              />
              <Select
                suffixIcon={<ChevronDown size={16} aria-hidden />}
                size="small"
                mode="multiple"
                allowClear
                disabled={readOnly}
                placeholder={t('SourceStream.file.qcTablesOptional')}
                value={item.tables ?? []}
                options={QC2000_TABLES.map((name) => ({ value: name, label: name }))}
                onChange={(tables) => updateResource(index, { tables })}
              />
              {!readOnly && (
                <ComButton
                  size="small"
                  type="text"
                  icon={<TrashCan />}
                  aria-label={t('common.delete')}
                  onClick={() => removeResource(index)}
                />
              )}
            </div>
          ))}
          {!readOnly && (
            <ComButton
              size="small"
              className={styles.formAddButton}
              icon={<Add />}
              disabled={atLimit}
              onClick={addResource}
            >
              {t('SourceStream.file.addFile')}
            </ComButton>
          )}
        </div>
      </div>

      <div className={`${styles.field} ${styles['full-width']}`}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
          <span>{t('SourceStream.file.directories')}</span>
        </div>
        <div className={styles.configGroupList}>
          {directories.map((dir, index) => (
            <div key={`dir-${index}`} className={styles.fileGroupRow}>
              <Input
                size="small"
                readOnly={readOnly}
                placeholder={t('SourceStream.file.resourceId')}
                value={dir.id}
                onChange={(event) => updateDirectory(index, { id: event.target.value })}
              />
              <Input
                size="small"
                readOnly={readOnly}
                placeholder="."
                value={dir.path}
                onChange={(event) => updateDirectory(index, { path: event.target.value })}
              />
              <Select
                suffixIcon={<ChevronDown size={16} aria-hidden />}
                size="small"
                disabled={readOnly}
                value={dir.format}
                options={[
                  { value: 'bytes', label: t('SourceStream.file.formatBytes') },
                  ...(scheme === 'sftp' ? [{ value: 'edifact', label: 'EDIFACT' }] : []),
                ]}
                onChange={(format) => updateDirectory(index, { format })}
              />
              <Select
                suffixIcon={<ChevronDown size={16} aria-hidden />}
                size="small"
                mode="tags"
                disabled={readOnly || dir.format === 'edifact'}
                placeholder=".csv"
                value={dir.extensions}
                options={COMMON_EXTENSIONS.map((ext) => ({ value: ext, label: ext }))}
                onChange={(extensions) => updateDirectory(index, { extensions })}
              />
              {!readOnly && (
                <ComButton
                  size="small"
                  type="text"
                  icon={<TrashCan />}
                  aria-label={t('common.delete')}
                  onClick={() => removeDirectory(index)}
                />
              )}
            </div>
          ))}
          {!readOnly && (
            <ComButton
              size="small"
              className={styles.formAddButton}
              icon={<Add />}
              disabled={atLimit}
              onClick={addDirectory}
            >
              {t('SourceStream.file.addDirectory')}
            </ComButton>
          )}
        </div>
      </div>
    </>
  );
};

export default FileSourceFields;
