import { useCallback, useEffect, useMemo, useRef, useState, type ComponentProps } from 'react';
import { Form, Radio, Select } from 'antd';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { Help, TreeView } from '@carbon/icons-react';
import ComButton from '@/components/com-button';
import HelpTooltip from '@/components/help-tooltip';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import { hasPermission } from '@/utils/auth';
import { metadataPath } from '../metadata/collection-usage';
import OpcuaCollectionTarget, { TableFolderSelect } from './OpcuaCollectionTarget';
import OpcuaRoutingCanvas, { type RoutingTable } from './OpcuaRoutingCanvas';
import OpcuaTablePlan from './OpcuaTablePlan';
import { matchesPointType, recordTableSchemas, type AcquisitionForm, type Point } from './opcua-collection';
import {
  activeMappingGroups,
  groupingPath,
  pointDestinationKey,
  SINGLE_TABLE_KEY,
  suggestedTableGroups,
  tableGroups,
} from './opcua-table-groups';
import { planTableDrafts } from './opcua-table-plan';
import styles from './opcua-collector.module.scss';

type TargetProps = ComponentProps<typeof OpcuaCollectionTarget>;
type Mapping = NonNullable<AcquisitionForm['mapping']>;

function DiscoveryMapping({ discovered, ...props }: TargetProps & { discovered?: Point[] }) {
  const t = useTranslate();
  const { form, table, items } = props;
  const [draft, setDraft] = useState<{ name: string; parent: string }>();
  const showDraft = useCallback((value?: { name: string; parent: string }) => setDraft(value), []);
  const approved = new Set(form.points.map((point) => point.key));
  const points = (discovered ?? []).filter(
    (point) =>
      matchesPointType(form, point) &&
      (point.name ?? '').startsWith(form.prefix) &&
      (form.policy === 'auto' || approved.has(point.key))
  );
  const path =
    form.rootPath?.map((folder) => folder.name).join(' / ') ||
    (form.root === 'i=85' ? t('Acquisition.rootFolder') : form.root);
  const parentId = table?.data.parentId ?? draft?.parent;
  const parent = parentId ? items.find((item) => item.id === parentId) : undefined;
  const tables: RoutingTable[] =
    table || draft
      ? [
          {
            key: table?.id ?? 'draft',
            name: table?.data.name ?? draft!.name,
            points,
            schema: table ? table.data.recordSchema : recordTableSchemas.recordSchema,
            folder: parent ? metadataPath(parent, items) : t('UnsMeta.root'),
            badge: t(table ? 'Acquisition.existingTable' : 'Acquisition.plannedTable'),
            badgeTone: table ? 'existing' : 'planned',
          },
        ]
      : [];
  return (
    <div className={styles.mapping}>
      <div className={styles['discovery-summary']}>
        <div>
          <strong>{t(form.policy === 'auto' ? 'Acquisition.autoAdd' : 'Acquisition.onlyApproved')}</strong>
          <div>
            {t(form.recursive ? 'Acquisition.recursiveScope' : 'Acquisition.discoveryScope', {
              path,
              seconds: form.scanSeconds,
            })}
          </div>
        </div>
      </div>
      <OpcuaCollectionTarget {...props} recordTablesOnly={form.type === 'declared'} onDraftTarget={showDraft} />
      <OpcuaRoutingCanvas
        groups={[{ key: form.root, name: path, points }]}
        tables={tables}
        disabled={props.disabled}
        readOnlyRouting
        dynamicCount={form.policy === 'auto' && (!!form.recursive || !discovered)}
        onRoute={() => {}}
      />
      <p className={styles['preview-hint']}>
        {t(form.policy === 'auto' ? 'Acquisition.autoWriteHint' : 'Acquisition.approvedWriteHint')}
      </p>
    </div>
  );
}

export default function OpcuaStorageMapping(
  props: TargetProps & { discovered?: Point[]; onSelectMappingPoints: () => void }
) {
  const { form, onChange, items, disabled, name } = props;
  const t = useTranslate();
  const fieldHelp = (label: string, hint: string) => (
    <ProtocolFieldHelp label={t(label)} hint={t('SourceStream.fieldHelp.' + hint)} />
  );
  const canCreate = useBaseStore(() => hasPermission(ButtonPermission['uns.metadataWrite']));
  const { mapping } = form;
  const single = !mapping || !!mapping.single;
  const rule = form.mode === 'rule';
  const previousSingle =
    useRef<Pick<AcquisitionForm, 'target' | 'storage' | 'field' | 'sample' | 'type' | 'mapping'>>();
  const previousLevels = useRef<Mapping>();
  const levels = useMemo(() => {
    const labels: Set<string>[] = [];
    for (const point of form.points)
      groupingPath(point).forEach((folder, depth) => (labels[depth] ??= new Set()).add(folder.name));
    return labels.map((names) => [...names]);
  }, [form.points]);
  const suggested = useMemo(() => suggestedTableGroups(form.points), [form.points]);
  const depth = single ? suggested.depth : mapping.depth;
  const groups = useMemo(() => tableGroups(form.points, depth), [form.points, depth]);
  const update = (next: Mapping) =>
    onChange({
      ...form,
      target: '',
      storage: 'recordTable',
      field: '',
      sample: '',
      type: rule ? form.type || 'declared' : '',
      mapping: next,
    });
  useEffect(() => {
    if (!mapping || disabled || !canCreate) return;
    // New selections can add source branches while the wizard is on the first step.
    const active = activeMappingGroups(form);
    if (active.every(({ key }) => mapping.targets[key] || mapping.drafts?.[key])) return;
    const drafts = planTableDrafts(active, items, mapping.drafts, mapping.targets, mapping.parentId ?? '', name);
    onChange({ ...form, mapping: { ...mapping, drafts } });
  }, [form, mapping, disabled, canCreate, items, name, onChange]);
  const changeLevel = (depth: number, previous?: Mapping) => {
    const nextGroups = tableGroups(form.points, depth);
    const targets = { ...previous?.targets };
    if (previous) {
      for (const group of nextGroups) {
        if (targets[group.key] || previous.drafts?.[group.key]) continue;
        const ids = new Set(group.points.map((point) => previous.targets[pointDestinationKey(point, previous)]));
        const [id] = ids;
        if (ids.size === 1 && id) targets[group.key] = id;
      }
    }
    const parentId = previous?.parentId ?? '';
    const drafts = canCreate
      ? planTableDrafts(nextGroups, items, previous?.drafts, targets, parentId, name)
      : previous?.drafts;
    update({ depth, targets, drafts, parentId, routes: previous?.routes, folderRoutes: previous?.folderRoutes });
  };
  const selectGrouping = (mode: 'one' | 'groups') => {
    if (mode === 'one') {
      previousLevels.current = mapping;
      if (previousSingle.current) {
        onChange({ ...form, ...previousSingle.current });
        return;
      }
      const active = activeMappingGroups(form);
      const only = new Set(active.map(({ key }) => mapping!.targets[key]).filter(Boolean));
      const id = active.every(({ key }) => mapping!.targets[key]) && only.size === 1 ? [...only][0] : undefined;
      if (rule) {
        onChange({ ...form, mapping: undefined, target: id ?? '', storage: 'recordTable' });
        return;
      }
      const targets: Record<string, string> = id ? { [SINGLE_TABLE_KEY]: id } : {};
      const parentId = mapping?.parentId ?? '';
      const one = { key: SINGLE_TABLE_KEY, path: [], direct: false, points: form.points };
      const priorDraft = active.length === 1 ? mapping?.drafts?.[active[0].key] : undefined;
      const drafts = canCreate
        ? planTableDrafts(
            [one],
            items,
            priorDraft ? { [SINGLE_TABLE_KEY]: priorDraft } : undefined,
            targets,
            parentId,
            name
          )
        : undefined;
      update({ single: true, depth: 0, targets, drafts, parentId });
    } else {
      const { target, storage, field, sample, type } = form;
      previousSingle.current = { target, storage, field, sample, type, mapping };
      const previous = previousLevels.current;
      if (rule && !form.points.length) {
        update(previous ?? { depth: suggested.depth, targets: {} });
        props.onSelectMappingPoints();
        return;
      }
      changeLevel(previous?.depth ?? suggested.depth, previous);
    }
  };
  return (
    <div className={styles.mapping}>
      <div className={styles['mapping-controls']}>
        <Form.Item label={fieldHelp('Acquisition.grouping', 'opcua.grouping')}>
          <Radio.Group
            aria-label={t('Acquisition.grouping')}
            value={single ? 'one' : 'groups'}
            disabled={disabled}
            onChange={(event) => selectGrouping(event.target.value)}
            options={[
              { value: 'one', label: t('Acquisition.oneTable') },
              { value: 'groups', label: t('Acquisition.byLevel') },
            ]}
          />
        </Form.Item>
        {!single && levels.length > 0 && (
          <Form.Item label={fieldHelp('Acquisition.groupLevel', 'opcua.groupLevel')}>
            <Select
              aria-label={t('Acquisition.groupLevel')}
              value={depth}
              disabled={disabled}
              onChange={(value) => changeLevel(value, mapping)}
              options={levels.map((names, index) => ({
                value: index,
                label:
                  t('Acquisition.levelNumber', { level: index + 1 }) +
                  ' · ' +
                  names.slice(0, 2).join(', ') +
                  (names.length > 2 ? '…' : ''),
              }))}
            />
          </Form.Item>
        )}
        {canCreate &&
          mapping?.drafts &&
          (single
            ? !!mapping.drafts[SINGLE_TABLE_KEY] && !mapping.targets[SINGLE_TABLE_KEY]
            : Object.keys(mapping.drafts).some((key) => !mapping.targets[key])) && (
            <Form.Item label={fieldHelp('Acquisition.newTableFolder', 'tableFolder')}>
              <TableFolderSelect
                items={items}
                disabled={disabled}
                label={t('Acquisition.newTableFolder')}
                value={mapping.parentId ?? ''}
                onChange={(parentId) => {
                  const drafts = { ...mapping.drafts };
                  for (const key of Object.keys(drafts))
                    if (!mapping.targets[key]) drafts[key] = { ...drafts[key], parentId };
                  update({ ...mapping, drafts, parentId });
                }}
              />
            </Form.Item>
          )}
        {rule && !single && (
          <div className={styles['mapping-point-action']}>
            <ComButton disabled={disabled} icon={<TreeView size={16} />} onClick={props.onSelectMappingPoints}>
              {t('Acquisition.mappingPoints')}
            </ComButton>
            <HelpTooltip
              title={t('Acquisition.folderMappingHint')}
              trigger={['hover', 'focus']}
              icon={<Help size={16} tabIndex={0} aria-label={t('Acquisition.folderMappingHint')} />}
            />
          </div>
        )}
      </div>
      {rule && !mapping ? (
        <DiscoveryMapping {...props} />
      ) : (
        <OpcuaTablePlan
          groups={groups}
          form={form}
          items={items}
          table={props.table}
          canCreate={canCreate}
          disabled={disabled}
          name={name}
          onChange={onChange}
        />
      )}
    </div>
  );
}
