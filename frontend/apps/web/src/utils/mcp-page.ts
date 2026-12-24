// The gateway supplies this only on the OAuth consent page and its login page.
// Never derive a credential-bearing API base from a user-provided redirect.
export function mcpPagePrefix(pathname: string, prefix: string) {
  if (!/^(\/[A-Za-z0-9._~-]+)+$/.test(prefix) || prefix.split('/').some((part) => part === '.' || part === '..')) {
    return '';
  }
  return pathname === prefix + '/mcp-authorize' || pathname === prefix + '/tier0-login' ? prefix : '';
}

export const mcpPrefix =
  typeof document === 'undefined'
    ? ''
    : mcpPagePrefix(
        window.location.pathname,
        document.querySelector<HTMLMetaElement>('meta[name="tier0-mcp-prefix"]')?.content || ''
      );

// Only normalize the two paths that the gateway mounts for browser OAuth.
export function mcpRoutePath(pathname: string, prefix = mcpPrefix) {
  return pathname.slice(mcpPagePrefix(pathname, prefix).length);
}
