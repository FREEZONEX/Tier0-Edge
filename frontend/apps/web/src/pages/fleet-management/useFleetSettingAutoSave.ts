import { useCallback, useLayoutEffect, useRef, useState } from 'react';

type AutoSaveOptions<T, R> = {
  enabled: boolean;
  save: (config: T, revision: number) => Promise<R>;
  isSame: (config: T, saved: R) => boolean;
  onSaved?: (saved: R) => void;
  onFailed?: () => void;
};

type Queue<T, R> = {
  saved?: R;
  pending?: { config: T; readyAt: number };
  timer?: number;
  running: boolean;
  generation: number;
  mounted: boolean;
};

export function useFleetSettingAutoSave<T, R extends { revision: number }>(options: AutoSaveOptions<T, R>) {
  const [saved, setSaved] = useState<R>();
  const [saving, setSaving] = useState(false);
  const [failed, setFailed] = useState(false);
  const latest = useRef(options);
  const queue = useRef<Queue<T, R>>({ running: false, generation: 0, mounted: false });

  useLayoutEffect(() => {
    latest.current = options;
  }, [options]);

  const run = useCallback(function drain() {
    const state = queue.current;
    window.clearTimeout(state.timer);
    state.timer = undefined;
    if (state.running) return;

    const { pending, saved: current } = state;
    const callbacks = latest.current;
    if (!callbacks.enabled || !pending || !current || callbacks.isSame(pending.config, current)) {
      state.pending = undefined;
      if (state.mounted) setSaving(false);
      return;
    }
    const remaining = pending.readyAt - Date.now();
    if (remaining > 0) {
      state.timer = window.setTimeout(drain, remaining);
      return;
    }

    state.pending = undefined;
    state.running = true;
    const generation = state.generation;
    void Promise.resolve()
      .then(() => callbacks.save(pending.config, current.revision))
      .then(
        (result) => {
          if (state.generation !== generation) return;
          state.saved = result;
          if (state.mounted) {
            setSaved(result);
            latest.current.onSaved?.(result);
          }
        },
        () => {
          if (state.generation !== generation) return;
          // 响应丢失时不能确定旧版本是否仍有效，刷新后再提交。
          state.pending = undefined;
          if (state.mounted) setFailed(true);
          latest.current.onFailed?.();
        }
      )
      .finally(() => {
        state.running = false;
        drain();
      });
  }, []);

  const cancelPending = useCallback(() => {
    queue.current.pending = undefined;
    run();
  }, [run]);

  const reset = useCallback(
    (value?: R) => {
      const state = queue.current;
      state.generation++;
      state.saved = value;
      setSaved(value);
      setFailed(false);
      cancelPending();
    },
    [cancelPending]
  );

  const schedule = useCallback(
    (config: T, delayMs = 0) => {
      const state = queue.current;
      if (!latest.current.enabled || !state.saved) return;
      state.pending = { config, readyAt: Date.now() + delayMs };
      setFailed(false);
      setSaving(true);
      run();
    },
    [run]
  );

  useLayoutEffect(() => {
    const state = queue.current;
    state.mounted = true;
    return () => {
      state.mounted = false;
      // 关闭页面或弹窗时，完成已经编辑的有效设置。
      if (state.pending) state.pending.readyAt = 0;
      run();
    };
  }, [run]);

  useLayoutEffect(() => {
    if (!options.enabled) cancelPending();
  }, [cancelPending, options.enabled]);

  return { saved, saving, failed, reset, schedule, cancelPending };
}
