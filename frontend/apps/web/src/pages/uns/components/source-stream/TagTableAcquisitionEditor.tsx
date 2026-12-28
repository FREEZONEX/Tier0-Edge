import TagPreview from './TagPreview';
import { scalarFields, scalarLimit, scalarProtocol, scalarType } from './scalar-fields.ts';
import AdsPoints, { type AdsPointActions } from './AdsPoints';
import {
  adsStrings,
  adsTemplate,
  adsTypes,
  adsValueType,
  adsWidth,
  adsPointLimit,
  exportAdsCsv,
} from './ads-points.ts';
import { isEqual } from 'lodash-es';
import { useDeferredValue, useEffect, useMemo, useState, type FC } from 'react';
import {
  Alert,
  Button,
  Checkbox,
  Dropdown,
  Empty,
  Form,
  Input,
  InputNumber,
  Pagination,
  Popover,
  Segmented,
  Select,
  Space,
  Switch,
  Tag,
  Tooltip,
} from 'antd';
import {
  Add,
  Checkmark,
  ChevronDown,
  DataTable,
  Document,
  Download,
  Folder,
  OverflowMenuHorizontal,
  TrashCan,
  Upload,
} from '@carbon/icons-react';
import { Search, SlidersHorizontal } from 'lucide-react';
import { v4 as uuid } from 'uuid';
import type { Source } from '@/apis/core-api/source-stream';
import type { MetaSchema, UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import PointOutputEditor, { PointRuleDialog } from './PointOutputEditor';
import { supportsTagOutput, pointOutputIssue, remapPointOutput } from './point-output';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { MAX_LENGTHS } from '@/utils/limits';
import CollectionSelect from '../metadata/collection-select';
import { metadataPath } from '../metadata/collection-usage';
import MqttTopicTreeWorkspace from './MqttTopicTreeWorkspace';
import { TableFolderSelect } from './OpcuaCollectionTarget';
import WizardStepBar from './WizardStepBar';
import { MAX_SOURCE_RESOURCES } from './program-limits';
import outputStyles from './point-output.module.scss';
import stepBarStyles from './wizard-step-bar.module.scss';
import OpcuaRoutingCanvas, { type RoutingGroup, type RoutingTable } from './OpcuaRoutingCanvas';
import { recordTableSchemas, type Point } from './opcua-collection';
import useWorkflowMetadata from './use-workflow-metadata';
import { inferRecordSchema } from './workflow-records';
import {
  BACNET_OBJECT_LABELS,
  defaultTagRow,
  seedTagsFromSource,
  sanitizeTagCode,
  deriveAutoTagCode,
  effectiveTagResourceRef,
  enabledTags,
  adsPoint,
  adsTag,
  exportTagTableCsv,
  formatTagAddress,
  hasAdvancedTagSettings,
  isWildcardMqttTopic,
  MODBUS_ENCODING_META,
  normalizeKnxType,
  normalizeS7Type,
  parseTagTableCsv,
  S7_WIRE_WIDTHS,
  TAG_TABLE_CSV_HEADER,
  tagTableIssues,
  tagTableReady,
  tagOutputPoints,
  uniqueTagResources,
  type ModbusEncoding,
  type ModbusTableType,
  type PlannedTagTable,
  type S7AreaType,
  type S7WireType,
  type TagDataType,
  type TagStorageMode,
  type TagTableRow,
  type TagTableSpec,
} from './tag-table-acquisition';
import opcuaStyles from './opcua-collector.module.scss';
import mqttStyles from './mqtt-workspace.module.scss';
import styles from './writeback.module.scss';
import SNMPPointPreview from './SNMPPointPreview';

const DATA_TYPES: TagDataType[] = ['number', 'integer', 'boolean', 'string'];
const MODBUS_TABLES: ModbusTableType[] = ['holding-register', 'input-register', 'coil', 'discrete-input'];
const S7_AREAS: S7AreaType[] = ['db', 'merker', 'input', 'output'];
const S7_WIRE_TYPES: S7WireType[] = [
  'bool',
  'byte',
  'int16',
  'uint16',
  'int32',
  'uint32',
  'float32',
  'float64',
  'string',
];
const KNX_DPTS = ['1.001', '5.001', '9.001', '9.004', '13.001', '14.056'];
const BACNET_OBJECTS = Object.entries(BACNET_OBJECT_LABELS).map(([value, label]) => ({
  value: Number(value),
  label: `${label} (${value})`,
}));

const CSV_PLACEHOLDERS: Record<string, string> = {
  'profinet-io': 'speed,Speed,0:2:uint16,integer,,1,0,,false',
  'profibus-dp': 'status,Status,0:bit0,boolean,,1,0,,false',
  'io-link': 'distance,Distance,1:0:uint16,integer,,1,0,,false',
  'keyence-iv2': 'inspection,Inspection,result,string,,1,0,,false',
  'modbus-tcp': 'temp_1,Temperature,holding-register:0:1,number,,0.1,0,°C,false',
  s7: 'temp_1,Temperature,DB1.0:float32,number,,1,0,°C,false\nsetpoint,Setpoint,DB1.4:float32,number,,1,0,°C,true',
  'knxnet-ip': 'lamp_1,Room Lamp,1/2/3:1.001,boolean,,1,0,,true',
  'bacnet-ip': 'room_temp,Room Temp,0:1:85,number,,1,0,°C,false',
  mqtt: 'temp_1,Temperature,factory/line1/plc1,number,metrics.temp,1,0,°C,false',
};

function hasSiblingCollection(items: UnsMetadata[], parentId: string, candidateName: string): boolean {
  const lower = candidateName.trim().toLowerCase();
  if (!lower) return false;
  return items.some(
    (item) =>
      !item.deletedAt && (item.data.parentId || '') === parentId && item.data.name.trim().toLowerCase() === lower
  );
}

const TagTableAcquisitionEditor: FC<{
  source?: Source;
  spec: TagTableSpec;
  name: string;
  step: number;
  setStep: (step: number) => void;
  onName: (name: string) => void;
  hideNameField?: boolean;
  triggerOnly?: boolean;
  onSample?: (text: string) => void;
  onChange: (spec: TagTableSpec) => void;
  onStepReady: (ready: boolean) => void;
  initialPlannedTable?: PlannedTagTable;
  onPlannedTablesChange?: (tables: PlannedTagTable[]) => void;
  disabled?: boolean;
}> = ({
  source: initialSource,
  spec,
  name,
  hideNameField = false,
  triggerOnly = false,
  onSample,
  step,
  setStep,
  onName,
  onChange: change,
  onStepReady,
  initialPlannedTable,
  onPlannedTablesChange,
  disabled = false,
}) => {
  const onChange = (next: TagTableSpec) => {
    if (next.tags === spec.tags || !next.pointOutput?.overrides) return change(next);
    const previous = new Map(spec.tags.map((tag) => [tag.id, tag.tagCode]));
    const keys = new Map(enabledTags(next).map((tag) => [previous.get(tag.id) ?? tag.tagCode, tag.tagCode]));
    change({ ...next, pointOutput: remapPointOutput(next.pointOutput, keys) });
  };
  const sourceStreamApi = useSourceStreamApi();
  const { nodeId } = useSourceStreamScope();
  const t = useTranslate();
  const fieldHelp = (label: string, hint: string) => (
    <ProtocolFieldHelp label={label} hint={t('SourceStream.fieldHelp.' + hint)} />
  );
  const [loadedSource, setLoadedSource] = useState<Source | undefined>(initialSource);
  const source = initialSource ?? loadedSource;
  const isSnmp = spec.protocol === 'snmp';
  const isOpcda = spec.protocol === 'opcda';
  const isDeclared = isSnmp || isOpcda;
  const isAds = spec.protocol === 'ads';
  const compactAds = triggerOnly && isAds;
  const scalar = scalarProtocol(spec.protocol) ? scalarFields[spec.protocol] : undefined;
  const writableProtocol = spec.protocol !== 'mqtt' && !isDeclared && !isAds && !scalar;
  const availableDeclaredTags =
    isDeclared && source?.configRevision === spec.revision
      ? seedTagsFromSource(source).filter((tag) => !spec.tags.some((item) => item.resourceRef === tag.resourceRef))
      : [];

  useEffect(() => {
    if (initialSource || !spec.sourceId) return;
    let alive = true;
    sourceStreamApi
      .source(spec.sourceId)
      .then((item) => {
        if (alive) setLoadedSource(item);
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [initialSource, spec.sourceId, sourceStreamApi]);

  const metadata = useWorkflowMetadata(!triggerOnly && (step === 1 || !!spec.targetCollectionId));
  const canCreateTable = !triggerOnly && hasPermission(ButtonPermission['uns.metadataWrite']) && !nodeId;

  const [search, setSearch] = useState('');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [csvOpen, setCsvOpen] = useState(false);
  const [csvText, setCsvText] = useState('');
  const [selectedRowIds, setSelectedRowIds] = useState<Set<string>>(() => new Set());
  const [showAdvancedCols, setShowAdvancedCols] = useState(() => hasAdvancedTagSettings(spec.tags));
  const [autoCodeRowIds, setAutoCodeRowIds] = useState<Set<string>>(() =>
    spec.targetCollectionId
      ? new Set()
      : new Set(
          spec.tags.filter((tag) => !tag.fromSourceResource && /^tag_\d+$/.test(tag.tagCode)).map((tag) => tag.id)
        )
  );
  const [payloadMap, setPayloadMap] = useState<Map<string, string>>(() => new Map());
  const [preferredTargetMode, setPreferredTargetMode] = useState<'existing' | 'create'>(() =>
    !spec.targetCollectionId && canCreateTable ? 'create' : 'existing'
  );
  const targetMode: 'existing' | 'create' =
    spec.targetCollectionId || !canCreateTable ? 'existing' : preferredTargetMode;
  const [newTableParent, setNewTableParent] = useState(initialPlannedTable?.parentId ?? '');
  const [customTableName, setCustomTableName] = useState<string | undefined>(initialPlannedTable?.name);
  const newTableName = customTableName ?? name.trim();
  const [topicDrafts, setTopicDrafts] = useState<
    Record<string, { mode?: 'create' | 'existing'; name?: string; parentId?: string }>
  >({});

  const storageMode: TagStorageMode = spec.storageMode === 'record' ? 'record' : 'sample';
  const issues = useMemo(() => tagTableIssues(spec), [spec]);
  const hasAdvancedIssues = useMemo(
    () => issues.some((code) => ['invalidTagCode', 'duplicateTagCode', 'invalidScale', 'invalidOffset'].includes(code)),
    [issues]
  );
  const advancedColsVisible = showAdvancedCols || hasAdvancedIssues;
  const activeTags = useMemo(() => enabledTags(spec), [spec]);
  const activeCount = activeTags.length;
  const writableCount = useMemo(() => activeTags.filter((tag) => tag.writable).length, [activeTags]);
  const wildcardCount = useMemo(
    () =>
      spec.protocol === 'mqtt'
        ? activeTags.filter((tag) => isWildcardMqttTopic(effectiveTagResourceRef('mqtt', tag))).length
        : 0,
    [spec.protocol, activeTags]
  );

  const topicSlots = useMemo(() => {
    const map = new Map<
      string,
      {
        ref: string;
        topic: string;
        defaultName: string;
        count: number;
        isWildcard: boolean;
        existingCollectionId: string;
      }
    >();
    for (const tag of activeTags) {
      const ref = effectiveTagResourceRef(spec.protocol, tag);
      if (!ref) continue;
      const topic = ref.replace(/^(mqtt|modbus|s7|knx|bacnet|snmp):/, '');
      const existing = map.get(ref);
      if (existing) {
        existing.count += 1;
        if (!existing.existingCollectionId && tag.targetCollectionId) {
          existing.existingCollectionId = tag.targetCollectionId;
        }
      } else {
        const cleanSeg =
          topic
            .split('/')
            .filter((s) => s && s !== '#' && s !== '+')
            .pop() ||
          tag.name ||
          tag.tagCode;
        map.set(ref, {
          ref,
          topic,
          defaultName: cleanSeg.slice(0, MAX_LENGTHS.name),
          count: 1,
          isWildcard: spec.protocol === 'mqtt' && isWildcardMqttTopic(ref),
          existingCollectionId: tag.targetCollectionId || '',
        });
      }
    }
    return [...map.values()];
  }, [activeTags, spec.protocol]);

  const duplicateDefaultTableName = useMemo(
    () =>
      storageMode === 'sample' && targetMode === 'create'
        ? hasSiblingCollection(metadata.items, newTableParent, newTableName)
        : false,
    [storageMode, targetMode, newTableParent, newTableName, metadata.items]
  );

  const { plannedTables, recordSlotsReady, duplicateSlotKeys } = useMemo(() => {
    if (storageMode === 'sample') {
      if (targetMode !== 'create' || !canCreateTable) {
        return {
          plannedTables: [] as PlannedTagTable[],
          recordSlotsReady: false,
          duplicateSlotKeys: new Set<string>(),
        };
      }
      const trimmed = newTableName.trim();
      if (!trimmed || duplicateDefaultTableName || Array.from(trimmed).length > MAX_LENGTHS.name) {
        return {
          plannedTables: [] as PlannedTagTable[],
          recordSlotsReady: false,
          duplicateSlotKeys: new Set<string>(),
        };
      }
      return {
        plannedTables: [{ slotKey: 'default', name: trimmed, parentId: newTableParent, mode: 'sample' as const }],
        recordSlotsReady: true,
        duplicateSlotKeys: new Set<string>(),
      };
    }

    const planned: PlannedTagTable[] = [];
    const seenInFolder = new Map<string, string>();
    const dupes = new Set<string>();
    let allReady = topicSlots.length > 0;

    for (const slot of topicSlots) {
      const draft = topicDrafts[slot.ref];
      const slotMode: 'create' | 'existing' =
        slot.existingCollectionId || !canCreateTable ? 'existing' : (draft?.mode ?? 'create');
      if (slotMode === 'existing') {
        if (!slot.existingCollectionId) allReady = false;
        continue;
      }
      const parentId = draft?.parentId ?? newTableParent;
      const trimmed = (draft?.name ?? slot.defaultName).trim();
      if (!trimmed || Array.from(trimmed).length > MAX_LENGTHS.name) {
        allReady = false;
        continue;
      }
      const folderKey = `${parentId}::${trimmed.toLowerCase()}`;
      if (hasSiblingCollection(metadata.items, parentId, trimmed) || seenInFolder.has(folderKey)) {
        dupes.add(slot.ref);
        const prior = seenInFolder.get(folderKey);
        if (prior) dupes.add(prior);
        allReady = false;
        continue;
      }
      seenInFolder.set(folderKey, slot.ref);

      let inferredSchema: MetaSchema | undefined;
      const sampleRaw = payloadMap.get(slot.topic);
      if (sampleRaw) {
        try {
          const parsed = JSON.parse(sampleRaw);
          if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
            inferredSchema = inferRecordSchema([parsed as Record<string, unknown>]);
          }
        } catch {
          /* ignore non-JSON sample */
        }
      }
      planned.push({
        slotKey: `topic:${slot.ref}`,
        name: trimmed,
        parentId,
        mode: 'record',
        recordSchema: inferredSchema,
        resourceRefs: [slot.ref],
      });
    }
    return { plannedTables: planned, recordSlotsReady: allReady, duplicateSlotKeys: dupes };
  }, [
    storageMode,
    targetMode,
    canCreateTable,
    newTableName,
    newTableParent,
    duplicateDefaultTableName,
    topicSlots,
    topicDrafts,
    payloadMap,
    metadata.items,
  ]);

  useEffect(() => {
    onPlannedTablesChange?.(plannedTables);
  }, [plannedTables, onPlannedTablesChange]);

  const outputPoints = useMemo(() => (supportsTagOutput(spec.protocol) ? tagOutputPoints(spec) : []), [spec]);
  const step0Ready =
    (triggerOnly || !!name.trim()) && issues.length === 0 && !pointOutputIssue(spec.pointOutput, outputPoints);
  const step1Ready =
    !!name.trim() &&
    (storageMode === 'sample'
      ? tagTableReady(spec, plannedTables.length > 0)
      : recordSlotsReady && tagTableReady(spec, plannedTables.length > 0));

  useEffect(() => {
    onStepReady(step === 0 ? step0Ready : step1Ready);
  }, [step, step0Ready, step1Ready, onStepReady]);

  const deferredSearch = useDeferredValue(search);
  const filteredTags = useMemo(() => {
    const q = deferredSearch.trim().toLowerCase();
    if (!q) return spec.tags.map((tag, index) => ({ tag, index }));
    return spec.tags
      .map((tag, index) => ({ tag, index }))
      .filter(({ tag }) =>
        [tag.tagCode, tag.name, tag.group, tag.resourceRef, formatTagAddress(spec.protocol, tag), tag.unit]
          .filter(Boolean)
          .join(' ')
          .toLowerCase()
          .includes(q)
      );
  }, [spec.protocol, spec.tags, deferredSearch]);

  const totalPages = Math.max(1, Math.ceil(filteredTags.length / pageSize));
  const safePage = Math.min(page, totalPages);
  const pagedTags = useMemo(
    () => filteredTags.slice((safePage - 1) * pageSize, safePage * pageSize),
    [filteredTags, safePage, pageSize]
  );

  const updateRow = (index: number, patch: Partial<TagTableRow>) => {
    if (disabled) return;
    const current = spec.tags[index];
    if (!current) return;
    const editedCodeManually = 'tagCode' in patch;
    if (editedCodeManually && autoCodeRowIds.has(current.id)) {
      setAutoCodeRowIds((prev) => {
        const next = new Set(prev);
        next.delete(current.id);
        return next;
      });
    }
    const shouldAutoDerive =
      !editedCodeManually &&
      !current.fromSourceResource &&
      autoCodeRowIds.has(current.id) &&
      ('name' in patch || 'resourceRef' in patch || 'jsonPath' in patch);
    const otherCodes = shouldAutoDerive
      ? new Set(spec.tags.filter((_, idx) => idx !== index).map((item) => item.tagCode))
      : undefined;

    onChange({
      ...spec,
      tags: spec.tags.map((item, idx) => {
        if (idx !== index) return item;
        const next: TagTableRow = { ...item, ...patch };
        if (shouldAutoDerive && otherCodes) {
          next.tagCode = deriveAutoTagCode(spec.protocol, next, otherCodes);
          if (spec.protocol !== 'mqtt') {
            next.resourceRef = effectiveTagResourceRef(spec.protocol, next);
          }
        }
        next.address = formatTagAddress(spec.protocol, next);
        return next;
      }),
    });
  };

  const removeRow = (index: number) => {
    if (disabled) return;
    const removed = spec.tags[index];
    if (removed) {
      setSelectedRowIds((prev) => {
        if (!prev.has(removed.id)) return prev;
        const next = new Set(prev);
        next.delete(removed.id);
        return next;
      });
    }
    onChange({ ...spec, tags: spec.tags.filter((_, idx) => idx !== index) });
  };

  const selectedIdsInSpec = useMemo(() => {
    const validIds = new Set(spec.tags.map((item) => item.id));
    return new Set([...selectedRowIds].filter((id) => validIds.has(id)));
  }, [spec.tags, selectedRowIds]);

  const [editSelectedOutput, setEditSelectedOutput] = useState(false);
  const selectedOutputPoints = useMemo(() => {
    if (
      disabled ||
      !selectedIdsInSpec.size ||
      !outputPoints.length ||
      issues.includes('invalidTagCode') ||
      issues.includes('duplicateTagCode')
    )
      return [];
    const codes = new Set(
      spec.tags.filter((tag) => selectedIdsInSpec.has(tag.id) && tag.enabled).map((tag) => tag.tagCode)
    );
    return outputPoints.filter((point) => codes.has(point.key));
  }, [selectedIdsInSpec, spec.tags, outputPoints, disabled, issues]);

  const toggleRowSelection = (id: string) =>
    setSelectedRowIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  const allPageSelected = pagedTags.length > 0 && pagedTags.every(({ tag }) => selectedIdsInSpec.has(tag.id));
  const somePageSelected = pagedTags.some(({ tag }) => selectedIdsInSpec.has(tag.id));

  const togglePageSelection = () => {
    setSelectedRowIds((prev) => {
      const next = new Set(prev);
      if (allPageSelected) {
        for (const { tag } of pagedTags) next.delete(tag.id);
      } else {
        for (const { tag } of pagedTags) next.add(tag.id);
      }
      return next;
    });
  };

  const selectedTags = spec.tags.filter((tag) => selectedIdsInSpec.has(tag.id));
  const applyBatchPatch = (patch: Partial<TagTableRow>) => {
    if (disabled || !selectedIdsInSpec.size) return;
    onChange({
      ...spec,
      tags: spec.tags.map((item) => {
        if (!selectedIdsInSpec.has(item.id)) return item;
        const next: TagTableRow = { ...item, ...patch };
        if (
          patch.writable &&
          spec.protocol === 'modbus-tcp' &&
          (next.modbusTable === 'input-register' || next.modbusTable === 'discrete-input')
        ) {
          next.writable = false;
        }
        return next;
      }),
    });
  };

  const deleteSelectedRows = () => {
    if (disabled || !selectedIdsInSpec.size) return;
    onChange({ ...spec, tags: spec.tags.filter((item) => !selectedIdsInSpec.has(item.id)) });
    setSelectedRowIds(new Set());
  };

  const tagGroups = useMemo(() => {
    const map = new Map<string, { group: string; count: number; targetCollectionId?: string }>();
    for (const tag of activeTags) {
      const grp = (tag.group || '').trim();
      if (!grp) continue;
      const cur = map.get(grp);
      if (cur) {
        cur.count += 1;
        if (!cur.targetCollectionId && tag.targetCollectionId) cur.targetCollectionId = tag.targetCollectionId;
      } else {
        map.set(grp, { group: grp, count: 1, targetCollectionId: tag.targetCollectionId });
      }
    }
    return [...map.values()].sort((a, b) => a.group.localeCompare(b.group));
  }, [activeTags]);

  const setGroupTargetCollection = (groupName: string, collectionId?: string) => {
    if (disabled) return;
    onChange({
      ...spec,
      tags: spec.tags.map((item) =>
        (item.group || '').trim() === groupName ? { ...item, targetCollectionId: collectionId || undefined } : item
      ),
    });
  };

  const addRow = () => {
    if (disabled) return;
    const existing = new Set(spec.tags.map((item) => item.tagCode));
    const row = defaultTagRow(spec.protocol, spec.tags.length + 1, existing);
    row.id = `tag-${uuid()}`;
    setAutoCodeRowIds((prev) => {
      const next = new Set(prev);
      next.add(row.id);
      return next;
    });
    onChange({ ...spec, tags: [...spec.tags, row] });
  };

  const [csvError, setCsvError] = useState(false);
  const setCsvInput = (text: string) => {
    setCsvText(text);
    if (!text) setReplaceSeed(false);
    setCsvError(false);
    setBatchStart(undefined);
  };
  const [replaceSeed, setReplaceSeed] = useState(false);
  const [batchStart, setBatchStart] = useState<number>();
  const csv = useMemo(() => {
    if (!csvOpen || !csvText.trim()) return;
    const industrial = supportsTagOutput(spec.protocol);
    const seed =
      industrial &&
      spec.tags.length === 1 &&
      !spec.pointOutput?.overrides &&
      isEqual(spec.tags[0], defaultTagRow(spec.protocol, 1, new Set()));
    const existing = seed && replaceSeed ? [] : spec.tags;
    let error: { row: number; field: string } | undefined;
    const rows = parseTagTableCsv(csvText, spec.protocol, existing, (row, field) => {
      error = { row, field };
    });
    const available = industrial
      ? Math.max(0, MAX_SOURCE_RESOURCES - uniqueTagResources({ ...spec, tags: existing }).length)
      : rows.length;
    return { existing, rows, available, seed, error };
  }, [csvOpen, csvText, spec, replaceSeed]);
  const needsBatch = !!csv && csv.rows.length > csv.available;
  const previewStart =
    needsBatch &&
    csv &&
    batchStart !== undefined &&
    batchStart < csv.rows.length &&
    csv.available > 0 &&
    batchStart % csv.available === 0
      ? batchStart
      : undefined;
  const previewRows =
    csv && previewStart !== undefined ? csv.rows.slice(previewStart, previewStart + csv.available) : csv?.rows;
  const handleImportCsv = () => {
    if (disabled || !csv || (needsBatch && previewStart === undefined)) return;
    if (!previewRows?.length) return;
    onChange({ ...spec, tags: [...csv.existing, ...previewRows] });
    setCsvInput('');
    setCsvOpen(false);
  };

  const handleExportCsv = () => {
    const csv = isAds
      ? exportAdsCsv(
          spec.tags.map((tag) => ({
            ...adsPoint(tag),
            engineering: {
              name: tag.name,
              group: tag.group,
              unit: tag.unit,
              scale: tag.scale,
              offset: tag.offset,
              enabled: tag.enabled,
            },
          }))
        )
      : exportTagTableCsv(spec.tags, spec.protocol);
    const blob = new Blob([csv], { type: 'text/csv;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = `${(name.trim() || 'tag-table').replace(/\s+/g, '_')}.csv`;
    link.click();
    URL.revokeObjectURL(url);
  };

  const setTopicTargetCollection = (ref: string, collectionId?: string) => {
    if (disabled) return;
    onChange({
      ...spec,
      tags: spec.tags.map((item) =>
        effectiveTagResourceRef(spec.protocol, item) === ref
          ? { ...item, targetCollectionId: collectionId || undefined }
          : item
      ),
    });
  };

  const selectedCollection = useMemo(
    () => metadata.items.find((item) => item.kind === 'collection' && item.id === spec.targetCollectionId),
    [metadata.items, spec.targetCollectionId]
  );

  const renderAdsType = (tag: TagTableRow, index: number) => (
    <>
      <Select
        size="small"
        disabled={disabled}
        style={{ minWidth: tag.adsType && adsStrings[tag.adsType] ? 180 : 96 }}
        popupMatchSelectWidth={180}
        aria-label={t(triggerOnly ? 'TagTable.plcType' : 'Acquisition.pointType')}
        value={tag.adsType}
        options={adsTypes.map((value) => ({ value, label: adsStrings[value] ?? value }))}
        onChange={(adsType) =>
          updateRow(index, {
            adsType,
            adsCount:
              adsWidth(adsType) ??
              (adsType === 'WSTRING' ? 162 : tag.adsType?.startsWith('STRING') ? tag.adsCount : 81),
            dataType: adsValueType(adsType),
          })
        }
      />
      {tag.adsType && adsStrings[tag.adsType] && (
        <InputNumber
          size="small"
          disabled={disabled}
          aria-label={t('Fieldbus.pointCount')}
          value={tag.adsCount}
          step={tag.adsType === 'WSTRING' ? 2 : 1}
          min={tag.adsType === 'WSTRING' ? 2 : 1}
          max={1024}
          precision={0}
          onChange={(n) => n !== null && updateRow(index, { adsCount: n })}
        />
      )}
    </>
  );

  const renderAddressEditor = (tag: TagTableRow, index: number) => {
    const locked = disabled || Boolean(tag.fromSourceResource);
    if (scalar)
      return (
        <Tooltip title={t('SourceStream.fieldHelp.' + scalar.hint)} trigger="focus">
          <Input
            size="small"
            disabled={disabled}
            aria-label={t('Fieldbus.pointAddress')}
            placeholder={scalar.placeholder}
            value={tag.address}
            onChange={(e) =>
              updateRow(index, { address: e.target.value, dataType: scalarType(spec.protocol, e.target.value) })
            }
          />
        </Tooltip>
      );
    if (isAds)
      return (
        <div className={styles['addr-group']}>
          <Input
            size="small"
            disabled={disabled}
            placeholder="symbol:MAIN.speed"
            aria-label={t('Fieldbus.pointAddress')}
            value={tag.address}
            onChange={(e) => updateRow(index, { address: e.target.value })}
          />
          {!triggerOnly && renderAdsType(tag, index)}
        </div>
      );
    if (spec.protocol === 'modbus-tcp') {
      const table = tag.modbusTable ?? 'holding-register';
      const isRegister = table === 'holding-register' || table === 'input-register';
      return (
        <div className={styles['addr-group']}>
          <Select
            size="small"
            disabled={locked}
            style={{ width: 126 }}
            value={table}
            options={MODBUS_TABLES.map((tb) => ({ value: tb, label: tb }))}
            onChange={(modbusTable) => {
              const isCoil = modbusTable === 'coil' || modbusTable === 'discrete-input';
              const writable = modbusTable === 'holding-register' || modbusTable === 'coil' ? tag.writable : false;
              updateRow(index, {
                modbusTable,
                modbusEncoding: isCoil ? undefined : tag.modbusEncoding,
                dataType: isCoil ? 'boolean' : 'number',
                writable,
              });
            }}
          />
          <InputNumber
            size="small"
            disabled={locked}
            min={0}
            max={65535}
            precision={0}
            style={{ width: 78 }}
            addonBefore="@"
            value={tag.modbusAddress ?? 0}
            onChange={(v) => v !== null && updateRow(index, { modbusAddress: v })}
          />
          {isRegister ? (
            <Select
              size="small"
              disabled={locked}
              style={{ width: 112 }}
              value={tag.modbusEncoding ?? 'uint16'}
              options={(Object.keys(MODBUS_ENCODING_META) as ModbusEncoding[]).map((enc) => ({
                value: enc,
                label: MODBUS_ENCODING_META[enc].label,
              }))}
              onChange={(modbusEncoding: ModbusEncoding) => {
                const meta = MODBUS_ENCODING_META[modbusEncoding];
                updateRow(index, {
                  modbusEncoding,
                  modbusQuantity: Math.max(tag.modbusQuantity ?? 1, meta.registers),
                  dataType: meta.dataType,
                });
              }}
            />
          ) : (
            <InputNumber
              size="small"
              disabled={locked}
              min={1}
              max={125}
              precision={0}
              style={{ width: 68 }}
              addonBefore="×"
              value={tag.modbusQuantity ?? 1}
              onChange={(v) => v !== null && updateRow(index, { modbusQuantity: v })}
            />
          )}
        </div>
      );
    }
    if (spec.protocol === 's7') {
      const area = tag.s7Area ?? 'db';
      const wireType = tag.s7DataType ?? 'float32';
      return (
        <div className={styles['addr-group']}>
          <Select
            size="small"
            disabled={locked}
            style={{ width: 76 }}
            value={area}
            options={S7_AREAS.map((a) => ({ value: a, label: a.toUpperCase() }))}
            onChange={(s7Area) =>
              updateRow(index, { s7Area, s7DbNumber: s7Area === 'db' ? (tag.s7DbNumber ?? 1) : undefined })
            }
          />
          {area === 'db' && (
            <InputNumber
              size="small"
              disabled={locked}
              min={1}
              max={65535}
              precision={0}
              style={{ width: 70 }}
              addonBefore="DB"
              value={tag.s7DbNumber ?? 1}
              onChange={(v) => v !== null && updateRow(index, { s7DbNumber: v })}
            />
          )}
          <InputNumber
            size="small"
            disabled={locked}
            min={0}
            max={65535}
            precision={0}
            style={{ width: 64 }}
            addonBefore="."
            value={tag.s7Start ?? 0}
            onChange={(v) => v !== null && updateRow(index, { s7Start: v })}
          />
          <Select
            size="small"
            disabled={locked}
            style={{ width: 78 }}
            value={wireType}
            options={S7_WIRE_TYPES.map((dt) => ({ value: dt, label: dt }))}
            onChange={(s7DataType) =>
              updateRow(index, {
                s7DataType,
                s7Size: S7_WIRE_WIDTHS[s7DataType],
                dataType: normalizeS7Type(s7DataType),
              })
            }
          />
        </div>
      );
    }
    if (spec.protocol === 'knxnet-ip') {
      return (
        <div className={styles['addr-group']}>
          <Input
            size="small"
            disabled={locked}
            style={{ width: 100 }}
            placeholder="1/2/3"
            value={tag.knxGroupAddress ?? ''}
            onChange={(e) => updateRow(index, { knxGroupAddress: e.target.value })}
          />
          <Select
            size="small"
            disabled={locked}
            style={{ width: 100 }}
            value={tag.knxDpt ?? '9.001'}
            options={KNX_DPTS.map((dpt) => ({ value: dpt, label: `DPT ${dpt}` }))}
            onChange={(knxDpt) => updateRow(index, { knxDpt, dataType: normalizeKnxType(knxDpt) })}
          />
        </div>
      );
    }
    if (spec.protocol === 'bacnet-ip') {
      return (
        <div className={styles['addr-group']}>
          <Select
            size="small"
            disabled={locked}
            style={{ width: 96 }}
            value={tag.bacnetObjectType ?? 0}
            options={BACNET_OBJECTS}
            onChange={(bacnetObjectType) => updateRow(index, { bacnetObjectType })}
          />
          <InputNumber
            size="small"
            disabled={locked}
            min={0}
            max={4194302}
            precision={0}
            style={{ width: 82 }}
            addonBefore="#"
            value={tag.bacnetInstance ?? 0}
            onChange={(v) => v !== null && updateRow(index, { bacnetInstance: v })}
          />
          <InputNumber
            size="small"
            disabled={locked}
            min={1}
            max={255}
            precision={0}
            style={{ width: 78 }}
            addonBefore="P"
            value={tag.bacnetProperty ?? 85}
            onChange={(v) => v !== null && updateRow(index, { bacnetProperty: v })}
          />
        </div>
      );
    }
    if (isDeclared) return <code>{tag.address}</code>;
    const topicDisplay = tag.resourceRef.replace(/^mqtt:/, '');
    const isWildcard = isWildcardMqttTopic(topicDisplay);
    return (
      <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
        <Input
          size="small"
          disabled={disabled}
          style={{ minWidth: 180, flex: 1 }}
          placeholder="factory/line1/plc1"
          value={topicDisplay}
          onChange={(e) => {
            const val = e.target.value.replace(/^mqtt:/, '');
            updateRow(index, {
              resourceRef: val ? `mqtt:${val}` : '',
              writable: !val.includes('+') && !val.includes('#'),
            });
          }}
        />
        {isWildcard && (
          <Tag bordered={false} color="green" style={{ marginInlineEnd: 0, flexShrink: 0 }}>
            {t('MqttTree.autoAddBadge')}
          </Tag>
        )}
      </div>
    );
  };

  const renderTagActions = (ads?: AdsPointActions) => {
    const declaredSelection = isDeclared && (
      <Select
        size="small"
        aria-label={t(isSnmp ? 'SourceStream.snmp.selectPoint' : 'SourceStream.opcdaSelectPoint')}
        placeholder={t(isSnmp ? 'SourceStream.snmp.selectPoint' : 'SourceStream.opcdaSelectPoint')}
        disabled={disabled || !availableDeclaredTags.length}
        options={availableDeclaredTags.map((tag) => ({ value: tag.resourceRef, label: tag.name }))}
        onChange={(ref) => {
          const tag = availableDeclaredTags.find((item) => item.resourceRef === ref);
          if (tag) {
            const tagCode = sanitizeTagCode(tag.tagCode, new Set(spec.tags.map((item) => item.tagCode)));
            onChange({ ...spec, tags: [...spec.tags, { ...tag, tagCode }] });
          }
        }}
      />
    );
    const manualDisabled =
      disabled || (isAds && spec.tags.length >= adsPointLimit) || (Boolean(scalar) && spec.tags.length >= scalarLimit);
    const toggleAdvanced = () => setShowAdvancedCols((v) => !v);
    const importCsv = ads?.importCsv ?? (() => setCsvOpen((v) => !v));
    const templateLink = {
      href: 'data:text/csv;charset=utf-8,' + encodeURIComponent(adsTemplate),
      download: 'ads.csv',
    };
    if (!triggerOnly)
      return (
        <Space wrap size={8}>
          <Tooltip title={t('TagTable.advancedColumnsTooltip')}>
            <ComButton
              size="small"
              type={advancedColsVisible ? 'dashed' : 'default'}
              icon={<SlidersHorizontal size={14} />}
              disabled={hasAdvancedIssues}
              onClick={toggleAdvanced}
            >
              {t('TagTable.advancedColumns')}
            </ComButton>
          </Tooltip>
          {ads?.browse && (
            <Button size="small" loading={ads.loading} onClick={ads.browse}>
              {t('Fieldbus.ads.browse')}
            </Button>
          )}
          {ads && (
            <>
              <Button size="small" onClick={ads.importCsv}>
                {t('Fieldbus.ads.import')}
              </Button>
              <Button size="small" type="link" {...templateLink}>
                {t('common.template')}
              </Button>
            </>
          )}
          {!isDeclared && !isAds && (
            <ComButton size="small" icon={<Upload />} disabled={disabled} onClick={importCsv}>
              {t('TagTable.importCsv')}
            </ComButton>
          )}
          <ComButton size="small" icon={<Download />} onClick={handleExportCsv}>
            {t('TagTable.exportCsv')}
          </ComButton>
          {isDeclared ? (
            declaredSelection
          ) : (
            <ComButton size="small" type="primary" icon={<Add />} disabled={manualDisabled} onClick={addRow}>
              {t('TagTable.addTag')}
            </ComButton>
          )}
        </Space>
      );
    return (
      <Space size={6}>
        {declaredSelection || (
          <Dropdown
            trigger={['click']}
            placement="bottomRight"
            disabled={disabled}
            menu={{
              items: [
                {
                  key: 'manual',
                  label: t('Acquisition.manualAdd'),
                  icon: <Add />,
                  disabled: manualDisabled,
                  onClick: addRow,
                },
                ...(ads?.browse
                  ? [{ key: 'browse', label: t('Fieldbus.ads.browse'), icon: <Folder />, onClick: ads.browse }]
                  : []),
                {
                  key: 'import',
                  label: t(ads ? 'Fieldbus.ads.import' : 'TagTable.importCsv'),
                  icon: <Upload />,
                  onClick: importCsv,
                },
              ],
            }}
          >
            <ComButton size="small" type="primary" icon={<Add />} disabled={disabled} loading={ads?.loading}>
              {t('TagTable.addTag')}
              <ChevronDown size={14} />
            </ComButton>
          </Dropdown>
        )}
        <Dropdown
          trigger={['click']}
          placement="bottomRight"
          menu={{
            items: [
              {
                key: 'advanced',
                label: t('TagTable.advancedColumns'),
                title: t('TagTable.advancedColumnsTooltip'),
                icon: advancedColsVisible ? <Checkmark /> : <SlidersHorizontal size={14} />,
                disabled: hasAdvancedIssues,
                onClick: toggleAdvanced,
              },
              { key: 'export', label: t('TagTable.exportCsv'), icon: <Download />, onClick: handleExportCsv },
              ...(ads
                ? [
                    {
                      key: 'template',
                      label: <a {...templateLink}>{t('Acquisition.downloadTemplate')}</a>,
                      icon: <Document />,
                    },
                  ]
                : []),
            ],
          }}
        >
          <ComButton
            size="small"
            type="text"
            aria-label={`${t('SourceStream.tags')} · ${t('common.more')}`}
            title={t('common.more')}
            icon={<OverflowMenuHorizontal />}
          />
        </Dropdown>
      </Space>
    );
  };

  const tagGridCard = (
    <div className={styles['tag-grid-card']} data-compact={triggerOnly || undefined}>
      <div className={styles['tag-grid-toolbar']}>
        {triggerOnly && (
          <span className={styles['point-total']}>
            {activeCount === spec.tags.length
              ? `${t('SourceStream.tags')} ${activeCount}`
              : t('TagTable.enabledCount', { count: `${activeCount}/${spec.tags.length}` })}
          </span>
        )}
        <Input
          size="small"
          allowClear
          prefix={<Search size={13} />}
          style={triggerOnly ? { flex: '1 1 120px', minWidth: 90, maxWidth: 320 } : { width: 220 }}
          placeholder={t('TagTable.searchPlaceholder')}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
        {isAds && !disabled ? (
          <AdsPoints
            key={String(spec.sourceId) + '-' + spec.revision}
            points={spec.tags.map(adsPoint)}
            renderActions={renderTagActions}
            browse={
              source && source.configRevision === spec.revision && hasPermission(ButtonPermission['uns.sourceManage'])
                ? async (q) => (await sourceStreamApi.discover(source.id, source.revision, 'ads:symbols:' + q)).list
                : undefined
            }
            onChange={(rows) =>
              onChange({ ...spec, tags: [...spec.tags, ...rows.map((p) => ({ ...adsTag(p), id: uuid() }))] })
            }
          />
        ) : (
          renderTagActions()
        )}
      </div>

      {isSnmp && source?.configRevision === spec.revision && (
        <SNMPPointPreview source={source} resourceRefs={spec.tags.map((tag) => tag.resourceRef)} />
      )}
      {csvOpen && (
        <div className={styles['csv-drawer']}>
          <span className={styles['intent-hint']}>
            {t('TagTable.csvHint')}: <code>{TAG_TABLE_CSV_HEADER}</code>
          </span>
          {supportsTagOutput(spec.protocol) && (
            <div className={outputStyles.batch}>
              <label className={outputStyles.action}>
                {t('common.file')} · CSV
                <input
                  className={outputStyles.file}
                  type="file"
                  accept=".csv,.tsv,text/csv"
                  onChange={async (e) => {
                    const file = e.target.files?.[0];
                    e.target.value = '';
                    if (!file) return;
                    try {
                      setCsvInput(await file.text());
                    } catch {
                      setCsvInput('');
                      setCsvError(true);
                    }
                  }}
                />
              </label>
              {csvText && (
                <button type="button" className={outputStyles.link} onClick={() => setCsvInput('')}>
                  {t('common.clear')}
                </button>
              )}
              {csvError && (
                <span className={outputStyles.error} role="alert">
                  {t('SourceStream.loadFailed')}
                </span>
              )}
            </div>
          )}
          {needsBatch && previewRows ? (
            <code>
              {previewRows[0].tagCode} … {previewRows.at(-1)?.tagCode}
            </code>
          ) : (
            <textarea
              className={outputStyles.csv}
              rows={4}
              spellCheck={false}
              value={csvText}
              placeholder={`${TAG_TABLE_CSV_HEADER}\n${CSV_PLACEHOLDERS[spec.protocol] ?? ''}`}
              onPaste={(e) => {
                if (!supportsTagOutput(spec.protocol)) return;
                // 避免浏览器先将上万行粘贴进编辑区并逐行排版。
                const text = e.clipboardData.getData('text/plain');
                if (text.split('\n', MAX_SOURCE_RESOURCES + 1).length <= MAX_SOURCE_RESOURCES) return;
                const { selectionStart, selectionEnd } = e.currentTarget;
                e.preventDefault();
                setCsvInput(csvText.slice(0, selectionStart) + text + csvText.slice(selectionEnd));
              }}
              onChange={(e) => setCsvInput(e.target.value)}
            />
          )}
          {csv?.error && (
            <span className={outputStyles.error} role="alert">
              {t('TagTable.csv', csv.error)}
            </span>
          )}
          {csv && (csv.seed || needsBatch) && (
            <div className={outputStyles.batch}>
              {csv.seed && (
                <label>
                  <input
                    type="checkbox"
                    checked={replaceSeed}
                    onChange={(e) => {
                      setReplaceSeed(e.target.checked);
                      setBatchStart(undefined);
                    }}
                  />
                  {t('TagTable.replaceSeed', { name: spec.tags[0].tagCode })}
                </label>
              )}
              {needsBatch && (
                <>
                  <span>{t('TagTable.csvCapacity', { count: csv.rows.length, available: csv.available })}</span>
                  {csv.available > 0 && (
                    <select
                      value={previewStart ?? ''}
                      aria-label={t('TagTable.chooseBatch')}
                      onChange={(e) => setBatchStart(Number(e.target.value))}
                    >
                      <option disabled value="">
                        {t('TagTable.chooseBatch')}
                      </option>
                      {Array.from({ length: Math.ceil(csv.rows.length / csv.available) }, (_, i) => {
                        const start = i * csv.available;
                        return (
                          <option key={start} value={start}>
                            {t('TagTable.csvBatch', {
                              start: start + 1,
                              end: Math.min(csv.rows.length, start + csv.available),
                            })}
                          </option>
                        );
                      })}
                    </select>
                  )}
                </>
              )}
            </div>
          )}
          <Space>
            <ComButton
              size="small"
              type="primary"
              disabled={!csv?.rows.length || (needsBatch && previewStart === undefined)}
              onClick={handleImportCsv}
            >
              {t('TagTable.confirmImport')}
            </ComButton>
            <ComButton size="small" onClick={() => setCsvOpen(false)}>
              {t('common.cancel')}
            </ComButton>
          </Space>
        </div>
      )}

      {selectedIdsInSpec.size > 0 && !disabled && (
        <div className={styles['batch-bar']}>
          <span className={styles['batch-count']}>
            {t('TagTable.batchSelected', { count: selectedIdsInSpec.size })}
          </span>
          <Space wrap size={6}>
            {filteredTags.length > pageSize && (
              <ComButton size="small" onClick={() => setSelectedRowIds(new Set(filteredTags.map(({ tag }) => tag.id)))}>
                {t('common.selectAll')} ({filteredTags.length})
              </ComButton>
            )}
            <ComButton size="small" onClick={() => setSelectedRowIds(new Set())}>
              {t('common.clear')}
            </ComButton>
            {supportsTagOutput(spec.protocol) && !issues.length && (
              <TagPreview spec={spec} rows={selectedTags} onSample={onSample} />
            )}
            <TagBatchEdit rows={selectedTags} apply={applyBatchPatch} />
            {!!selectedOutputPoints.length && (
              <button type="button" className={outputStyles.action} onClick={() => setEditSelectedOutput(true)}>
                {t('PointOutput.editSelected', { count: selectedOutputPoints.length })}
              </button>
            )}
            {editSelectedOutput && (
              <PointRuleDialog
                points={selectedOutputPoints}
                selectAll
                value={spec.pointOutput}
                onChange={(pointOutput) => onChange({ ...spec, pointOutput })}
                onClose={() => setEditSelectedOutput(false)}
              />
            )}
            <ComButton size="small" onClick={() => applyBatchPatch({ enabled: true })}>
              {t('TagTable.batchEnable')}
            </ComButton>
            <ComButton size="small" onClick={() => applyBatchPatch({ enabled: false })}>
              {t('TagTable.batchDisable')}
            </ComButton>
            {writableProtocol && (
              <>
                <ComButton size="small" onClick={() => applyBatchPatch({ writable: true })}>
                  {t('Fieldbus.writable')}
                </ComButton>
                <ComButton size="small" onClick={() => applyBatchPatch({ writable: false })}>
                  {t('Fieldbus.readOnly', {}, 'Read-only')}
                </ComButton>
              </>
            )}
            <ComButton size="small" danger onClick={deleteSelectedRows}>
              {t('TagTable.batchDelete')}
            </ComButton>
          </Space>
        </div>
      )}

      {issues.length > 0 && (
        <div className={styles['tag-grid-alert']}>
          <Alert type="warning" showIcon message={issues.map((code) => t(`TagTable.issue.${code}`)).join(' · ')} />
        </div>
      )}

      {filteredTags.length === 0 ? (
        <div className={styles['tag-grid-empty']}>
          <Empty
            image={Empty.PRESENTED_IMAGE_SIMPLE}
            description={t(
              isSnmp
                ? 'SourceStream.snmp.emptyTags'
                : spec.protocol === 'opcda'
                  ? 'SourceStream.opcdaEmptyTags'
                  : 'TagTable.empty'
            )}
          />
        </div>
      ) : (
        <div className={styles['tag-grid-scroll']}>
          <table className={styles['tag-grid']} data-basic-ads={(compactAds && !advancedColsVisible) || undefined}>
            <thead>
              <tr>
                <th style={{ width: 32 }}>
                  <Checkbox
                    checked={allPageSelected}
                    indeterminate={!allPageSelected && somePageSelected}
                    disabled={disabled}
                    onChange={togglePageSelection}
                  />
                </th>
                {advancedColsVisible && (
                  <th style={{ width: 38 }}>{fieldHelp(t('TagTable.colEnabled'), 'tag.enabled')}</th>
                )}
                {advancedColsVisible && (
                  <th style={{ minWidth: 112 }}>{fieldHelp(t('TagTable.colCode'), 'tag.code')}</th>
                )}
                <th style={{ minWidth: 136 }}>{fieldHelp(t('TagTable.colName'), 'tag.name')}</th>
                {advancedColsVisible && (
                  <th style={{ minWidth: 108 }}>{fieldHelp(t('TagTable.colGroup'), 'tag.group')}</th>
                )}
                <th style={{ minWidth: compactAds ? 218 : 230 }}>
                  {fieldHelp(
                    t(spec.protocol === 'mqtt' ? 'TagTable.colMqttTopic' : 'TagTable.colAddress'),
                    `address.${spec.protocol}`
                  )}
                </th>
                {spec.protocol === 'mqtt' && (
                  <th style={{ minWidth: 120 }}>{fieldHelp(t('TagTable.colJsonPath'), 'tag.jsonPath')}</th>
                )}
                {compactAds && <th style={{ width: 116 }}>{t('TagTable.plcType')}</th>}
                {(!compactAds || advancedColsVisible) && (
                  <th style={{ width: 96 }}>{fieldHelp(t('TagTable.colType'), 'tag.type')}</th>
                )}
                {advancedColsVisible && (
                  <th style={{ width: 152 }}>{fieldHelp(t('TagTable.colScaling'), 'tag.scaling')}</th>
                )}
                <th className={styles['unit-cell']} style={{ width: compactAds ? 68 : 72 }}>
                  {fieldHelp(t('Fieldbus.unit'), 'unit')}
                </th>
                {writableProtocol && <th style={{ width: 58 }}>{fieldHelp(t('Fieldbus.writable'), 'tag.writable')}</th>}
                <th style={{ width: 38 }}></th>
              </tr>
            </thead>
            <tbody>
              {pagedTags.map(({ tag, index }) => {
                const modbusReadOnly =
                  spec.protocol === 'modbus-tcp' &&
                  (tag.modbusTable === 'input-register' || tag.modbusTable === 'discrete-input');
                return (
                  <tr key={tag.id} data-disabled={!tag.enabled || undefined}>
                    <td>
                      <Checkbox
                        checked={selectedIdsInSpec.has(tag.id)}
                        disabled={disabled}
                        onChange={() => toggleRowSelection(tag.id)}
                      />
                    </td>
                    {advancedColsVisible && (
                      <td>
                        <Switch
                          size="small"
                          checked={tag.enabled}
                          disabled={disabled}
                          onChange={(enabled) => updateRow(index, { enabled })}
                        />
                      </td>
                    )}
                    {advancedColsVisible && (
                      <td>
                        <Input
                          size="small"
                          disabled={disabled}
                          value={tag.tagCode}
                          onChange={(e) => updateRow(index, { tagCode: e.target.value })}
                        />
                      </td>
                    )}
                    <td>
                      <Input
                        size="small"
                        disabled={disabled}
                        placeholder={t('TagTable.namePlaceholder')}
                        value={tag.name}
                        onChange={(e) => updateRow(index, { name: e.target.value })}
                      />
                    </td>
                    {advancedColsVisible && (
                      <td>
                        <Input
                          size="small"
                          disabled={disabled}
                          placeholder="Line1"
                          value={tag.group ?? ''}
                          onChange={(e) => updateRow(index, { group: e.target.value || undefined })}
                        />
                      </td>
                    )}
                    <td>{renderAddressEditor(tag, index)}</td>
                    {spec.protocol === 'mqtt' && (
                      <td>
                        <Input
                          size="small"
                          disabled={disabled}
                          placeholder="metrics.temp"
                          value={tag.jsonPath ?? ''}
                          onChange={(e) => updateRow(index, { jsonPath: e.target.value })}
                        />
                      </td>
                    )}
                    {compactAds && (
                      <td>
                        <div className={styles['addr-group']}>{renderAdsType(tag, index)}</div>
                      </td>
                    )}
                    {(!compactAds || advancedColsVisible) && (
                      <td>
                        <Select
                          size="small"
                          disabled={disabled || isAds || Boolean(scalar)}
                          style={{ width: '100%' }}
                          value={tag.dataType}
                          options={DATA_TYPES.map((dt) => ({ value: dt, label: dt }))}
                          onChange={(dataType) => updateRow(index, { dataType })}
                        />
                      </td>
                    )}
                    {advancedColsVisible && (
                      <td>
                        <div className={styles['scale-group']}>
                          <InputNumber
                            size="small"
                            disabled={disabled}
                            addonBefore="×"
                            style={{ width: 72 }}
                            value={tag.scale ?? 1}
                            onChange={(v) => updateRow(index, { scale: v ?? 1 })}
                          />
                          <InputNumber
                            size="small"
                            disabled={disabled}
                            addonBefore="+"
                            style={{ width: 68 }}
                            value={tag.offset ?? 0}
                            onChange={(v) => updateRow(index, { offset: v ?? 0 })}
                          />
                        </div>
                      </td>
                    )}
                    <td className={styles['unit-cell']}>
                      <Input
                        size="small"
                        disabled={disabled}
                        placeholder="°C"
                        value={tag.unit ?? ''}
                        onChange={(e) => updateRow(index, { unit: e.target.value })}
                      />
                    </td>
                    {writableProtocol && (
                      <td>
                        <Switch
                          size="small"
                          checked={Boolean(tag.writable)}
                          disabled={disabled || Boolean(tag.fromSourceResource) || modbusReadOnly}
                          onChange={(writable) => updateRow(index, { writable })}
                        />
                      </td>
                    )}
                    <td>
                      <ComButton
                        size="small"
                        type="text"
                        danger
                        icon={<TrashCan />}
                        disabled={disabled}
                        onClick={() => removeRow(index)}
                      />
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {filteredTags.length > pageSize && (
        <div style={{ display: 'flex', justifyContent: 'flex-end', padding: '10px 12px 4px' }}>
          <Pagination
            size="small"
            current={safePage}
            pageSize={pageSize}
            total={filteredTags.length}
            showSizeChanger
            pageSizeOptions={[50, 100, 200]}
            onChange={(nextPage, nextSize) => {
              setPage(nextPage);
              if (nextSize !== pageSize) {
                setPageSize(nextSize);
                setPage(1);
              }
            }}
          />
        </div>
      )}
    </div>
  );

  const outputEditor = supportsTagOutput(spec.protocol) && (
    <PointOutputEditor
      compact={triggerOnly}
      disabled={disabled || issues.includes('invalidTagCode') || issues.includes('duplicateTagCode')}
      value={spec.pointOutput}
      points={outputPoints}
      onChange={(pointOutput) => onChange({ ...spec, pointOutput })}
    />
  );
  const step0Controls =
    step === 0 ? (
      <>
        {spec.protocol === 'mqtt' ? (
          <span className={stepBarStyles.inlineField}>
            <span className={stepBarStyles.inlineLabel}>{fieldHelp('QoS', 'qos')}</span>
            <Select
              size="small"
              disabled={disabled}
              aria-label="QoS"
              style={{ width: 88 }}
              value={spec.qos ?? 1}
              onChange={(qos) => onChange({ ...spec, qos: qos as 0 | 1 | 2 })}
              options={[0, 1, 2].map((q) => ({ value: q, label: `QoS ${q}` }))}
            />
          </span>
        ) : (
          <span className={stepBarStyles.inlineField}>
            {isAds && (
              <Select
                size={triggerOnly ? 'middle' : 'small'}
                disabled={disabled}
                aria-label={t('Acquisition.method')}
                style={{ width: triggerOnly ? 116 : 124 }}
                value={spec.adsMethod ?? 'poll'}
                onChange={(adsMethod) =>
                  onChange({
                    ...spec,
                    adsMethod,
                    pollIntervalMs:
                      adsMethod === 'subscribe' ? Math.min(60000, spec.pollIntervalMs ?? 1000) : spec.pollIntervalMs,
                  })
                }
                options={[
                  { value: 'poll', label: t('Acquisition.poll') },
                  { value: 'subscribe', label: t('Acquisition.subscribe') },
                ]}
              />
            )}
            {spec.adsMethod === 'subscribe'
              ? t('Acquisition.sampling')
              : fieldHelp(t('TagTable.pollIntervalMs'), 'pollInterval')}
            <InputNumber
              size={triggerOnly ? 'middle' : 'small'}
              disabled={disabled}
              aria-label={t(spec.adsMethod === 'subscribe' ? 'Acquisition.sampling' : 'TagTable.pollIntervalMs')}
              min={100}
              max={spec.adsMethod === 'subscribe' ? 60000 : 3600000}
              precision={0}
              addonAfter={spec.adsMethod === 'subscribe' ? undefined : 'ms'}
              style={{ width: spec.adsMethod === 'subscribe' ? 84 : 118 }}
              value={spec.pollIntervalMs ?? 1000}
              onChange={(v) => v !== null && onChange({ ...spec, pollIntervalMs: v })}
            />
          </span>
        )}
        {!triggerOnly && (
          <>
            <span className={stepBarStyles.controlDivider} aria-hidden="true" />
            <Tag bordered={false} style={{ marginInlineEnd: 0 }}>
              {t('TagTable.enabledCount', { count: activeCount })}
            </Tag>
          </>
        )}
        {wildcardCount > 0 && (
          <Tag bordered={false} color="green" style={{ marginInlineEnd: 0 }}>
            {t('MqttTree.autoAddActive')}
          </Tag>
        )}
        {writableProtocol && writableCount > 0 && (
          <Tag bordered={false} color="green" style={{ marginInlineEnd: 0 }}>
            {t('TagTable.writableSummary', { count: writableCount })}
          </Tag>
        )}
      </>
    ) : undefined;

  return (
    <div className={styles['wizard-shell']}>
      {!triggerOnly && (
        <WizardStepBar
          current={step}
          onChange={(next) => {
            if (next === 0 || step0Ready) setStep(next);
          }}
          items={[
            { title: t('TagTable.stepConfigure'), disabled },
            { title: t('TagTable.stepTarget'), disabled: disabled || !step0Ready },
          ]}
          controls={step0Controls}
        />
      )}

      <Form layout="vertical" component="div" disabled={disabled} className={styles['writeback-root']}>
        {step === 0 && (
          <>
            {!hideNameField && !triggerOnly && (
              <div className={styles.parameters}>
                <Form.Item className={styles['param-name']} label={t('SourceStream.name')} required>
                  <Input
                    value={name}
                    disabled={disabled}
                    aria-label={t('SourceStream.name')}
                    count={{ max: MAX_LENGTHS.name, strategy: (v) => Array.from(v).length }}
                    onChange={(event) => {
                      const val = event.target.value;
                      if (Array.from(val).length <= MAX_LENGTHS.name) onName(val);
                    }}
                  />
                </Form.Item>
              </div>
            )}

            {triggerOnly ? (
              <div className={styles['tag-controls']}>
                {step0Controls}
                {outputEditor}
              </div>
            ) : (
              outputEditor
            )}
            {spec.protocol === 'mqtt' ? (
              <MqttTopicTreeWorkspace
                key={source?.id}
                source={source}
                spec={spec}
                disabled={disabled}
                onChange={onChange}
                onPayloadMapChange={setPayloadMap}
                selectedTableNode={tagGridCard}
              />
            ) : (
              tagGridCard
            )}
          </>
        )}

        {step === 1 &&
          (() => {
            const toPoint = (tag: TagTableRow): Point => ({
              key: tag.id,
              ref: effectiveTagResourceRef(spec.protocol, tag),
              alias: tag.name || tag.tagCode,
              name: tag.jsonPath || tag.tagCode,
              type: tag.dataType,
            });
            const folderLabel = (parentId?: string) => {
              if (!parentId) return t('UnsMeta.root');
              const folder = metadata.items.find((item) => item.id === parentId);
              return folder ? metadataPath(folder, metadata.items) : t('UnsMeta.root');
            };

            const routingGroups: RoutingGroup[] = [];
            const routingTables: RoutingTable[] = [];

            if (storageMode === 'sample') {
              const defaultTableKey =
                targetMode === 'existing' ? `existing:${spec.targetCollectionId || 'none'}` : 'draft:default';
              const customGroupTables = new Map<string, { collection: UnsMetadata; points: Point[] }>();
              const defaultPoints: Point[] = [];

              if (tagGroups.length > 0) {
                const ungrouped: Point[] = [];
                const byGroup = new Map<string, Point[]>();
                for (const tag of activeTags) {
                  const pt = toPoint(tag);
                  const grp = (tag.group || '').trim();
                  if (!grp) {
                    ungrouped.push(pt);
                    defaultPoints.push(pt);
                  } else {
                    const list = byGroup.get(grp) ?? [];
                    list.push(pt);
                    byGroup.set(grp, list);
                  }
                }
                for (const entry of tagGroups) {
                  const pts = byGroup.get(entry.group) ?? [];
                  const targetCol = entry.targetCollectionId
                    ? metadata.items.find((item) => item.kind === 'collection' && item.id === entry.targetCollectionId)
                    : undefined;
                  if (targetCol) {
                    const existing = customGroupTables.get(targetCol.id);
                    if (existing) existing.points.push(...pts);
                    else customGroupTables.set(targetCol.id, { collection: targetCol, points: [...pts] });
                  } else {
                    defaultPoints.push(...pts);
                  }
                  routingGroups.push({
                    key: `group:${entry.group}`,
                    name: entry.group,
                    points: pts,
                    defaultTable: targetCol ? `existing:${targetCol.id}` : defaultTableKey,
                  });
                }
                if (ungrouped.length > 0) {
                  routingGroups.push({
                    key: 'group:default',
                    name: source?.name || spec.protocol,
                    points: ungrouped,
                    defaultTable: defaultTableKey,
                  });
                }
              } else if (topicSlots.length > 0) {
                for (const slot of topicSlots) {
                  const pts = activeTags
                    .filter((tag) => effectiveTagResourceRef(spec.protocol, tag) === slot.ref)
                    .map(toPoint);
                  defaultPoints.push(...pts);
                  routingGroups.push({
                    key: slot.ref,
                    name: slot.topic,
                    points: pts,
                    defaultTable: defaultTableKey,
                  });
                }
              }

              if (targetMode === 'create') {
                routingTables.push({
                  key: 'draft:default',
                  name: newTableName.trim() || name.trim() || t('Acquisition.newTable'),
                  points: defaultPoints,
                  schema: recordTableSchemas.recordSchema,
                  folder: folderLabel(newTableParent),
                  badge: t('Acquisition.plannedTable'),
                  badgeTone: 'planned',
                  editable: canCreateTable,
                  error: duplicateDefaultTableName
                    ? t('UnsMeta.nameTaken')
                    : !newTableName.trim()
                      ? t('Acquisition.tableName')
                      : undefined,
                  actions: (
                    <>
                      <Popover
                        trigger="click"
                        placement="bottomRight"
                        content={
                          <TableFolderSelect
                            items={metadata.items}
                            disabled={disabled}
                            value={newTableParent}
                            onChange={setNewTableParent}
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
                      <Popover
                        trigger="click"
                        placement="bottomRight"
                        content={
                          <div className={mqttStyles['picker-popover']}>
                            <CollectionSelect
                              items={metadata.items}
                              value={spec.targetCollectionId || undefined}
                              disabled={disabled}
                              onChange={(targetCollectionId) => {
                                setPreferredTargetMode('existing');
                                onChange({ ...spec, targetCollectionId: targetCollectionId || '' });
                              }}
                            />
                          </div>
                        }
                      >
                        <Button
                          type="text"
                          size="small"
                          disabled={disabled}
                          icon={<DataTable size={14} />}
                          aria-label={t('Workbench.step2.useExisting')}
                          title={t('Workbench.step2.useExisting')}
                        />
                      </Popover>
                    </>
                  ),
                });
              } else if (selectedCollection) {
                routingTables.push({
                  key: `existing:${selectedCollection.id}`,
                  name: selectedCollection.data.name,
                  points: defaultPoints,
                  schema: selectedCollection.data.recordSchema,
                  folder: folderLabel(selectedCollection.data.parentId),
                  badge: t('Acquisition.existingTable'),
                  badgeTone: 'existing',
                  actions: (
                    <Popover
                      trigger="click"
                      placement="bottomRight"
                      content={
                        <div className={mqttStyles['picker-popover']}>
                          {canCreateTable && (
                            <Segmented<'create' | 'existing'>
                              size="small"
                              block
                              value="existing"
                              disabled={disabled}
                              options={[
                                { value: 'create', label: t('Workbench.step2.autoCreate') },
                                { value: 'existing', label: t('Workbench.step2.useExisting') },
                              ]}
                              onChange={(nextMode) => {
                                setPreferredTargetMode(nextMode);
                                if (nextMode === 'create') onChange({ ...spec, targetCollectionId: '' });
                              }}
                            />
                          )}
                          <CollectionSelect
                            items={metadata.items}
                            value={spec.targetCollectionId || undefined}
                            disabled={disabled}
                            onChange={(targetCollectionId) =>
                              onChange({ ...spec, targetCollectionId: targetCollectionId || '' })
                            }
                          />
                        </div>
                      }
                    >
                      <Button
                        type="text"
                        size="small"
                        disabled={disabled}
                        icon={<DataTable size={14} />}
                        aria-label={t('TagTable.selectCollection')}
                        title={t('TagTable.selectCollection')}
                      />
                    </Popover>
                  ),
                });
              }

              for (const [colId, entry] of customGroupTables.entries()) {
                if (colId === spec.targetCollectionId) continue;
                routingTables.push({
                  key: `existing:${colId}`,
                  name: entry.collection.data.name,
                  points: entry.points,
                  schema: entry.collection.data.recordSchema,
                  folder: folderLabel(entry.collection.data.parentId),
                  badge: t('Acquisition.existingTable'),
                  badgeTone: 'existing',
                });
              }
            } else {
              for (const slot of topicSlots) {
                const draft = topicDrafts[slot.ref];
                const slotMode: 'create' | 'existing' =
                  slot.existingCollectionId || !canCreateTable ? 'existing' : (draft?.mode ?? 'create');
                const slotName = draft?.name ?? slot.defaultName;
                const slotParentId = draft?.parentId ?? newTableParent;
                const isDupe = duplicateSlotKeys.has(slot.ref);
                const pts = activeTags
                  .filter((tag) => effectiveTagResourceRef(spec.protocol, tag) === slot.ref)
                  .map(toPoint);
                const tableKey = `slot:${slot.ref}`;
                const existingCol = slot.existingCollectionId
                  ? metadata.items.find((item) => item.kind === 'collection' && item.id === slot.existingCollectionId)
                  : undefined;

                let inferredSchema: MetaSchema | undefined;
                const sampleRaw = payloadMap.get(slot.topic);
                if (sampleRaw) {
                  try {
                    const parsed = JSON.parse(sampleRaw);
                    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
                      inferredSchema = inferRecordSchema([parsed as Record<string, unknown>]);
                    }
                  } catch {
                    /* ignore non-JSON sample */
                  }
                }

                routingGroups.push({
                  key: slot.ref,
                  name: slot.topic,
                  points: pts,
                  defaultTable: tableKey,
                });

                routingTables.push({
                  key: tableKey,
                  name:
                    slotMode === 'create'
                      ? slotName || slot.defaultName
                      : existingCol?.data.name || t('TagTable.unselected'),
                  points: pts,
                  schema:
                    slotMode === 'existing'
                      ? existingCol?.data.recordSchema
                      : (inferredSchema ?? recordTableSchemas.recordSchema),
                  folder: folderLabel(slotMode === 'existing' ? existingCol?.data.parentId : slotParentId),
                  badge: t(slotMode === 'create' ? 'Acquisition.plannedTable' : 'Acquisition.existingTable'),
                  badgeTone: slotMode === 'create' ? 'planned' : 'existing',
                  editable: slotMode === 'create' && canCreateTable,
                  error:
                    slotMode === 'create' && isDupe
                      ? t('UnsMeta.nameTaken')
                      : slotMode === 'create' && !slotName.trim()
                        ? t('Acquisition.tableName')
                        : undefined,
                  actions: (
                    <>
                      {slotMode === 'create' && canCreateTable && (
                        <Popover
                          trigger="click"
                          placement="bottomRight"
                          content={
                            <TableFolderSelect
                              items={metadata.items}
                              disabled={disabled}
                              value={slotParentId}
                              onChange={(parentId) =>
                                setTopicDrafts((prev) => ({
                                  ...prev,
                                  [slot.ref]: { ...prev[slot.ref], mode: 'create', parentId },
                                }))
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
                      <Popover
                        trigger="click"
                        placement="bottomRight"
                        content={
                          <div className={mqttStyles['picker-popover']}>
                            {canCreateTable && (
                              <Segmented<'create' | 'existing'>
                                size="small"
                                block
                                value={slotMode}
                                disabled={disabled}
                                onChange={(nextMode) => {
                                  setTopicDrafts((prev) => ({
                                    ...prev,
                                    [slot.ref]: { ...prev[slot.ref], mode: nextMode },
                                  }));
                                  if (nextMode === 'create' && slot.existingCollectionId) {
                                    setTopicTargetCollection(slot.ref, undefined);
                                  }
                                }}
                                options={[
                                  { value: 'create', label: t('Workbench.step2.autoCreate') },
                                  { value: 'existing', label: t('Workbench.step2.useExisting') },
                                ]}
                              />
                            )}
                            {slotMode === 'existing' && (
                              <CollectionSelect
                                items={metadata.items}
                                value={slot.existingCollectionId || undefined}
                                disabled={disabled}
                                onChange={(cid) => setTopicTargetCollection(slot.ref, cid || undefined)}
                              />
                            )}
                          </div>
                        }
                      >
                        <Button
                          type="text"
                          size="small"
                          disabled={disabled}
                          icon={<DataTable size={14} />}
                          aria-label={t('TagTable.selectCollection')}
                          title={t('TagTable.selectCollection')}
                        />
                      </Popover>
                    </>
                  ),
                });
              }
            }

            const handleCanvasRename = (tableKey: string, nextName: string) => {
              if (Array.from(nextName).length > MAX_LENGTHS.name) return;
              if (tableKey === 'draft:default') {
                setCustomTableName(nextName);
              } else if (tableKey.startsWith('slot:')) {
                const ref = tableKey.slice('slot:'.length);
                setTopicDrafts((prev) => ({
                  ...prev,
                  [ref]: { ...prev[ref], mode: 'create', name: nextName },
                }));
              }
            };

            return (
              <div className={opcuaStyles.mapping}>
                <div className={opcuaStyles['mapping-controls']}>
                  <Form.Item label={fieldHelp(t('TagTable.storageMode.label'), 'storageMode')}>
                    <Segmented<TagStorageMode>
                      value={storageMode}
                      disabled={disabled}
                      onChange={(next) => onChange({ ...spec, storageMode: next })}
                      options={[
                        { value: 'sample', label: t('TagTable.storageMode.sampleTitle') },
                        { value: 'record', label: t('TagTable.storageMode.recordTitle') },
                      ]}
                    />
                  </Form.Item>

                  {storageMode === 'sample' && canCreateTable && (
                    <Form.Item label={fieldHelp(t('TagTable.targetUnsTable'), 'targetTable')}>
                      <Segmented<'create' | 'existing'>
                        value={targetMode}
                        disabled={disabled}
                        onChange={(nextMode) => {
                          setPreferredTargetMode(nextMode);
                          if (nextMode === 'create' && spec.targetCollectionId) {
                            onChange({ ...spec, targetCollectionId: '' });
                          }
                        }}
                        options={[
                          { value: 'create', label: t('Workbench.step2.autoCreate') },
                          { value: 'existing', label: t('Workbench.step2.useExisting') },
                        ]}
                      />
                    </Form.Item>
                  )}

                  {storageMode === 'sample' && targetMode === 'existing' ? (
                    <Form.Item label={fieldHelp(t('TagTable.selectCollection'), 'existingTable')} required>
                      <CollectionSelect
                        items={metadata.items}
                        value={spec.targetCollectionId || undefined}
                        disabled={disabled}
                        onChange={(targetCollectionId) =>
                          onChange({ ...spec, targetCollectionId: targetCollectionId || '' })
                        }
                      />
                    </Form.Item>
                  ) : (
                    canCreateTable && (
                      <Form.Item label={fieldHelp(t('Acquisition.newTableFolder'), 'tableFolder')}>
                        <TableFolderSelect
                          items={metadata.items}
                          value={newTableParent}
                          disabled={disabled}
                          onChange={setNewTableParent}
                        />
                      </Form.Item>
                    )
                  )}

                  {storageMode === 'record' && !spec.pointOutput && (
                    <Form.Item label={fieldHelp(t('TagTable.storageMode.recordIdField'), 'recordId')}>
                      <Input
                        value={spec.recordIdField ?? ''}
                        disabled={disabled}
                        placeholder={t('TagTable.storageMode.recordIdPlaceholder')}
                        onChange={(e) => onChange({ ...spec, recordIdField: e.target.value || undefined })}
                      />
                    </Form.Item>
                  )}
                </div>

                <OpcuaRoutingCanvas
                  groups={routingGroups}
                  tables={routingTables}
                  disabled={disabled}
                  readOnlyRouting
                  dynamicCount={wildcardCount > 0}
                  summary={t('TagTable.enabledCount', { count: activeCount })}
                  onRoute={() => {}}
                  onRename={handleCanvasRename}
                />

                {storageMode === 'sample' && tagGroups.length > 0 && (
                  <div className={styles['group-routing-card']}>
                    <div className={styles['group-routing-header']}>
                      <span className={styles['section-title']}>{t('TagTable.groupRoutingTitle')}</span>
                      <span className={styles['intent-hint']}>{t('TagTable.groupRoutingHint')}</span>
                    </div>
                    <div className={styles['group-routing-list']}>
                      {tagGroups.map((entry) => (
                        <div key={entry.group} className={styles['group-routing-row']}>
                          <div className={styles['group-routing-label']}>
                            <strong>{entry.group}</strong>
                            <Tag bordered={false}>{entry.count}</Tag>
                          </div>
                          <CollectionSelect
                            items={metadata.items}
                            value={entry.targetCollectionId || undefined}
                            placeholder={t('TagTable.useDefaultTable')}
                            allowClear
                            disabled={disabled}
                            onChange={(cid) => setGroupTargetCollection(entry.group, cid || undefined)}
                          />
                        </div>
                      ))}
                    </div>
                  </div>
                )}
              </div>
            );
          })()}
      </Form>
    </div>
  );
};

export default TagTableAcquisitionEditor;

function TagBatchEdit({ rows, apply }: { rows: TagTableRow[]; apply: (patch: Partial<TagTableRow>) => void }) {
  const t = useTranslate();
  const [open, setOpen] = useState(false);
  const [patch, setPatch] = useState<Partial<TagTableRow>>({});
  const numeric = rows.every((row) => row.dataType === 'number' || row.dataType === 'integer');
  const title = t('TagTable.edit');
  return (
    <Popover
      trigger="click"
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        setPatch({});
      }}
      title={title + ' (' + rows.length + ')'}
      content={
        <Space direction="vertical">
          {(['group', 'unit'] as const).map((k) => (
            <Input
              key={k}
              addonBefore={t(k === 'group' ? 'TagTable.colGroup' : 'Fieldbus.unit')}
              value={patch[k] ?? ''}
              onChange={(e) => setPatch({ ...patch, [k]: e.target.value })}
            />
          ))}
          {numeric && (
            <Space>
              {(['scale', 'offset'] as const).map((k) => (
                <InputNumber
                  key={k}
                  aria-label={k}
                  placeholder={k}
                  style={{ width: 118 }}
                  addonBefore={k === 'scale' ? '×' : '+'}
                  value={patch[k] ?? null}
                  status={k === 'scale' && patch.scale === 0 ? 'error' : undefined}
                  onChange={(v) => setPatch({ ...patch, [k]: v ?? undefined })}
                />
              ))}
            </Space>
          )}
          <Button
            size="small"
            type="primary"
            disabled={patch.scale === 0 || Object.values(patch).every((v) => v === undefined)}
            onClick={() => {
              apply(Object.fromEntries(Object.entries(patch).filter(([, v]) => v !== undefined)));
              setOpen(false);
            }}
          >
            {t('common.confirm')}
          </Button>
        </Space>
      }
    >
      <Button size="small">{title}</Button>
    </Popover>
  );
}
