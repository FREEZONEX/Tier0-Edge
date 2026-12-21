import { useEffect, useState } from 'react';
import { useSearchParams } from 'react-router';
import { Alert, Avatar, Button, Checkbox, Select, Spin, Tag } from 'antd';
import { ChevronRight, User } from 'lucide-react';
import logo from '@/assets/custom-nav/logo-edge-light.svg';
import darkLogo from '@/assets/custom-nav/logo-edge-dark.svg';
import HelpTooltip from '@/components/help-tooltip';
import { getMcpOAuthRequest, decideMcpOAuth, type McpOAuthRequest } from '@/apis/core-api/mcp';
import { LOGIN_URL } from '@/common-types/constans';
import { isLocalEdgeDesktop } from '@/utils/product-edition';
import { useBaseStore } from '@/stores/base';
import { hasSession } from '@/utils/auth';
import { useTranslate } from '@/hooks';
import {
  MCP_APP_DEPLOY_SCOPE,
  MCP_APP_ROLES_SCOPE,
  MCP_MQTT_MANAGE_SCOPE,
  mcpCanRequestAppDeploy,
  mcpCanRequestMQTT,
  mcpPresetScopes,
  type McpAccessPreset,
} from '@/utils/mcp-scopes';
import styles from './index.module.scss';

export default function McpAuthorizePage() {
  const [params] = useSearchParams();
  const requestId = params.get('requestId') || '';
  return <ConsentForm key={requestId} requestId={requestId} />;
}

function ConsentForm({ requestId }: { requestId: string }) {
  const t = useTranslate('MCPOAuth');
  const localDesktop = useBaseStore((state) => isLocalEdgeDesktop(state.systemInfo));
  const [completed, setCompleted] = useState(false);
  const [request, setRequest] = useState<McpOAuthRequest>();
  const [preset, setPreset] = useState<McpAccessPreset>('read');
  const [deploy, setDeploy] = useState(false);
  const [mqtt, setMqtt] = useState(false);
  const [loading, setLoading] = useState(true);
  const [decision, setDecision] = useState<'allow' | 'deny'>();
  const submitting = !!decision;
  const [expired, setExpired] = useState(false);
  const [error, setError] = useState('');
  useEffect(() => {
    const controller = new AbortController();
    if (!hasSession()) {
      window.location.replace(
        `${LOGIN_URL}?redirectUri=${encodeURIComponent(window.location.pathname + window.location.search)}`
      );
      return () => controller.abort();
    }
    const prepare = async () => {
      try {
        const value = await getMcpOAuthRequest(requestId, controller.signal);
        if (!controller.signal.aborted) {
          setRequest(value);
          setError('');
          setDeploy(false);
          setMqtt(false);
          const fullAccess =
            localDesktop &&
            mcpPresetScopes('all', value.requestedScopes, value.availableScopes).includes(MCP_APP_ROLES_SCOPE);
          setPreset(fullAccess ? 'all' : 'read');
          setExpired(false);
        }
      } catch (err) {
        if (controller.signal.aborted) return;
        if ((err as { response?: { status?: number } }).response?.status === 401) {
          window.location.replace(
            `${LOGIN_URL}?redirectUri=${encodeURIComponent(window.location.pathname + window.location.search)}`
          );
          return;
        }
        setRequest(undefined);
        setError(t('invalidRequest'));
      } finally {
        if (!controller.signal.aborted) setLoading(false);
      }
    };
    void prepare();
    return () => controller.abort();
  }, [localDesktop, requestId, t]);

  useEffect(() => {
    if (!request) return;
    const timer = window.setTimeout(() => setExpired(true), Math.max(0, request.expiresAt - Date.now()));
    return () => window.clearTimeout(timer);
  }, [request]);

  const selected = request
    ? mcpPresetScopes(preset, request.requestedScopes, request.availableScopes, { deploy, mqtt })
    : [];
  const writeScopes = request ? mcpPresetScopes('write', request.requestedScopes, request.availableScopes) : [];
  const readScopes = request ? mcpPresetScopes('read', request.requestedScopes, request.availableScopes) : [];
  const changeScopes = selected.filter((scope) => !readScopes.includes(scope));
  const canWrite = writeScopes.length > readScopes.length;
  const requestedWrite = request
    ? mcpPresetScopes('write', request.requestedScopes, request.requestedScopes).length >
      mcpPresetScopes('read', request.requestedScopes, request.requestedScopes).length
    : false;
  const canDeploy = !!request && mcpCanRequestAppDeploy(request.requestedScopes, request.availableScopes);
  const canMQTT = !!request && mcpCanRequestMQTT(request.requestedScopes, request.availableScopes);
  const canDelete = !!request?.requestedScopes.includes('uns.delete') && request.availableScopes.includes('uns.delete');

  const decide = async (allow: boolean) => {
    if (!request || request.requestId !== requestId || submitting) return;
    setDecision(allow ? 'allow' : 'deny');
    setError('');
    try {
      const value = await decideMcpOAuth(requestId, allow, selected);
      const redirect = new URL(value.redirectUri);
      const expected = new URL(request.redirectUri);
      // 服务端验证并签发的 callback 才可打开，不使用页面查询参数当跳转目标。
      if (redirect.origin !== expected.origin || redirect.pathname !== expected.pathname)
        throw new Error('callback mismatch');
      // A loopback callback on a different port still shares the host's cookies.
      // Deliver only the OAuth result without cookies or redirect following.
      const isLoopbackHost = (host: string) =>
        host === 'localhost' ||
        host === '127.0.0.1' ||
        host === '::1' ||
        host === '[::1]' ||
        /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host);
      if (
        redirect.protocol === 'http:' &&
        (localDesktop ||
          redirect.hostname === window.location.hostname ||
          (isLoopbackHost(window.location.hostname) && isLoopbackHost(redirect.hostname)))
      ) {
        await fetch(redirect.href, {
          mode: 'no-cors',
          credentials: 'omit',
          redirect: 'manual',
          referrerPolicy: 'no-referrer',
          cache: 'no-store',
        });
        setCompleted(true);
        return;
      }
      window.location.assign(redirect.href);
    } catch {
      // A completed decision consumes the request, even if the client has already closed.
      setRequest(undefined);
      setError(t('decisionFailed'));
      setDecision(undefined);
    }
  };

  const options = (
    [
      { value: 'read', color: 'gold', disabled: false },
      { value: 'write', color: 'purple', disabled: !canWrite },
      { value: 'all', color: 'blue', disabled: !canDelete && !canDeploy && !canMQTT },
    ] as const
  ).map(({ value, color, disabled }) => ({
    value,
    disabled,
    label: <Tag color={color}>{t(`preset.${value}`)}</Tag>,
  }));

  const capabilities = [
    { scope: MCP_APP_DEPLOY_SCOPE, permitted: canDeploy, checked: deploy, change: setDeploy, name: 'deploy' },
    { scope: MCP_APP_ROLES_SCOPE, permitted: true, checked: false, change: undefined, name: 'roles' },
    { scope: MCP_MQTT_MANAGE_SCOPE, permitted: canMQTT, checked: mqtt, change: setMqtt, name: 'mqtt' },
  ].filter(({ scope, change }) =>
    preset === 'all' ? selected.includes(scope) : change && request?.requestedScopes.includes(scope)
  );

  return (
    <main className={styles.page}>
      <div className={styles.content}>
        <header className={styles.brand}>
          <img className={styles.lightLogo} src={logo} alt="Tier0 Edge" height={16} />
          <img className={styles.darkLogo} src={darkLogo} alt="Tier0 Edge" height={16} />
          <span>MCP</span>
        </header>
        <section className={styles.card} aria-label={t('title')} aria-busy={loading || (submitting && !completed)}>
          {loading && <Spin aria-label={t('loading')} />}
          {error && <Alert type="error" showIcon message={error} />}
          {completed && <p role="status">{t('returnToClient')}</p>}
          {!completed && request && (
            <>
              <div className={styles.account}>
                <Avatar size={32} icon={<User size={18} />} aria-hidden />
                <bdi aria-label={t('account')}>{request.userName}</bdi>
              </div>
              <h1>
                {t('clientTitle', { clientName: request.clientName })}&nbsp;
                <HelpTooltip title={t('unverified')} />
              </h1>
              <div className={styles.field}>
                <strong>{t('instance')}</strong>
                <code>{request.resource}</code>
              </div>
              <div className={styles.field}>
                <strong>
                  {t('scopeTitle')} <HelpTooltip title={t('presetHelp')} />
                </strong>
                <Select<McpAccessPreset>
                  aria-label={t('scopeTitle')}
                  aria-describedby="scope-description"
                  className={styles.scopes}
                  value={preset}
                  disabled={submitting}
                  onChange={(value) => {
                    setPreset(value);
                    setDeploy(false);
                    setMqtt(false);
                  }}
                  options={options}
                />
                <p id="scope-description">{t(`presetDesc.${preset}`)}</p>
                {!canWrite && !canMQTT && !canDelete && !canDeploy && (
                  <p>
                    {t(
                      requestedWrite || request.requestedScopes.includes(MCP_MQTT_MANAGE_SCOPE)
                        ? 'accountReadOnly'
                        : 'requestReadOnly'
                    )}
                  </p>
                )}
              </div>
              {preset === 'all' && canDelete && <Alert type="warning" showIcon message={t('deleteIncluded')} />}
              {capabilities.length > 0 && (
                <div className={styles.capabilities} role="group" aria-label={t('capabilities')}>
                  {capabilities.map(({ scope, permitted, checked, change, name }) => (
                    <Checkbox
                      key={scope}
                      checked={preset === 'all' || (checked && permitted)}
                      disabled={submitting || !permitted || preset === 'all'}
                      onChange={(event) => change?.(event.target.checked)}
                    >
                      <span>{t(`scope.${scope}`)}</span>
                      <small>{t(permitted ? `${name}Brief` : 'notGranted')}</small>
                    </Checkbox>
                  ))}
                </div>
              )}
              <details className={styles.details}>
                <summary>
                  <ChevronRight size={16} aria-hidden />
                  {t('scopeDetails', { clientName: request.clientName })}
                </summary>
                <div className={styles.breakdown}>
                  {Object.entries({ viewGroup: readScopes, changeGroup: changeScopes }).map(([group, scopes]) => {
                    if (!scopes.length) return null;
                    return (
                      <div key={group}>
                        <strong>{t(group)}</strong>
                        <ul>
                          {scopes.map((scope) => {
                            const capability = capabilities.find((item) => item.scope === scope);
                            return (
                              <li key={scope}>{t(capability ? `${capability.name}Warning` : `scope.${scope}`)}</li>
                            );
                          })}
                        </ul>
                      </div>
                    );
                  })}
                  {request.requestedScopes.includes('offline_access') && (
                    <p>{t('refreshBrief', { clientName: request.clientName })}</p>
                  )}
                  <details>
                    <summary>
                      <ChevronRight size={16} aria-hidden />
                      {t('technicalDetails')}
                    </summary>
                    <p>{t('callback')}</p>
                    <code>{request.redirectUri}</code>
                    <p>{t('scopeCodes')}</p>
                    <code>{selected.join(' ')}</code>
                  </details>
                </div>
              </details>
              {expired && <Alert type="warning" showIcon message={t('invalidRequest')} />}
              {!request.availableScopes.includes('uns.read') && <Alert type="warning" showIcon message={t('noRead')} />}
              <div className={styles.actions}>
                <Button onClick={() => decide(false)} loading={decision === 'deny'} disabled={submitting || expired}>
                  {t('deny')}
                </Button>
                <Button
                  type="primary"
                  onClick={() => decide(true)}
                  loading={decision === 'allow'}
                  disabled={submitting || !request.availableScopes.includes('uns.read') || expired}
                >
                  {t(preset === 'all' ? 'allowFull' : 'allow')}
                </Button>
              </div>
            </>
          )}
        </section>
      </div>
    </main>
  );
}
