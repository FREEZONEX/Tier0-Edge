import { useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { AutoComplete, Collapse, Input, Popover, Select, Tabs } from 'antd';
import { Add, Close, DataReference } from '@carbon/icons-react';
import { useTranslate } from '@/hooks';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import { outputPaths, type WorkflowTrace, type WorkflowValue } from './program-workflow';
import { displayValue, outputAt } from './workflow-data';
import styles from './workflow.module.scss';

export interface WorkflowFieldTest {
  scope: object;
  render: (stepId: string, onPassed: () => void) => ReactNode;
}

export default function WorkflowValueEditor({
  value,
  onChange,
  steps,
  results = [],
  label,
  fieldTest,
  suggestions,
  placeholder,
  invalid,
  disabled = false,
  allowJSON = true,
}: {
  value: WorkflowValue;
  onChange: (value: WorkflowValue) => void;
  steps: { value: string; label: string; paths?: string[]; referenced?: boolean }[];
  results?: WorkflowTrace[];
  label: string;
  fieldTest: WorkflowFieldTest;
  suggestions?: { value: string; label: string }[];
  placeholder?: string;
  invalid?: boolean;
  disabled?: boolean;
  allowJSON?: boolean;
}) {
  const t = useTranslate();
  const inputRow = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState('');
  const [test, setTest] = useState<{ step: string; scope: object }>();
  useLayoutEffect(() => {
    if (!open || disabled) return;
    // 测试结果展开后，原来的字段可能已经移出配置面板。
    const revealInput = () => inputRow.current?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
    revealInput();
    window.addEventListener('resize', revealInput);
    return () => window.removeEventListener('resize', revealInput);
  }, [open, disabled]);
  const testedStep = test?.scope === fieldTest.scope && steps.find((step) => step.value === test.step);
  const source = value.kind === 'field' ? steps.find((step) => step.value === value.step) : undefined;
  const trace = value.kind === 'field' ? results.find((step) => step.id === value.step) : undefined;
  const preview = value.kind === 'field' && trace ? outputAt(trace.output, value.path) : undefined;
  const select = (step: string, path: string) => {
    onChange({ kind: 'field', step, path });
    setOpen(false);
    setSearch('');
  };
  const groups = steps
    .map((step) => {
      const result = results.find((item) => item.id === step.value);
      const paths = result ? outputPaths(result.output) : (step.paths ?? []);
      const fields = ['', ...paths].filter((path) =>
        `${step.label} ${path || t('Workflow.entireOutput')} ${result ? displayValue(outputAt(result.output, path)) : ''}`
          .toLowerCase()
          .includes(search.toLowerCase())
      );
      return { step, result, fields };
    })
    .filter(({ step, result, fields }) => (!result && !step.paths) || fields.length);
  const picker = (
    <div className={styles['data-picker']}>
      <div className={styles['picker-heading']}>
        <strong>{t('Workflow.insertData')}</strong>
        <ComButton type="text" aria-label={t('Workflow.closePicker')} icon={<Close />} onClick={() => setOpen(false)} />
      </div>
      <Tabs
        items={[
          {
            key: 'data',
            label: t('Workflow.previousStep'),
            children: (
              <>
                <Input.Search
                  className={styles['picker-search']}
                  aria-label={t('Workflow.searchFields')}
                  placeholder={t('Workflow.searchFields')}
                  value={search}
                  onChange={(event) => setSearch(event.target.value)}
                  allowClear
                />
                <div className={styles['picker-results']}>
                  {groups.length ? (
                    <Collapse
                      ghost
                      defaultActiveKey={source?.value ?? steps.at(-1)?.value}
                      items={groups.map(({ step, result, fields }) => ({
                        key: step.value,
                        label: step.label,
                        children: (
                          <>
                            {!result && step.referenced && (
                              <span className={styles['muted-text']}>{t('Workflow.referencedFields')}</span>
                            )}
                            {fields.map((path) => (
                              <button
                                type="button"
                                key={path}
                                className={styles['data-option']}
                                onClick={() => select(step.value, path)}
                              >
                                <span>{path || t('Workflow.entireOutput')}</span>
                                {result && (
                                  <span className={styles['muted-text']}>
                                    {displayValue(outputAt(result.output, path))}
                                  </span>
                                )}
                              </button>
                            ))}
                            {!result && (
                              <div className={styles['empty-data']}>
                                {!fields.length && <span>{t('Workflow.testToSeeFields')}</span>}
                                <ComButton
                                  size="small"
                                  onClick={() => {
                                    setOpen(false);
                                    setTest({ step: step.value, scope: fieldTest.scope });
                                  }}
                                >
                                  {t('Workflow.testStep')}
                                </ComButton>
                              </div>
                            )}
                          </>
                        ),
                      }))}
                    />
                  ) : (
                    <p className={styles['muted-text']}>{t('Workflow.noFields')}</p>
                  )}
                </div>
              </>
            ),
          },
          {
            key: 'advanced',
            label: t('Workflow.advancedValue'),
            children: (
              <div className={styles['form-stack']}>
                <Select
                  aria-label={`${label} · ${t('Workflow.valueMode')}`}
                  value={value.kind}
                  options={(allowJSON ? ['text', 'json', 'field'] : ['text', 'field']).map((kind) => ({
                    value: kind,
                    label: t(`Workflow.value.${kind}`),
                  }))}
                  onChange={(kind) =>
                    onChange(
                      kind === 'field'
                        ? { kind, step: steps[steps.length - 1]?.value ?? 'trigger', path: '' }
                        : { kind, value: '' }
                    )
                  }
                />
                {value.kind === 'field' && (
                  <>
                    <Select
                      aria-label={`${label} · ${t('Workflow.previousStep')}`}
                      value={source?.value}
                      placeholder={t('Workflow.insertData')}
                      options={steps}
                      status={source ? undefined : 'error'}
                      onChange={(step) => onChange({ ...value, step, path: source ? '' : value.path })}
                    />
                    <AutoComplete
                      aria-label={`${label} · ${t('Workflow.fieldPath')}`}
                      value={value.path}
                      placeholder={t('Workflow.wholeOutput')}
                      onChange={(path) => onChange({ ...value, path })}
                      options={outputPaths(trace?.output).map((path) => ({ value: path }))}
                      filterOption={(input, option) =>
                        String(option?.value).toLowerCase().includes(input.toLowerCase())
                      }
                    />
                  </>
                )}
              </div>
            ),
          },
        ]}
      />
    </div>
  );
  return (
    <div className={styles['value-editor']}>
      <div className={styles['value-input']} ref={inputRow}>
        {value.kind === 'field' ? (
          <div className={styles['reference-value']}>
            <button
              type="button"
              disabled={disabled}
              aria-invalid={!source || invalid || undefined}
              className={styles['reference-chip']}
              onClick={() => setOpen(true)}
            >
              <DataReference size={16} />
              <span className={!source || invalid ? styles['field-error'] : undefined}>
                {source?.label ?? t('Workflow.insertData')} / {value.path || t('Workflow.entireOutput')}
              </span>
            </button>
            <ComButton
              type="text"
              size="small"
              disabled={disabled}
              aria-label={`${label} · ${t('Workflow.clearValue')}`}
              icon={<Close />}
              onClick={() => onChange({ kind: 'text', value: '' })}
            />
          </div>
        ) : value.kind === 'json' ? (
          <Input.TextArea
            aria-label={label}
            disabled={disabled}
            aria-invalid={invalid || undefined}
            status={invalid ? 'error' : undefined}
            autoSize={{ minRows: 2, maxRows: 7 }}
            value={value.value}
            placeholder={t('Workflow.jsonValue')}
            onChange={(event) => onChange({ ...value, value: event.target.value })}
          />
        ) : suggestions ? (
          <AutoComplete
            aria-label={label}
            disabled={disabled}
            aria-invalid={invalid || undefined}
            status={invalid ? 'error' : undefined}
            value={value.value}
            placeholder={placeholder ?? t('Workflow.valuePlaceholder')}
            options={suggestions}
            filterOption={(input, option) => {
              const q = input.trim().toLowerCase();
              if (!q) return true;
              return (
                String(option?.value ?? '')
                  .toLowerCase()
                  .includes(q) ||
                String(option?.label ?? '')
                  .toLowerCase()
                  .includes(q)
              );
            }}
            onChange={(next) => onChange({ ...value, value: next })}
          />
        ) : (
          <Input
            aria-label={label}
            disabled={disabled}
            aria-invalid={invalid || undefined}
            status={invalid ? 'error' : undefined}
            value={value.value}
            placeholder={placeholder ?? t('Workflow.valuePlaceholder')}
            onChange={(event) => onChange({ ...value, value: event.target.value })}
          />
        )}
        <Popover open={!disabled && open} onOpenChange={setOpen} trigger="click" placement="left" content={picker}>
          <ComButton disabled={disabled} aria-label={`${label} · ${t('Workflow.insertData')}`} icon={<Add />} />
        </Popover>
      </div>
      {testedStep && !disabled && (
        <ProModal
          open
          title={`${t('Workflow.test')} · ${testedStep.label}`}
          footer={null}
          onCancel={() => setTest(undefined)}
        >
          {fieldTest.render(testedStep.value, () => {
            setTest(undefined);
            setSearch('');
            setOpen(true);
          })}
        </ProModal>
      )}
      {value.kind === 'field' && source && (
        <span className={styles['muted-text']}>
          {trace
            ? preview === undefined
              ? t('Workflow.missingField')
              : `${t('Workflow.exampleValue')}: ${displayValue(preview)}`
            : t('Workflow.noTestData')}
        </span>
      )}
    </div>
  );
}
