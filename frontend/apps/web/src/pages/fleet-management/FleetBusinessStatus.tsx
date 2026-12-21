import { Space, Tag, Tooltip } from 'antd';
import type { FleetManagementLink, FleetNodeHealth } from '@/apis/core-api/fleet-acquisition';
import { useTranslate } from '@/hooks';

export function FleetReportStatus({ link }: { link?: FleetManagementLink }) {
  const t = useTranslate();
  if (!link?.reportTransport) return null;
  const via = link.reportCarrier ? ` / ${link.reportCarrier.toUpperCase()}` : '';
  const protocol = link.reportTransport === 'mqtt5' ? `MQTT 5${via}` : 'WSS';
  const status = link.reportStatus || 'pending';
  const color = { pending: 'default', failed: 'error', stale: 'warning', sent: 'success', received: 'success' };
  return (
    <Tooltip title={t('fleet.link.reportHelp')}>
      <Tag color={color[status]}>
        {protocol} · {t(`fleet.link.report.${status}`)}
      </Tag>
    </Tooltip>
  );
}

export function FleetManagementStatus({ link }: { link?: FleetManagementLink }) {
  const t = useTranslate();
  if (!link?.managementTransport) return null;
  const protocol = link.managementTransport === 'mqtt5' ? 'MQTT 5' : 'WSS';
  const status = link.managementStatus ?? 'unchecked';
  return (
    <Tag color={status === 'online' ? 'success' : 'default'}>
      {t('fleet.link.management')} · {protocol} · {t('fleet.collaboration.' + status)}
    </Tag>
  );
}

export default function FleetBusinessStatus({
  link,
  health,
  registrationStatus,
  networkStatus: observedNetworkStatus,
}: {
  link?: FleetManagementLink;
  health?: FleetNodeHealth;
  registrationStatus?: string;
  networkStatus?: string;
}) {
  const t = useTranslate();
  const networkStatus =
    (registrationStatus === 'registered' ? health?.networkStatus : undefined) || observedNetworkStatus || 'unchecked';
  const businessStatus =
    registrationStatus && registrationStatus !== 'registered'
      ? registrationStatus
      : health?.businessStatus || 'unchecked';
  return (
    <Space wrap>
      {networkStatus !== 'direct' && (
        <Tooltip title={health?.networkAddresses?.join(', ') || t('fleet.collaboration.networkHelp')}>
          <Tag color={networkStatus === 'online' ? 'success' : 'default'}>
            Tailscale: {t('fleet.collaboration.' + networkStatus)}
          </Tag>
        </Tooltip>
      )}
      <FleetManagementStatus link={health?.managementTransport ? health : link} />
      <FleetReportStatus link={health?.reportTransport ? health : link} />
      <Tooltip title={health?.reason === 'MANAGEMENT_OFFLINE' ? t('fleet.link.offline') : health?.reason}>
        <Tag color={businessStatus === 'available' ? 'success' : 'default'}>
          {t('fleet.ui.connection')}:{' '}
          {t(businessStatus === 'available' ? 'fleet.ui.connected' : 'fleet.collaboration.' + businessStatus)}
        </Tag>
      </Tooltip>
    </Space>
  );
}
