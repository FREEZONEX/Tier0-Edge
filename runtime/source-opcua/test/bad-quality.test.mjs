import assert from "node:assert/strict";
import { test } from "node:test";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import {
  DataType,
  DataValue,
  MessageSecurityMode,
  OPCUAServer,
  SecurityPolicy,
  StatusCodes,
  Variant,
} from "node-opcua";
import { createServer } from "../server.mjs";

test(
  "typed watch emits bad quality, uncertain quality, non-finite floats and disconnect status in subscribe and poll modes",
  { timeout: 45000 },
  async (t) => {
    const directory = await mkdtemp(join(tmpdir(), "tier0-bad-quality-"));
    const ua = new OPCUAServer({
      port: 0,
      hostname: "localhost",
      securityModes: [MessageSecurityMode.None],
      securityPolicies: [SecurityPolicy.None],
    });
    await ua.initialize();
    const space = ua.engine.addressSpace;
    const ns = space.registerNamespace("urn:tier0:test:quality");
    const root = ns.addObject({
      organizedBy: space.rootFolder.objects,
      browseName: "Line",
      nodeId: `ns=${ns.index};s=Line`,
    });

    let sensorStatus = StatusCodes.BadSensorFailure;
    let sensorVal = 99.9;
    const badNode = ns.addVariable({
      organizedBy: root,
      browseName: "Sensor",
      nodeId: `ns=${ns.index};s=Sensor`,
      dataType: "Double",
      minimumSamplingInterval: 100,
      value: {
        timestamped_get: () =>
          new DataValue({
            value: new Variant({ dataType: DataType.Double, value: sensorVal }),
            statusCode: sensorStatus,
            sourceTimestamp: new Date(),
          }),
      },
    });
    const uncertainNode = ns.addVariable({
      organizedBy: root,
      browseName: "UncertainTemp",
      nodeId: `ns=${ns.index};s=UncertainTemp`,
      dataType: "Double",
      minimumSamplingInterval: 100,
      value: {
        timestamped_get: () =>
          new DataValue({
            value: new Variant({ dataType: DataType.Double, value: 18.2 }),
            statusCode: StatusCodes.UncertainLastUsableValue,
            sourceTimestamp: new Date(),
          }),
      },
    });
    const nanNode = ns.addVariable({
      organizedBy: root,
      browseName: "NaNTemp",
      nodeId: `ns=${ns.index};s=NaNTemp`,
      dataType: "Double",
      minimumSamplingInterval: 100,
      value: {
        timestamped_get: () =>
          new DataValue({
            value: new Variant({ dataType: DataType.Double, value: Number.NaN }),
            statusCode: StatusCodes.Good,
            sourceTimestamp: new Date(),
          }),
      },
    });

    await ua.start();
    const runtime = createServer({ pkiRoot: directory });
    await new Promise((resolve) => runtime.listen(0, "127.0.0.1", resolve));
    const controllers = [];
    let uaClosed = false;
    t.after(async () => {
      controllers.forEach((c) => c.abort());
      await runtime.closeClients();
      runtime.closeAllConnections();
      await new Promise((resolve) => runtime.close(resolve));
      if (!uaClosed) await ua.shutdown(0);
      await rm(directory, { recursive: true, force: true });
    });

    const nodeIds = [badNode.nodeId.toString(), uncertainNode.nodeId.toString(), nanNode.nodeId.toString()];
    let nextSourceId = 77;

    async function openWatch(method) {
      const ctrl = new AbortController();
      controllers.push(ctrl);
      const body = {
        sourceId: nextSourceId++,
        configRevision: 1,
        method,
        pointIdentity: true,
        pointSchema: true,
        namespaceUris: { [ns.index]: ns.namespaceUri },
        definition: {
          name: "QualityLine",
          protocol: "opcua",
          endpoint: ua.getEndpointUrl(),
          opcua: {
            securityMode: "None",
            securityPolicy: "None",
            nodeIds,
            samplingIntervalMs: 100,
          },
        },
      };
      const res = await fetch(`http://127.0.0.1:${runtime.address().port}/watch`, {
        method: "POST",
        signal: ctrl.signal,
        body: JSON.stringify(body),
      });
      if (!res.headers.get("x-tier0-watch-ready")) assert.fail(await res.text());
      const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
      const events = [];
      let pending = "";
      const finished = (async () => {
        for (;;) {
          const { value, done } = await reader.read();
          if (done) return;
          pending += value;
          const lines = pending.split("\n");
          pending = lines.pop();
          for (const line of lines) {
            if (!line.trim()) continue;
            const event = JSON.parse(line);
            if (event.error) return;
            events.push(event);
          }
        }
      })().catch(() => {});
      return {
        events,
        stop: async () => {
          ctrl.abort();
          await finished;
        },
      };
    }

    for (const method of ["subscribe", "poll"]) {
      sensorStatus = StatusCodes.BadSensorFailure;
      sensorVal = 99.9;
      const stream = await openWatch(method);
      const waitFor = async (predicate) => {
        const deadline = Date.now() + 10000;
        while (Date.now() < deadline) {
          if (predicate()) return;
          await delay(40);
        }
        assert.fail(`timeout in ${method}, got: ${JSON.stringify(stream.events.slice(-5))}`);
      };

      await waitFor(() =>
        nodeIds.every((id) => stream.events.some((e) => e.data.nodeId === id)),
      );
      const badEvt = stream.events.find((e) => e.data.nodeId === badNode.nodeId.toString());
      assert.equal(badEvt.data.good, false);
      assert.equal(badEvt.data.statusCode, "BadSensorFailure");
      assert.deepEqual(badEvt.data.sample, {});
      assert.equal(badEvt.data.sampleSchema.properties.value.type, "number");
      assert.equal(badEvt.data.name, "Sensor");

      const uncEvt = stream.events.find((e) => e.data.nodeId === uncertainNode.nodeId.toString());
      assert.equal(uncEvt.data.good, false);
      assert.equal(uncEvt.data.statusCode, "UncertainLastUsableValue");
      assert.deepEqual(uncEvt.data.sample, {});
      assert.equal(uncEvt.data.sampleSchema.properties.value.type, "number");

      const nanEvt = stream.events.find((e) => e.data.nodeId === nanNode.nodeId.toString());
      assert.equal(nanEvt.data.good, false);
      assert.equal(nanEvt.data.statusCode, "BadOutOfRange");
      assert.equal(nanEvt.data.value, null);
      assert.deepEqual(nanEvt.data.sample, {});
      assert.equal(nanEvt.data.sampleSchema.properties.value.type, "number");

      // Recover sensor back to Good
      sensorStatus = StatusCodes.Good;
      sensorVal = 24.5;
      await waitFor(() =>
        stream.events.some((e) => e.data.nodeId === badNode.nodeId.toString() && e.data.good === true),
      );
      const recovered = stream.events.find(
        (e) => e.data.nodeId === badNode.nodeId.toString() && e.data.good === true,
      );
      assert.equal(recovered.data.statusCode, "Good");
      assert.deepEqual(recovered.data.sample, { value: 24.5 });

      await stream.stop();
    }

    // Verify disconnect emits BadCommunicationError in poll mode
    const pollStream = await openWatch("poll");
    const deadline = Date.now() + 10000;
    while (Date.now() < deadline && pollStream.events.length === 0) await delay(40);
    assert.ok(pollStream.events.length > 0);
    uaClosed = true;
    await ua.shutdown(0);
    const disconnectDeadline = Date.now() + 10000;
    while (
      Date.now() < disconnectDeadline &&
      !pollStream.events.some((e) => e.data.statusCode === "BadCommunicationError")
    ) {
      await delay(50);
    }
    const disc = pollStream.events.find((e) => e.data.statusCode === "BadCommunicationError");
    assert.ok(disc, "expected BadCommunicationError observation on server shutdown");
    assert.equal(disc.data.good, false);
    assert.deepEqual(disc.data.sample, {});
    assert.equal(disc.data.value, null);
    await pollStream.stop();
  },
);
