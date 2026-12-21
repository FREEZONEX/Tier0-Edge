// Starts a node-opcua server whose points carry declared Sample types,
// including custom structures covering the built-in field types. Prints
// "READY <endpoint>" and "POINTS <json>" once listening and serves until
// killed.
// usage: node sampleschema_parity_server.mjs [port]
const nodeOpcuaPath = process.env.NODE_OPCUA_PATH || "node-opcua";
const {
  OPCUAServer, MessageSecurityMode, SecurityPolicy, Variant, DataType,
  VariantArrayType, Range, DataValue, ensureDatatypeExtracted, NodeId,
  NodeIdType, ExpandedNodeId, QualifiedName, LocalizedText, StatusCodes,
} = await import(nodeOpcuaPath);

const resolve = (space, name) => {
  const id = space.resolveNodeId(name);
  if (!id) throw new Error("unknown type " + name);
  return id;
};

const port = Number(process.argv[2] || process.env.PARITY_PORT || 0);
const server = new OPCUAServer({
  port,
  hostname: "localhost",
  securityModes: [MessageSecurityMode.None],
  securityPolicies: [SecurityPolicy.None],
});
await server.initialize();
const space = server.engine.addressSpace;
const ns = space.registerNamespace("urn:tier0:parity");
const folder = ns.addObject({ organizedBy: space.rootFolder.objects, browseName: "Parity", nodeId: "ns=" + ns.index + ";s=Parity" });
const type = (name) => resolve(space, name);

const makePoint = (name, dataType, variant, rank = -1) => ns.addVariable({
  organizedBy: folder, browseName: name, nodeId: "ns=" + ns.index + ";s=" + name,
  dataType, valueRank: rank, ...(rank === 1 && { arrayDimensions: [0] }),
  minimumSamplingInterval: 100, value: { get: () => new Variant(variant) },
}).nodeId.toString();

const instant = new Date("2025-03-19T12:34:56.123Z");
const points = [];
points.push(makePoint("Running", "Boolean", { dataType: DataType.Boolean, value: false }));
points.push(makePoint("Axes", "Float", { dataType: DataType.Float, arrayType: VariantArrayType.Array, value: [1, 2.5, -3] }, 1));
points.push(makePoint("Limits", "Range", { dataType: DataType.ExtensionObject, value: new Range({ low: -5, high: 32 }) }));
points.push(makePoint("Interval", "Duration", { dataType: DataType.Double, value: 1000 }));
points.push(makePoint("Clock", "DateTime", { dataType: DataType.DateTime, value: instant }));
points.push(makePoint("LastReset", "UtcTime", { dataType: DataType.DateTime, value: instant }));
points.push(makePoint("Count", "Int32", { dataType: DataType.Int32, value: 4 }));
points.push(makePoint("SpeedRpm", "Int64", { dataType: DataType.Int64, arrayType: VariantArrayType.Scalar, value: [0xffffffff, 0xfffffa24] }));
points.push(makePoint("Overflow", "Int64", { dataType: DataType.Int64, arrayType: VariantArrayType.Scalar, value: [0x200000, 1] }));
points.push(makePoint("Wide", "UInt64", { dataType: DataType.UInt64, arrayType: VariantArrayType.Scalar, value: [0xffffffff, 1] }));

// A custom structure with one field per built-in type, a nested custom
// structure and an optional field.
const sinkChild = ns.createDataType({
  browseName: "SinkChild", isAbstract: false, subtypeOf: "Structure",
  partialDefinition: [
    { name: "A", dataType: type("Int32"), valueRank: -1 },
    { name: "B", dataType: type("String"), valueRank: -1 },
  ],
});
const sink = ns.createDataType({
  browseName: "KitchenSink", isAbstract: false, subtypeOf: "Structure",
  partialDefinition: [
    { name: "Name", dataType: type("String"), valueRank: -1 },
    { name: "When", dataType: type("DateTime"), valueRank: -1 },
    { name: "Ratio", dataType: type("Float"), valueRank: -1 },
    { name: "Precise", dataType: type("Double"), valueRank: -1 },
    { name: "Small", dataType: type("SByte"), valueRank: -1 },
    { name: "Tiny", dataType: type("Byte"), valueRank: -1 },
    { name: "Short", dataType: type("Int16"), valueRank: -1 },
    { name: "Wide16", dataType: type("UInt16"), valueRank: -1 },
    { name: "Big", dataType: type("Int32"), valueRank: -1 },
    { name: "Wide32", dataType: type("UInt32"), valueRank: -1 },
    { name: "Huge", dataType: type("Int64"), valueRank: -1 },
    { name: "HugeU", dataType: type("UInt64"), valueRank: -1 },
    { name: "Flag", dataType: type("Boolean"), valueRank: -1 },
    { name: "Blob", dataType: type("ByteString"), valueRank: -1 },
    { name: "Markup", dataType: type("XmlElement"), valueRank: -1 },
    { name: "Ref", dataType: type("NodeId"), valueRank: -1 },
    { name: "RefEx", dataType: type("ExpandedNodeId"), valueRank: -1 },
    { name: "Code", dataType: type("StatusCode"), valueRank: -1 },
    { name: "Label", dataType: type("QualifiedName"), valueRank: -1 },
    { name: "Text", dataType: type("LocalizedText"), valueRank: -1 },
    { name: "Ident", dataType: type("Guid"), valueRank: -1 },
    { name: "Extra", dataType: type("i=24"), valueRank: -1 },
    { name: "DV", dataType: type("DataValue"), valueRank: -1 },
    { name: "Tags", dataType: type("String"), valueRank: 1 },
    { name: "Nums", dataType: type("Int32"), valueRank: 1 },
    { name: "Opt", dataType: type("String"), valueRank: -1, isOptional: true },
  ],
});
for (const dataType of [sink, sinkChild]) {
  ns.addObject({ browseName: { name: "Default Binary", namespaceIndex: 0 }, encodingOf: dataType, typeDefinition: "DataTypeEncodingType" });
}

// The custom structure array from the original Node test.
const reading = ns.createDataType({
  browseName: "PumpReading", isAbstract: false, subtypeOf: "Structure",
  partialDefinition: [
    { name: "Pressure", dataType: type("Float"), valueRank: -1 },
    { name: "Limits", dataType: type("Range"), valueRank: -1 },
    { name: "Label", dataType: type("String"), valueRank: -1, isOptional: true },
  ],
});
ns.addObject({ browseName: { name: "Default Binary", namespaceIndex: 0 }, encodingOf: reading, typeDefinition: "DataTypeEncodingType" });
await ensureDatatypeExtracted(space);

const sinkValue = (withOptional) => space.constructExtensionObject(sink, {
  name: "sink", when: instant, ratio: 0.5, precise: 1.25, small: -3, tiny: 200,
  short: -300, wide16: 65535, big: -700, wide32: 4294967295,
  huge: [0x7fffffff, 0xffffffff], hugeU: [0xfedcba98, 0x76543210],
  flag: true, blob: Buffer.from([1, 2, 3]), markup: "<a>b</a>",
  ref: new NodeId(NodeIdType.STRING, "abc", 2),
  refEx: new ExpandedNodeId(NodeIdType.NUMERIC, 300, 2, "urn:parity", 4),
  code: StatusCodes.BadInternalError,
  label: new QualifiedName({ namespaceIndex: 3, name: "demo" }),
  text: new LocalizedText({ text: "hello" }),
  ident: "c0ba71dd-2011-44da-ab01-d0f03e2b7bc6",
  extra: new Variant({ dataType: DataType.String, value: "v" }),
  dv: new DataValue({ value: new Variant({ dataType: DataType.Int32, value: 9 }) }),
  tags: ["a", "b"], nums: [10, 20, 30],
  ...(withOptional ? { opt: "present" } : {}),
});
points.push(makePoint("Sink", sink.nodeId, { dataType: DataType.ExtensionObject, value: sinkValue(true) }));
points.push(makePoint("SinkBare", sink.nodeId, { dataType: DataType.ExtensionObject, value: sinkValue(false) }));
points.push(makePoint("ChildPoint", sinkChild.nodeId, { dataType: DataType.ExtensionObject,
  value: space.constructExtensionObject(sinkChild, { a: 1, b: "nested" }) }));


const readingValues = [
  { pressure: 12.5, limits: { low: 1, high: 21 } },
  { pressure: 42, limits: { low: 5, high: 43 }, label: "Pump 2" },
];
points.push(makePoint("Pumps", reading.nodeId, { dataType: DataType.ExtensionObject,
  arrayType: VariantArrayType.Array, value: readingValues.map((v) => space.constructExtensionObject(reading, v)) }, 1));

await server.start();
console.log("READY", server.getEndpointUrl());
console.log("POINTS", JSON.stringify(points));
setInterval(() => {}, 1 << 30);
