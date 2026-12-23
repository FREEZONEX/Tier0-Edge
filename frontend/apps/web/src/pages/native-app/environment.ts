import type { NativeAppEnvironment } from '@/apis/core-api/native-app';

// A saved value belongs to its stage, even when another stage uses the same name.
export function savedSecretStatus(
  saved: NativeAppEnvironment[],
  current: NativeAppEnvironment[],
  variable: NativeAppEnvironment
) {
  if (variable.value !== undefined) return;
  const key = variable.key.trim();
  const previous = saved.filter((item) => item.key === key);
  const exact = previous.find((item) => item.scope === variable.scope || item.scope === 'both');
  if (exact) return exact.secret && exact.configured ? 'retained' : undefined;
  const secrets = previous.filter((item) => item.secret && item.configured);
  if (variable.scope === 'both') return secrets.length === 1 ? 'retained' : undefined;
  if (secrets.some((old) => !current.some((item) => item.key.trim() === key && item.scope === old.scope))) {
    return 'moved';
  }
}
