import { Tag, Tooltip } from 'antd';
import type { FleetManagementLink } from '@/apis/core-api/fleet-acquisition';
import { useTranslate } from '@/hooks';

type StatusProps = { link?: FleetManagementLink; statusOnly?: boolean };

export function FleetReportStatus({ link, statusOnly }: StatusProps) {
  const t = useTranslate();
  if (!link?.reportTransport) return null;
  const via = link.reportCarrier ? ` / ${link.reportCarrier.toUpperCase()}` : '';
  const protocol = link.reportTransport === 'mqtt5' ? `MQTT 5${via}` : 'WSS';
  const status = link.reportStatus || 'pending';
  const color = { pending: 'default', failed: 'error', stale: 'warning', sent: 'success', received: 'success' };
  return (
    <Tooltip title={t('fleet.link.reportHelp')}>
      <Tag color={color[status]}>
        {!statusOnly && `${protocol} · `}
        {t(`fleet.link.report.${status}`)}
      </Tag>
    </Tooltip>
  );
}

export function FleetManagementStatus({ link, statusOnly }: StatusProps) {
  const t = useTranslate();
  if (!link?.managementTransport) return null;
  const protocol = link.managementTransport === 'mqtt5' ? 'MQTT 5' : 'WSS';
  const status = link.managementStatus ?? 'unchecked';
  return (
    <Tag color={status === 'online' ? 'success' : 'default'}>
      {!statusOnly && `${t('fleet.link.management')} · ${protocol} · `}
      {t('fleet.collaboration.' + status)}
    </Tag>
  );
}
