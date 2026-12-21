import { AttributeIds, BrowseDirection, DataType, DataTypeIds, VariantArrayType, lowerFirstLetter, resolveNodeId } from "node-opcua";

const primitives = new Map([
  [DataType.Boolean, "boolean"], [DataType.String, "string"], [DataType.DateTime, "string"],
  [DataType.SByte, "integer"], [DataType.Byte, "integer"], [DataType.Int16, "integer"],
  [DataType.UInt16, "integer"], [DataType.Int32, "integer"], [DataType.UInt32, "integer"],
  [DataType.Float, "number"], [DataType.Double, "number"],
]);
const formats = new Map([[DataType.Int32, "int32"], [DataType.Float, "float"], [DataType.Double, "double"], [DataType.DateTime, "date-time"]]);
const pointPlans = new WeakMap();
const unsupported = Symbol("unsupported");
const objectSchema = (properties, required) => ({ type: "object", properties, required, additionalProperties: false });

function validMember(name, topLevel) {
  return typeof name === "string" && name.length > 0 && Buffer.byteLength(name.replace(/[.\\]/g, "\\$&")) <= 512
    && !name.startsWith("$") && !/\p{Cc}/u.test(name)
    && !["__proto__", "prototype", "constructor"].includes(name)
    && !(topLevel && (name === "_id" || name === "_meta"));
}

// One cache per browse or discovery scan: repeated points can share a declaration,
// and the next scan can observe changes to the server's address space.
export function createTypeResolver(session) {
  const definitions = new Map();
  function definitionFor(nodeId) {
    const key = nodeId.toString();
    if (!definitions.has(key)) {
      definitions.set(key, session.read({ nodeId, attributeId: AttributeIds.DataTypeDefinition })
        .then((result) => result.statusCode.isGood() ? result.value.value : null));
    }
    return definitions.get(key);
  }

  // A simple subtype can reuse its declared primitive encoding. Never use a
  // base structure's fields in place of a missing derived structure definition.
  const bases = new Map();
  async function primitiveBase(nodeId) {
    for (let levels = 0; levels < 16; levels++) {
      if (nodeId.namespace === 0 && primitives.has(nodeId.value)) return nodeId.value;
      if (nodeId.namespace === 0 && nodeId.value === DataTypeIds.Enumeration) return DataType.Int32;
      if (nodeId.namespace === 0 && typeof nodeId.value === "number" && nodeId.value <= DataType.DiagnosticInfo) break;
      const key = nodeId.toString();
      if (!bases.has(key)) {
        bases.set(key, session.browse({ nodeId, browseDirection: BrowseDirection.Inverse, referenceTypeId: "HasSubtype",
          includeSubtypes: false, resultMask: 0 }).then(async (result) => {
          if (result.continuationPoint?.length) {
            await session.browseNext(result.continuationPoint, true);
            return null;
          }
          const refs = result.references;
          if (!result.statusCode.isGood() || refs?.length !== 1 || refs[0].nodeId.serverIndex || refs[0].nodeId.namespaceUri) return null;
          return refs[0].nodeId;
        }));
      }
      nodeId = await bases.get(key);
      if (!nodeId) break;
    }
    throw unsupported;
  }

  function scalarPlan(type) {
    const schema = { type: primitives.get(type) };
    if (formats.has(type)) schema.format = formats.get(type);
    return { kind: "scalar", type, schema };
  }

  async function resolve(id, rank, depth, parents, budget) {
    if (!id || (rank !== -1 && rank !== 1) || depth > 8 || ++budget.fields > 512) throw unsupported;
    if (rank === 1) {
      const element = await resolve(id, -1, depth + 1, parents, budget);
      return { kind: "array", type: element.type, element, schema: { type: "array", items: element.schema } };
    }
    const nodeId = resolveNodeId(id);
    const type = nodeId.namespace === 0 ? nodeId.value : undefined;
    if (type === DataType.Int64 && depth === 0) return { kind: "scalar", type, schema: { type: "integer" } };
    if (primitives.has(type)) return scalarPlan(type);
    // Abstract built-ins, 64-bit integers, and opaque wire values have no
    // lossless representation in the current Sample types.
    if (typeof type === "number" && type <= DataType.DiagnosticInfo) throw unsupported;
    const key = nodeId.toString();
    if (parents.has(key)) throw unsupported;
    const definition = await definitionFor(nodeId);
    // OPC UA Structure and StructureWithOptionalFields declare concrete fields.
    // Unions and structures that allow field subtyping need another mapping.
    if (definition?.structureType === undefined) return scalarPlan(await primitiveBase(nodeId));
    if (![0, 1].includes(definition.structureType) ||
        !Array.isArray(definition.fields) || !definition.fields.length || definition.fields.length > 128) throw unsupported;
    const fields = [];
    const names = new Set();
    const ancestry = new Set([...parents, key]);
    for (const field of definition.fields) {
      if (!validMember(field.name, depth === 0)) throw unsupported;
      const member = lowerFirstLetter(field.name);
      if (names.has(member) || ["constructor", "__proto__", "schema"].includes(member) ||
          (field.isOptional && definition.structureType !== 1)) throw unsupported;
      names.add(member);
      fields.push({ name: field.name, member, optional: !!field.isOptional,
        plan: await resolve(field.dataType, field.valueRank, depth + 1, ancestry, budget) });
    }
    return { kind: "structure", type: DataType.ExtensionObject, key, fields,
      schema: objectSchema(Object.fromEntries(fields.map((field) => [field.name, field.plan.schema])),
        fields.filter((field) => !field.optional).map((field) => field.name)) };
  }

  return async (resource) => {
    const { metadata } = resource;
    try {
      // An array is nested under the point's "value" property. A scalar
      // structure starts directly at the Sample root.
      const depth = metadata.valueRank === 1 ? 1 : 0;
      const plan = await resolve(metadata.dataType, metadata.valueRank, depth, new Set(), { fields: 0 });
      metadata.sampleSchema = plan.kind === "structure" ? plan.schema : objectSchema({ value: plan.schema }, ["value"]);
      metadata.sampleKind = plan.kind;
      pointPlans.set(resource, plan);
    } catch (error) {
      if (error !== unsupported) throw error;
      metadata.sampleSchemaStatus = "unsupported";
    }
  };
}

function convert(plan, raw, budget) {
  if (++budget.count > 100000) throw unsupported;
  if (plan.kind === "array") {
    if ((!Array.isArray(raw) && !ArrayBuffer.isView(raw)) || !Number.isSafeInteger(raw.length) || raw.length > 100000) throw unsupported;
    return Array.from(raw, (item) => convert(plan.element, item, budget));
  }
  if (plan.kind === "structure") {
    // The SDK dynamically decodes ExtensionObjects. Its JS members use
    // lowerFirstLetter while the Sample retains the original UA field names.
    if (raw?.schema?.dataTypeNodeId?.toString() !== plan.key) throw unsupported;
    const members = [];
    for (const field of plan.fields) {
      const value = Object.hasOwn(raw, field.member) ? raw[field.member] : undefined;
      if (field.optional && value === undefined) continue;
      members.push([field.name, convert(field.plan, value, budget)]);
    }
    return Object.fromEntries(members);
  }
  if (plan.type === DataType.DateTime) {
    if (!(raw instanceof Date) || !Number.isFinite(raw.getTime())) throw unsupported;
    return raw.toISOString();
  }
  if (plan.type === DataType.Int64) {
    const n = signedInt64Number(raw);
    if (Number.isSafeInteger(n)) return n;
    throw unsupported;
  }
  switch (plan.schema.type) {
    case "boolean": if (typeof raw === "boolean") return raw; break;
    case "string": if (typeof raw === "string") return raw; break;
    case "integer": if (Number.isSafeInteger(raw)) return raw; break;
    case "number": if (Number.isFinite(raw)) return raw; break;
  }
  throw unsupported;
}

// node-opcua represents a signed Int64 as two unsigned 32-bit words.
function signedInt64Number([high, low]) {
  return (high | 0) * 0x100000000 + low;
}

export function acquisitionReading(resource, variant, guided) {
  const raw = variant?.value;
  if (guided && resource.metadata.dataType === "ns=0;i=8" && resource.metadata.valueRank === -1 &&
      variant?.dataType === DataType.Int64 && variant.arrayType === VariantArrayType.Scalar) {
    const n = signedInt64Number(raw);
    return Number.isSafeInteger(n) ? { value: n } : { value: null, error: "Int64 exceeds the safe integer range" };
  }
  return hasNonFiniteNumber(raw) ? { value: raw, error: "Non-finite numeric value" } : { value: raw };
}

export function declaredPointMetadata(resource) {
  if (!resource?.metadata?.sampleSchema) return null;
  return {
    sampleSchema: resource.metadata.sampleSchema,
    name: resource.name,
    dataType: resource.metadata.dataType,
    valueRank: resource.metadata.valueRank,
  };
}

export function hasNonFiniteNumber(raw, depth = 0) {
  if (depth > 8 || raw == null) return false;
  if (typeof raw === "number") return !Number.isFinite(raw);
  if (Array.isArray(raw) || ArrayBuffer.isView(raw)) {
    const limit = Math.min(raw.length, 100000);
    for (let i = 0; i < limit; i++) {
      if (hasNonFiniteNumber(raw[i], depth + 1)) return true;
    }
    return false;
  }
  if (typeof raw === "object" && !(raw instanceof Date)) {
    for (const key of Object.keys(raw)) {
      if (hasNonFiniteNumber(raw[key], depth + 1)) return true;
    }
  }
  return false;
}

export function declaredSample(resource, variant) {
  const plan = pointPlans.get(resource);
  const arrayType = plan?.kind === "array" ? VariantArrayType.Array : VariantArrayType.Scalar;
  if (!plan || variant?.dataType !== plan.type || variant.arrayType !== arrayType) return null;
  try {
    const value = convert(plan, variant.value, { count: 0 });
    return { value, sample: plan.kind === "structure" ? value : { value }, sampleSchema: resource.metadata.sampleSchema,
      name: resource.name, dataType: resource.metadata.dataType, valueRank: resource.metadata.valueRank };
  } catch (error) {
    if (error === unsupported) return null;
    throw error;
  }
}
