import { useCallback, useState } from 'react';
import { saveFleetCollectionScope, type FleetCollectionScope } from '@/apis/core-api/fleet-connection';
import { useFleetSettingAutoSave } from './useFleetSettingAutoSave';

type CollectionSelection = Pick<FleetCollectionScope, 'mode' | 'collectionIds'>;

export function useFleetCollectionScopeAutoSave({
  enabled,
  onSaved,
  onFailed,
}: {
  enabled: boolean;
  onSaved: (scope: FleetCollectionScope) => void;
  onFailed: () => void;
}) {
  const [draft, setDraft] = useState<CollectionSelection>();
  const { saved, saving, failed, reset, schedule } = useFleetSettingAutoSave<CollectionSelection, FleetCollectionScope>(
    {
      enabled,
      onSaved,
      onFailed,
      save: (config, revision) => saveFleetCollectionScope({ ...config, expectedRevision: revision }),
      isSame: (selection, current) => {
        if (selection.mode !== current.mode) return false;
        if (selection.mode === 'all') return true;
        const currentIds = new Set(current.collectionIds);
        return (
          selection.collectionIds.length === currentIds.size &&
          selection.collectionIds.every((id) => currentIds.has(id))
        );
      },
    }
  );
  const resetScope = useCallback(
    (value?: FleetCollectionScope) => {
      reset(value);
      setDraft((previous) =>
        value?.mode === 'all' && previous?.collectionIds.length
          ? { mode: 'all', collectionIds: previous.collectionIds }
          : undefined
      );
    },
    [reset]
  );
  const changeScope = (value: CollectionSelection) => {
    setDraft(value);
    schedule(value, 250);
  };
  return { selection: draft ?? saved, saving, failed, resetScope, changeScope };
}
