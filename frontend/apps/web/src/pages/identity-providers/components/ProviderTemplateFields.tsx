import { Form, Input, Radio, Select, Space, type FormInstance } from 'antd';
import type { IdentityProviderInput } from '@/apis/core-api/identity-provider';
import { useTranslate } from '@/hooks';
import HelpTooltip from '@/components/help-tooltip';

const templates = {
  custom: 'identityProvider.templateCustom',
  entra: 'identityProvider.templateEntra',
  adfs: 'identityProvider.templateAdfs',
  keycloak: 'identityProvider.templateKeycloak',
};
type Template = keyof typeof templates;
export type ProviderFormValues = IdentityProviderInput & {
  template?: Template;
  entraAudience?: 'single' | 'common';
  tenantId?: string;
  keycloakBase?: string;
  keycloakRealm?: string;
};

export function providerInput(values: ProviderFormValues, savedIssuer?: string): IdentityProviderInput {
  const { template, entraAudience, tenantId, keycloakBase, keycloakRealm, ...input } = values;
  if (savedIssuer) return { ...input, issuer: savedIssuer };
  if (template === 'entra') {
    const tenant = entraAudience === 'common' ? 'common' : tenantId!.trim().toLowerCase();
    input.issuer = `https://login.microsoftonline.com/${tenant}/v2.0`;
  } else if (template === 'keycloak') {
    const base = keycloakBase!.trim().replace(/\/+$/, '');
    input.issuer = `${base}/realms/${encodeURIComponent(keycloakRealm!.trim())}`;
  } else {
    input.issuer = input.issuer.trim();
  }
  return input;
}

function validBase(raw: string) {
  try {
    const value = raw.trim();
    if (!/^https?:\/\/[^/@]+(?:\/|$)/i.test(value) || /[\\?#\s]/.test(value)) return false;
    const url = new URL(value);
    return url.protocol === 'https:' || ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname);
  } catch {
    return false;
  }
}

export function ProviderTemplateFields({ form }: { form: FormInstance<ProviderFormValues> }) {
  const t = useTranslate();
  const template: Template = Form.useWatch('template', form) || 'custom';
  const audience = Form.useWatch('entraAudience', form) || 'single';
  const required = { required: true, whitespace: true, message: t('rule.required') };
  const selectTemplate = (next: Template) => {
    const name = form.getFieldValue('name');
    const autoName = !name || name === t(templates[template]);
    form.setFieldsValue({
      name: autoName ? (next === 'custom' ? '' : t(templates[next])) : name,
      issuer: '',
      keycloakBase: '',
      keycloakRealm: '',
      tenantId: '',
      entraAudience: 'single',
      clientId: '',
      clientSecret: '',
      authMethod: next === 'adfs' || next === 'entra' ? 'client_secret_post' : 'client_secret_basic',
      scopes: next === 'adfs' ? ['openid'] : ['openid', 'profile', 'email'],
    });
  };
  return (
    <>
      <Form.Item name="template" label={t('identityProvider.template')}>
        <Select
          onChange={selectTemplate}
          options={Object.entries(templates).map(([value, key]) => ({ value, label: t(key) }))}
        />
      </Form.Item>
      {template === 'entra' ? (
        <>
          <Form.Item name="entraAudience" label={t('identityProvider.entraAccountScope')}>
            <Radio.Group
              options={[
                { value: 'single', label: t('identityProvider.entraSingleTenant') },
                { value: 'common', label: t('identityProvider.entraCommon') },
              ]}
            />
          </Form.Item>
          {audience === 'single' && (
            <Form.Item
              name="tenantId"
              label={t('identityProvider.entraTenant')}
              rules={[
                required,
                {
                  pattern: /^(?!00000000-0000-0000-0000-000000000000$)[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i,
                  transform: (v) => v?.trim(),
                  message: t('identityProvider.tenantInvalid'),
                },
              ]}
            >
              <Input />
            </Form.Item>
          )}
        </>
      ) : template === 'keycloak' ? (
        <>
          <Form.Item
            name="keycloakBase"
            label={t('identityProvider.keycloakBase')}
            rules={[
              required,
              {
                validator: (_, v) =>
                  !v || validBase(v)
                    ? Promise.resolve()
                    : Promise.reject(new Error(t('identityProvider.keycloakBaseInvalid'))),
              },
            ]}
          >
            <Input placeholder="https://sso.example.com" />
          </Form.Item>
          <Form.Item
            name="keycloakRealm"
            label={t('identityProvider.keycloakRealm')}
            rules={[
              required,
              {
                pattern: /^(?!\.{1,2}$)[^/\\%?#\p{Cc}]+$/u,
                transform: (v) => v?.trim(),
                message: t('identityProvider.realmInvalid'),
              },
            ]}
          >
            <Input />
          </Form.Item>
        </>
      ) : (
        <IssuerField adfs={template === 'adfs'} />
      )}
    </>
  );
}

export function IssuerField({ saved = false, adfs = false }: { saved?: boolean; adfs?: boolean }) {
  const t = useTranslate();
  return (
    <Form.Item
      name="issuer"
      label={
        <Space>
          {t('identityProvider.issuer')}
          <HelpTooltip title={t('identityProvider.issuerHelp')} />
        </Space>
      }
      rules={
        saved
          ? undefined
          : [
              { required: true, whitespace: true, message: t('rule.required') },
              {
                validator: (_, value) =>
                  !value || validBase(value)
                    ? Promise.resolve()
                    : Promise.reject(new Error(t('identityProvider.issuerInvalid'))),
              },
            ]
      }
    >
      <Input
        disabled={saved}
        placeholder={adfs ? 'https://fs.example.com/adfs' : t('identityProvider.issuerExample')}
      />
    </Form.Item>
  );
}
