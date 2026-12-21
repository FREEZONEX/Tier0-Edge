import assert from "node:assert/strict";
import { test } from "node:test";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import {
  OPCUAServer,
  Variant,
  DataType,
  MessageSecurityMode,
  SecurityPolicy,
} from "node-opcua";
import { createServer } from "../server.mjs";

test(
  "a running Stream discovers new variables and keeps approvals, type and folder boundaries",
  { timeout: process.env.TEST_OPCUA_LARGE_DIRECTORY ? 240000 : 45000 },
  async (t) => {
    const directory = await mkdtemp(join(tmpdir(), "tier0-watch-rule-"));
    const ua = new OPCUAServer({
      port: 0,
      serverCapabilities: {operationLimits: {maxNodesPerRead: 24, maxNodesPerBrowse: 4}},
      securityModes: [MessageSecurityMode.None],
      securityPolicies: [SecurityPolicy.None],
    });
    await ua.initialize();
    const space = ua.engine.addressSpace;
    const ns = space.registerNamespace("urn:tier0:test:points");
    const root = ns.addObject({
      organizedBy: space.rootFolder.objects,
      browseName: "Line",
      nodeId: "ns=" + ns.index + ";s=Line",
    });
    const add = (name, dataType = "Double", parent = root) =>
      ns.addVariable({
        organizedBy: parent,
        browseName: name,
        nodeId: "ns=" + ns.index + ";s=" + name,
        dataType,
        minimumSamplingInterval: 100,
        value: {
          get: () =>
            new Variant({
              dataType: DataType[dataType],
              value: dataType === "String" ? "text" : 21.5,
            }),
        },
      });
    const large = process.env.TEST_OPCUA_LARGE_DIRECTORY === "1";
    const folder = ns.addObject({organizedBy: root, browseName: "Machine"});
    if (large) {
      for (let i = 0; i < 10000; i++) add("Channel" + i, "Double", folder);
    }
    add("Temp1");
    add("TempText", "String");
    add("Pressure");
    add("TempOutside", "Double", space.rootFolder.objects);
    await ua.start();
    const runtime = createServer({ pkiRoot: directory });
    await new Promise((resolve) => runtime.listen(0, "127.0.0.1", resolve));
    const requests = [];
    t.after(async () => {
      requests.forEach((c) => c.abort());
      await runtime.closeClients();
      runtime.closeAllConnections();
      await new Promise((resolve) => runtime.close(resolve));
      await ua.shutdown(0);
      await rm(directory, { recursive: true, force: true });
    });
    async function startRule(approved, method, fixedIds, largeRule = false, recursive = false, exactType) {
      const ctrl = new AbortController();
      requests.push(ctrl);
      const body = {
        sourceId: 52,
        configRevision: 1,
        definition: {
          name: "Line",
          protocol: "opcua",
          endpoint: ua.getEndpointUrl(),
          opcua: {
            securityMode: "None",
            securityPolicy: "None",
            nodeIds: [root.nodeId.toString()],
            samplingIntervalMs: 100,
          },
        },
        discovery: {
          root: root.nodeId.toString(),
          namespaceUri: ns.namespaceUri,
          prefix: largeRule ? "Channel" : "Temp",
          recursive: largeRule || recursive,
          valueType: "number",
          intervalMs: largeRule ? 5000 : 1000,
          autoInclude: approved === null,
          approved,
        },
      };
      if (exactType) {
        body.pointSchema = true;
        body.discovery.valueType = exactType;
      }
      if (method) body.method = method;
      if (largeRule) {
        body.pointSchema = true;
        body.discovery.valueType = "declared";
        body.definition.opcua.samplingIntervalMs = 1000;
      }
      if (fixedIds) {
        delete body.discovery;
        body.definition.opcua.nodeIds = fixedIds;
        body.pointIdentity = true;
        body.pointSchema = true;
        body.namespaceUris = { [ns.index]: ns.namespaceUri };
      }
      const res = await fetch(
        "http://127.0.0.1:" + runtime.address().port + "/watch",
        { method: "POST", signal: ctrl.signal, body: JSON.stringify(body) },
      );
      if (!res.headers.get("x-tier0-watch-ready"))
        assert.fail(await res.text());
      const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
      const events = [];
      let pending = "";
      let failure;
      const finished = (async () => {
        for (;;) {
          const { value, done } = await reader.read();
          if (done) return;
          pending += value;
          const lines = pending.split("\n");
          pending = lines.pop();
          for (const line of lines) {
            const event = JSON.parse(line);
            if (event.error) throw Error(event.error);
            events.push(event);
          }
        }
      })().catch((err) => {
        if (!ctrl.signal.aborted) failure = err;
      });
      return {
        events,
        check: () => {
          if (failure) throw failure;
        },
        stop: async () => {
          ctrl.abort();
          await finished;
        },
      };
    }
    if (large) {
      for (const method of ["subscribe", "poll"]) {
        const stream = await startRule(null, method, null, true);
        const ids = new Set();
        let cursor = 0;
        const collect = async (count) => {
          const deadline = Date.now() + 90000;
          while (Date.now() < deadline && ids.size < count) {
            stream.check();
            for (; cursor < stream.events.length; cursor++) {
              const e = stream.events[cursor];
              assert.equal(e.resourceRef, "opcua:" + root.nodeId);
              assert.equal(e.data.value, 21.5);
              ids.add(e.data.nodeId);
            }
            if (ids.size < count) await delay(50);
          }
          assert.equal(ids.size, count);
        };
        const expected = method === "subscribe" ? 10000 : 10001;
        await collect(expected);
        // The editor may preview the same large directory while the Stream is running.
        const preview = await fetch("http://127.0.0.1:" + runtime.address().port + "/discover", {
          method: "POST", body: JSON.stringify({sourceId: 52, configRevision: 1,
            definition: {name: "Line", protocol: "opcua", endpoint: ua.getEndpointUrl(),
              opcua: {securityMode: "None", securityPolicy: "None", nodeIds: [], samplingIntervalMs: 1000}},
            parent: "opcua:" + folder.nodeId}),
        });
        assert.equal((await preview.json()).error, "SourceStream.opcuaFolderLimit");
        add("ChannelNew" + method, "Double", folder);
        await collect(expected + 1);
        assert.ok(ids.has("ns=" + ns.index + ";s=ChannelNew" + method));
        await stream.stop();
      }
      return;
    }
    add("TempFloat", "Float");
    for (const method of ["poll", "subscribe"]) {
      const exact = await startRule(null, method, null, false, false, "i=10");
      for (let i = 0; i < 100 && !exact.events.length; i++) {
        exact.check();
        await delay(50);
      }
      assert.deepEqual(new Set(exact.events.map(e => e.data.nodeId)), new Set(["ns=" + ns.index + ";s=TempFloat"]));
      await exact.stop();
    }
    const all = await startRule(null);
    const approved = await startRule([
      JSON.stringify([ns.namespaceUri, "s=Temp1"]),
    ]);
    const changes = await startRule(null, "subscribe", null, false, true);
    const subtree = await startRule(null, "poll", null, false, true);
    add("TempNested", "Double", folder);
    const fixedIds = Array.from({length: 33}, (_, i) => add("Fixed" + i).nodeId.toString());
    const polled = await startRule(null, "poll", fixedIds);
    add("Temp2");
    const waitFor = async (predicate) => {
      for (let i = 0; i < 120; i++) {
        all.check();
        approved.check();
        if (predicate()) return;
        await delay(50);
      }
      assert.fail(
        "missing expected data change: " + JSON.stringify(all.events.slice(-2)),
      );
    };
    await waitFor(
      () =>
        all.events.some((e) => e.data.nodeId.endsWith("s=Temp2")) &&
        approved.events.length >= 4,
    );
    assert.deepEqual(
      new Set(all.events.map((e) => e.data.nodeId.split(";").pop())),
      new Set(["s=Temp1", "s=Temp2", "s=TempFloat"]),
    );
    assert.deepEqual(
      new Set(approved.events.map((e) => e.data.nodeId.split(";").pop())),
      new Set(["s=Temp1"]),
    );
    const measured = all.events.find((e) => e.data.nodeId.endsWith("s=Temp1"));
    assert.equal(measured.resourceRef, "opcua:" + root.nodeId);
    assert.equal(measured.data.recordId, approved.events[0].data.recordId);
    assert.equal(measured.data.value, 21.5);
    await waitFor(() => changes.events.some((e) => e.data.nodeId.endsWith("s=Temp2")) &&
      fixedIds.every((id) => polled.events.filter((e) => e.data.nodeId === id).length >= 2));
    for (const stream of [changes, subtree]) {
      await waitFor(() => stream.events.some(e => e.data.nodeId.endsWith("s=TempNested")));
      const nested = stream.events.find(e => e.data.nodeId.endsWith("s=TempNested"));
      assert.deepEqual(nested.data.folderPath, [
        { id: root.nodeId.toString(), name: "Line", namespaceUri: ns.namespaceUri },
        { id: folder.nodeId.toString(), name: "Machine", namespaceUri: ns.namespaceUri },
      ]);
    }
    assert.equal(polled.events[0].data.folderPath, undefined);
    const initial = changes.events.filter((e) => e.data.nodeId.endsWith("s=Temp1"));
    assert.equal(initial.length, 1, "rediscovery must not resubscribe unchanged points");
    assert.equal(initial[0].resourceRef, "opcua:" + root.nodeId);
    const repeated = polled.events.filter((e) => e.data.nodeId === fixedIds.at(-1));
    assert.equal(repeated[0].resourceRef, "opcua:" + fixedIds.at(-1));
    assert.equal(repeated[0].data.recordId, repeated[1].data.recordId);
    assert.deepEqual(repeated[0].data.sample, {value: 21.5});
    assert.ok(repeated[1].data.sampleTime > repeated[0].data.sampleTime);
    await polled.stop();
    await changes.stop();
    await approved.stop();
    await all.stop();
  },
);
