import { type RuntimeInt64, requireRuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
export type InfluxDestination = { database: string } | { org: string; bucket: string };

export function validInfluxDestination(target?: InfluxDestination) {
  if (!target) return false;
  return 'database' in target ? !!target.database?.trim() : !!target.org?.trim() && !!target.bucket?.trim();
}

export type InfluxTarget = InfluxDestination & {
  sourceId: RuntimeInt64;
  revision: RuntimeInt64;
  name: string;
  measurement: string;
};

export function influxScript(target: InfluxTarget, sourceId: RuntimeInt64, resources?: string[]): string {
  const measurement = target.measurement.trim().replace(/([\\ ,])/g, '\\$1');
  const v2 = 'bucket' in target;
  const path = v2 ? 'api/v2/write' : 'write';
  const query = v2
    ? { org: target.org, bucket: target.bucket, precision: 'ms' }
    : { db: target.database, precision: 'ms' };
  return [
    'module.exports = function (api) {',
    '  const points = api.sources.use("points");',
    '  const influx = api.sources.use("influx");',
    '  const measurement = ' + JSON.stringify(measurement) + ';',
    '  const query = ' + JSON.stringify(query) + ';',
    '  api.stream.onMessage({id:"collect", source:points' +
      (resources ? ', resourceRefs:' + JSON.stringify(resources) : '') +
      '}, async function (ctx) {',
    String.raw`    const point = ctx.input;
    if (!point.recordId || !point.nodeId || !Number.isSafeInteger(point.sampleTime)) throw Error("Invalid OPC UA identity or timestamp");
    function textField(value) {
      if (/[\r\n]/.test(value)) throw Error("InfluxDB string contains a line break");
      return '"' + value.replace(/(["\\])/g, '\\$1') + '"';
    }
    const fields = ["nodeId=" + textField(point.nodeId), "quality=" + textField(point.statusCode)];
    if (point.good) {
      const value = point.value;
      if (Number.isFinite(value)) fields.push("numberValue=" + value);
      else if (typeof value === "boolean") fields.push("booleanValue=" + value);
      else if (typeof value === "string") fields.push("textValue=" + textField(value));
      else throw Error("Unsupported OPC UA scalar");
    }`,
    '    const line = measurement + ",source=' +
      requireRuntimeInt64(sourceId) +
      ',point=" + point.recordId + " " + fields.join(",") + " " + point.sampleTime;',
    '    const headers = {"Content-Type":"text/plain"};',
    ...(v2
      ? [
          '    const {token} = await influx.secrets();',
          '    if (!token) throw Error("InfluxDB API token required");',
          '    headers.Authorization = "Token " + token;',
        ]
      : []),
    '    const response = await influx.request({method:"POST", path:' +
      JSON.stringify(path) +
      ', query, headers, body:line});',
    '    if (response.status !== 204) throw Error("InfluxDB write HTTP " + response.status);',
    '  });',
    '};',
  ].join('\n');
}
