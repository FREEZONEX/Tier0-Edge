import { useEffect, useState } from 'react';
import { useSearchParams } from 'react-router';
import { Alert, Button, Checkbox, Radio, Spin } from 'antd';
import { Connect } from '@carbon/icons-react';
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
  const [submitting, setSubmitting] = useState(false);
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
    setSubmitting(true);
    setError('');
    try {
      const value = await decideMcpOAuth(requestId, allow, selected);
      const redirect = new URL(value.redirectUri);
      const expected = new URL(request.redirectUri);
      // 服务端验证并签发的 callback 才可打开，不使用页面查询参数当跳转目标。
      if (redirect.origin !== expected.origin || redirect.pathname !== expected.pathname)
        throw new Error('callback mismatch');
      // A loopback callback on a different port still shares the host's cookies.
      // Deliver only the OAuth result, including when access is denied.
      if (redirect.protocol === 'http:' && (localDesktop || redirect.hostname === window.location.hostname)) {
        await fetch(redirect.href, {
          mode: 'no-cors',
          credentials: 'omit',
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
      setSubmitting(false);
    }
  };

  return (
    <main className={styles.page}>
      <section className={styles.card} aria-label={t('title')}>
        <header>
          <Connect size={28} />
          <span>Tier0 · MCP</span>
        </header>
        <h1>{t('title')}</h1>
        {loading && <Spin aria-label={t('loading')} />}
        {error && <Alert type="error" showIcon message={error} />}
        {completed && <p role="status">{t('returnToClient')}</p>}
        {!completed && request && (
          <>
            <dl>
              <dt>
                {t('client')} <HelpTooltip title={t('unverified')} />
              </dt>
              <dd>{request.clientName}</dd>
              <dt>{t('instance')}</dt>
              <dd>
                <code>{request.resource}</code>
              </dd>
              <dt>{t('account')}</dt>
              <dd>{request.userName}</dd>
            </dl>
            <h2>
              {t('scopeTitle')} <HelpTooltip title={t('presetHelp')} />
            </h2>
            <Radio.Group
              className={styles.scopes}
              value={preset}
              disabled={submitting}
              onChange={(event) => {
                setPreset(event.target.value);
                setDeploy(false);
                setMqtt(false);
              }}
              optionType="button"
              buttonStyle="solid"
              options={[
                { value: 'read', label: t('preset.read') },
                { value: 'write', label: t('preset.write'), disabled: !canWrite },
                { value: 'all', label: t('preset.all'), disabled: !canDelete && !canDeploy && !canMQTT },
              ]}
            />
            <p>{t(`presetDesc.${preset}`)}</p>
            {preset === 'all' && canDelete && <Alert type="warning" showIcon message={t('deleteIncluded')} />}
            {!canWrite && !canMQTT && !canDelete && (
              <p className={styles.hint}>
                {t(
                  requestedWrite || request.requestedScopes.includes(MCP_MQTT_MANAGE_SCOPE)
                    ? 'accountReadOnly'
                    : 'requestReadOnly'
                )}
              </p>
            )}
            {preset !== 'all' && request.requestedScopes.includes(MCP_APP_DEPLOY_SCOPE) && (
              <Alert
                type="warning"
                showIcon
                message={
                  <Checkbox
                    checked={deploy && canDeploy}
                    disabled={submitting || !canDeploy}
                    onChange={(event) => setDeploy(event.target.checked)}
                  >
                    {t('scope.uns.app.deploy')}
                  </Checkbox>
                }
                description={t(canDeploy ? 'deployWarning' : 'notGranted')}
              />
            )}
            {preset === 'all' && selected.includes(MCP_APP_DEPLOY_SCOPE) && <p>{t('deployWarning')}</p>}
            {selected.includes(MCP_APP_ROLES_SCOPE) && <p>{t('rolesWarning')}</p>}
            {preset !== 'all' && request.requestedScopes.includes(MCP_MQTT_MANAGE_SCOPE) && (
              <Alert
                type="warning"
                showIcon
                message={
                  <Checkbox
                    checked={mqtt && canMQTT}
                    disabled={submitting || !canMQTT}
                    onChange={(event) => setMqtt(event.target.checked)}
                  >
                    {t('scope.mqtt.manage')}
                  </Checkbox>
                }
                description={t(canMQTT ? 'mqttWarning' : 'notGranted')}
              />
            )}
            {preset === 'all' && selected.includes(MCP_MQTT_MANAGE_SCOPE) && <p>{t('mqttWarning')}</p>}
            <details className={styles.details}>
              <summary>{t('scopeDetails')}</summary>
              <ul>
                {selected.map((scope) => (
                  <li key={scope}>
                    {t(`scope.${scope}`)} <code>{scope}</code>
                  </li>
                ))}
              </ul>
              <p>
                {t('callback')} · <code>{request.redirectUri}</code>
              </p>
              {request.requestedScopes.includes('offline_access') && <p>{t('refreshBrief')}</p>}
            </details>
            {!request.availableScopes.includes('uns.read') && <Alert type="warning" showIcon message={t('noRead')} />}
            <div className={styles.actions}>
              <Button onClick={() => decide(false)} disabled={submitting}>
                {t('deny')}
              </Button>
              <Button
                type="primary"
                onClick={() => decide(true)}
                loading={submitting}
                disabled={!request.availableScopes.includes('uns.read') || expired}
              >
                {t(preset === 'all' ? 'allowFull' : 'allow')}
              </Button>
            </div>
          </>
        )}
      </section>
    </main>
  );
}
