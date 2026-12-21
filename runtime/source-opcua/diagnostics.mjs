import { StatusCodes } from "node-opcua";

// node-opcua drops the structured status in these specific connect() errors.
function wrappedConnectionCode(message) {
  if (message.length > 4096) return undefined;
  const certificate = /^server Certificate verification failed with err (Bad[A-Za-z]{1,48}) \(0x([0-9a-f]{8})\)$/.exec(message);
  if (certificate && StatusCodes[certificate[1]]?.value === Number.parseInt(certificate[2], 16)) return certificate[1];

  if (message.startsWith("The connection cannot be established with server ") ||
      message.startsWith("The connection may have been rejected by server,\n")) {
    return /\n ?Err = \((?:(?:connect|getaddrinfo) )?(ECONNREFUSED|ECONNRESET|ETIMEDOUT|EHOSTUNREACH|ENETUNREACH|ENOTFOUND|EAI_AGAIN)(?: [^()\r\n]+)?\)$/.exec(message)?.[1];
  }
}

export function errorDetail(error, recoverConnectionCode = true) {
  const status = error?.statusCode ?? error?.response?.responseHeader?.serviceResult;
  const message = typeof error?.message === "string" ? error.message : String(error);
  const code = status?.name ?? (typeof status === "string" || typeof status === "number" ? status : undefined) ?? error?.code ??
    (recoverConnectionCode && error instanceof Error ? wrappedConnectionCode(message) : undefined) ?? error?.name;
  return {
    ...(typeof code === "string" || typeof code === "number" ? { code: String(code) } : {}),
    message,
  };
}

// Recover wrapped transport codes only during connect. Session diagnostics
// keep structured status codes and recognize the exact anonymous-policy error.
export function connectionErrorDetail(error, phase, anonymousAttempt) {
  const detail = errorDetail(error, phase === "connect");
  if (detail.code === "Error" && phase === "session" && anonymousAttempt &&
      detail.message === "Cannot find ANONYMOUS user token policy in end point description") {
    return { ...detail, code: "OPCUA_ANONYMOUS_TOKEN_UNAVAILABLE" };
  }
  return detail;
}

export function failure(code = "SourceStream.protocolFailed", cause) {
  return Object.assign(new Error(code, { cause }), { code, ...(cause ? { diagnostic: errorDetail(cause) } : {}) });
}
