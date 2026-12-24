import { createHash } from "node:crypto";
import { constants } from "node:fs";
import { open } from "node:fs/promises";
import http from "node:http";
import https from "node:https";
import { pipeline } from "node:stream/promises";

const maxBytes = 512 * 1024 * 1024;
const uploadURL = /^https?:\/\/(?:localhost|127\.0\.0\.1|\[::1\])(?::[1-9]\d{0,4})?\/mcp\/app-upload$/;
class InputError extends Error {}

function parseTarget(raw) {
  // Match the raw string first: URL normalizes alternate IP spellings and dot segments.
  if (!uploadURL.test(raw) || !URL.canParse(raw)) {
    throw new InputError("Expected an exact loopback URL ending in /mcp/app-upload.");
  }
  return new URL(raw);
}

// Use the configured MCP endpoint, never an upload URL from a package or tool response.
function fromEndpoint(raw) {
  const url = URL.canParse(raw) && new URL(raw);
  const match = /^https?:\/\/[^/]+((?:\/[A-Za-z0-9._~-]+)*\/mcp)$/.exec(raw);
  if (!url || !match || url.username || url.password ||
      /[\s\\?#@]/.test(raw) || match[1] !== url.pathname) {
    throw new InputError("Expected the configured HTTP(S) MCP endpoint ending in /mcp.");
  }
  url.pathname += "/app-upload";
  return url;
}

async function readTicket() {
  if (process.stdin.isTTY) {
    throw new InputError("Pipe the single-use upload ticket through standard input.");
  }
  let value = "";
  for await (const chunk of process.stdin) {
    value += chunk.toString("latin1");
    if (value.length > 71) throw new InputError("Invalid upload ticket.");
  }
  const ticket = value.replace(/\r?\n$/, "");
  if (!/^mcap_[0-9a-f]{64}$/.test(ticket)) throw new InputError("Invalid upload ticket.");
  return ticket;
}

async function upload(url, ticket, stream, sizeBytes) {
  const transport = url.protocol === "https:" ? https : http;
  const request = transport.request(url, {
    method: "POST",
    agent: false,
    rejectUnauthorized: true,
    // Preserve localhost as HTTP Host and TLS identity without consulting DNS.
    ...(url.hostname === "localhost" && {
      family: 4,
      lookup: (_host, _options, done) => done(null, "127.0.0.1", 4),
    }),
    headers: {
      Authorization: "Bearer " + ticket,
      "Content-Type": "application/zip",
      "Content-Length": sizeBytes,
    },
    signal: AbortSignal.timeout(300_000),
  });
  const accepted = new Promise((resolve, reject) => {
    request.once("error", reject);
    request.once("response", (response) => {
      response.destroy();
      if (response.statusCode === 204 && request.writableFinished) resolve();
      else reject(new InputError("Upload was not acknowledged by Edge."));
    });
  });
  try {
    await Promise.all([accepted, pipeline(stream, request)]);
  } finally {
    request.destroy();
  }
}

async function main(args) {
  const [path, flag, target] = args;
  if (!/\.zip$/i.test(path) || !(args.length === 1 || (args.length === 3 && (flag === "--url" || flag === "--mcp-url")))) {
    throw new InputError("Usage: node scripts/mcp-app-upload.mjs ./app.zip [--mcp-url <configured MCP endpoint> | --url <loopback URL>]");
  }
  const url = target === undefined ? null : flag === "--mcp-url" ? fromEndpoint(target) : parseTarget(target);
  const file = await open(path, constants.O_RDONLY | constants.O_NONBLOCK);
  try {
    const info = await file.stat();
    const sizeBytes = info.size;
    if (!info.isFile() || sizeBytes < 1 || sizeBytes > maxBytes) {
      throw new InputError("Expected a nonempty ZIP file of at most 512 MiB.");
    }
    const ticket = url && await readTicket();
    const hash = createHash("sha256");
    const stream = file.createReadStream({ autoClose: false, end: sizeBytes - 1 });
    if (url) {
      stream.on("data", (chunk) => hash.update(chunk));
      await upload(url, ticket, stream, sizeBytes);
    } else {
      for await (const chunk of stream) hash.update(chunk);
    }
    if (stream.bytesRead !== sizeBytes) throw new InputError("ZIP size changed during transfer.");
    const sha256 = hash.digest("hex");
    console.log(JSON.stringify(url ? { uploaded: true, sha256, sizeBytes } : { sizeBytes, sha256 }));
  } finally {
    await file.close();
  }
}

main(process.argv.slice(2)).catch((error) => {
  // Never include request details, the ticket, or server responses in output.
  console.error(error instanceof InputError ? error.message : "Could not read or upload the ZIP file.");
  process.exitCode = 1;
});
