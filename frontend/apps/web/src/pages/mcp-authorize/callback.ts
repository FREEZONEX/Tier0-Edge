function isLoopback(hostname: string) {
  return hostname === 'localhost' || hostname === '[::1]' || /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(hostname);
}

export async function deliverMcpCallback(redirectUri: string, expectedUri: string, localDesktop: boolean) {
  const redirect = new URL(redirectUri);
  const expected = new URL(expectedUri);
  if (redirect.origin !== expected.origin || redirect.pathname !== expected.pathname) {
    throw new Error('callback mismatch');
  }

  const { hostname, origin } = window.location;
  const local =
    localDesktop || redirect.hostname === hostname || (isLoopback(hostname) && isLoopback(redirect.hostname));
  if (redirect.protocol !== 'http:' || !local) {
    window.location.assign(redirect.href);
    return;
  }

  // Send one simple GET. Browsers reject cross-origin no-cors requests with manual redirects.
  try {
    const response = await fetch(redirect.href, {
      mode: 'cors',
      credentials: 'omit',
      redirect: 'manual',
      referrerPolicy: 'no-referrer',
      cache: 'no-store',
    });
    if (!response.ok && response.type !== 'opaqueredirect') throw new Error('callback failed');
  } catch (error) {
    // A CLI can accept the result without CORS headers. A cross-origin TypeError cannot
    // distinguish that from a network failure. Let the client confirm, never resend.
    if (!(error instanceof TypeError) || redirect.origin === origin) throw error;
  }
}
