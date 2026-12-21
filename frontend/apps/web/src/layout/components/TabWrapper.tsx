import { type ReactNode, Suspense, useContext, useMemo, useRef, useState } from 'react';
import { Spin } from 'antd';
import { TabsLifecycleContext } from '@/contexts/tabs-lifecycle-context.ts';
import { useMount, useUpdateEffect } from 'ahooks';
import { type Location, NavigationType, UNSAFE_LocationContext } from 'react-router';

const TabWrapper = ({
  children,
  isActive,
  isCurrent,
  location,
}: {
  children: ReactNode;
  isActive: boolean;
  isCurrent: boolean;
  location: Location;
}) => {
  const browserLocation = useContext(UNSAFE_LocationContext);
  // 路由匹配与页签缓存可能分两次更新。旧页面只能读取自己的 location。
  const isCurrentRoute = isCurrent && browserLocation.location.pathname === location.pathname;
  const cachedLocation = useMemo(() => ({ location, navigationType: NavigationType.Pop }), [location]);
  const [activated, setActivated] = useState(isActive);
  const isFirstRender = useRef(true);
  const isShowRef = useRef(true);

  useMount(() => {
    isFirstRender.current = false;
  });

  useUpdateEffect(() => {
    if (isActive && !activated) {
      setActivated(true);
      isShowRef.current = true;
    } else if (!isActive && activated) {
      setActivated(false);
      isShowRef.current = false;
    }
  }, [isActive, activated]); // 监听 isActive 和 activated 的变化

  const activate = (callback: () => void) => {
    if (!activated && isActive && !isFirstRender.current) {
      callback();
    }
  };

  const unActivate = (callback: () => void) => {
    if (activated && !isActive) {
      callback();
    }
  };

  return (
    <TabsLifecycleContext.Provider value={{ activate, unActivate, isShowRef, isCurrent: isCurrentRoute }}>
      <Suspense
        fallback={
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'center', height: '100%' }}>
            <Spin />
          </div>
        }
      >
        <UNSAFE_LocationContext.Provider value={isCurrentRoute ? browserLocation : cachedLocation}>
          {children}
        </UNSAFE_LocationContext.Provider>
      </Suspense>
    </TabsLifecycleContext.Provider>
  );
};

export { TabWrapper };
