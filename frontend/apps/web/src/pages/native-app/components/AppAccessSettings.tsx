import { Tabs } from 'antd';
import type { NativeAppInstallation } from '@/apis/core-api/native-app';
import { useTranslate } from '@/hooks';
import AppRoleCards from './AppRoleCards';
import KioskAccessPanel from './KioskAccessPanel';

export default function AppAccessSettings({ app }: { app: NativeAppInstallation }) {
  const t = useTranslate();
  return (
    <Tabs
      destroyOnHidden
      items={[
        { key: 'roles', label: t('nativeApp.businessRoles'), children: <AppRoleCards appId={app.appId} /> },
        {
          key: 'kiosk',
          label: t('nativeApp.kiosk.title'),
          children: <KioskAccessPanel appId={app.appId} name={app.name} />,
        },
      ]}
    />
  );
}
