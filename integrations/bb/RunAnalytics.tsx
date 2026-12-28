import type { ReactNode } from "react";
import type { Reliability } from "./reliability.js";

export type RunReport = {
  duration: string;
  timingPartial: boolean;
  callsPartial: boolean;
  files: { path: string; added: number | null; removed: number | null }[];
  segments: { label: string; ms: number }[];
  insight: string | null;
  metrics: { label: string; value: string }[];
  notes: string[];
  acceptance: { label: string; value: string; ok: boolean | null }[];
};

const sectionStyle = { borderTop: '1px solid var(--border)', paddingBlock: '0.75rem' };
const headingStyle = { margin: '0 0 0.5rem', fontSize: 'inherit', fontWeight: 600 };
const listStyle = { listStyle: 'none', margin: 0, padding: 0 };
const rowStyle = { display: 'flex', flexWrap: 'wrap', justifyContent: 'space-between', gap: '0.25rem 0.75rem', paddingBlock: '0.2rem' } as const;
const mutedStyle = { color: 'var(--muted-foreground)' };
const chartColors = new Map([
  ['Разведка', 'bg-[#4169ae] dark:bg-[#89b4fa]'],
  ['План и его ревью', 'bg-[#087f75] dark:bg-[#2dd4bf]'],
  ['Код и тесты', 'bg-[#946400] dark:bg-[#f9c74f]'],
  ['Проверка и воспроизведение', 'bg-[#8450b0] dark:bg-[#c084fc]'],
  ['Ревью результата', 'bg-[#ad3554] dark:bg-[#fb7185]'],
  ['Анализ дополнений', 'bg-[#4f7728] dark:bg-[#a6da95]'],
  ['Публикация', 'bg-[#af5225] dark:bg-[#fb923c]'],
  ['Применение изменений', 'bg-[#036b91] dark:bg-[#67d9f3]'],
  ['Параллельно', 'bg-[#5453a2] dark:bg-[#a5a2ff]'],
  ['Ожидание ответа', 'bg-[#865d3b] dark:bg-[#e4ab84]'],
  ['Остальное', 'bg-[#596b90] dark:bg-[#b8c0e0]'],
]);
const chartColor = (label: string) => chartColors.get(label) ?? 'bg-muted-foreground';
const seconds = new Intl.NumberFormat('ru', { maximumFractionDigits: 2 });
const percent = new Intl.NumberFormat('ru', { style: 'percent' });
const count = new Intl.NumberFormat('ru');
const numberStyle = { fontVariantNumeric: 'tabular-nums', whiteSpace: 'nowrap' } as const;
type CompactMetrics = { added: number | null; removed: number | null };

function signedCount(value: number, sign: '+' | '−') {
  return <span className={sign === '+' ? 'text-emerald-700 dark:text-emerald-300' : 'text-red-700 dark:text-red-300'}>{sign}{count.format(value)}</span>;
}

function lineCounts(added: number | null, removed: number | null) {
  if (added === null || removed === null) return <abbr title="Нет данных о строках" aria-label="Нет данных о строках">—</abbr>;
  if (added === 0 && removed === 0) return <span style={mutedStyle}>0 строк</span>;
  return <>{added > 0 && signedCount(added, '+')}{added > 0 && removed > 0 && ' '}{removed > 0 && signedCount(removed, '−')}</>;
}

const cohortLabels = { working: 'Рабочие запуски', diagnostic: 'Диагностические запуски', unclassified: 'Старые запуски без отметки' } as const;
const displayCount = (value: number | null) => value === null ? 'нет данных' : count.format(value);
const coverage = (measured: number, runs: number) => ` (учтено запусков: ${count.format(measured)} из ${count.format(runs)})`;

export function RunReliability({ data, elapsed }: { data: Reliability; elapsed: (ms: number) => string }) {
  return <section aria-label="Надёжность последних запусков" className="space-y-2 break-words">
    {(Object.keys(cohortLabels) as (keyof Reliability)[]).map(key => {
      const group = data[key];
      const { repairUsage: usage, answers, waitMs } = group;
      const assessed = group.firstAttempt + group.recovered + group.stopped;
      return <details key={key} open={key === 'working' ? true : undefined}>
        <summary className="w-fit cursor-pointer font-medium focus-visible:outline focus-visible:outline-2 focus-visible:outline-ring">
          {cohortLabels[key]}: {count.format(group.runs)}
        </summary>
        {group.runs > 0 && <ul className="space-y-1 text-muted-foreground">
          <li>Успех с первой попытки: {count.format(group.firstAttempt)}{key === 'working' && assessed > 0 && ` из ${count.format(assessed)}`}</li>
          <li>Успех после восстановления: {count.format(group.recovered)}{key === 'working' && assessed > 0 && ` из ${count.format(assessed)}`}</li>
          <li>Успешные запуски без данных о восстановлении: {count.format(group.successUnclassified)}</li>
          <li>Подтверждённые остановки: {count.format(group.stopped)}{group.stopReasons.length > 0 && ` · ${group.stopReasons
            .map(({ code, count: n }) => `${code ?? 'код не указан'} × ${count.format(n)}`).join(', ')}`}</li>
          <li>Исход не подтверждён: {count.format(group.unknown)} · в работе: {count.format(group.running)}</li>
          <li>Вопросов в журналах: {group.observedRuns ? count.format(group.questions) : 'нет данных'}{coverage(group.observedRuns, group.runs)}</li>
          <li>Принято ответов: {displayCount(answers.total)}{coverage(answers.runs, group.runs)}</li>
          <li>Время ожидания ответа по замерам: {waitMs.total === null ? 'нет данных' : elapsed(waitMs.total)}{coverage(waitMs.runs, group.runs)}</li>
          <li>Переделки по ролям: {group.observedRuns ? `план ${count.format(group.reworks.plan)} · код ${count.format(group.reworks.code)} · тесты ${count.format(group.reworks.tests)}` : 'нет данных'}</li>
          <li>Повторные запуски ролей после сбоя: {group.startRetries || usage.runs ? count.format(group.startRetries) : 'нет данных'}</li>
          <li>Ошибки формата по моделям: {group.formatErrors.length ? group.formatErrors
            .map(({ model, count: n }) => `${model} × ${displayCount(n)}`).join(', ') : usage.runs ? 'не зафиксированы' : 'нет данных'}</li>
          <li>Вызовы Pi для исправлений: {displayCount(usage.calls)}{coverage(usage.runs, group.runs)}</li>
          <li>Токены на исправления: {usage.measured ? displayCount(usage.tokens) : 'нет измерений'}
            {usage.calls !== null && ` (измерено ${displayCount(usage.measured)} из ${displayCount(usage.calls)} вызовов)`}</li>
        </ul>}
      </details>;
    })}
  </section>;
}

export function RunAnalytics({ data, summary, compact, structureOnly, onOpen, placeholder }: {
  data?: RunReport; summary?: string; compact: CompactMetrics; structureOnly?: boolean; onOpen: () => void; placeholder?: ReactNode;
}) {
  const totalMs = data?.segments.reduce((sum, { ms }) => sum + ms, 0) ?? 0;
  const proportional = !!data && !data.timingPartial && totalMs > 0;

  return (
    <details className="min-w-0 rounded-md bg-muted/50 px-2.5 text-xs leading-normal [overflow-wrap:anywhere]"
      onToggle={event => { if (event.currentTarget.open) onOpen(); }}>
      <summary className="cursor-pointer py-1.5 font-medium focus-visible:outline focus-visible:outline-2 focus-visible:outline-ring">
        Аналитика{' '}
        <span className="ml-1 inline-block" style={numberStyle}>{lineCounts(compact.added, compact.removed)}</span>
      </summary>
      {structureOnly && <p className="pb-2 font-medium text-amber-800 dark:text-amber-300">Проверена только структура. Тесты проекта не запускались</p>}
      {data ? <>
        <section style={sectionStyle}>
          <h3 style={headingStyle}>Приёмка</h3>
          {summary && <p style={mutedStyle}>{summary}</p>}
          <dl style={{ margin: 0 }}>
            {data.acceptance.map(({ label, value, ok }, index) => (
              <div key={index} style={rowStyle}>
                <dt style={{ minWidth: 0 }}>{label}</dt>
                <dd className={ok === true ? 'text-emerald-700 dark:text-emerald-300' : ok === false ? 'text-red-700 dark:text-red-300' : 'text-muted-foreground'}
                  style={{ margin: 0, minWidth: 0 }}>
                  <span aria-hidden="true">{ok === true ? '✓ ' : ok === false ? '✗ ' : '— '}</span>{value}
                </dd>
              </div>
            ))}
          </dl>
        </section>
        <section style={sectionStyle}>
          <h3 style={headingStyle}>Изменения в патче</h3>
          {data.files.length === 0 ? <p style={mutedStyle}>Нет данных о путях к файлам</p> : (
            <ul className="divide-y divide-border" style={listStyle}>
              {data.files.map(({ path, added, removed }) => (
                <li key={path} style={rowStyle}>
                  <code style={{ minWidth: 0, overflowWrap: 'anywhere' }}>{path}</code>
                  <span style={numberStyle}>{lineCounts(added, removed)}</span>
                </li>
              ))}
            </ul>
          )}
        </section>
        <section style={sectionStyle}>
          <div style={{ ...rowStyle, alignItems: 'baseline' }}>
            <h3 style={headingStyle}>Куда ушло время</h3><span style={numberStyle}>{data.duration}</span>
          </div>
          {data.timingPartial && data.segments.length > 0 && <p style={mutedStyle}>Разбивка времени неполная</p>}
          {data.segments.length === 0 ? <p style={mutedStyle}>Нет разбивки по времени</p> : (
            <>
              {proportional && (
                <div aria-hidden="true" style={{ display: 'flex', height: '0.5rem', gap: 1, overflow: 'hidden', borderRadius: '0.25rem', marginBottom: '0.5rem' }}>
                  {data.segments.map(({ label, ms }) => (
                    <span key={label} className={chartColor(label)} style={{ flex: `${ms / totalMs} 1 0`, minWidth: 1 }} />
                  ))}
                </div>
              )}
              <ul style={listStyle}>
                {data.segments.map(({ label, ms }) => (
                  <li key={label} style={rowStyle}>
                    <span style={{ minWidth: 0 }}>
                      <span aria-hidden="true" className={chartColor(label)} style={{ display: 'inline-block', width: '0.5rem', height: '0.5rem', borderRadius: '0.125rem', marginInlineEnd: '0.4rem' }} />
                      {label === 'Разведка' ? 'Поиск файлов' : label}
                    </span>
                    <span style={{ ...mutedStyle, ...numberStyle }}>{ms < 10 ? `${ms} мс` : `${seconds.format(ms / 1000)} с`}
                      {proportional && <> · {ms / totalMs < 0.01 ? '<1%' : percent.format(ms / totalMs)}</>}</span>
                  </li>
                ))}
              </ul>
            </>
          )}
          {data.insight !== null && <p style={mutedStyle}>{data.insight}</p>}
        </section>
        <section style={sectionStyle}>
          <h3 style={headingStyle}>Запросы и повторная работа</h3>
          {data.callsPartial && <p style={mutedStyle}>Метрики Pi неполные. В отчёте только подтверждённые данные</p>}
          <dl className="mt-2 grid gap-1.5 tabular-nums" style={{ gridTemplateColumns: 'repeat(auto-fit, minmax(min(100%, 8rem), 1fr))' }}>
            {data.metrics.filter(({ value }) => value !== 'Не измерено').map(({ label, value }) => (
              <div key={label} className="min-w-0 rounded-md bg-card px-2 py-1.5">
                <dt style={mutedStyle}>{label}</dt>
                <dd style={{ margin: 0, fontSize: '1rem', fontWeight: 600 }}>{value}</dd>
              </div>
            ))}
          </dl>
        </section>
        {data.notes.length > 0 && <details style={sectionStyle}>
          <summary className="cursor-pointer font-medium focus-visible:outline focus-visible:outline-2 focus-visible:outline-ring">Диагностика отчёта</summary>
          {data.notes.map((note, index) => <p key={index} style={mutedStyle}>{note}</p>)}
        </details>}
      </> : placeholder}
    </details>
  );
}
