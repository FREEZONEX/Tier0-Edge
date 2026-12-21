import { useSyncExternalStore } from 'react';
import { deleteNotifications } from '@/apis/core-api/notifications';
import { useBaseStore } from '@/stores/base';
import { getSessionHint } from '@/utils/auth-token';
import { createNotificationDeleteQueue } from './notification-delete-queue';
import { notifyNotificationChanged } from './notification-events';

const actor = () => {
  const userId = useBaseStore.getState().currentUserInfo?.sub;
  const session = getSessionHint();
  return userId && session ? `${userId}:${session}` : '';
};
export const notificationDeletions = createNotificationDeleteQueue({
  actor,
  remove: (ids, keepalive, expectedActor) => deleteNotifications(ids, keepalive, () => actor() === expectedActor),
  changed: notifyNotificationChanged,
});

useBaseStore.subscribe((state, previous) => {
  if (state.currentUserInfo?.sub !== previous.currentUserInfo?.sub) notificationDeletions.accountChanged();
});
window.addEventListener('pagehide', () => notificationDeletions.flush());

export const usePendingNotificationDeletes = () =>
  useSyncExternalStore(notificationDeletions.subscribe, notificationDeletions.getSnapshot);
