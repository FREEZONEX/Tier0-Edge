import type { SourceDocument } from '@/apis/core-api/source-stream';
import type { SourceCredentialsDraft } from './source-credentials';

// OAuth 沿用既有协议合同，只切换认证配置，保留 HTTP 连接草稿。
export function withHTTPAuthentication(
  document: SourceDocument,
  kind: SourceCredentialsDraft['kind'],
  oauth?: NonNullable<SourceDocument['http']>['oauth']
): SourceDocument {
  const next = { ...document };
  delete next.credentialRef;
  const http = { ...document.http };
  delete http.oauth;
  delete http.authentication;
  return {
    ...next,
    protocol: kind === 'oauth2' ? 'oauth2' : 'http-api',
    http: kind === 'oauth2' ? { ...http, oauth } : { ...http, authentication: kind },
  };
}
