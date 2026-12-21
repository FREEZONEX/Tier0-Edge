import { declaredPointMetadata, declaredSample, acquisitionReading } from "./sample-schema.mjs";
import { createHash } from "node:crypto";
import { setTimeout as delay } from "node:timers/promises";
import {
  AttributeIds,
  DataType,
  NodeClass,
  VariantArrayType,
  VariableIds,
  resolveNodeId,
} from "node-opcua";

const scalarTypes = {
  boolean: [DataType.Boolean],
  string: [DataType.String],
  integer: [
    DataType.SByte,
    DataType.Byte,
    DataType.Int16,
    DataType.UInt16,
    DataType.Int32,
    DataType.UInt32,
    DataType.Int64,
  ],
};
scalarTypes.number = [...scalarTypes.integer, DataType.Float, DataType.Double];

for (const id of [...scalarTypes.number, DataType.Boolean, DataType.String, DataType.DateTime]) {
  scalarTypes["i=" + id] = [id];
}

function matchesDeclaredPoint(metadata, valueType) {
  if (!metadata.sampleSchema) return false;
  if (valueType === "declared") return true;
  if (metadata.sampleKind !== "scalar") return false;
  if (valueType.startsWith("i=")) return metadata.dataType?.replace(/^ns=0;/, "") === valueType;
  const type = metadata.sampleSchema.properties.value.type;
  return type === valueType || (type === "integer" && valueType === "number");
}

export function pointIdentity(sourceId, resource) {
  const { namespaceUri, nodeId } = resource.metadata;
  if (!namespaceUri) return null;
  // Namespace indexes may change when a server restarts.
  const key = JSON.stringify([namespaceUri, nodeId.replace(/^ns=\d+;/, "")]);
  return {
    key,
    recordId: createHash("sha256")
      .update(JSON.stringify([sourceId, key]))
      .digest("hex"),
  };
}

export async function discoverPoints(session, body, discover) {
  const rule = body.discovery;
  const options = body.definition.opcua;
  const types = scalarTypes[rule.valueType];
  const typed = body.pointSchema === true;
  const useDeclared = typed && rule.valueType === "declared";
  if (
    (!useDeclared && !Array.isArray(types)) ||
    options.nodeIds.length !== 1 ||
    options.nodeIds[0] !== rule.root ||
    typeof rule.prefix !== "string" ||
    !Number.isInteger(rule.intervalMs) ||
    rule.intervalMs < 1000 ||
    rule.intervalMs > 86400000 ||
    !rule.namespaceUri ||
    typeof rule.autoInclude !== "boolean" ||
    !(rule.approved === null || Array.isArray(rule.approved))
  ) {
    throw new Error("Invalid OPC UA discovery rule");
  }
  const approved =
    rule.autoInclude === true ? null : new Set(rule.approved ?? []);
  const namespaces = await session.readNamespaceArray();
  const root = resolveNodeId(rule.root);
  const ns = namespaces.indexOf(rule.namespaceUri);
  if (ns < 0) throw new Error("OPC UA discovery namespace unavailable");
  const id = "ns=" + ns + ";" + root.toString().replace(/^ns=\d+;/, "");
  const nodeClass = await session.read({ nodeId: id, attributeId: AttributeIds.NodeClass });
  if (
    !nodeClass.statusCode.isGood() ||
    nodeClass.value.value !== NodeClass.Object
  )
    throw new Error("Invalid OPC UA discovery root");
  const displayName = await session.read({ nodeId: id, attributeId: AttributeIds.DisplayName });
  const children = await discover(session, id, typed, displayName.value?.value?.text || id);
  const matched = new Map();
  for (const item of children) {
    if (!item.models.includes("publish") || !item.name.startsWith(rule.prefix)) continue;
    const { dataType, valueRank } = item.metadata;
    const matches = typed
      ? matchesDeclaredPoint(item.metadata, rule.valueType)
      : valueRank === -1 && types.some((type) => "i=" + type === dataType?.replace(/^ns=0;/, ""));
    if (!matches) continue;
    const identity = pointIdentity(body.sourceId, item);
    if (identity && (!approved || approved.has(identity.key)))
      matched.set(identity.key, { item, identity });
  }
  return [...matched.values()].map(({ item, identity }) => ({
    item, identity, resourceRef: "opcua:" + rule.root,
  }));
}

// Optional server limits use zero (or an absent capability node) for no advertised limit.
export async function operationLimit(session, nodeId, ceiling) {
  const value = await session.read({ nodeId, attributeId: AttributeIds.Value });
  const limit = value.statusCode.isGood() ? value.value.value : 0;
  return Number.isInteger(limit) && limit > 0 ? Math.min(limit, ceiling) : ceiling;
}

async function writeWatchEvent(response, payload) {
  const line = JSON.stringify(payload);
  if (Buffer.byteLength(line) > 1024 * 1024)
    throw new Error("OPC UA sample too large");
  await new Promise((resolve, reject) =>
    response.write(line + "\n", (err) => (err ? reject(err) : resolve())),
  );
}

async function emitDisconnectObservations(response, points, typed, message) {
  if (!response.headersSent || response.destroyed || response.writableEnded || !points.length) return;
  const disconnectTime = Date.now();
  for (const { item, identity, resourceRef } of points) {
    const meta = typed ? declaredPointMetadata(item) : null;
    if (typed && !meta) continue;
    try {
      await writeWatchEvent(response, {
        resourceRef,
        receivedAt: disconnectTime,
        data: {
          ...(identity && { recordId: identity.recordId }),
          nodeId: item.metadata.nodeId,
          namespaceUri: item.metadata.namespaceUri,
          folderPath: item.metadata.folderPath,
          sampleTime: disconnectTime,
          value: null,
          good: false,
          statusCode: "BadCommunicationError",
          statusMessage: message || "OPC UA connection lost",
          engineeringUnit: item.metadata.engineeringUnit,
          ...(meta && { ...meta, sample: {} }),
        },
      });
    } catch {
      break;
    }
  }
}

export async function pollPoints(session, body, response, signal, loadPoints, clientSignal) {
  const rule = body.discovery;
  const typed = body.pointSchema === true;
  const types = scalarTypes[rule?.valueType];
  const batchSize = await operationLimit(session, VariableIds.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead, 32);
  let points = [];
  let nextScan = 0;
  let nextSample = 0;
  let disconnectEmitted = false;
  const emitDisconnect = async (message) => {
    if (disconnectEmitted || clientSignal?.aborted) return;
    disconnectEmitted = true;
    await emitDisconnectObservations(response, points, typed, message);
  };
  try {
    while (!signal.aborted) {
      if (performance.now() >= nextScan) {
        points = await loadPoints();
        nextScan = rule ? performance.now() + rule.intervalMs : Infinity;
        if (!response.headersSent && !signal.aborted) {
          response.writeHead(200, {
            "Content-Type": "application/x-ndjson",
            "Cache-Control": "no-store",
            ...(body.pollOnce && { "X-Tier0-Poll-Once": "1" }),
            "X-Tier0-Watch-Ready": "1",
          });
          response.flushHeaders();
        }
      }
      if (performance.now() >= nextSample) {
        const cycleTime = Date.now();
        for (let i = 0; i < points.length && !signal.aborted; i += batchSize) {
          const batch = points.slice(i, i + batchSize);
          const values = await session.read(
            batch.map(({ item }) => ({
              nodeId: item.metadata.nodeId,
              attributeId: AttributeIds.Value,
            })),
          );
          if (values.length !== batch.length) throw new Error("Incomplete OPC UA Read response");
          for (const [index, value] of values.entries()) {
            if (signal.aborted) break;
            const { item, identity, resourceRef } = batch[index];
            const reading = acquisitionReading(item, value.value, typed || identity);
            const statusGood = value.statusCode.isGood();
            const rangeError = statusGood && reading.error;
            const sampleTime =
              body.method === "poll"
                ? cycleTime
                : (value.sourceTimestamp || value.serverTimestamp)?.getTime() ?? Date.now();
            if (!statusGood || rangeError) {
              const meta = typed ? declaredPointMetadata(item) : null;
              if (typed && !meta) continue;
              const data = {
                ...(identity && { recordId: identity.recordId }),
                nodeId: item.metadata.nodeId,
                namespaceUri: item.metadata.namespaceUri,
                folderPath: item.metadata.folderPath,
                sampleTime,
                value: rangeError ? null : (reading.value ?? null),
                good: false,
                statusCode: rangeError ? "BadOutOfRange" : value.statusCode.name,
                statusMessage: rangeError ? reading.error : value.statusCode.description,
                sourceTimestamp: value.sourceTimestamp,
                serverTimestamp: value.serverTimestamp,
                engineeringUnit: item.metadata.engineeringUnit,
                ...(meta && { ...meta, sample: {} }),
              };
              await writeWatchEvent(response, {
                resourceRef,
                data,
                receivedAt: Date.now(),
              });
              continue;
            }
            if (
              types && !typed && (value.value.arrayType !== VariantArrayType.Scalar ||
                !types.includes(value.value.dataType))
            )
              continue;
            const sample = typed ? declaredSample(item, value.value) : null;
            if (typed && !sample) continue;
            const data = {
              ...(identity && { recordId: identity.recordId }),
              nodeId: item.metadata.nodeId,
              namespaceUri: item.metadata.namespaceUri,
              folderPath: item.metadata.folderPath,
              sampleTime,
              value: reading.value,
              good: true,
              statusCode: value.statusCode.name,
              statusMessage: value.statusCode.description,
              sourceTimestamp: value.sourceTimestamp,
              serverTimestamp: value.serverTimestamp,
              engineeringUnit: item.metadata.engineeringUnit,
              ...sample,
            };
            await writeWatchEvent(response, {
              resourceRef,
              data,
              receivedAt: Date.now(),
            });
          }
        }
        if (body.pollOnce && !signal.aborted) {
          await writeWatchEvent(response, { roundComplete: true });
          return;
        }
        nextSample = performance.now() + body.definition.opcua.samplingIntervalMs;
      }
      if (signal.aborted) break;
      await delay(
        Math.max(1, Math.min(nextScan, nextSample) - performance.now()),
        undefined,
        { signal },
      );
    }
    if (signal.aborted && !clientSignal?.aborted) {
      await emitDisconnect("OPC UA connection lost");
    }
  } catch (error) {
    if (!clientSignal?.aborted) {
      await emitDisconnect(error?.message || "OPC UA read failed");
    }
    throw error;
  }
}
