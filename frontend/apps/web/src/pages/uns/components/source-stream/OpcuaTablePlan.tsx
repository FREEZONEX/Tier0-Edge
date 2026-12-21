import { useState } from 'react';
import { Button, Popover } from 'antd';
import { Add, Folder, Renew, TrashCan } from '@carbon/icons-react';
import { v4 as uuid } from 'uuid';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import CollectionSelect from '../metadata/collection-select';
import { metadataPath } from '../metadata/collection-usage';
import OpcuaRoutingCanvas, { type RoutingTable } from './OpcuaRoutingCanvas';
import { AcquisitionValueFields, TableFolderSelect, withAcquisitionTable } from './OpcuaCollectionTarget';
import { isRecordTable, recordTableSchemas, type AcquisitionForm } from './opcua-collection';
import {
  activeMappingGroups,
  groupByDestination,
  removeTableSlot,
  resetTableRouting,
  SINGLE_TABLE_KEY,
  routePoints,
  routeFolder,
  type tableGroups,
} from './opcua-table-groups';
import { draftNameErrors, planTableDrafts } from './opcua-table-plan';
import styles from './opcua-collector.module.scss';

type Mapping = NonNullable<AcquisitionForm['mapping']>;
type Groups = ReturnType<typeof tableGroups>;

export default function OpcuaTablePlan({
  groups,
  form,
  items,
  table,
  canCreate,
  disabled,
  name,
  onChange,
}: {
  groups: Groups;
  form: AcquisitionForm;
  items: UnsMetadata[];
  table?: UnsMetadata;
  canCreate: boolean;
  disabled: boolean;
  name: string;
  onChange: (value: AcquisitionForm) => void;
}) {
  const t = useTranslate();
  const [pickingTable, setPickingTable] = useState(false);
  const mapping: Mapping = form.mapping ?? {
    single: true,
    depth: 0,
    targets: form.target ? { [SINGLE_TABLE_KEY]: form.target } : {},
  };
  const single = !!mapping.single;
  const { targets, drafts } = mapping;
  const saveMapping = (next: Mapping) =>
    onChange({
      ...form,
      target: '',
      storage: 'recordTable',
      field: '',
      sample: '',
      type: form.mode === 'rule' ? form.type || 'declared' : '',
      mapping: next,
    });
  const metadata = new Map(items.filter((item) => !item.deletedAt && !item.mountId).map((item) => [item.id, item]));
  const routed = activeMappingGroups({ ...form, mapping });
  const routedPoints = new Map(routed.map((group) => [group.key, group.points]));
  const defaults = single ? [SINGLE_TABLE_KEY] : groups.map(({ key }) => key);
  const added = single
    ? []
    : [...Object.keys(targets), ...Object.keys(drafts ?? {})].filter(
        (key) => key.startsWith('table:') || key.startsWith('draft:')
      );
  const slots = [...new Set([...defaults, ...added, ...routedPoints.keys()])];
  const errors = draftNameErrors(routed, drafts, targets, items);
  const destinations = groupByDestination(slots, (slot) => (targets[slot] ? 'existing:' + targets[slot] : slot));
  const tables: RoutingTable[] = [];
  for (const groupedSlots of destinations.values()) {
    const key = groupedSlots[0];
    const id = targets[key];
    const existing = id ? metadata.get(id) : undefined;
    if (id && existing?.kind !== 'collection') continue;
    const draft = !id ? drafts?.[key] : undefined;
    if (!existing && !draft) continue;
    const parentId = existing?.data.parentId ?? draft?.parentId;
    const parent = parentId ? metadata.get(parentId) : undefined;
    const removable = !single && (key.startsWith('table:') || key.startsWith('draft:'));
    const destination: RoutingTable = {
      key,
      name: existing?.data.name ?? draft!.name,
      points: groupedSlots.flatMap((slot) => routedPoints.get(slot) ?? []),
      schema: existing ? existing.data.recordSchema : recordTableSchemas.recordSchema,
      folder: parent ? metadataPath(parent, items) : t('UnsMeta.root'),
      badge: t(draft ? 'Acquisition.plannedTable' : 'Acquisition.existingTable'),
      badgeTone: draft ? 'planned' : 'existing',
      editable: !!draft && canCreate,
      error: errors[key] ? t(errors[key], { length: MAX_LENGTHS.name }) : undefined,
      actions:
        (draft && canCreate) || removable ? (
          <>
            {draft && canCreate && (
              <Popover
                trigger="click"
                placement="bottomRight"
                content={
                  <TableFolderSelect
                    items={items}
                    disabled={disabled}
                    value={draft.parentId}
                    onChange={(parentId) =>
                      saveMapping({ ...mapping, drafts: { ...drafts, [key]: { ...draft, parentId } } })
                    }
                  />
                }
              >
                <Button
                  type="text"
                  size="small"
                  disabled={disabled}
                  icon={<Folder size={14} />}
                  aria-label={t('Acquisition.tableFolder')}
                  title={t('Acquisition.tableFolder')}
                />
              </Popover>
            )}
            {removable && (
              <Button
                type="text"
                size="small"
                disabled={disabled}
                icon={<TrashCan size={14} />}
                aria-label={t('Acquisition.removeTable')}
                title={t('Acquisition.removeTable')}
                onClick={() => saveMapping(removeTableSlot(mapping, key))}
              />
            )}
          </>
        ) : undefined,
    };
    tables.push(destination);
  }
  const selectExisting = (id?: string) => {
    const selected = id && metadata.get(id);
    if (!selected) return;
    setPickingTable(false);
    if (single && !isRecordTable(selected.data)) {
      onChange(withAcquisitionTable({ ...form, mapping: undefined }, selected));
      return;
    }
    if (single) saveMapping({ ...mapping, routes: undefined, targets: { [SINGLE_TABLE_KEY]: selected.id } });
    else if (!destinations.has('existing:' + selected.id)) {
      const slot = 'table:' + selected.id;
      const next = { ...mapping, targets: { ...targets, [slot]: selected.id } };
      saveMapping(
        tables.length ? next : groups.reduce((result, group) => routeFolder(result, group.key, slot), next as Mapping)
      );
    }
  };
  const addDraft = () => {
    const key = single ? SINGLE_TABLE_KEY : 'draft:' + uuid();
    const nextTargets = { ...targets };
    delete nextTargets[key];
    const nextGroups = [...new Set([...slots, key])].map((slot) => ({
      key: slot,
      path: [],
      points: [],
      direct: false,
    }));
    const nextDrafts = planTableDrafts(nextGroups, items, drafts, nextTargets, mapping.parentId ?? '', name);
    saveMapping({ ...mapping, targets: nextTargets, drafts: nextDrafts, ...(single && { routes: undefined }) });
  };
  const sourceGroups = groups.map((group) => ({
    key: group.key,
    name: group.path.map((item) => item.name).join(' / ') || t('Acquisition.noGroup'),
    points: group.points,
    defaultTable:
      form.mode === 'rule' && !single
        ? tables.find((table) => {
            const slot = mapping.folderRoutes?.[group.key] ?? group.key;
            return table.key === slot || (!!targets[slot] && targets[table.key] === targets[slot]);
          })?.key
        : undefined,
  }));
  const hasCustomRouting =
    !single &&
    (Object.keys(mapping.routes ?? {}).length > 0 ||
      Object.keys(mapping.folderRoutes ?? {}).length > 0 ||
      added.length > 0);
  const activeTableCount = new Set(routed.map(({ key }) => targets[key] || key)).size;
  const actions = (
    <>
      {hasCustomRouting && (
        <Button
          type="text"
          disabled={disabled}
          icon={<Renew size={14} />}
          onClick={() => saveMapping(resetTableRouting(mapping))}
        >
          {t('Acquisition.resetRouting')}
        </Button>
      )}
      <Popover
        trigger="click"
        open={pickingTable}
        onOpenChange={setPickingTable}
        placement="bottomRight"
        content={
          <div className={styles['target-picker']}>
            <CollectionSelect
              items={items}
              disabled={disabled}
              optionPath={(item) => metadataPath(item, items)}
              optionTag={(item) =>
                t(isRecordTable(item.data) ? 'Acquisition.recordTableBadge' : 'Acquisition.standardTableBadge')
              }
              canSelect={(item) =>
                !item.mountId && (isRecordTable(item.data) || (single && item.data.sampleSchemaMode !== 'record'))
              }
              onChange={selectExisting}
            />
          </div>
        }
      >
        <Button disabled={disabled}>{t('Acquisition.useTable')}</Button>
      </Popover>
      {canCreate && (!single || !tables.some((item) => item.editable)) && (
        <Button disabled={disabled} onClick={addDraft} icon={<Add size={16} />}>
          {t('Acquisition.newTable')}
        </Button>
      )}
    </>
  );
  return (
    <>
      <OpcuaRoutingCanvas
        groups={sourceGroups}
        tables={tables}
        actions={actions}
        summary={t('Acquisition.planCounts', { tables: activeTableCount, points: form.points.length })}
        disabled={disabled}
        readOnlyRouting={single}
        dynamicCount={form.mode === 'rule' && form.policy === 'auto'}
        onRoute={(keys, slot, groupKeys) => {
          if (single || disabled) return;
          if (groupKeys?.length) {
            saveMapping(groupKeys.reduce((next, group) => routeFolder(next, group, slot), mapping));
            return;
          }
          const selected = new Set(keys);
          if (!single && !disabled && tables.some((item) => item.key === slot))
            saveMapping(
              routePoints(
                mapping,
                form.points.filter((point) => selected.has(point.key)),
                slot
              )
            );
        }}
        onRename={(key, name) => {
          const draft = drafts?.[key];
          if (draft && canCreate && !disabled)
            saveMapping({ ...mapping, drafts: { ...drafts, [key]: { ...draft, name } } });
        }}
      />
      {single && !form.mapping && table && !form.storage && (
        <AcquisitionValueFields form={form} table={table} onChange={onChange} disabled={disabled} />
      )}
    </>
  );
}
