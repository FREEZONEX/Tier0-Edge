import assert from "node:assert/strict";
import { test } from "node:test";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  AttributeIds, DataType, ensureDatatypeExtracted, MessageSecurityMode, OPCUAServer, Range, resolveNodeId, SecurityPolicy,
  StatusCodes, Variant, VariantArrayType,
} from "node-opcua";
import { createTypeResolver, declaredSample } from "../sample-schema.mjs";
import { createServer } from "../server.mjs";

test("type definitions preserve field names, optionality and nested arrays within Sample limits", async () => {
  const outer = resolveNodeId("ns=2;s=Reading"), inner = resolveNodeId("ns=2;s=State");
  const field = (name, id, rank = -1, optional = false) => ({ name, dataType: resolveNodeId(id), valueRank: rank, isOptional: optional });
  const definitions = new Map([
    [outer.toString(), { structureType: 1, fields: [field("States", inner, 1), field("Comment", DataType.String, -1, true)] }],
    [inner.toString(), { structureType: 0, fields: [field("RPM", DataType.Int32)] }],
  ]);
  const reads = new Map();
  const resolver = createTypeResolver({ read: async ({ nodeId, attributeId }) => {
    assert.equal(attributeId, AttributeIds.DataTypeDefinition);
    const id = nodeId.toString();
    reads.set(id, (reads.get(id) ?? 0) + 1);
    return { statusCode: StatusCodes.Good, value: { value: definitions.get(id) } };
  }, browse: async () => ({ statusCode: StatusCodes.Good, references: [] }) });
  const resolve = async (id, rank = -1) => {
    const resource = { name: "Pump", metadata: { dataType: resolveNodeId(id).toString(), valueRank: rank } };
    await resolver(resource);
    return resource;
  };
  const resource = await resolve(outer);
  assert.equal(resource.metadata.sampleKind, "structure");
  assert.deepEqual(resource.metadata.sampleSchema.required, ["States"]);
  assert.deepEqual(resource.metadata.sampleSchema.properties.States.items.properties.RPM, { type: "integer", format: "int32" });
  const decoded = (type, fields) => ({ ...fields, schema: { dataTypeNodeId: type } });
  const variant = { arrayType: VariantArrayType.Scalar, dataType: DataType.ExtensionObject,
    value: decoded(outer, { states: [decoded(inner, { RPM: 1200 })] }) };
  assert.deepEqual(declaredSample(resource, variant).sample, { States: [{ RPM: 1200 }] });
  variant.value.comment = "Ready";
  assert.deepEqual(declaredSample(resource, variant).sample.Comment, "Ready");
  variant.value.states = [decoded(outer, { RPM: 0 })];
  assert.equal(declaredSample(resource, variant), null);
  assert.equal((await resolve(outer)).metadata.sampleKind, "structure");
  assert.equal(reads.get(inner.toString()), 1);
  const invalid = async (id, definition) => {
    definitions.set(resolveNodeId(id).toString(), definition);
    assert.equal((await resolve(id)).metadata.sampleSchemaStatus, "unsupported");
  };
  await invalid("ns=2;s=Recursive", { structureType: 0, fields: [field("Child", "ns=2;s=Recursive")] });
  await invalid("ns=2;s=Collision", { structureType: 0, fields: [field("Value", 11), field("value", 11)] });
  await invalid("ns=2;s=Huge", { structureType: 0, fields: Array.from({ length: 129 }, (_, i) => field("F" + i, 11)) });
  await invalid("ns=2;s=Reserved", { structureType: 0, fields: [field("_id", 11)] });
  await invalid("ns=2;s=Union", { structureType: 2, fields: [field("F", 11)] });
  await invalid("ns=2;s=Legacy", undefined);
  await invalid("ns=0;s=11", undefined);
  assert.deepEqual((await resolve("ns=0;i=11")).metadata.sampleSchema.properties.value, { type: "number", format: "double" });
  const date = await resolve(DataType.DateTime);
  const instant = new Date("2025-03-19T12:34:56.123Z");
  assert.deepEqual(date.metadata.sampleSchema.properties.value, { type: "string", format: "date-time" });
  assert.deepEqual(declaredSample(date, new Variant({ dataType: DataType.DateTime, value: instant })).sample, { value: instant.toISOString() });
  assert.equal((await resolve(DataType.UInt64)).metadata.sampleSchemaStatus, "unsupported");
  assert.equal((await resolve(DataType.Double, 2)).metadata.sampleSchemaStatus, "unsupported");
});

test("browses real declarations and emits native scalar, array and structure Samples in both acquisition modes",
  { timeout: 45000 }, async (t) => {
    const directory = await mkdtemp(join(tmpdir(), "tier0-point-schema-"));
    const ua = new OPCUAServer({ port: 0, hostname: "localhost", securityModes: [MessageSecurityMode.None], securityPolicies: [SecurityPolicy.None] });
    await ua.initialize();
    const space = ua.engine.addressSpace;
    const ns = space.registerNamespace("urn:tier0:declared");
    const folder = ns.addObject({ organizedBy: space.rootFolder.objects, browseName: "Line", nodeId: "ns=" + ns.index + ";s=Folder" });
    const makePoint = (name, dataType, variant, rank = -1) => ns.addVariable({ organizedBy: folder, browseName: name,
      nodeId: "ns=" + ns.index + ";s=" + name, dataType, valueRank: rank, ...(rank === 1 && { arrayDimensions: [0] }),
      minimumSamplingInterval: 100, value: { get: () => new Variant(variant) } }).nodeId.toString();
    const flag = makePoint("Running", "Boolean", { dataType: DataType.Boolean, value: false });
    const axes = makePoint("Axes", "Float", { dataType: DataType.Float, arrayType: VariantArrayType.Array, value: [1, 2.5, -3] }, 1);
    const range = makePoint("Limits", "Range", { dataType: DataType.ExtensionObject, value: new Range({ low: -5, high: 32 }) });
    const reading = ns.createDataType({ browseName: "PumpReading", isAbstract: false, subtypeOf: "Structure",
      partialDefinition: [
        { name: "Pressure", dataType: resolveNodeId(DataType.Float), valueRank: -1 },
        { name: "Limits", dataType: resolveNodeId("Range"), valueRank: -1 },
        { name: "Label", dataType: resolveNodeId(DataType.String), valueRank: -1, isOptional: true },
      ] });
    ns.addObject({ browseName: { name: "Default Binary", namespaceIndex: 0 }, encodingOf: reading, typeDefinition: "DataTypeEncodingType" });
    await ensureDatatypeExtracted(space);
    const readingValues = [{ pressure: 12.5, limits: { low: 1, high: 21 } },
      { pressure: 42, limits: { low: 5, high: 43 }, label: "Pump 2" }];
    const pumps = makePoint("Pumps", reading.nodeId, { dataType: DataType.ExtensionObject,
      arrayType: VariantArrayType.Array, value: readingValues.map((v) => space.constructExtensionObject(reading, v)) }, 1);
    const duration = makePoint("Interval", "Duration", { dataType: DataType.Double, value: 1000 });
    const instant = new Date("2025-03-19T12:34:56.123Z");
    const date = makePoint("Clock", "DateTime", { dataType: DataType.DateTime, value: instant });
    const utc = makePoint("LastReset", "UtcTime", { dataType: DataType.DateTime, value: instant });
    const count = makePoint("Count", "Int32", { dataType: DataType.Int32, value: 4 });
    const speed = makePoint("SpeedRpm", "Int64", { dataType: DataType.Int64, value: [0xffffffff, 0xfffffa24], arrayType: VariantArrayType.Scalar });
    const overflow = makePoint("Overflow", "Int64", { dataType: DataType.Int64, value: [0x200000, 1], arrayType: VariantArrayType.Scalar });
    const wide = makePoint("Wide", "UInt64", { dataType: DataType.UInt64, arrayType: VariantArrayType.Scalar, value: [0xffffffff, 1] });
    await ua.start();
    const runtime = createServer({ pkiRoot: directory });
    await new Promise((resolve) => runtime.listen(0, "127.0.0.1", resolve));
    const controllers = [];
    t.after(async () => {
      controllers.forEach((c) => c.abort());
      await runtime.closeClients();
      runtime.closeAllConnections();
      await new Promise((resolve) => runtime.close(resolve));
      await ua.shutdown(0);
      await rm(directory, { recursive: true, force: true });
    });
    const definition = { name: "Line", protocol: "opcua", endpoint: ua.getEndpointUrl(),
      opcua: { securityMode: "None", securityPolicy: "None", nodeIds: [], samplingIntervalMs: 100 } };
    const request = (path, body, signal) => fetch("http://127.0.0.1:" + runtime.address().port + "/" + path,
      { method: "POST", signal, body: JSON.stringify({ sourceId: 43, definition, ...body }) });
    const refs = (...ids) => ids.map((id) => "opcua:" + id);
    const ids = [flag, axes, range, pumps, duration, date, utc, count, speed, overflow];
    const result = await (await request("discover", { resourceRefs: refs(...ids, wide, "ns=2;s=missing", "not-a-node-id") })).json();
    assert.ok(!result.error, JSON.stringify(result));
    const { data } = result;
    assert.deepEqual(data.map((r) => r.metadata.sampleKind), ["scalar", "array", "structure", "array", "scalar", "scalar", "scalar", "scalar", "scalar", "scalar", undefined]);
    assert.deepEqual(data[1].metadata.arrayDimensions, [0]);
    assert.equal(data.at(-1).metadata.sampleSchemaStatus, "unsupported");
    assert.deepEqual(Object.keys(data[2].metadata.sampleSchema.properties), ["Low", "High"]);
    const scoped = { ...definition, opcua: { ...definition.opcua, nodeIds: [flag] } };
    assert.equal((await (await request("discover", { definition: scoped, resourceRefs: refs(axes) })).json()).error, "SourceStream.resourceScope");
    for (const body of [{ parent: "opcua:" + folder.nodeId, resourceRefs: refs(flag) }, { resourceRefs: Array(101).fill("opcua:" + flag) }]) {
      assert.ok((await (await request("discover", body)).json()).error);
    }
    const expected = { SpeedRpm: { value: -1500 }, Overflow: {}, Running: { value: false }, Axes: { value: [1, 2.5, -3] }, Limits: { Low: -5, High: 32 },
      Interval: { value: 1000 }, Clock: { value: instant.toISOString() }, LastReset: { value: instant.toISOString() }, Count: { value: 4 },
      Pumps: { value: [{ Pressure: 12.5, Limits: { Low: 1, High: 21 } }, { Pressure: 42, Limits: { Low: 5, High: 43 }, Label: "Pump 2" }] } };
    let manual = {};
    for (const [filter, names] of [
      [null, Object.keys(expected)], ["declared", Object.keys(expected)], ["number", ["Interval", "Count", "SpeedRpm", "Overflow"]],
      ["integer", ["Count", "SpeedRpm", "Overflow"]], ["string", ["Clock", "LastReset"]], ["boolean", ["Running"]],
    ]) {
      const ctrl = new AbortController();
      controllers.push(ctrl);
      const root = folder.nodeId.toString();
      const body = { pointSchema: true, pointIdentity: true,
        definition: { ...definition, opcua: { ...definition.opcua, nodeIds: filter ? [root] : ids } },
        ...(filter && { discovery: { root, namespaceUri: ns.namespaceUri, prefix: "", valueType: filter,
          intervalMs: 1000, autoInclude: true, approved: null } }) };
      const response = await request("watch", body, ctrl.signal);
      if (!response.headers.get("x-tier0-watch-ready")) assert.fail(await response.text());
      const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
      let buffer = "";
      const seen = {};
      while (Object.keys(seen).length < names.length) {
        const { value, done } = await reader.read();
        assert.ok(!done);
        buffer += value;
        const lines = buffer.split("\n");
        buffer = lines.pop();
        for (const line of lines) {
          const event = JSON.parse(line);
          assert.ok(!event.error, JSON.stringify(event));
          const point = event.data;
          assert.ok(names.includes(point.name), `unexpected ${point.name} for ${filter}`);
          assert.deepEqual(point.sample, expected[point.name]);
          if (point.name === "Overflow") {
            assert.equal(point.value, null);
            assert.equal(point.statusCode, "BadOutOfRange");
            assert.match(point.statusMessage, /safe integer/);
          }
          assert.deepEqual(point.sampleSchema, data.find((r) => r.name === point.name).metadata.sampleSchema);
          assert.ok(point.recordId && point.sampleTime);
          seen[point.name] = point.recordId;
        }
      }
      if (filter) {
        for (const name of names) assert.equal(seen[name], manual[name]);
      } else manual = seen;
      ctrl.abort();
    }
  });
