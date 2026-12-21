import assert from "node:assert/strict";
import test from "node:test";
import { connectionErrorDetail, errorDetail } from "../diagnostics.mjs";

test("preserves native and previously unknown errors without mappings", () => {
  const original = Object.assign(new Error("server rejected node ns=1;s=Temperature"), { code: "BadFutureDriverStatus" });
  assert.deepEqual(errorDetail(original), { code: "BadFutureDriverStatus", message: original.message });
  const session = Object.assign(new Error("The server rejected this user identity"), { statusCode: { name: "BadIdentityTokenRejected" } });
  assert.deepEqual(errorDetail(session), { code: "BadIdentityTokenRejected", message: session.message });
  const wire = Object.assign(new Error("session request failed"), { response: { responseHeader: { serviceResult: { name: "BadUnexpectedError" } } } });
  assert.equal(errorDetail(wire).code, "BadUnexpectedError");
  assert.equal(errorDetail({ statusCode: "BadNewDriverStatus", message: "native detail" }).code, "BadNewDriverStatus");
  assert.deepEqual(errorDetail(Object.assign(new Error("driver error"), { code: 42 })), { code: "42", message: "driver error" });
  assert.deepEqual(errorDetail(new Error("query SELECT * FROM missing_table")), { code: "Error", message: "query SELECT * FROM missing_table" });
  assert.deepEqual(errorDetail("device failure"), { message: "device failure" });
});

test("classifies only exact node-opcua handshake failures", () => {
  const untrusted = new Error("server Certificate verification failed with err BadCertificateUntrusted (0x801a0000)");
  assert.equal(connectionErrorDetail(untrusted, "connect", true).code, "BadCertificateUntrusted");
  assert.equal(connectionErrorDetail(untrusted, "session", true).code, "Error");
  assert.equal(connectionErrorDetail(new Error(`${untrusted.message}: device-supplied suffix`), "connect", true).code, "Error");
  const noAnonymous = new Error("Cannot find ANONYMOUS user token policy in end point description");
  assert.equal(connectionErrorDetail(noAnonymous, "session", true).code, "OPCUA_ANONYMOUS_TOKEN_UNAVAILABLE");
  assert.equal(connectionErrorDetail(noAnonymous, "session", false).code, "Error");
});

test("recovers the native code only from node-opcua's connect error wrappers", () => {
  const wrapped = (inner) => new Error(`The connection may have been rejected by server,\n Err = (${inner})`);
  for (const code of ["ENOTFOUND", "EAI_AGAIN"]) {
    const error = wrapped(`getaddrinfo ${code} device.invalid`);
    assert.deepEqual(errorDetail(error), { code, message: error.message });
  }
  assert.equal(errorDetail(wrapped("ECONNRESET")).code, "ECONNRESET");
  assert.equal(errorDetail(Object.assign(wrapped("ECONNRESET"), { code: "NativeDriverCode" })).code, "NativeDriverCode");
  assert.equal(errorDetail(wrapped("peer said connect ECONNREFUSED")).code, "Error");
  assert.equal(errorDetail(new Error("query result: BadCertificateUntrusted ECONNREFUSED")).code, "Error");
  assert.equal(errorDetail(new Error("server Certificate verification failed with err BadCertificateUntrusted (0x00000000)")).code, "Error");
  assert.equal(errorDetail(wrapped(`getaddrinfo ENOTFOUND ${"x".repeat(5000)}`)).code, "Error");
});
