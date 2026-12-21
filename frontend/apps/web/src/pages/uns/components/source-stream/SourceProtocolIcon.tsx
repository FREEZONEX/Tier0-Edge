import type { SourceDocument } from '@/apis/core-api/source-stream';
import { databaseType } from './source-types';
import { sourceCatalogPreset } from './source-catalog-preset';
import { SourceMarkArtwork } from './source-mark-artwork';
import styles from './registry.module.scss';

export function protocolIconId(
  doc: Pick<SourceDocument, 'sourceType' | 'protocol' | 'role' | 'extensions'> &
    Partial<Pick<SourceDocument, 'endpoint'>> & { catalogId?: string }
) {
  return (
    doc.sourceType ||
    sourceCatalogPreset(doc.protocol, doc.extensions?.catalogPreset, doc.role) ||
    databaseType(doc) ||
    doc.catalogId ||
    (doc.protocol === 'http-api' && doc.role === 'server' ? 'http-server' : doc.protocol)
  );
}

export default function SourceProtocolIcon({ protocol, small = false }: { protocol: string; small?: boolean }) {
  return (
    <span className={small ? styles.glyph : styles.icon} aria-hidden="true">
      <SourceMarkArtwork id={protocol} width={small ? 22 : 32} height={small ? 18 : 24} />
    </span>
  );
}
