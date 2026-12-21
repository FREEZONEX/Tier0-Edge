/** 延迟删除与 React 生命周期解耦；卸载消息栏不能提前删除或丢失撤销窗口。 */
export const NOTIFICATION_UNDO_MS = 5000;

interface PendingDelete {
  actor: string;
  timer?: ReturnType<typeof setTimeout>;
  committing: boolean;
  onError: () => void;
  onDone: () => void;
}

export function createNotificationDeleteQueue(dependencies: {
  actor: () => string;
  remove: (ids: string[], keepalive: boolean, actor: string) => Promise<void>;
  changed: () => void;
}) {
  const pending = new Map<string, PendingDelete>();
  const listeners = new Set<() => void>();
  let snapshot: string[] = [];
  const emit = () => {
    snapshot = [...pending.keys()];
    listeners.forEach((listener) => listener());
  };
  const commit = async (id: string, keepalive = false) => {
    const entry = pending.get(id);
    if (!entry || entry.committing) return;
    clearTimeout(entry.timer);
    if (entry.actor !== dependencies.actor()) {
      pending.delete(id);
      emit();
      return;
    }
    entry.committing = true;
    try {
      // 在进入请求前检查身份；退出/换号会取消尚未提交的删除，不借用新账号执行。
      await dependencies.remove([id], keepalive, entry.actor);
    } catch {
      if (entry.actor === dependencies.actor()) entry.onError();
    } finally {
      if (pending.get(id) === entry) {
        pending.delete(id);
        emit();
      }
      if (entry.actor === dependencies.actor()) {
        entry.onDone();
        dependencies.changed();
      }
    }
  };
  return {
    subscribe(listener: () => void) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    getSnapshot: () => snapshot,
    stage(id: string, onError: () => void, onDone: () => void): boolean {
      const actor = dependencies.actor();
      if (!actor || pending.has(id)) return false;
      const entry: PendingDelete = { actor, onError, onDone, committing: false };
      pending.set(id, entry);
      entry.timer = setTimeout(() => {
        void commit(id);
      }, NOTIFICATION_UNDO_MS);
      emit();
      return true;
    },
    undo(id: string): boolean {
      const entry = pending.get(id);
      if (!entry || entry.committing || entry.actor !== dependencies.actor()) return false;
      clearTimeout(entry.timer);
      pending.delete(id);
      emit();
      entry.onDone();
      return true;
    },
    accountChanged() {
      for (const [id, entry] of pending) {
        if (entry.actor === dependencies.actor()) continue;
        clearTimeout(entry.timer);
        pending.delete(id);
        entry.onDone();
      }
      emit();
    },
    flush() {
      for (const id of pending.keys()) void commit(id, true);
    },
  };
}
