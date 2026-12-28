import { catalogMatch } from './source-catalog-search';
import SourceProtocolIcon from './SourceProtocolIcon';
import { type FC, type MutableRefObject, useLayoutEffect, useRef } from 'react';
import { Button, Empty, Tooltip } from 'antd';
import { SearchField } from '@/components/arc/search-field/search-field';

import { useI18nStore } from '@/stores/i18n-store';
import { useTranslate } from '@/hooks';
import { type ProtocolDefinition, type SourceTypeDefinition } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';

import { type DatabaseType, sqlDatabases, vendorSourceTypes } from './source-types';

type CatalogCategory = 'industrial' | 'messaging' | 'database' | 'business';
export type SourceCatalogPreset = 'sinumerik' | 'aws-iot-core' | 'azure-iot-hub' | 'telegraf';

type CatalogEntry = {
  id: string;
  category: CatalogCategory;
  protocolId?: string;
  role?: 'client' | 'server';
  sourceType?: string;
  database?: DatabaseType;
  preset?: SourceCatalogPreset;
};

const CATEGORY_ORDER: CatalogCategory[] = ['industrial', 'messaging', 'database', 'business'];

const databaseProfiles = new Set([
  'google-bigquery',
  'amazon-redshift',
  'amazon-s3',
  'azure-blob',
  'snowflake-sql',
  'influxdb-v1',
  'influxdb-v2',
  'databricks-sql',
]);
const industrialProfiles = new Set(['pi-web-api', 'mtconnect', 'hikvision-isapi']);

const catalog: CatalogEntry[] = [
  ...vendorSourceTypes.map((id): CatalogEntry => ({
    id,
    sourceType: id,
    role: 'client',
    category: databaseProfiles.has(id) ? 'database' : industrialProfiles.has(id) ? 'industrial' : 'business',
  })),
  { id: 'opcua', category: 'industrial' },
  { id: 'opcda', category: 'industrial' },
  { id: 'sinumerik', preset: 'sinumerik', protocolId: 'opcua', role: 'client', category: 'industrial' },
  { id: 'aws-iot-core', preset: 'aws-iot-core', protocolId: 'mqtt', role: 'client', category: 'messaging' },
  { id: 'azure-iot-hub', preset: 'azure-iot-hub', protocolId: 'mqtt', role: 'client', category: 'messaging' },
  { id: 'telegraf', preset: 'telegraf', protocolId: 'mqtt', role: 'client', category: 'messaging' },
  { id: 'tcp-client', protocolId: 'tcp', role: 'client', category: 'industrial' },
  { id: 'tcp-server', protocolId: 'tcp', role: 'server', category: 'industrial' },
  { id: 'modbus-tcp', category: 'industrial' },
  { id: 's7', category: 'industrial' },
  { id: 'profinet-io', category: 'industrial' },
  { id: 'profibus-dp', category: 'industrial' },
  { id: 'io-link', category: 'industrial' },
  { id: 'keyence-iv2', category: 'industrial' },
  { id: 'ethercat', category: 'industrial' },
  { id: 'ethernet-ip', category: 'industrial' },
  { id: 'mc-slmp', category: 'industrial' },
  { id: 'iec104', category: 'industrial' },
  { id: 'fins', category: 'industrial' },
  { id: 'serial-line', category: 'industrial' },
  { id: 'mt-sics', category: 'industrial' },
  { id: 'modbus-rtu', category: 'industrial' },
  { id: 'dlt645', category: 'industrial' },
  { id: 'heidenhain-lsv2', category: 'industrial' },
  { id: 'fanuc-focas', category: 'industrial' },
  { id: 'ads', category: 'industrial' },
  { id: 'knxnet-ip', category: 'industrial' },
  { id: 'bacnet-ip', category: 'industrial' },
  { id: 'snmp', category: 'industrial' },
  { id: 'open-protocol', category: 'industrial' },
  { id: 'rtsp', role: 'client', category: 'industrial' },
  { id: 'usb-hid', category: 'industrial' },
  { id: 'kafka', category: 'messaging' },
  { id: 'mqtt', category: 'messaging' },
  { id: 'http-client', protocolId: 'http-api', role: 'client' as const, category: 'messaging' },
  { id: 'http-server', protocolId: 'http-api', role: 'server' as const, category: 'messaging' },
  ...Object.keys(sqlDatabases).map((id) => ({
    id,
    database: id as DatabaseType,
    protocolId: 'edge-sql',
    category: 'database' as const,
  })),
  {
    id: 'influxdb',
    database: 'influxdb' as const,
    protocolId: 'http-api',
    role: 'client' as const,
    category: 'database',
  },
  { id: 'file-read', category: 'business' },
];

export type CatalogPosition = { key: string; top: number };

const SourceProtocolCatalog: FC<{
  position: MutableRefObject<CatalogPosition | undefined>;
  protocols: ProtocolDefinition[];
  sourceTypes?: SourceTypeDefinition[];
  search: string;
  setSearch: (value: string) => void;
  categoryFilter: string;
  setCategoryFilter: (value: string) => void;
  onSelect: (
    protocol: ProtocolDefinition,
    role?: 'client' | 'server',
    profile?: SourceTypeDefinition,
    database?: DatabaseType,
    preset?: SourceCatalogPreset
  ) => void;
}> = ({ position, protocols, sourceTypes = [], onSelect, search, setSearch, categoryFilter, setCategoryFilter }) => {
  const t = useTranslate();
  const messages = useI18nStore((state) => state.langMessages);
  const results = useRef<HTMLDivElement>(null);
  const searchInput = useRef<HTMLInputElement>(null);
  useLayoutEffect(() => {
    const saved = position.current;
    const list = results.current;
    if (saved && list) {
      const card = Array.from(list.querySelectorAll('button')).find((button) => button.dataset.sourceKey === saved.key);
      if (card) {
        list.scrollTop = saved.top;
        card.focus({ preventScroll: true });
        return;
      }
    }
    searchInput.current?.focus();
  }, [position]);

  const query = search.trim();
  const profiles = new Map(sourceTypes.map((profile) => [profile.id, profile]));
  const definitions = new Map<string, ProtocolDefinition>(protocols.map((protocol) => [protocol.id, protocol]));
  const filtered = catalog
    .flatMap((item) => {
      const profile = item.sourceType ? profiles.get(item.sourceType) : undefined;
      if (item.sourceType && !profile) return [];
      const protocol = definitions.get(profile?.protocol || item.protocolId || item.id);
      if (!protocol) return [];
      // OAuth presets declare the client role on their document instead of the protocol.
      if (item.role && !(protocol.roles?.includes(item.role) ?? profile?.document.role === item.role)) return [];
      const hintKey = item.sourceType
        ? `SourceStream.vendorHint.${item.sourceType}`
        : `SourceStream.catalogHint.${item.id}`;
      const hint = messages[hintKey] || profile?.description || '';
      const label = t(
        item.sourceType ? `SourceStream.vendorName.${item.sourceType}` : `SourceStream.catalogName.${item.id}`
      );
      const match = catalogMatch(
        query,
        item.id,
        label,
        profile?.name || protocol.name,
        hint + ' ' + t(`SourceStream.category.${item.category}`),
        profile?.operations
      );
      return match ? [{ ...item, label, hint, profile, protocol, ...match }] : [];
    })
    .sort((a, b) => a.rank - b.rank);
  const popularIds = ['mqtt', 'opcua', 'modbus-tcp', 'http-server', 'http-client', 'sinumerik', 'postgresql', 's7'];
  const common = popularIds.flatMap((id) => filtered.filter((item) => item.id === id));
  const groups = [
    { category: 'common', title: t('SourceStream.commonConnections'), items: common },
    ...CATEGORY_ORDER.map((category) => ({
      category,
      title: t(`SourceStream.category.${category}`),
      items: filtered.filter((item) => item.category === category),
    })),
  ];
  const overview = categoryFilter === 'all' && !query;
  const sections = overview
    ? groups
    : categoryFilter === 'all'
      ? [{ category: 'all', title: t('SourceStream.catalogResults'), items: filtered }]
      : groups.filter((group) => group.category === categoryFilter);
  return (
    <div className={styles['source-catalog']}>
      <div className={styles.catalogTools}>
        <SearchField
          label={t('SourceStream.catalogSearch')}
          ref={searchInput}
          placeholder={t('common.search')}
          onKeyDown={(event) => {
            if (
              event.nativeEvent.isComposing ||
              event.keyCode === 229 ||
              event.altKey ||
              event.ctrlKey ||
              event.metaKey
            )
              return;
            if (event.key === 'Escape' && search) {
              event.preventDefault();
              event.stopPropagation();
              setSearch('');
              return;
            }
            const first = results.current?.querySelector<HTMLButtonElement>('button[data-source-key]');
            if (!first) return;
            if (event.key === 'ArrowDown') {
              event.preventDefault();
              first.focus();
            } else if (event.key === 'Enter' && query && sections[0]?.items.length === 1) {
              event.preventDefault();
              first.click();
            }
          }}
          value={search}
          onValueChange={setSearch}
        />
        <nav aria-label={t('SourceStream.chooseConnection')} className={styles.categoryNav}>
          {[{ category: 'all', title: t('common.all'), items: filtered }, ...groups].map((group) => (
            <button
              type="button"
              key={group.category}
              aria-pressed={categoryFilter === group.category}
              onClick={() => setCategoryFilter(group.category)}
            >
              {group.title}
              <span aria-live={categoryFilter === group.category ? 'polite' : undefined}>{group.items.length}</span>
            </button>
          ))}
        </nav>
      </div>
      <div ref={results} key={categoryFilter + ':' + query} className={styles['catalog-results']}>
        {!sections.some((section) => section.items.length) && (
          <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('SourceStream.catalogEmpty')}>
            <Button
              onClick={() => {
                if (!filtered.length) setSearch('');
                setCategoryFilter('all');
                searchInput.current?.focus();
              }}
            >
              {filtered.length
                ? t('SourceStream.showAllMatches', { count: filtered.length })
                : t('common.clearFilters')}
            </Button>
          </Empty>
        )}
        {sections
          .filter(({ items }) => items.length)
          .map(({ category, title, items }) => (
            <section key={category} className={styles['catalog-section']}>
              <h3>
                {title} <span>{items.length}</span>
              </h3>
              <div className={styles['protocol-grid']} data-search={query ? true : undefined}>
                {items.map((entry) => {
                  const { id, role, protocol } = entry;
                  const op = entry.operation;
                  const description = op
                    ? [
                        op.name && /\p{Script=Han}/u.test(query) ? op.name : op.id,
                        typeof op.readOnly === 'boolean'
                          ? t(op.readOnly ? 'SourceStream.vendorReadOperation' : 'SourceStream.vendorWriteOperation')
                          : undefined,
                      ]
                        .filter(Boolean)
                        .join(' · ')
                    : entry.hint.split(/[。；;]|\.\s/)[0];
                  return (
                    <Tooltip
                      key={id}
                      title={
                        <>
                          <strong>{entry.label}</strong>
                          {description && <div>{description}</div>}
                        </>
                      }
                      placement="bottom"
                      trigger={['hover', 'focus']}
                      mouseEnterDelay={0.25}
                      mouseLeaveDelay={0}
                      overlayStyle={{ pointerEvents: 'none' }}
                    >
                      <button
                        type="button"
                        className={styles['protocol-card']}
                        aria-label={entry.label}
                        data-source-key={category + ':' + id}
                        onClick={() => {
                          position.current = { key: category + ':' + id, top: results.current?.scrollTop ?? 0 };
                          onSelect(protocol, role, entry.profile, entry.database, entry.preset);
                        }}
                      >
                        <SourceProtocolIcon protocol={id} />
                        <span className={styles['protocol-copy']}>
                          <strong>{entry.label}</strong>
                          {query && description && <small>{description}</small>}
                        </span>
                        <span aria-hidden="true" className={styles.addCue}>
                          +
                        </span>
                      </button>
                    </Tooltip>
                  );
                })}
              </div>
            </section>
          ))}
      </div>
    </div>
  );
};

export default SourceProtocolCatalog;
