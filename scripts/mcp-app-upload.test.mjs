import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { once } from "node:events";
import { mkdtemp, rm, truncate, writeFile } from "node:fs/promises";
import http from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const script = fileURLToPath(new URL("./mcp-app-upload.mjs", import.meta.url));
const ticket = "mcap_" + randomBytes(32).toString("hex");
const bytes = Buffer.concat([Buffer.from("PK\x03\x04"), randomBytes(300_000)]);
const digest = { sizeBytes: bytes.length, sha256: createHash("sha256").update(bytes).digest("hex") };

async function fixture(t) {
  const dir = await mkdtemp(join(tmpdir(), "edge-app-upload-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const file = join(dir, "app.zip");
  await writeFile(file, bytes);
  return file;
}

async function run(args, input = "") {
  const child = spawn(process.execPath, [script, ...args], { timeout: 10_000 });
  let out = "";
  let err = "";
  child.stdout.on("data", (chunk) => { out += chunk; });
  child.stderr.on("data", (chunk) => { err += chunk; });
  child.stdin.end(input);
  const [code, signal] = await once(child, "close");
  assert.equal(signal, null);
  assert.ok(!out.includes(ticket) && !err.includes(ticket), "ticket leaked");
  return { code, out, err };
}

async function listen(t, address, status = 204) {
  const requests = [];
  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    requests.push({
      method: req.method, path: req.url, body: Buffer.concat(chunks),
      authorized: req.headers.authorization === "Bearer " + ticket,
      cookie: req.headers.cookie, length: req.headers["content-length"],
      type: req.headers["content-type"], encoding: req.headers["transfer-encoding"],
    });
    res.writeHead(status, { Location: "/must-not-follow" });
    res.end(status === 204 ? undefined : "untrusted-body " + ticket);
  });
  server.listen(0, address);
  await once(server, "listening");
  t.after(() => server.close());
  return { requests, port: server.address().port };
}

test("metadata mode hashes raw bytes without needing a ticket", async (t) => {
  const result = await run([await fixture(t)]);
  assert.equal(result.code, 0);
  assert.equal(result.err, "");
  assert.deepEqual(JSON.parse(result.out), digest);
});

for (const host of ["127.0.0.1", "localhost", "[::1]"]) {
  test("streams the original ZIP to " + host + " and accepts only 204", async (t) => {
    const file = await fixture(t);
    const { requests, port } = await listen(t, host === "[::1]" ? "::1" : "127.0.0.1");
    const url = "http://" + host + ":" + port + "/mcp/app-upload";
    const result = await run([file, "--url", url], ticket + "\r\n");
    assert.equal(result.code, 0, result.err);
    assert.equal(result.err, "");
    assert.deepEqual(JSON.parse(result.out), { uploaded: true, ...digest });
    assert.deepEqual(requests, [{
      method: "POST", path: "/mcp/app-upload", body: bytes, authorized: true,
      cookie: undefined, length: String(bytes.length), type: "application/zip", encoding: undefined,
    }]);
  });
}

test("does not follow redirects or print response bodies", async (t) => {
  const file = await fixture(t);
  for (const status of [200, 302, 307, 403, 500]) {
    const { requests, port } = await listen(t, "127.0.0.1", status);
    const result = await run([file, "--url", "http://127.0.0.1:" + port + "/mcp/app-upload"], ticket);
    assert.notEqual(result.code, 0);
    assert.equal(result.out, "");
    assert.ok(!result.err.includes("untrusted-body"));
    assert.equal(requests.length, 1);
  }
});

test("rejects ambiguous targets before connecting and never accepts a ticket argument", async (t) => {
  const file = await fixture(t);
  const { requests, port } = await listen(t, "127.0.0.1");
  const url = "http://127.0.0.1:" + port + "/mcp/app-upload";
  for (const target of [
    url.replace("127.0.0.1", "127.1"), url.replace("127.0.0.1", "2130706433"),
    url.replace("127.0.0.1", "localhost@127.0.0.1"), url.replace("127.0.0.1", "[::ffff:127.0.0.1]"),
    url.replace("127.0.0.1", "example.invalid"), url.replace("http:", "ftp:"),
    url.replace("/mcp/", "/other/../mcp/"), url + "/", url + "?", url + "#",
    url + "?ticket=" + ticket, url.replace("/mcp/", "/MCP/"),
  ]) {
    const result = await run([file, "--url", target], ticket + "\n");
    assert.notEqual(result.code, 0);
    assert.match(result.err, /loopback/);
  }
  assert.notEqual((await run([file, "--url", url, ticket])).code, 0);
  for (const value of ["", "Bearer " + ticket, ticket.toUpperCase(), ticket + "\nextra", ticket.slice(1)]) {
    const result = await run([file, "--url", url], value);
    assert.notEqual(result.code, 0);
    assert.equal(result.out, "");
    assert.match(result.err, /ticket/);
  }
  assert.equal(requests.length, 0);
});

test("rejects missing, empty, and oversized files", async (t) => {
  const path = await fixture(t);
  assert.notEqual((await run([path + ".missing.zip"])).code, 0);
  for (const size of [0, 512 * 1024 * 1024 + 1]) {
    await truncate(path, size);
    const result = await run([path]);
    assert.notEqual(result.code, 0);
    assert.match(result.err, /512 MiB/);
  }
});

test("the configured MCP endpoint determines the upload scheme, host, port and proxy prefix", async (t) => {
  const file = await fixture(t);
  const { requests, port } = await listen(t, "127.0.0.1");
  const base = "http://127.0.0.1:" + port;
  const endpoint = base + "/site-1/mcp";
  const result = await run([file, "--mcp-url", endpoint], ticket);
  assert.equal(result.code, 0);
  assert.equal(requests[0].path, "/site-1/mcp/app-upload");
  assert.equal(requests[0].authorized, true);
  assert.notEqual((await run([file, "--mcp-url", endpoint.replace("http:", "https:")], ticket)).code, 0);
  for (const target of [
    endpoint + "/app-upload", endpoint + "?query", endpoint + "#", base + "/x/../mcp",
    base + "/%2e/mcp", endpoint.replace("http:", "file:"), endpoint.replace("//", "//user@"),
  ]) {
    const bad = await run([file, "--mcp-url", target], ticket);
    assert.notEqual(bad.code, 0);
    assert.match(bad.err, /endpoint/);
  }
  assert.equal(requests.length, 1);
});
