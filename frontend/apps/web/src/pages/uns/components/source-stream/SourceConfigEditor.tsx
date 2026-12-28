import { scalarProtocol, streamPointsOnly } from './scalar-fields.ts';
import type { RuntimeInt64 } from '@/apis/core-api/runtime-int64';
import { ChevronDown, ChevronRight, Plus, Trash2 } from 'lucide-react';
import { Fragment, useEffect, useMemo, useState, type FC, type ReactElement, type ReactNode } from 'react';
import { Alert, Checkbox, Collapse, Input, InputNumber, Segmented, Select } from 'antd';
import SourceValidatedField from './SourceValidatedField';
import { cameraFields, sourceFieldIssues } from './source-field-validation';
import SourceAdvancedFields from './SourceAdvancedFields';
import SourceJsonCode from './SourceJsonCode';
import ComButton from '@/components/com-button';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import type { ProtocolDefinition, SourceDocument, SourceTypeDefinition } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';
import cameraStyles from './camera.module.scss';
import OPCUAServerNodes from './OPCUAServerNodes';
import OPCUAEndpointDiscovery from './OPCUAEndpointDiscovery';
import OPCDAItemBrowser from './OPCDAItemBrowser';
import OPCDAServerPicker from './OPCDAServerPicker';
import SqlSourceFields from './SqlSourceFields';
import OdbcSourceFields from './OdbcSourceFields';
import KafkaFields from './KafkaFields';
import TCPFields from './TCPFields';
import IndustrialReadFields from './IndustrialReadFields';
import OpenProtocolSourceFields, { validOpenProtocolConfig } from './OpenProtocolSourceFields';
import FileSourceFields, { readableFileConfig, validFileSourceConfig } from './FileSourceFields';
import HTTPParameters from './HTTPParameters';
import HTTPHeaders from './HTTPHeaders';
import VendorConfigFields from './VendorConfigFields';
import { validInfluxDestination } from './influx-write';
import { influxDestination, validSourceType } from './source-types';
import HIDDevicePicker from './HIDDevicePicker';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { readMqttEndpoint, updateMqttEndpoint } from './mqtt-endpoint';
import {
  modeOfPermissionTopics,
  topicsForPermissionMode,
  validatePermissionTopics,
  type MqttPermissionKind,
  type MqttPermissionMode,
} from './mqtt-permission';

const mqttIssueKeys = {
  required: 'validation.mqttTopicsRequired',
  all: 'validation.mqttSelectAll',
  wildcards: 'validation.mqttNoWildcard',
} as const;

const snmpWriteTypes = ['integer', 'gauge', 'octet-string'];

export function readSourceDocument(text: string): SourceDocument | undefined {
  try {
    const d = JSON.parse(text);
    if (!d || Array.isArray(d) || typeof d !== 'object') return;
    if (['sdkVersion', 'configVersion', 'supportedVersions'].some((key) => key in d)) return;
    if (!validSourceType(d)) return;
    if (d.description === undefined) d.description = '';
    if (
      typeof d.name !== 'string' ||
      typeof d.description !== 'string' ||
      typeof d.endpoint !== 'string' ||
      d.runtimeLocation !== 'local'
    )
      return;
    const configCount = [
      'mqtt',
      'opcua',
      'opcda',
      'modbus',
      's7',
      'industrial',
      'kafka',
      'tcp',
      'camera',
      'knx',
      'bacnet',
      'snmp',
      'http',
      'sql',
      'file',
      'openProtocol',
    ].filter((key) => d[key] !== undefined).length;
    const integerInRange = (n: unknown, min: number, max: number) =>
      n === undefined || (typeof n === 'number' && Number.isInteger(n) && n >= min && n <= max);
    if (
      (d.connectionCheckTimeoutMs !== 0 && !integerInRange(d.connectionCheckTimeoutMs, 100, 10000)) ||
      !integerInRange(d.fieldbusTimeoutMs, 0, d.opcda || d.modbus || d.s7 || d.knx || d.bacnet || d.snmp ? 10000 : 0) ||
      !integerInRange(d.mqtt?.keepAliveSeconds, 0, 65535) ||
      (d.role === 'server' && d.mqtt?.keepAliveSeconds !== undefined) ||
      !integerInRange(d.http?.responseHeaderTimeoutMs, 0, d.role === 'server' ? 0 : 45000) ||
      !integerInRange(d.industrial?.operationTimeoutMs, 0, 10000) ||
      (d.kafka?.fetchMaxWaitMs !== 0 && !integerInRange(d.kafka?.fetchMaxWaitMs, 10, 30000)) ||
      !integerInRange(d.sql?.queryTimeoutMs, 0, 45000) ||
      !integerInRange(d.file?.connectTimeoutMs, 0, 45000)
    )
      return;
    if (d.protocol === 'usb-hid') {
      if (!configCount && (!d.role || d.role === 'client') && (!d.endpoint || d.endpoint.startsWith('usb-hid://')))
        return d;
      return;
    }
    if (configCount !== 1) return;
    if (d.protocol === 'rtsp') {
      return d.role === 'client' &&
        d.camera?.sampling?.mode === 'fixed' &&
        cameraFields.every(({ key }) => typeof d.camera[key] === 'number')
        ? d
        : undefined;
    }
    if (d.protocol === 'kafka') {
      return (!d.role || d.role === 'client') && Array.isArray(d.kafka?.partitions) ? d : undefined;
    }
    if (d.protocol === 'tcp') {
      return ['client', 'server', undefined].includes(d.role) &&
        d.tcp &&
        ['chunk', 'delimiter', 'fixed'].includes(d.tcp.framing)
        ? d
        : undefined;
    }
    if (
      [
        'iec104',
        'snmp',
        'ethercat',
        'io-link',
        'keyence-iv2',
        'profinet-io',
        'profibus-dp',
        'ethernet-ip',
        'mc-slmp',
        'fins',
        'ads',
        'serial-line',
        'mt-sics',
        'modbus-rtu',
        'dlt645',
        'heidenhain-lsv2',
        'fanuc-focas',
      ].includes(d.protocol) &&
      !(d.protocol === 'snmp' && d.snmp)
    ) {
      return (!d.role || d.role === 'client') &&
        (streamPointsOnly(d.protocol)
          ? d.industrial && !Object.hasOwn(d.industrial, 'points')
          : Array.isArray(d.industrial?.points))
        ? d
        : undefined;
    }
    if (d.role !== undefined && !['client', 'server'].includes(d.role)) return;
    if (d.role === 'server' && !['mqtt', 'opcua', 'http-api'].includes(d.protocol)) return;
    const nativeKey = { 'edge-sql': 'sql', 'file-read': 'file', 'open-protocol': 'openProtocol' }[d.protocol as string];
    if (nativeKey) {
      const options = d[nativeKey];
      if (!options || typeof options !== 'object' || Array.isArray(options)) return;
      if (nativeKey === 'file' && !readableFileConfig(options)) return;
      if (
        nativeKey === 'openProtocol' &&
        options.controllerName !== undefined &&
        typeof options.controllerName !== 'string'
      )
        return;
      return d;
    }
    const managedEndpoint =
      d.protocol === 'mqtt' ? 'mqtt://managed' : d.protocol === 'opcua' ? 'opc.tcp://managed' : 'http://managed';
    if (d.role === 'server' && d.endpoint !== managedEndpoint) return;
    if (
      d.protocol === 'oauth2' &&
      d.http?.oauth &&
      ['tokenUrl', 'clientId', 'clientAuthentication'].every((key) => typeof d.http.oauth[key] === 'string') &&
      (d.http.oauth.grantType === 'client_credentials' || typeof d.http.oauth.authorizationUrl === 'string') &&
      (d.http.oauth.scopes === undefined || typeof d.http.oauth.scopes === 'string')
    )
      return d;
    if (
      d.protocol === 'http-api' &&
      d.http &&
      !d.http.oauth &&
      ['none', 'basic', 'bearer', 'custom', 'http'].includes(
        d.http.authentication ?? (d.role === 'server' ? 'bearer' : 'none')
      ) &&
      (d.http.parameters === undefined ||
        (d.http.parameters && typeof d.http.parameters === 'object' && !Array.isArray(d.http.parameters))) &&
      (d.http.anonymous === undefined || typeof d.http.anonymous === 'boolean') &&
      (d.http.port === undefined ||
        (Number.isInteger(d.http.port) && (d.http.port === 0 || (d.http.port >= 1024 && d.http.port <= 65535)))) &&
      (d.role !== 'server' ||
        (d.http.anonymous ? d.http.authentication === 'none' : (d.http.authentication ?? 'bearer') === 'bearer'))
    )
      return d;
    if (
      d.protocol === 'mqtt' &&
      d.mqtt &&
      typeof d.mqtt.clientId === 'string' &&
      (d.mqtt.qos === undefined || [0, 1, 2].includes(d.mqtt.qos)) &&
      (d.mqtt.asyncPublish === undefined ||
        d.mqtt.asyncPublish === false ||
        (d.mqtt.asyncPublish === true &&
          d.role !== 'server' &&
          !d.mqtt.deviceIdentity &&
          d.mqtt.payloadFormat !== 'sparkplug-b' &&
          (d.mqtt.qos ?? 0) === 0)) &&
      [d.mqtt.topicFilters, d.mqtt.publishTopics, d.mqtt.serverSubscribeTopics].every(
        (list) => list === undefined || (Array.isArray(list) && list.every((item) => typeof item === 'string'))
      )
    )
      return d;
    if (
      d.protocol === 'opcda' &&
      d.opcda &&
      typeof d.opcda.clsid === 'string' &&
      (d.opcda.pollIntervalMs === undefined || typeof d.opcda.pollIntervalMs === 'number') &&
      (d.opcda.itemIds === undefined ||
        (Array.isArray(d.opcda.itemIds) && d.opcda.itemIds.every((id: unknown) => typeof id === 'string'))) &&
      (d.opcda.writableItemIds === undefined ||
        (Array.isArray(d.opcda.writableItemIds) &&
          d.opcda.writableItemIds.every((id: unknown) => typeof id === 'string')))
    )
      return d;
    if (
      d.protocol === 'opcua' &&
      d.opcua &&
      typeof d.opcua.securityMode === 'string' &&
      typeof d.opcua.securityPolicy === 'string' &&
      [d.opcua.requestTimeoutMs, d.opcua.sessionTimeoutMs, d.opcua.readBatchSize].every(
        (n) => n === undefined || (Number.isInteger(n) && n >= 0 && n <= (d.role === 'server' ? 0 : 0xffffffff))
      ) &&
      (d.opcua.samplingIntervalMs === undefined || typeof d.opcua.samplingIntervalMs === 'number') &&
      (d.opcua.nodeIds === undefined ||
        (Array.isArray(d.opcua.nodeIds) && d.opcua.nodeIds.every((id: unknown) => typeof id === 'string')))
    ) {
      if (
        d.opcua.serverNodes !== undefined &&
        (!Array.isArray(d.opcua.serverNodes) ||
          !d.opcua.serverNodes.every(
            (node: Record<string, unknown>) =>
              node &&
              typeof node.id === 'string' &&
              typeof node.name === 'string' &&
              ['Variable', 'Method'].includes(String(node.nodeClass)) &&
              ['Double', 'Int32', 'Boolean', 'String'].includes(String(node.dataType)) &&
              ['ingress', 'egress', 'bidirectional'].includes(String(node.direction))
          ))
      )
        return;
      return d;
    }
    if (
      d.protocol === 'modbus-tcp' &&
      d.modbus &&
      typeof d.modbus.unitId === 'number' &&
      (d.modbus.registrationPacket === undefined || typeof d.modbus.registrationPacket === 'string') &&
      (d.modbus.pollIntervalMs === undefined || typeof d.modbus.pollIntervalMs === 'number') &&
      (d.modbus.ranges === undefined ||
        (Array.isArray(d.modbus.ranges) &&
          d.modbus.ranges.every(
            (range: Record<string, unknown>) =>
              range &&
              typeof range.id === 'string' &&
              typeof range.table === 'string' &&
              typeof range.address === 'number' &&
              typeof range.quantity === 'number' &&
              (range.unitId === undefined ||
                (Number.isInteger(range.unitId) && Number(range.unitId) >= 1 && Number(range.unitId) <= 247)) &&
              (range.writable === undefined || typeof range.writable === 'boolean')
          )))
    )
      return d;
    if (
      d.protocol === 's7' &&
      d.s7 &&
      typeof d.s7.rack === 'number' &&
      typeof d.s7.slot === 'number' &&
      (d.s7.pollIntervalMs === undefined || typeof d.s7.pollIntervalMs === 'number') &&
      (d.s7.points === undefined || Array.isArray(d.s7.points))
    )
      return d;
    if (
      d.protocol === 'knxnet-ip' &&
      d.knx &&
      (d.knx.pollIntervalMs === undefined || typeof d.knx.pollIntervalMs === 'number') &&
      (d.knx.points === undefined || Array.isArray(d.knx.points))
    )
      return d;
    if (
      d.protocol === 'snmp' &&
      d.snmp &&
      ['sha256', 'sha1'].includes(d.snmp.authProtocol) &&
      (d.snmp.pollIntervalMs === undefined || typeof d.snmp.pollIntervalMs === 'number') &&
      (d.snmp.points === undefined ||
        (Array.isArray(d.snmp.points) &&
          d.snmp.points.every(
            (point: Record<string, unknown>) =>
              point &&
              typeof point.id === 'string' &&
              typeof point.oid === 'string' &&
              (point.writeType === undefined || snmpWriteTypes.some((type) => type === point.writeType)) &&
              (point.unit === undefined || typeof point.unit === 'string')
          )))
    )
      return d;
    if (
      d.protocol === 'bacnet-ip' &&
      d.bacnet &&
      (d.bacnet.pollIntervalMs === undefined || typeof d.bacnet.pollIntervalMs === 'number') &&
      (d.bacnet.points === undefined || Array.isArray(d.bacnet.points))
    )
      return d;
  } catch {
    /* Keep invalid JSON in the editor until the user fixes it. */
  }
}

const endpointExamples: Partial<Record<SourceDocument['protocol'], string>> = {
  rtsp: 'rtsp://camera.local:554/stream1',
  tcp: 'tcp://device:9000',
  mqtt: 'mqtt://broker:1883',
  opcua: 'opc.tcp://device:4840',
  opcda: 'opcda://device',
  ethercat: 'ethercat://local/0',
  'profibus-dp': 'profibus-dp://local/dp0',
  'profinet-io': 'profinet-io://local/eth1',
  s7: 's7://plc:102',
  'knxnet-ip': 'knxnet-ip://gateway:3671',
  'bacnet-ip': 'bacnet-ip://device:47808',
  kafka: 'kafka://broker:9092',
  snmp: 'udp://device:161',
};

export type SourceConfigSection = 'connection';

const SourceConfigEditor: FC<{
  protocol?: string;
  definition?: ProtocolDefinition;
  value: string;
  onChange: (text: string) => void;
  readOnly?: boolean;
  section?: SourceConfigSection;
  heading?: ReactNode;
  templateField?: ReactNode;
  connectionExtra?: ReactNode;
  creating?: boolean;
  showValidation?: boolean;
  sourceId?: RuntimeInt64;
  onValidityChange?: (valid: boolean, hasInvalidDraft: boolean, issue?: string) => void;
  profile?: SourceTypeDefinition;
}> = ({
  protocol,
  definition,
  value,
  onChange,
  readOnly = false,
  heading,
  templateField,
  connectionExtra,
  creating = false,
  showValidation = false,
  sourceId,
  onValidityChange,
  profile,
}) => {
  const t = useTranslate();
  const scope = useSourceStreamScope();
  const [mode, setMode] = useState('form');
  const [parametersValid, setParametersValid] = useState(true);
  const [headersValid, setHeadersValid] = useState(true);
  const [sqlIssue, setSqlIssue] = useState<string>();
  const [hidValid, setHidValid] = useState(!creating);
  const doc = useMemo(() => readSourceDocument(value), [value]);
  const schemes = doc?.industrial ? definition?.endpointSchemes : undefined;
  const scheme = schemes && /^([a-z][a-z\d+.-]*):/i.exec(doc?.endpoint ?? '')?.[1].toLowerCase();
  const unsupportedScheme = Boolean(schemes && scheme && !schemes.includes(scheme));
  const mqttEndpoint = doc?.protocol === 'mqtt' && doc.role !== 'server' ? readMqttEndpoint(doc.endpoint) : undefined;
  const permissionOwner = sourceId === undefined ? 'draft' : String(sourceId);
  const [mqttPermissionOverrides, setMqttPermissionOverrides] = useState<{
    owner: string;
    publish?: MqttPermissionMode;
    subscribe?: MqttPermissionMode;
  }>({ owner: '' });
  const permissionOverrides = mqttPermissionOverrides.owner === permissionOwner ? mqttPermissionOverrides : undefined;
  const publishPermissionMode = permissionOverrides?.publish ?? modeOfPermissionTopics(doc?.mqtt?.topicFilters);
  const subscribePermissionMode =
    permissionOverrides?.subscribe ?? modeOfPermissionTopics(doc?.mqtt?.serverSubscribeTopics);
  const publishPermissionIssue =
    doc?.role === 'server' && doc.protocol === 'mqtt'
      ? validatePermissionTopics(publishPermissionMode, doc.mqtt?.topicFilters ?? [], 'publish')
      : undefined;
  const subscribePermissionIssue =
    doc?.role === 'server' && doc.protocol === 'mqtt'
      ? validatePermissionTopics(subscribePermissionMode, doc.mqtt?.serverSubscribeTopics ?? [], 'subscribe')
      : undefined;
  const mqttPermissionIssue = publishPermissionIssue ?? subscribePermissionIssue;
  const isHid = doc?.protocol === 'usb-hid';
  const selectedProtocol = protocol ?? doc?.protocol;
  const [fixedSql] = useState(() => Boolean(doc?.sql?.query || doc?.sql?.wms));
  const sqlForm = selectedProtocol === 'edge-sql' && !fixedSql;
  const DatabaseFields = doc?.endpoint.startsWith('odbc://') ? OdbcSourceFields : SqlSourceFields;
  const openProtocolForm = selectedProtocol === 'open-protocol';
  const fileForm = selectedProtocol === 'file-read';
  const jsonOnly = fixedSql;
  const previewOnly = sqlForm || isHid;
  const influx = doc && influxDestination(doc);
  const influxV2 = influx && 'bucket' in influx;
  const influxValid =
    (!doc?.extensions?.influxdb2 && !doc?.extensions?.influxdb18) ||
    (validInfluxDestination(influx) && (!influxV2 || doc?.http?.authentication === 'custom'));
  const packet = doc?.modbus?.registrationPacket ?? '';
  const packetValid = packet.length <= 128 && !/[^ -~]/.test(packet);
  const snmpPoints = doc?.snmp?.points ?? [];
  const snmpPointsValid =
    snmpPoints.length <= 256 &&
    new Set(snmpPoints.map((point) => point.id)).size === snmpPoints.length &&
    snmpPoints.every((point) => {
      const arcs = point.oid.replace(/^\./, '').split('.');
      return (
        !!point.id &&
        point.id === point.id.trim() &&
        Array.from(point.id).length <= MAX_LENGTHS.name &&
        ![':', '\u0000', '\r', '\n'].some((character) => point.id.includes(character)) &&
        (point.writeType === undefined || snmpWriteTypes.includes(point.writeType)) &&
        arcs.length >= 2 &&
        arcs.length <= 128 &&
        arcs.every((arc) => /^\d{1,10}$/.test(arc) && Number(arc) <= 0xffffffff) &&
        Number(arcs[0]) <= 2 &&
        (Number(arcs[0]) === 2 ? Number(arcs[1]) <= 0xffffffff - 80 : Number(arcs[1]) <= 39)
      );
    });
  const configurationIssue =
    (unsupportedScheme && 'validation.endpointScheme') ||
    (!influxValid && 'validation.influxTarget') ||
    (!parametersValid && 'invalidParameters') ||
    (!headersValid && 'httpHeadersInvalid') ||
    (!packetValid && 'validation.registrationPacket') ||
    (!snmpPointsValid && 'snmp.invalidPoints') ||
    (mqttPermissionIssue && mqttIssueKeys[mqttPermissionIssue]) ||
    (sqlForm && sqlIssue) ||
    (doc && openProtocolForm && !validOpenProtocolConfig(doc) && 'validation.controller') ||
    (doc && fileForm && !validFileSourceConfig(doc) && 'validation.fileSource') ||
    (isHid && !hidValid && 'hid.confirmRequired') ||
    undefined;
  const hasInvalidDraft =
    unsupportedScheme ||
    !parametersValid ||
    !headersValid ||
    !packetValid ||
    !snmpPointsValid ||
    Boolean(mqttPermissionIssue) ||
    (isHid && !hidValid && !!doc?.endpoint);
  useEffect(() => {
    onValidityChange?.(!configurationIssue, hasInvalidDraft, configurationIssue);
  }, [configurationIssue, hasInvalidDraft, onValidityChange]);
  const change = (patch: Partial<SourceDocument>) => doc && onChange(JSON.stringify({ ...doc, ...patch }, null, 2));
  const jsonChange = (text: string) => {
    setMqttPermissionOverrides({ owner: permissionOwner });
    onChange(text);
  };
  const mqtt = (patch: Partial<NonNullable<SourceDocument['mqtt']>>) =>
    doc?.mqtt && change({ mqtt: { ...doc.mqtt, ...patch } });
  const updateMqttPermissionMode = (kind: MqttPermissionKind, nextMode: MqttPermissionMode) => {
    if (!doc?.mqtt) return;
    setMqttPermissionOverrides((current) => ({
      ...(current.owner === permissionOwner ? current : { owner: permissionOwner }),
      [kind]: nextMode === 'specified' ? 'specified' : undefined,
    }));
    const topics = kind === 'publish' ? doc.mqtt.topicFilters : doc.mqtt.serverSubscribeTopics;
    const nextTopics = topicsForPermissionMode(nextMode, topics);
    mqtt(kind === 'publish' ? { topicFilters: nextTopics } : { serverSubscribeTopics: nextTopics });
  };
  const updateMqttPermissionTopics = (kind: MqttPermissionKind, topics: string[]) => {
    if (!doc?.mqtt) return;
    setMqttPermissionOverrides((current) => ({
      ...(current.owner === permissionOwner ? current : { owner: permissionOwner }),
      [kind]: 'specified',
    }));
    mqtt(kind === 'publish' ? { topicFilters: topics } : { serverSubscribeTopics: topics });
  };
  const opcda = (patch: Partial<NonNullable<SourceDocument['opcda']>>) => {
    if (!doc?.opcda) return;
    const next = { ...doc.opcda, ...patch };
    if (patch.itemIds) next.itemIds = [...new Set(patch.itemIds)];
    if (patch.writableItemIds) next.writableItemIds = [...new Set(patch.writableItemIds)];
    change({ opcda: next });
  };
  const opcua = (patch: Partial<NonNullable<SourceDocument['opcua']>>) =>
    doc?.opcua && change({ opcua: { ...doc.opcua, ...patch } });
  const modbus = (patch: Partial<NonNullable<SourceDocument['modbus']>>) =>
    doc?.modbus && change({ modbus: { ...doc.modbus, ...patch } });
  const s7 = (patch: Partial<NonNullable<SourceDocument['s7']>>) => doc?.s7 && change({ s7: { ...doc.s7, ...patch } });
  const knx = (patch: Partial<NonNullable<SourceDocument['knx']>>) =>
    doc?.knx && change({ knx: { ...doc.knx, ...patch } });
  const bacnet = (patch: Partial<NonNullable<SourceDocument['bacnet']>>) =>
    doc?.bacnet && change({ bacnet: { ...doc.bacnet, ...patch } });
  const fieldLabel = (label: string, hint: string) => (
    <ProtocolFieldHelp label={t(label)} hint={t('SourceStream.fieldHelp.' + hint)} />
  );
  const fieldIssues = showValidation ? sourceFieldIssues(doc) : {};
  if (showValidation && influx) {
    if ('database' in influx) {
      if (!influx.database.trim()) fieldIssues['sql.database'] = 'validation.influxTarget';
    } else {
      if (!influx.org.trim()) fieldIssues.influxOrg = 'validation.influxTarget';
      if (!influx.bucket.trim()) fieldIssues.influxBucket = 'validation.influxTarget';
    }
  }
  if (showValidation && !packetValid) fieldIssues.registrationPacket = 'validation.registrationPacket';
  const field = (key: string, input: ReactElement, wide = false) => {
    const protocol = doc?.protocol;
    const hint =
      key === 'endpoint' &&
      doc?.role !== 'server' &&
      protocol &&
      [
        'rtsp',
        'opcua',
        'ethercat',
        'io-link',
        'keyence-iv2',
        'profinet-io',
        'profibus-dp',
        'modbus-tcp',
        's7',
        'knxnet-ip',
        'bacnet-ip',
        'snmp',
        'mqtt',
      ].includes(protocol)
        ? `endpoint.${protocol}`
        : ['mqttPublishPermission', 'mqttSubscribePermission'].includes(key)
          ? key === 'mqttPublishPermission'
            ? 'mqtt.publishPermission'
            : 'mqtt.subscribePermission'
          : [
                'camera.maxFps',
                'mqttHost',
                'mqttPort',
                'unitId',
                'registrationPacket',
                'payloadFormat',
                'securityMode',
                'securityPolicy',
                'publishTopics',
                'clientId',
                'snmp.authProtocol',
                'snmp.pollInterval',
              ].includes(key)
            ? key
            : undefined;
    const label =
      key === 'httpPort' ? (
        <ProtocolFieldHelp
          label={t('SourceStream.httpPort')}
          hint={[t('SourceStream.httpPortHint'), sourceId && t('SourceStream.httpPortImmutable')]
            .filter(Boolean)
            .join(' ')}
        />
      ) : hint ? (
        fieldLabel('SourceStream.' + key, hint)
      ) : (
        t('SourceStream.' + key)
      );
    const required =
      !readOnly &&
      ([
        'name',
        'clientId',
        'mqttHost',
        'opcdaClsid',
        'camera.maxFps',
        'camera.maxWidth',
        'camera.jpegQuality',
        'oauth.clientId',
        'oauth.authorizationUrl',
        'oauth.tokenUrl',
        'influxOrg',
        'influxBucket',
        'sql.database',
      ].includes(key) ||
        ((doc?.role !== 'server' || doc.protocol === 'tcp') && ['endpoint', 'apiBaseUrl'].includes(key)));
    const issue = fieldIssues[key] || (key === 'mqttHost' ? fieldIssues.endpoint : undefined);
    return (
      <SourceValidatedField
        label={label}
        control={input}
        required={required}
        error={issue ? t('SourceStream.' + issue) : undefined}
        wide={wide}
      />
    );
  };
  const mqttPermissionField = (kind: MqttPermissionKind) => {
    const publish = kind === 'publish';
    const mode = publish ? publishPermissionMode : subscribePermissionMode;
    const topics = publish ? (doc?.mqtt?.topicFilters ?? []) : (doc?.mqtt?.serverSubscribeTopics ?? []);
    const issue = publish ? publishPermissionIssue : subscribePermissionIssue;
    return field(
      publish ? 'mqttPublishPermission' : 'mqttSubscribePermission',
      <div className={styles['mqtt-permission-control']}>
        <Segmented
          block
          value={mode}
          disabled={readOnly}
          aria-label={t(publish ? 'SourceStream.mqttPublishPermission' : 'SourceStream.mqttSubscribePermission')}
          options={(['all', 'specified', 'none'] as const).map((value) => ({
            value,
            label: t('SourceStream.mqttPermission.' + value),
          }))}
          onChange={(value) => updateMqttPermissionMode(kind, value as MqttPermissionMode)}
        />
        {mode === 'specified' && (
          <Select
            className={styles['mqtt-permission-topics']}
            suffixIcon={<ChevronDown size={16} aria-hidden />}
            mode="tags"
            tokenSeparators={['\n']}
            aria-label={t(publish ? 'SourceStream.mqttPublishPermission' : 'SourceStream.mqttSubscribePermission')}
            placeholder={t('SourceStream.mqttPermission.addTopic')}
            value={topics}
            disabled={readOnly}
            status={showValidation && issue ? 'error' : undefined}
            onChange={(nextTopics: string[]) => updateMqttPermissionTopics(kind, nextTopics)}
          />
        )}
        {showValidation && issue && <Alert type="error" showIcon message={t('SourceStream.' + mqttIssueKeys[issue])} />}
      </div>,
      true
    );
  };
  const SecurityGroup = creating && doc?.opcua ? 'details' : Fragment;
  const SecurityBody = SecurityGroup === 'details' ? 'div' : Fragment;
  const ConnectionFields =
    creating &&
    doc &&
    doc.protocol !== 'tcp' &&
    !influx &&
    !doc.http?.oauth &&
    !sqlForm &&
    !openProtocolForm &&
    !fileForm &&
    !isHid &&
    !mqttEndpoint
      ? 'div'
      : Fragment;
  const connection = doc && (
    <div className={styles.editor}>
      {doc.protocol === 'tcp' && <strong className={styles['full-width']}>{t('TCP.connectionSettings')}</strong>}
      <ConnectionFields {...(ConnectionFields === 'div' ? { className: styles.connectionFieldPair } : {})}>
        {field(
          'name',
          <Input
            value={doc.name}
            placeholder={t(doc.http ? 'SourceStream.oauth.namePlaceholder' : 'SourceStream.namePlaceholder')}
            maxLength={MAX_LENGTHS.name}
            readOnly={readOnly}
            onChange={(event) => change({ name: event.target.value })}
          />,
          doc.protocol === 'tcp'
        )}
        {influx &&
          field(
            'version',
            <Select
              suffixIcon={<ChevronDown size={16} aria-hidden />}
              aria-label={t('SourceStream.version')}
              disabled={readOnly}
              value={influxV2 ? '2.x' : '1.8'}
              options={['1.8', '2.x'].map((value) => ({ value, label: value }))}
              onChange={(version) => {
                const extensions = { ...doc.extensions };
                delete extensions.influxdb18;
                delete extensions.influxdb2;
                if (version === '2.x') extensions.influxdb2 = { org: '', bucket: '' };
                else extensions.influxdb18 = { database: '' };
                change({
                  extensions,
                  http: {
                    ...doc.http,
                    authentication: version === '2.x' ? 'custom' : doc.credentialRef ? 'basic' : 'none',
                  },
                });
              }}
            />
          )}
        {sqlForm ? (
          <DatabaseFields
            document={doc}
            change={change}
            readOnly={readOnly}
            showValidation={showValidation}
            onIssueChange={setSqlIssue}
          />
        ) : openProtocolForm ? (
          <OpenProtocolSourceFields document={doc} change={change} readOnly={readOnly} />
        ) : fileForm ? (
          <FileSourceFields document={doc} change={change} readOnly={readOnly} />
        ) : isHid ? (
          scope.nodeId ? (
            <span>{t('SourceStream.hid.localOnly')}</span>
          ) : (
            <HIDDevicePicker
              endpoint={doc.endpoint}
              creating={creating}
              disabled={readOnly}
              onValidityChange={setHidValid}
              onConfirm={(device) =>
                change({
                  endpoint: device.endpoint,
                  name: doc.name.trim() || Array.from(device.label).slice(0, MAX_LENGTHS.name).join(''),
                })
              }
            />
          )
        ) : mqttEndpoint ? (
          <>
            {field(
              'mqttHost',
              <Input
                aria-label={t('SourceStream.mqttHost')}
                value={mqttEndpoint.host}
                placeholder="broker.example.com"
                onPaste={(event) => {
                  if (readOnly) return;
                  const address = event.clipboardData.getData('text').trim();
                  if (!/^(?:[^:/?#@\s]+|\[[^\]]+\]):\d+$/.test(address)) return;
                  event.preventDefault();
                  change({ endpoint: mqttEndpoint.scheme + '://' + address });
                }}
                readOnly={readOnly}
                addonBefore={
                  <Select
                    suffixIcon={<ChevronDown size={16} aria-hidden />}
                    aria-label={t('SourceStream.mqttTransport')}
                    value={mqttEndpoint.scheme}
                    disabled={readOnly}
                    options={[
                      { value: 'mqtt', label: 'mqtt://' },
                      { value: 'mqtts', label: 'mqtts://' },
                    ]}
                    onChange={(scheme) => change({ endpoint: updateMqttEndpoint(doc.endpoint, { scheme }) })}
                  />
                }
                onChange={(event) =>
                  change({ endpoint: updateMqttEndpoint(doc.endpoint, { host: event.target.value }) })
                }
              />
            )}
            {field(
              'mqttPort',
              <InputNumber
                min={1}
                max={65535}
                precision={0}
                aria-label={t('SourceStream.mqttPort')}
                value={mqttEndpoint.port}
                disabled={readOnly}
                onChange={(port) => port !== null && change({ endpoint: updateMqttEndpoint(doc.endpoint, { port }) })}
              />
            )}
          </>
        ) : (
          field(
            doc.http ? 'apiBaseUrl' : 'endpoint',
            <Input
              aria-label={t(doc.http ? 'SourceStream.apiBaseUrl' : 'SourceStream.endpoint')}
              value={doc.endpoint}
              placeholder={
                doc.protocol === 'tcp' && doc.role === 'server'
                  ? 'tcp://managed:31200'
                  : doc.http
                    ? 'https://api.example.com/v1'
                    : schemes?.[0] && definition?.defaultPort
                      ? `${schemes[0]}://device:${definition.defaultPort}`
                      : (endpointExamples[doc.protocol] ?? 'tcp://device:502')
              }
              readOnly={readOnly || (doc.role === 'server' && doc.protocol !== 'tcp')}
              onChange={(e) => change({ endpoint: e.target.value })}
            />,
            Boolean(doc.http?.oauth || doc.protocol === 'tcp')
          )
        )}
      </ConnectionFields>
      {influxV2 &&
        (['org', 'bucket'] as const).map((key) => (
          <div key={key}>
            {field(
              key === 'org' ? 'influxOrg' : 'influxBucket',
              <Input
                value={influx[key]}
                readOnly={readOnly}
                onChange={(event) =>
                  change({ extensions: { ...doc.extensions, influxdb2: { ...influx, [key]: event.target.value } } })
                }
              />
            )}
          </div>
        ))}
      {influx &&
        'database' in influx &&
        field(
          'sql.database',
          <Input
            value={influx.database}
            readOnly={readOnly}
            onChange={(event) =>
              change({ extensions: { ...doc.extensions, influxdb18: { database: event.target.value } } })
            }
          />
        )}
      {profile && (
        <VendorConfigFields
          profile={profile}
          value={doc.http?.parameters ?? {}}
          readOnly={readOnly}
          onChange={(parameters) => change({ http: { ...doc.http, parameters } })}
        />
      )}
      {doc.protocol === 'http-api' && doc.role === 'server' && (
        <>
          {field(
            'httpPort',
            <InputNumber
              min={0}
              max={65535}
              precision={0}
              value={doc.http?.port ?? 0}
              disabled={readOnly || Boolean(sourceId)}
              onChange={(port) => port !== null && change({ http: { ...doc.http, port } })}
            />
          )}
          <div className={styles['full-width']}>
            <Checkbox
              checked={Boolean(doc.http?.anonymous)}
              disabled={readOnly}
              onChange={(event) =>
                change({
                  http: {
                    ...doc.http,
                    anonymous: event.target.checked,
                    authentication: event.target.checked ? 'none' : 'bearer',
                  },
                })
              }
            >
              {t('SourceStream.httpAnonymous')}
            </Checkbox>
            {doc.http?.anonymous && <Alert type="warning" showIcon message={t('SourceStream.httpAnonymousRisk')} />}
          </div>
        </>
      )}
      {doc.camera && (
        <div className={cameraStyles.fields}>
          {cameraFields.map(({ key, min, max, step }) => (
            <Fragment key={key}>
              {field(
                'camera.' + key,
                <InputNumber
                  aria-label={t('SourceStream.camera.' + key)}
                  min={min}
                  max={max}
                  step={step}
                  precision={key === 'maxFps' ? undefined : 0}
                  value={doc.camera![key] || null}
                  disabled={readOnly}
                  onChange={(value) => change({ camera: { ...doc.camera!, [key]: value ?? 0 } })}
                />
              )}
            </Fragment>
          ))}
        </div>
      )}
      <SecurityGroup {...(SecurityGroup === 'details' ? { className: styles.securityDisclosure } : {})}>
        {creating && doc.opcua && (
          <summary>
            <ChevronRight size={16} aria-hidden />
            {t('settings.security')}
            <span>{doc.opcua.securityMode}</span>
          </summary>
        )}
        <SecurityBody {...(SecurityBody === 'div' ? { className: styles.securityFields } : {})}>
          {creating && connectionExtra && !doc.opcua && !(doc.http && doc.role === 'server' && doc.http.anonymous) && (
            <h3 className={styles.groupTitle}>{t('settings.security')}</h3>
          )}
          {connectionExtra}
          {doc.http?.oauth &&
            field(
              'oauth.grantType',
              <Select
                suffixIcon={<ChevronDown size={16} aria-hidden />}
                value={doc.http.oauth.grantType || 'authorization_code'}
                disabled={readOnly}
                options={['authorization_code', 'client_credentials'].map((value) => ({
                  value,
                  label: t('SourceStream.oauth.' + value),
                }))}
                onChange={(grantType) =>
                  change({
                    http: {
                      ...doc.http!,
                      oauth: {
                        ...doc.http!.oauth!,
                        grantType,
                        authorizationUrl: grantType === 'client_credentials' ? '' : doc.http!.oauth!.authorizationUrl,
                        clientAuthentication:
                          doc.http!.oauth!.clientAuthentication === 'none' && grantType === 'client_credentials'
                            ? 'client_secret_basic'
                            : doc.http!.oauth!.clientAuthentication,
                      },
                    },
                  })
                }
              />,
              true
            )}
          {doc.http?.oauth ? (
            <Collapse
              expandIcon={({ isActive }) => (
                <ChevronRight size={16} aria-hidden style={{ transform: isActive ? 'rotate(90deg)' : undefined }} />
              )}
              className={styles['config-advanced']}
              defaultActiveKey={creating ? ['integration'] : []}
              items={[
                {
                  key: 'integration',
                  label: (
                    <>
                      <ProtocolFieldHelp
                        label={t('SourceStream.oauth.setup')}
                        hint={t('SourceStream.oauth.setupHint')}
                      />
                    </>
                  ),
                  children: (
                    <div className={styles.editor}>
                      {(['authorizationUrl', 'tokenUrl', 'clientId'] as const)
                        .filter(
                          (key) => key !== 'authorizationUrl' || doc.http!.oauth!.grantType !== 'client_credentials'
                        )
                        .map((key) => (
                          <div key={key}>
                            {field(
                              'oauth.' + key,
                              <Input
                                value={doc.http!.oauth![key]}
                                readOnly={readOnly}
                                onChange={(e) =>
                                  change({
                                    http: { ...doc.http!, oauth: { ...doc.http!.oauth!, [key]: e.target.value } },
                                  })
                                }
                              />
                            )}
                          </div>
                        ))}
                      {field(
                        'oauth.clientAuthentication',
                        <Select
                          suffixIcon={<ChevronDown size={16} aria-hidden />}
                          value={doc.http.oauth.clientAuthentication}
                          disabled={readOnly}
                          options={[
                            'client_secret_basic',
                            'client_secret_post',
                            ...(doc.http.oauth.grantType === 'client_credentials' ? [] : ['none']),
                          ].map((value) => ({
                            value,
                            label: t('SourceStream.oauth.' + value),
                          }))}
                          onChange={(clientAuthentication) =>
                            change({ http: { ...doc.http!, oauth: { ...doc.http!.oauth!, clientAuthentication } } })
                          }
                        />
                      )}
                      {field(
                        'oauth.scopes',
                        <Input
                          value={doc.http.oauth.scopes}
                          readOnly={readOnly}
                          onChange={(e) =>
                            change({ http: { ...doc.http!, oauth: { ...doc.http!.oauth!, scopes: e.target.value } } })
                          }
                        />
                      )}
                      {doc.http.oauth.grantType !== 'client_credentials' &&
                        field('oauth.redirectUri', <Input readOnly value={window.location.origin + '/uns'} />)}
                    </div>
                  ),
                },
              ]}
            />
          ) : null}
          {doc.opcua && (
            <>
              {doc.role === 'server' && (
                <div className={styles['full-width']}>
                  <OPCUAServerNodes
                    value={doc.opcua.serverNodes || []}
                    readOnly={readOnly}
                    onChange={(serverNodes) => opcua({ serverNodes })}
                  />
                  <Alert type="info" showIcon message={t('SourceStream.opcuaPrivateListener')} />
                </div>
              )}
              {field(
                'securityMode',
                <Select
                  suffixIcon={<ChevronDown size={16} aria-hidden />}
                  aria-label={t('SourceStream.securityMode')}
                  value={doc.opcua.securityMode}
                  disabled={readOnly}
                  options={['None', 'Sign', 'SignAndEncrypt'].map((value) => ({ value }))}
                  onChange={(securityMode) =>
                    opcua({ securityMode, securityPolicy: securityMode === 'None' ? 'None' : 'Basic256Sha256' })
                  }
                />
              )}
              {field(
                'securityPolicy',
                <Select
                  suffixIcon={<ChevronDown size={16} aria-hidden />}
                  aria-label={t('SourceStream.securityPolicy')}
                  value={doc.opcua.securityPolicy}
                  disabled={readOnly || doc.opcua.securityMode === 'None'}
                  options={['None', 'Basic256Sha256', 'Aes128_Sha256_RsaOaep', 'Aes256_Sha256_RsaPss'].map((value) => ({
                    value,
                  }))}
                  onChange={(securityPolicy) => opcua({ securityPolicy })}
                />
              )}
              {doc.role !== 'server' && !readOnly && !sourceFieldIssues(doc).endpoint && (
                <div className={styles.discoveryAction}>
                  <OPCUAEndpointDiscovery endpoint={doc.endpoint} disabled={readOnly} onChange={opcua} />
                </div>
              )}
              {doc.role === 'server' &&
                doc.opcua.securityMode !== 'None' &&
                field(
                  'serverCertificate',
                  <Input.TextArea
                    value={doc.opcua.serverCertificate}
                    rows={3}
                    placeholder={'-----BEGIN CERTIFICATE-----'}
                    readOnly={readOnly}
                    onChange={(e) => opcua({ serverCertificate: e.target.value })}
                  />,
                  true
                )}
              {!creating && doc.opcua.securityMode === 'None' && (
                <div className={styles['full-width']}>
                  <Alert type="warning" showIcon message={t('SourceStream.opcuaNoSecurity')} />
                </div>
              )}
            </>
          )}
        </SecurityBody>
      </SecurityGroup>
      {creating && doc.opcua?.securityMode === 'None' && (
        <Alert className={styles['full-width']} type="warning" showIcon message={t('SourceStream.opcuaNoSecurity')} />
      )}
      {creating &&
        !scalarProtocol(doc.protocol) &&
        (doc.opcda ||
          doc.modbus ||
          doc.industrial ||
          doc.kafka ||
          doc.s7 ||
          doc.knx ||
          doc.bacnet ||
          doc.snmp ||
          doc.mqtt) && <h3 className={styles.groupTitle}>{t('SourceStream.protocol')}</h3>}
      {doc.opcda && (
        <>
          <div className={styles.opcdaPicker}>
            {field(
              'opcdaClsid',
              <Input
                aria-label={t('SourceStream.opcdaClsid')}
                value={doc.opcda.clsid}
                readOnly={readOnly}
                placeholder="D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001"
                onChange={(event) => opcda({ clsid: event.target.value })}
              />
            )}
            <OPCDAServerPicker
              sourceId={sourceId}
              endpoint={doc.endpoint}
              disabled={readOnly}
              onPick={(clsid) => opcda({ clsid })}
            />
          </div>
          {field(
            'opcdaPollInterval',
            <InputNumber
              aria-label={t('SourceStream.opcdaPollInterval')}
              value={doc.opcda.pollIntervalMs ?? 1000}
              min={1000}
              max={3600000}
              disabled={readOnly}
              onChange={(value) => value !== null && opcda({ pollIntervalMs: value })}
            />
          )}
          <div className={`${styles.opcdaPicker} ${styles['full-width']}`}>
            {field(
              'opcdaItemIds',
              <Select
                mode="tags"
                aria-label={t('SourceStream.opcdaItemIds')}
                value={doc.opcda.itemIds ?? []}
                disabled={readOnly}
                tokenSeparators={['\n']}
                onChange={(itemIds: string[]) => {
                  const selected = new Set(itemIds);
                  opcda({
                    itemIds,
                    writableItemIds: (doc.opcda?.writableItemIds ?? []).filter((item) => selected.has(item)),
                  });
                }}
              />
            )}
            <OPCDAItemBrowser
              sourceId={sourceId}
              disabled={readOnly}
              existingItemIds={doc.opcda.itemIds ?? []}
              onAdd={(items) => {
                const merged = [...new Set([...(doc.opcda?.itemIds ?? []), ...items])];
                const selected = new Set(merged);
                opcda({
                  itemIds: merged,
                  writableItemIds: (doc.opcda?.writableItemIds ?? []).filter((item) => selected.has(item)),
                });
              }}
            />
          </div>
          {field(
            'opcdaWritableItemIds',
            <Select
              mode="multiple"
              aria-label={t('SourceStream.opcdaWritableItemIds')}
              value={doc.opcda.writableItemIds ?? []}
              disabled={readOnly}
              options={(doc.opcda.itemIds ?? []).map((itemId) => ({ value: itemId, label: itemId }))}
              onChange={(writableItemIds: string[]) => opcda({ writableItemIds })}
            />,
            true
          )}
        </>
      )}
      {doc.modbus &&
        field(
          'unitId',
          <InputNumber
            aria-label={t('SourceStream.unitId')}
            value={doc.modbus.unitId}
            disabled={readOnly}
            min={1}
            max={247}
            onChange={(value) => value !== null && modbus({ unitId: value })}
          />
        )}
      {doc.modbus &&
        field(
          'registrationPacket',
          <Input
            aria-label={t('SourceStream.registrationPacket')}
            value={packet}
            maxLength={128}
            placeholder="TASTEK"
            status={packetValid ? undefined : 'error'}
            readOnly={readOnly}
            onChange={(e) => modbus({ registrationPacket: e.target.value || undefined })}
          />
        )}
      {doc.kafka && <KafkaFields value={doc.kafka} readOnly={readOnly} onChange={(kafka) => change({ kafka })} />}
      {doc.tcp && (
        <TCPFields
          value={doc.tcp}
          server={doc.role === 'server'}
          readOnly={readOnly}
          onChange={(tcp) => change({ tcp })}
        />
      )}
      {doc.industrial && (
        <IndustrialReadFields
          protocol={doc.protocol}
          localSerial={!unsupportedScheme && doc.endpoint.startsWith('serial:')}
          fieldIssues={fieldIssues}
          optionsSchema={definition?.optionsSchema}
          value={doc.industrial}
          readOnly={readOnly}
          onChange={(industrial) => change({ industrial })}
        />
      )}
      {doc.mqtt &&
        doc.role !== 'server' &&
        field(
          'payloadFormat',
          <Select
            suffixIcon={<ChevronDown size={16} aria-hidden />}
            disabled={readOnly}
            aria-label={t('SourceStream.payloadFormat')}
            value={doc.mqtt.payloadFormat || 'json'}
            options={[
              { value: 'json', label: 'MQTT JSON' },
              { value: 'sparkplug-b', label: 'Sparkplug B' },
            ]}
            onChange={(format) =>
              mqtt(
                format === 'sparkplug-b'
                  ? { payloadFormat: 'sparkplug-b', asyncPublish: undefined }
                  : { payloadFormat: undefined }
              )
            }
          />
        )}
      {doc.s7 && (
        <>
          <label className={styles.field}>
            {fieldLabel('Fieldbus.s7Rack', 's7.rack')}
            <InputNumber
              aria-label={t('Fieldbus.s7Rack')}
              value={doc.s7.rack}
              disabled={readOnly}
              min={0}
              max={7}
              precision={0}
              onChange={(value) => value !== null && s7({ rack: value })}
            />
          </label>
          <label className={styles.field}>
            {fieldLabel('Fieldbus.s7Slot', 's7.slot')}
            <InputNumber
              aria-label={t('Fieldbus.s7Slot')}
              value={doc.s7.slot}
              disabled={readOnly}
              min={0}
              max={31}
              precision={0}
              onChange={(value) => value !== null && s7({ slot: value })}
            />
          </label>
        </>
      )}
      {doc.knx && (
        <label className={styles.field}>
          {fieldLabel('Fieldbus.knxIndividualAddress', 'knx.individualAddress')}
          <Input
            aria-label={t('Fieldbus.knxIndividualAddress')}
            value={doc.knx.individualAddress ?? ''}
            placeholder="1.1.1"
            readOnly={readOnly}
            onChange={(e) => knx({ individualAddress: e.target.value || undefined })}
          />
        </label>
      )}
      {doc.snmp &&
        (() => {
          const config = doc.snmp;
          const points = config.points ?? [];
          const updatePoint = (index: number, patch: Partial<(typeof points)[number]>) =>
            change({
              snmp: { ...config, points: points.map((point, i) => (i === index ? { ...point, ...patch } : point)) },
            });
          return (
            <div className={`${styles.section} ${styles['full-width']}`}>
              <div className={styles.editor}>
                {field(
                  'snmp.authProtocol',
                  <Select
                    suffixIcon={<ChevronDown size={16} aria-hidden />}
                    aria-label={t('SourceStream.snmp.authProtocol')}
                    value={config.authProtocol}
                    disabled={readOnly}
                    options={[
                      { value: 'sha256', label: 'SHA-256 / AES-128' },
                      { value: 'sha1', label: 'SHA-1 / AES-128' },
                    ]}
                    onChange={(authProtocol) => change({ snmp: { ...config, authProtocol } })}
                  />
                )}
                {field(
                  'snmp.pollInterval',
                  <InputNumber
                    aria-label={t('SourceStream.snmp.pollInterval')}
                    value={config.pollIntervalMs || 1000}
                    min={100}
                    max={3600000}
                    precision={0}
                    disabled={readOnly}
                    onChange={(pollIntervalMs) =>
                      change({ snmp: { ...config, pollIntervalMs: pollIntervalMs ?? undefined } })
                    }
                  />
                )}
              </div>
              <div className={styles.repeatFieldsHeading}>
                <strong>{t('SourceStream.snmp.points')}</strong>
              </div>
              {!snmpPointsValid && <Alert type="warning" showIcon message={t('SourceStream.snmp.invalidPoints')} />}
              <div className={styles.configGroupList}>
                {points.map((point, index) => (
                  <div key={index} className={styles.pointFields}>
                    <label className={styles.field}>
                      {fieldLabel('SourceStream.resourceId', 'snmp.pointId')}
                      <Input
                        aria-label={t('SourceStream.resourceId')}
                        placeholder="sysName"
                        maxLength={MAX_LENGTHS.name}
                        readOnly={readOnly}
                        value={point.id}
                        onChange={(event) => updatePoint(index, { id: event.target.value })}
                      />
                    </label>
                    <label className={styles.field}>
                      {fieldLabel('SourceStream.snmp.oid', 'snmp.oid')}
                      <Input
                        aria-label={t('SourceStream.snmp.oid')}
                        placeholder=".1.3.6.1.2.1.1.5.0"
                        readOnly={readOnly}
                        value={point.oid}
                        onChange={(event) => updatePoint(index, { oid: event.target.value })}
                      />
                    </label>
                    <label className={styles.field}>
                      {fieldLabel('Fieldbus.writeType', 'snmp.writeType')}
                      <Select
                        suffixIcon={<ChevronDown size={16} aria-hidden />}
                        aria-label={t('Fieldbus.writeType')}
                        placeholder={t('Fieldbus.writeType')}
                        disabled={readOnly}
                        allowClear
                        value={point.writeType}
                        options={snmpWriteTypes.map((value) => ({ value, label: value }))}
                        onChange={(writeType) => updatePoint(index, { writeType })}
                      />
                    </label>
                    <label className={styles.field}>
                      {fieldLabel('Fieldbus.unit', 'unit')}
                      <Input
                        aria-label={t('Fieldbus.unit')}
                        placeholder="°C"
                        maxLength={MAX_LENGTHS.name}
                        readOnly={readOnly}
                        value={point.unit ?? ''}
                        onChange={(event) => updatePoint(index, { unit: event.target.value })}
                      />
                    </label>
                    {!readOnly && (
                      <ComButton
                        icon={<Trash2 size={16} />}
                        aria-label={t('common.delete')}
                        onClick={() => change({ snmp: { ...config, points: points.filter((_, i) => i !== index) } })}
                      />
                    )}
                  </div>
                ))}
                {!readOnly && (
                  <ComButton
                    className={styles.formAddButton}
                    icon={<Plus size={16} aria-hidden />}
                    disabled={points.length >= 256}
                    onClick={() => change({ snmp: { ...config, points: [...points, { id: '', oid: '' }] } })}
                  >
                    {t('SourceStream.snmp.addPoint')}
                  </ComButton>
                )}
              </div>
            </div>
          );
        })()}
      {doc.bacnet && (
        <label className={styles.field}>
          {fieldLabel('Fieldbus.bacnetDeviceInstance', 'bacnet.deviceInstance')}
          <InputNumber
            aria-label={t('Fieldbus.bacnetDeviceInstance')}
            value={doc.bacnet.deviceInstance ?? 0}
            disabled={readOnly}
            min={0}
            max={4194303}
            precision={0}
            onChange={(value) => value !== null && bacnet({ deviceInstance: value })}
          />
        </label>
      )}
      {!creating &&
        field(
          'description',
          <Input.TextArea
            value={doc.description}
            maxLength={MAX_LENGTHS.description}
            readOnly={readOnly}
            onChange={(e) => change({ description: e.target.value })}
          />,
          true
        )}

      {doc.http && !influx && doc.role !== 'server' && (
        <div className={styles['full-width']}>
          <HTTPHeaders
            value={doc.http.headers ?? {}}
            readOnly={readOnly}
            onValidityChange={setHeadersValid}
            onChange={(headers) => change({ http: { ...doc.http, headers } })}
          />
        </div>
      )}
      {doc.http && !influx && (
        <Collapse
          expandIcon={({ isActive }) => (
            <ChevronRight size={16} aria-hidden style={{ transform: isActive ? 'rotate(90deg)' : undefined }} />
          )}
          ghost
          defaultActiveKey={creating ? ['parameters'] : []}
          className={styles['config-advanced']}
          items={[
            {
              key: 'parameters',
              label: t('SourceStream.publicParameters'),
              children: (
                <HTTPParameters
                  value={doc.http.parameters ?? {}}
                  readOnly={readOnly}
                  onValidityChange={setParametersValid}
                  onChange={(parameters) => change({ http: { ...doc.http, parameters } })}
                />
              ),
            },
          ]}
        />
      )}
      {doc.mqtt &&
        field(
          'clientId',
          <Input
            aria-label={t('SourceStream.clientId')}
            spellCheck={false}
            value={doc.mqtt.clientId}
            readOnly={readOnly}
            onChange={(e) => mqtt({ clientId: e.target.value })}
          />
        )}
      {doc.mqtt &&
        doc.role !== 'server' &&
        field(
          'publishTopics',
          <Select
            suffixIcon={<ChevronDown size={16} aria-hidden />}
            mode="tags"
            aria-label={t('SourceStream.publishTopics')}
            value={doc.mqtt.publishTopics || []}
            disabled={readOnly}
            onChange={(publishTopics) => mqtt({ publishTopics })}
          />,
          true
        )}

      {doc.mqtt && doc.role === 'server' && mqttPermissionField('publish')}
      {doc.mqtt && doc.role === 'server' && mqttPermissionField('subscribe')}
      <SourceAdvancedFields doc={doc} readOnly={readOnly} change={change} />
    </div>
  );
  return (
    <div className={styles.section}>
      {!jsonOnly && (
        <div className={styles['config-mode']}>
          <Segmented
            value={jsonOnly ? 'json' : mode}
            options={[
              { value: 'form', label: t('SourceStream.form'), disabled: !doc || jsonOnly },
              { value: 'json', label: t('SourceStream.code'), disabled: !parametersValid || !headersValid },
            ]}
            onChange={(next) => setMode(String(next))}
          />
          <ProtocolFieldHelp
            label={t(mode === 'json' ? 'SourceStream.jsonConfig' : 'SourceStream.form')}
            hint={t(doc?.modbus && mode === 'json' ? 'SourceStream.modbusRangeHint' : 'SourceStream.modeSyncHint')}
            showLabel={false}
          />
        </div>
      )}
      {templateField}
      {heading}
      {unsupportedScheme && !fieldIssues.endpoint && (
        <Alert type="error" showIcon message={t('SourceStream.endpointRequired')} />
      )}
      {!doc && <Alert type="error" showIcon message={t('SourceStream.invalidConfiguration')} />}
      {previewOnly && doc ? (
        <>
          <div hidden={mode === 'json'}>{connection}</div>
          {mode === 'json' && <SourceJsonCode value={value} onChange={jsonChange} readOnly fill />}
        </>
      ) : jsonOnly || mode === 'json' || !doc ? (
        <SourceJsonCode value={value} onChange={jsonChange} readOnly={readOnly} fill />
      ) : (
        <>{connection}</>
      )}
      {jsonOnly && doc && <SourceAdvancedFields doc={doc} readOnly={readOnly} change={change} />}
      {jsonOnly && connectionExtra}
    </div>
  );
};

export default SourceConfigEditor;
