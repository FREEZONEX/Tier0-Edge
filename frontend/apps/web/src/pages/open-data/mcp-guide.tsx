import { useEffect, useState } from 'react';
import { Alert, App, Button, Checkbox, Pagination, Spin, Tabs, Tag } from 'antd';
import { Copy, Connect, Renew } from '@carbon/icons-react';
import { AuthButton, ProModal } from '@/components';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import {
  getMcpInfo,
  getMcpOAuthGrants,
  revokeMcpOAuthGrant,
  resolveMcpUrl,
  type McpInfo,
  type McpOAuthGrant,
} from '@/apis/core-api/mcp';
import { copyToClipboard } from '@/utils/common';
import { formatTimestamp } from '@/utils/format';
import { MCP_APP_DEPLOY_SCOPE, MCP_APP_ROLES_SCOPE, MCP_MQTT_MANAGE_SCOPE, mcpGrantPreset } from '@/utils/mcp-scopes';
import McpGrantAdmin from './components/McpGrantAdmin';
import cardStyles from './index.module.scss';
import styles from './mcp-guide.module.scss';

export default function McpGuide({ onCreateKey }: { onCreateKey: (availableScopes: string[]) => void }) {
  const t = useTranslate('MCP');
  const common = useTranslate();
  const { message } = App.useApp();
  const [info, setInfo] = useState<McpInfo>();
  const [loading, setLoading] = useState(true);
  const [failure, setFailure] = useState<'missing' | 'unknown'>();
  const [refreshCount, setRefreshCount] = useState(0);
  const [open, setOpen] = useState(false);
  const [adminOpen, setAdminOpen] = useState(false);
  const isAdmin = useBaseStore(
    ({ currentUserInfo }) => currentUserInfo?.superAdmin === true && !!currentUserInfo.roleCode?.trim()
  );
  const [tab, setTab] = useState('codex');
  const [grants, setGrants] = useState<McpOAuthGrant[]>([]);
  const [grantFailure, setGrantFailure] = useState(false);
  const [revoking, setRevoking] = useState<string>();
  const [showHistory, setShowHistory] = useState(false);
  const [grantPage, setGrantPage] = useState(1);
  useEffect(() => {
    const controller = new AbortController();
    getMcpInfo(controller.signal)
      .then((data) => {
        if (controller.signal.aborted) return;
        setInfo(data);
        setFailure(undefined);
      })
      .catch((error) => {
        if (controller.signal.aborted) return;
        setInfo(undefined);
        const status = (error as { response?: { status?: number } }).response?.status;
        setFailure(status === 404 ? 'missing' : 'unknown');
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [refreshCount]);

  useEffect(() => {
    if (!info?.oauth?.available) return;
    const controller = new AbortController();
    void getMcpOAuthGrants(controller.signal)
      .then((value) => {
        if (!controller.signal.aborted) {
          setGrants(value.list);
          setGrantFailure(false);
        }
      })
      .catch(() => {
        if (!controller.signal.aborted) setGrantFailure(true);
      });
    return () => controller.abort();
  }, [info]);

  const retry = () => {
    setLoading(true);
    setRefreshCount((count) => count + 1);
  };

  const url = info ? resolveMcpUrl(info) : '';
  const available = !!info?.enabled;
  const oauthAvailable = !!info?.oauth?.available;
  const visibleGrants = grants.filter((grant) => showHistory || (!grant.revokedAt && !grant.expired));
  const shownGrants = visibleGrants.slice((grantPage - 1) * 5, grantPage * 5);
  const canRead = info?.availableScopes.includes('uns.read') || false;
  const copy = (value: string) =>
    copyToClipboard(value, (success) => {
      if (success) message.success(common('common.copySuccess'));
      else message.error(common('common.copyFail'));
    });
  const code = (value: string, label: string, singleLine = false) => (
    <div className={cardStyles.codeBox}>
      <pre className={singleLine ? styles.endpoint : undefined} title={singleLine ? value : undefined}>
        {value}
      </pre>
      <Button type="text" aria-label={label} title={label} icon={<Copy size={16} />} onClick={() => copy(value)} />
    </div>
  );
  const command = `claude mcp add --transport http --scope local tier0-uns "${url}"`;
  const codexCommand = `codex mcp add tier0-uns --url "${url}"`;
  const config = JSON.stringify({ mcpServers: { 'tier0-uns': { type: 'http', url } } }, null, 2);
  const revoke = async (grantId: string) => {
    setRevoking(grantId);
    try {
      await revokeMcpOAuthGrant(grantId);
      const value = await getMcpOAuthGrants();
      setGrants(value.list);
      setGrantPage(1);
      message.success(t('grantRevoked'));
    } catch {
      message.error(t('grantRevokeFailed'));
    } finally {
      setRevoking(undefined);
    }
  };
  const localAddress =
    url && /^https?:\/\/(localhost|127\.|0\.0\.0\.0|\[::1\]|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)/i.test(url);
  const statusLabel = failure === 'missing' ? t('missing') : failure ? t('unknown') : t('disabled');

  return (
    <section className={cardStyles.accessCard} aria-label={t('cardTitle')}>
      <div className={cardStyles.accessCardTitle}>
        <span className={cardStyles.accessIcon}>
          <Connect size={20} />
        </span>
        <strong>{t('cardTitle')}</strong>
      </div>
      <p>{t('purpose')}</p>
      {available ? (
        <>
          {code(url, t('copyAddress'), true)}
          <div className={styles['access-links']}>
            <Button type="link" className={cardStyles.apiListLink} onClick={() => setOpen(true)}>
              {t('setup')}
            </Button>
            {isAdmin && oauthAvailable && (
              <AuthButton
                type="link"
                auth={ButtonPermission['OpenData.mcpGrantManage']}
                className={cardStyles.apiListLink}
                onClick={() => setAdminOpen(true)}
              >
                {t('manageGrants')}
              </AuthButton>
            )}
          </div>
        </>
      ) : loading ? (
        <span role="status" aria-label={t('checking')}>
          <Spin size="small" />
        </span>
      ) : (
        <Alert
          type="warning"
          showIcon
          message={statusLabel}
          action={
            <Button
              type="text"
              size="small"
              icon={<Renew size={16} />}
              aria-label={t('refresh')}
              title={t('refresh')}
              onClick={retry}
            />
          }
        />
      )}
      {isAdmin && adminOpen && oauthAvailable && (
        <McpGrantAdmin onClose={() => setAdminOpen(false)} onRevoked={() => setRefreshCount((count) => count + 1)} />
      )}
      <ProModal
        title={t('setup')}
        open={open && available}
        width={640}
        fullScreenable={false}
        draggable={false}
        destroyOnClose
        onCancel={() => setOpen(false)}
      >
        <div className={styles.setup}>
          {!canRead && <Alert type="warning" showIcon message={t('noRead')} />}
          {oauthAvailable ? (
            <>
              <Tabs
                activeKey={tab}
                onChange={setTab}
                items={[
                  {
                    key: 'codex',
                    label: 'Codex',
                    children: (
                      <>
                        {code(codexCommand, t('copyCodexCommand'))}
                        <p>{t('codexBrief')}</p>
                      </>
                    ),
                  },
                  {
                    key: 'claude',
                    label: 'Claude Code',
                    children: (
                      <>
                        {code(command, t('copyCommand'))}
                        <p>{t('claudeBrief')}</p>
                      </>
                    ),
                  },
                  {
                    key: 'generic',
                    label: t('generic'),
                    children: (
                      <>
                        {code(config, t('copyConfig'))}
                        <p>{t('genericBrief')}</p>
                      </>
                    ),
                  },
                ]}
              />
              {info?.oauth?.scopes?.includes(MCP_MQTT_MANAGE_SCOPE) && <p>{t('mqttReauthorize')}</p>}
              <details>
                <summary>{t('grantsTitle')}</summary>
                <div className={styles.grants}>
                  <Checkbox
                    checked={showHistory}
                    onChange={(event) => {
                      setShowHistory(event.target.checked);
                      setGrantPage(1);
                    }}
                  >
                    {t('showGrantHistory')}
                  </Checkbox>
                  {grantFailure && (
                    <Alert
                      type="warning"
                      message={t('grantsFailed')}
                      action={
                        <Button size="small" loading={loading} onClick={retry}>
                          {common('common.refresh')}
                        </Button>
                      }
                    />
                  )}
                  {!grantFailure && visibleGrants.length === 0 && <p>{t('grantsEmpty')}</p>}
                  {shownGrants.map((grant) => (
                    <div key={grant.grantId} className={styles['grant-row']}>
                      <div>
                        <strong>{grant.clientName}</strong>
                        <code>{grant.resource}</code>
                        <small>
                          {t(`access.${mcpGrantPreset(grant.scopes)}`)}
                          {grant.scopes.includes(MCP_APP_DEPLOY_SCOPE) && ` · ${t('access.deploy')}`}
                          {grant.scopes.includes(MCP_APP_ROLES_SCOPE) && ` · ${t('access.roles')}`}
                          {grant.scopes.includes(MCP_MQTT_MANAGE_SCOPE) && ` · ${t('access.mqtt')}`}
                        </small>
                        <small>
                          {t('authorizedAt')} {formatTimestamp(grant.createdAt)} · {grant.grantId.slice(-8)}
                        </small>
                      </div>
                      {grant.revokedAt > 0 ? (
                        <Tag>{t('revoked')}</Tag>
                      ) : grant.expired ? (
                        <Tag>{t('expired')}</Tag>
                      ) : (
                        <Button
                          loading={revoking === grant.grantId}
                          disabled={!!revoking}
                          onClick={() => revoke(grant.grantId)}
                        >
                          {t('revokeGrant')}
                        </Button>
                      )}
                    </div>
                  ))}
                  {visibleGrants.length > 5 && (
                    <Pagination
                      size="small"
                      current={grantPage}
                      pageSize={5}
                      total={visibleGrants.length}
                      showSizeChanger={false}
                      onChange={setGrantPage}
                    />
                  )}
                </div>
              </details>
            </>
          ) : (
            <Alert type="warning" showIcon message={t('oauthUnavailable')} />
          )}
          <details open={!oauthAvailable}>
            <summary>{t('apiKeyAdvanced')}</summary>
            <div className={styles['key-help']}>
              <AuthButton
                auth={ButtonPermission['OpenData.addKey']}
                disabled={!canRead}
                onClick={() => {
                  if (!info) return;
                  setOpen(false);
                  onCreateKey(info.availableScopes);
                }}
              >
                {t('createKey')}
              </AuthButton>
              {code('$env:TIER0_API_KEY = "<API_KEY>"', t('copyKeyEnv'))}
              {code(`${codexCommand} --bearer-token-env-var TIER0_API_KEY`, t('copyCodexCommand'))}
              {code(`${command} --header "X-API-Key: <API_KEY>"`, t('copyCommand'))}
              <p>{t('keyStorage')}</p>
            </div>
          </details>
          <details>
            <summary>{t('tryTitle')}</summary>
            {['inspect', 'source', 'build'].map((scene) => (
              <div key={scene} className={styles['prompt-row']}>
                <span>{t(`scenario.${scene}`)}</span>
                <Button
                  type="text"
                  aria-label={t('copyPrompt')}
                  title={t('copyPrompt')}
                  icon={<Copy size={16} />}
                  onClick={() => copy(t(`scenario.${scene}`))}
                />
              </div>
            ))}
          </details>
          <details>
            <summary>{t('trouble')}</summary>
            <ul>
              {oauthAvailable && tab === 'codex' && (
                <li>
                  {t('loginWhenNeeded')} <code>codex mcp login tier0-uns</code>
                </li>
              )}
              {localAddress && <li>{t('localOnly')}</li>}
              <li>{t('troubleAuth')}</li>
              <li>{t('troublePermission')}</li>
              <li>{t('troubleNetwork')}</li>
            </ul>
          </details>
        </div>
      </ProModal>
    </section>
  );
}
