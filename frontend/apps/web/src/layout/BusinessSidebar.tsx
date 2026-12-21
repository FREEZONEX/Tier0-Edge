import { useState } from 'react';
import { Grid } from 'antd';
import { PanelLeftClose, PanelLeftOpen } from 'lucide-react';
import { MenuLucideIcon } from '@/components/lucide-icon';
import { useMenuNavigate, useTranslate } from '@/hooks';
import LogoImg from '@/layout/custom-menu-header/components/LogoImg.tsx';
import { isHiddenSidebarMenuResourceKey } from '@/apis/core-api/core-adapter';
import { useBaseStore } from '@/stores/base';
import { useMqttAccess } from '@/pages/mqtt-auth/mqtt-permission';
import { useFleetConnectionAccess } from '@/pages/fleet-management/fleet-permission';
import type { ResourceProps } from '@/stores/types';
import { ThemeType, useThemeStore } from '@/stores/theme-store.ts';
import { useLocation, useNavigate } from 'react-router';
import styles from './business-sidebar.module.scss';

const sidebarGroups = [
  {
    key: 'home',
    titleKey: '',
    match: (item: ResourceProps) => item.resourceKey === 'home.page' || item.url === '/home',
  },
  {
    key: 'uns',
    titleKey: 'sidebar.unifiedNamespace',
    match: (item: ResourceProps) =>
      ['uns.connect.page', 'uns.page', 'uns.collections.page', 'mqtt.auth.manage'].includes(
        String(item.resourceKey || '')
      ) ||
      ['/uns', '/connect', '/collections', '/uns/data-quality-alarms', '/edge-connection'].includes(
        String(item.url || '')
      ),
  },
  {
    key: 'app',
    titleKey: 'sidebar.app',
    match: (item: ResourceProps) =>
      ['uns.app.read', 'launchpad.view'].includes(String(item.resourceKey || '')) ||
      ['/app', '/launchpad'].includes(String(item.url || '')),
  },
  {
    key: 'anchor',
    titleKey: 'sidebar.anchor',
    match: (item: ResourceProps) =>
      ['anchor.model', 'anchor.scene'].includes(String(item.resourceKey || '')) ||
      ['/anchor/model', '/anchor/scene'].includes(String(item.url || '')),
  },
  {
    key: 'analysis',
    titleKey: 'sidebar.analysis',
    match: (item: ResourceProps) => item.resourceKey === 'vision.camera.page' || item.url === '/vision',
  },
];

const flattenMenuItems = (items: ResourceProps[] = []) => {
  const out: ResourceProps[] = [];
  const walk = (nodes: ResourceProps[]) => {
    nodes
      .slice()
      .sort((a, b) => Number(a.sort || 0) - Number(b.sort || 0))
      .forEach((node) => {
        if (node.type === 2 || node.url) {
          out.push(node);
          return;
        }
        if (node.children?.length) {
          walk(node.children);
        }
      });
  };
  walk(items);
  return out;
};

const menuIdentity = (item: ResourceProps) => `${item.code || ''}|${item.resourceKey || ''}|${item.url || ''}`;

const hiddenBusinessResourceKeys = new Set([
  'iam.user.view',
  'iam.role.view',
  'iam.resource.view',
  'gateway.route.manage',
  'apikey.manage',
  'oauth.client.manage',
  'system.menu.config',
  'system.audit.log',
]);

const BusinessSidebar = ({ onSelect }: { onSelect?: () => void }) => {
  const navigate = useNavigate();
  const { allowed: nodesAllowed } = useFleetConnectionAccess();
  const mqttAllowed = useMqttAccess();
  const edgeAllowed = nodesAllowed || mqttAllowed;
  const location = useLocation();
  const compact = Grid.useBreakpoint().md === false;
  const desktopSidebar = useState(false);
  const compactSidebar = useState(true);
  const [collapsed, setCollapsed] = compact && !onSelect ? compactSidebar : desktopSidebar;
  const { menuTree, currentMenuInfo } = useBaseStore((state) => ({
    menuTree: state.menuTree,
    currentMenuInfo: state.currentMenuInfo,
  }));
  const theme = useThemeStore((state) => state.theme);
  const formatMessage = useTranslate();
  const handleNavigate = useMenuNavigate();
  const menuLabel = (showName?: string) => formatMessage(showName || '', undefined, showName || '');
  const menuItems = flattenMenuItems(menuTree)
    .map((item) => ({ ...item }))
    .filter(
      (item) =>
        !hiddenBusinessResourceKeys.has(String(item.resourceKey || '')) &&
        (item.url !== '/edge-connection' || edgeAllowed) &&
        item.url !== '/uns/topology' &&
        item.resourceKey !== 'uns.topology.ui' &&
        !isHiddenSidebarMenuResourceKey(item.resourceKey)
    );
  const edgeMenu = menuItems.find((item) => item.url === '/edge-connection');
  if (edgeMenu) edgeMenu.showName = 'menu.mqttAuth';
  else if (edgeAllowed) {
    // 仅有 Fleet 权限的用户也需要独立入口，不依赖 MQTT 凭据菜单权限。
    menuItems.push({
      id: 'fleet-connection',
      code: 'menu.mqttAuth',
      resourceKey: 'fleet.connection.manage',
      type: 2,
      sort: 50,
      url: '/edge-connection',
      showName: 'menu.mqttAuth',
      isFrontend: true,
      urlType: 1,
      openType: 0,
    });
  }
  const groupedItems = sidebarGroups.map((group) => ({
    ...group,
    items: menuItems.filter(group.match),
  }));
  const groupedKeys = new Set(groupedItems.flatMap((group) => group.items.map(menuIdentity)));
  const otherItems = menuItems.filter((item) => !groupedKeys.has(menuIdentity(item)));

  const isSelected = (item: ResourceProps) =>
    location.pathname === '/edge-connection' || location.pathname.startsWith('/edge-connection/')
      ? item.url === '/edge-connection'
      : location.pathname === '/connect'
        ? item.url === '/connect'
        : location.pathname === '/uns'
          ? item.url === '/uns'
          : currentMenuInfo?.code === item.code || item.children?.some((child) => child.code === currentMenuInfo?.code);

  const renderMenuEntry = (item: ResourceProps) => {
    return (
      <button
        type="button"
        key={item.code}
        className={isSelected(item) ? `${styles['menu-item']} ${styles.active}` : styles['menu-item']}
        title={menuLabel(item.showName)}
        onClick={() => {
          handleNavigate(item);
          onSelect?.();
        }}
      >
        <MenuLucideIcon item={item} size={18} className={styles['menu-icon']} />
        <span>{menuLabel(item.showName)}</span>
      </button>
    );
  };

  const renderGroup = (group: { key: string; titleKey: string; items: ResourceProps[] }) => {
    if (!group.items.length) return null;
    return (
      <div className={styles['menu-group']} key={group.key}>
        {!collapsed && group.titleKey ? (
          <div className={styles['group-title']}>{formatMessage(group.titleKey)}</div>
        ) : null}
        <div className={styles['group-items']}>{group.items.map(renderMenuEntry)}</div>
      </div>
    );
  };

  // App 设置使用自己的分区导航，返回目录时恢复平台侧栏。
  if (!onSelect && location.pathname.replace(/\/$/, '') === '/app' && new URLSearchParams(location.search).get('appId'))
    return null;

  return (
    <aside
      className={
        onSelect
          ? styles['drawer-sidebar']
          : collapsed
            ? `${styles['business-sidebar']} ${styles.collapsed}`
            : styles['business-sidebar']
      }
    >
      <div className={styles['sidebar-logo']}>
        <LogoImg
          isDark={theme === ThemeType.Dark}
          onClick={() => {
            navigate('/home');
          }}
          width={collapsed ? 28 : undefined}
        />
        {!onSelect && (
          <button
            type="button"
            className={styles['collapse-trigger']}
            onClick={() => setCollapsed((value) => !value)}
            aria-label={collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
            aria-expanded={!collapsed}
          >
            {collapsed ? (
              <PanelLeftOpen size={16} strokeWidth={1.75} aria-hidden />
            ) : (
              <PanelLeftClose size={16} strokeWidth={1.75} aria-hidden />
            )}
          </button>
        )}
      </div>
      <nav className={styles['business-menu']}>
        {groupedItems.map(renderGroup)}
        {otherItems.length ? renderGroup({ key: 'other', titleKey: 'sidebar.other', items: otherItems }) : null}
      </nav>
    </aside>
  );
};

export default BusinessSidebar;
