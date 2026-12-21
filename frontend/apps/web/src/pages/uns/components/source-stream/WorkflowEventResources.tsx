import { useMemo, useState } from 'react';
import { Alert, AutoComplete, Segmented, Select } from 'antd';
import type { Source } from '@/apis/core-api/source-stream';
import { useTranslate } from '@/hooks';
import ComButton from '@/components/com-button';
import { eventResources, type WorkflowSource } from './program-workflow';
import { MAX_SOURCE_RESOURCES } from './program-limits';
import { topicFolders, topicMatcher } from './workflow-topics';
import styles from './workflow.module.scss';

export default function WorkflowEventResources({
  source,
  resources,
  value,
  label,
  onChange,
}: {
  source: Source;
  resources: Map<string, string>;
  value: WorkflowSource;
  label: string;
  onChange: (refs: string[]) => void;
}) {
  const t = useTranslate();
  const mqtt = source.protocol === 'mqtt';
  const selected = eventResources(value);
  const activeFilter = mqtt && selected.length === 1 && /[+#]/.test(value.resource) ? value.resource.slice(5) : '';
  const [mode, setMode] = useState('topics');
  const [folder, setFolder] = useState<string>();
  const [pattern, setPattern] = useState(activeFilter);
  const { options, topics, filters } = useMemo(() => {
    const topics: string[] = [];
    const filters: string[] = [];
    const options = Array.from(resources, ([ref, name]) => {
      const topic = ref.replace(/^mqtt:/, '');
      if (mqtt) {
        if (/[+#]/.test(topic)) filters.push(topic);
        else topics.push(topic);
      }
      return { value: ref, label: mqtt ? topic : name || ref };
    });
    return { options, topics, filters };
  }, [resources, mqtt]);
  const folders = useMemo(() => (mode === 'folders' ? topicFolders(topics) : []), [topics, mode]);
  const filter = mode === 'folders' ? folder : mode === 'filter' ? pattern : activeFilter;
  const dynamic = !!filter && filters.includes(filter);
  const matches = useMemo(() => (filter ? topics.filter(topicMatcher(filter)) : []), [topics, filter]);
  const added = dynamic ? ['mqtt:' + filter] : matches.map((topic) => 'mqtt:' + topic);
  const next = [...new Set([...selected, ...added])];
  const overLimit = next.length > MAX_SOURCE_RESOURCES;
  return (
    <div className={styles.field}>
      <span>{label}</span>
      {mqtt && (
        <Segmented
          block
          value={mode}
          onChange={(next) => {
            setMode(next);
            if (next === 'filter' && activeFilter) setPattern(activeFilter);
          }}
          options={[
            { value: 'topics', label: t('Workflow.pickTopics') },
            { value: 'folders', label: t('Workflow.pickFolder') },
            { value: 'filter', label: t('Workflow.pickFilter') },
          ]}
        />
      )}
      {mode === 'folders' && (
        <Select
          showSearch
          allowClear
          aria-label={t('Workflow.pickFolder')}
          placeholder={t('Workflow.pickFolder')}
          value={folder}
          options={folders}
          onChange={setFolder}
        />
      )}
      {mode === 'filter' && (
        <AutoComplete
          allowClear
          aria-label={t('Workflow.pickFilter')}
          placeholder="factory/+/temperature"
          value={pattern}
          options={filters.map((value) => ({ value }))}
          onChange={(v: string) => setPattern(v)}
        />
      )}
      {filter && (
        <div className={styles['field']}>
          <span>{t('Workflow.knownMatches', { count: matches.length })}</span>
          {dynamic && <span>{t('Workflow.liveFilter')}</span>}
          {mode !== 'topics' &&
            (overLimit ? (
              <Alert
                type="warning"
                showIcon
                message={t('Workflow.folderLimit', { filter, count: MAX_SOURCE_RESOURCES })}
              />
            ) : (
              !selected.includes('mqtt:' + filter) && (
                <ComButton
                  disabled={next.length === selected.length}
                  onClick={() => {
                    onChange(next);
                    setMode('topics');
                  }}
                >
                  {t(dynamic ? 'Workflow.addFilter' : 'Workflow.addMatches')}
                </ComButton>
              )
            ))}
        </div>
      )}
      <Select
        mode="multiple"
        showSearch
        allowClear
        virtual
        maxTagCount={2}
        maxCount={MAX_SOURCE_RESOURCES}
        optionFilterProp="label"
        aria-label={label}
        placeholder={label}
        value={selected}
        options={options}
        onChange={onChange}
      />
      {selected.length > 1 && (
        <span>{t(mqtt ? 'Workflow.selectedTopics' : 'Workflow.selectedResources', { count: selected.length })}</span>
      )}
    </div>
  );
}
