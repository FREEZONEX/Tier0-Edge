import type { SourceTypeDefinition } from '@/apis/core-api/source-stream';

// Search metadata only. Visible names and hints come from the deployment's language pack.
const aliases: Record<string, string> = {
  s7: 'Siemens SIMATIC 西门子',
  sinumerik: 'Siemens 西门子 数控 CNC',
  'mc-slmp': 'Mitsubishi MELSEC 三菱',
  'profinet-io': 'PROFINET PNIO RT mirror TAP',
  'profibus-dp': 'PROFIBUS DP RS485 FDL',
  'io-link': 'Balluff BNI IO-Link JSON master PDIn',
  'keyence-iv2': 'Keyence IV2 Vision TCP',
  ethercat: 'IgH EtherLab CoE SDO',
  'ethernet-ip': 'Rockwell Allen-Bradley CIP 罗克韦尔',
  fins: 'Omron 欧姆龙',
  'fanuc-focas': 'FANUC 发那科',
  'heidenhain-lsv2': '海德汉',
  ads: 'Beckhoff 倍福 TwinCAT',
  'mt-sics': 'METTLER TOLEDO 梅特勒托利多',
  dlt645: '电表',
  iec104: 'IEC 60870-5-104',
  'serial-line': '串口',
  'file-read': 'SFTP SMB 文件 共享目录',
  mqtt: 'Sparkplug B',
  'aws-iot-core': 'Amazon 亚马逊',
  'azure-iot-hub': 'Microsoft 微软',
  'dynamics-365': 'Microsoft D365 微软',
  'amazon-s3': 'AWS 亚马逊 对象存储',
  'google-bigquery': 'GCP 谷歌',
  telegraf: 'InfluxData InfluxDB',
  'knxnet-ip': '楼宇自动化',
  'bacnet-ip': '楼宇自动化',
  'http-client': 'REST API OAuth2 OAuth 2.0',
  'http-server': 'Webhook',
  postgresql: 'Postgres pgsql',
  sqlserver: 'MSSQL Microsoft SQL Server',
  odbc: 'unixODBC DSN Open Database Connectivity',
};

const normalize = (value: string) =>
  value
    .normalize('NFKC')
    .toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, '');

type Operation = NonNullable<SourceTypeDefinition['operations']>[number];

// Prefer connector names. If a search also names an operation, match all
// remaining terms against the same operation and show it on the card.
export function catalogMatch(
  search: string,
  id: string,
  label: string,
  name = '',
  hint = '',
  operations?: Operation[]
): { rank: number; operation?: Operation } | undefined {
  if (!search.trim()) return { rank: 0 };
  const query = normalize(search);
  if (!query) return;
  const names = [id, label, name].map(normalize);
  if (names[0] === query || names[1] === query) return { rank: 0 };
  if (names.some((value) => value.startsWith(query))) return { rank: 1 };
  const terms =
    search
      .normalize('NFKC')
      .match(/[\p{Script=Han}]+|[^\p{Script=Han}\s]+/gu)
      ?.map(normalize)
      .filter(Boolean) || [];
  names.push(normalize(aliases[id] || ''));
  const missing = terms.filter((term) => !names.some((value) => value.includes(term)));
  if (!missing.length || names.some((value) => value.includes(query))) return { rank: 2 };
  const operation = operations?.find((op) => {
    const fields = [op.id, op.name || ''].map(normalize);
    return missing.every((term) => fields.some((value) => value.includes(term)));
  });
  if (operation) return { rank: 3, operation };
  const description = normalize(hint);
  if (missing.every((term) => description.includes(term))) return { rank: 4 };
}
