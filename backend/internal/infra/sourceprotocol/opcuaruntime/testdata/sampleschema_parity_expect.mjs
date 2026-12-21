// Connects to the parity server, describes each point the way the Node
// adapter would (createTypeResolver + declaredSample) and prints one JSON
// record per point. The Go parity test compares these against its own
// results.
// usage: node sampleschema_parity_expect.mjs <endpoint> <json array of node ids>
const nodeOpcuaPath = process.env.NODE_OPCUA_PATH || "node-opcua";
const { OPCUAClient, MessageSecurityMode, SecurityPolicy, AttributeIds, UserTokenType } = await import(nodeOpcuaPath);
const sampleSchemaPath = process.env.SAMPLESCHEMA_PATH ||
  new URL("../../../../../../runtime/source-opcua/sample-schema.mjs", import.meta.url).href;
const { createTypeResolver, declaredSample } = await import(sampleSchemaPath);

const endpoint = process.argv[2];
if (!endpoint || !process.argv[3]) throw new Error("usage: sampleschema_parity_expect.mjs <endpoint> <ids json>");

const client = OPCUAClient.create({
  endpointMustExist: false,
  securityMode: MessageSecurityMode.None,
  securityPolicy: SecurityPolicy.None,
  connectionStrategy: { maxRetry: 0 },
});
await client.connect(endpoint);
const session = await client.createSession({ type: UserTokenType.Anonymous });

const pointIds = JSON.parse(process.argv[3]);
// describe the points the way server.mjs does: one resolver per scan
const resolve = createTypeResolver(session);
const records = [];
for (const idText of pointIds) {
  const id = idText.replace(/^opcua:/, "");
  const attributes = await session.read([
    { nodeId: id, attributeId: AttributeIds.DisplayName },
    { nodeId: id, attributeId: AttributeIds.DataType },
    { nodeId: id, attributeId: AttributeIds.ValueRank },
    { nodeId: id, attributeId: AttributeIds.Value },
  ]);
  const [name, dataType, valueRank, value] = attributes;
  const resource = {
    name: name.value?.value?.text || id,
    metadata: { dataType: dataType.value?.value?.toString() ?? null, valueRank: valueRank.statusCode.isGood() ? valueRank.value?.value ?? null : null },
  };
  await resolve(resource);
  const sample = declaredSample(resource, value.value);
  records.push({
    name: resource.name,
    sampleKind: resource.metadata.sampleKind ?? null,
    sampleSchema: resource.metadata.sampleSchema ?? null,
    sampleSchemaStatus: resource.metadata.sampleSchemaStatus ?? null,
    sampleOk: !!sample,
    sample: sample ? sample.sample : null,
    value: sample ? sample.value : null,
    extra: sample ? sample : null,
    valueJSON: JSON.stringify(value.value?.value ?? null),
  });
}
await session.close();
await client.disconnect();
console.log(JSON.stringify(records));
