import { useRange } from '../utils/preferences';
// ANALYTICS EXPLORER — the /admin/usage report, exposed properly.
//
// The old design was ONE toggle called "granularity" that folded two
// independent questions into one enum: which DIMENSION do I split by, and
// which COLUMN do I care about. Choosing "Cache" silently meant "group by
// account" — you could not see cache spend per model, and you could not see
// token volume per client. Both axes are separate here:
//
//   split → group_by. Eight choices; the server has supported all eight
//           (store.usageGroupColumn) since M3 and the dashboard used three.
//   focus → which column the chart and the ranking emphasise. Free: the row
//           already carries every column, so a focus change re-reads the data
//           already in hand — no second request.
//   range → 24h / 7d / 30d / 1y.
//
// Every combination is still ONE /admin/usage query. Nothing here aggregates
// raw ledger rows in the browser; the SQL does it and this renders it.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import {
  BarChart, Bar, XAxis, YAxis, CartesianGrid, Tooltip, ResponsiveContainer, AreaChart, Area,
} from 'recharts';
import {
  usage, usageHours, turns, RANGE_HOURS, FOCUS_HINT, FOCUS_LABEL, SPLIT_HINT, SPLIT_LABEL,
  focusFormat, focusValue, RANGE_LABEL,
  type FocusKey, type RangeKey, type SplitKey, type TurnsResp, type UsageResp, type UsageRow,
} from '../utils/api';
import {
  ChartTooltip, BarList, CompositionBar, Panel, Sparkline, StatCard, VIZ, axisProps,
  catColor, chartGrid, cursorFill,
} from '../components/charts';
import { Reveal, Stagger, StaggerItem } from '../components/motion';
import {
  Chip, EmptyState, Mono, SectionLabel, Segmented, cx, fmtMs, formatTokens, nfmt, pct,
} from '../components/ui';
import { deltaNote, MAX_SPAN_H, priorFrom } from '../utils/lib';
import RecentFeed from './RecentFeed';

const SPLITS: SplitKey[] = ['global', 'day', 'account', 'model', 'client', 'alias', 'key', 'surface'];
const FOCI: FocusKey[] = ['tokens', 'cache', 'savings', 'reasoning', 'latency', 'errors'];
const RANGES: RangeKey[] = ['24h', '7d', '30d', '365d'];

// Which series a focus draws on a multi-series chart. `global` and named
// splits both read this; single-valued focuses (latency, errors, reasoning)
// draw one series rather than meaningless ones. Keys are LEDGER FIELDS —
// the chart reads row[s.key], so a key that is not a UsageRow field draws
// nothing (that is exactly how 'compression'/'savings'/'latency' drew no
// bars for their whole lives: the key was the focus NAME, not the column).
function seriesOf(focus: FocusKey): { key: keyof UsageRow | string; label: string; color: string }[] {
  switch (focus) {
    case 'cache':
      return [
        { key: 'cread', label: 'cached read', color: VIZ.cached },
        { key: 'cwrite', label: 'cached write', color: VIZ.out },
      ];
    case 'tokens':
      return [
        { key: 'tin', label: 'tokens in', color: VIZ.in },
        { key: 'tout', label: 'tokens out', color: VIZ.out },
      ];
    case 'savings':
      // Two mechanisms, two bars, two colours: compression actually rewrote
      // (and shipped a shorter prompt); the context-budget stage kept history
      // out. Either can be 0 — the zero-filter below drops those rows.
      // The compression series reads applied_saved, NOT saved: `saved` sums
      // the raw ledger column and sweeps in legacy declined rows (~21k tokens
      // from before the applied/notional split) — evidence, not savings.
      // applied_saved is SUM(tokens_saved) gated on compression_applied=1.
      return [
        { key: 'applied_saved', label: 'compression', color: VIZ.saved },
        { key: 'context_saved', label: 'context budget', color: VIZ.budget },
      ];
    case 'latency':
      return [{ key: 'p50_ttft_ms', label: 'p50 ttft', color: VIZ.latency }];
    case 'reasoning':
      return [{ key: 'reasoning', label: 'reasoning', color: VIZ.reasoning }];
    case 'errors':
      return [{ key: 'errors', label: 'errors', color: VIZ.error }];
  }
}

function focusColor(focus: FocusKey): string {
  switch (focus) {
    case 'cache': return VIZ.cached;
    case 'savings': return VIZ.saved;
    case 'reasoning': return VIZ.reasoning;
    case 'latency': return VIZ.latency;
    case 'errors': return VIZ.error;
    default: return VIZ.in;
  }
}

// Table columns the operator can sort by (click the header again to flip).
type SortCol = 'k' | 'calls' | 'tin' | 'tout' | 'cached' | 'reasoning' | 'saved' | 'p50' | 'errors' | 'errRate' | 'cacheHit' | 'avg';
const sortValue = (r: UsageRow, c: SortCol): number | string => {
  switch (c) {
    case 'k': return r.k;
    case 'calls': return r.calls;
    case 'tin': return r.tin;
    case 'tout': return r.tout;
    case 'cached': return r.cread + r.cwrite;
    case 'reasoning': return r.reasoning;
    case 'saved': return r.applied_saved;
    case 'p50': return r.p50_ttft_ms;
    case 'errors': return r.errors;
    case 'errRate': return r.calls > 0 ? r.errors / r.calls : 0;
    case 'cacheHit': { const d = r.tin + r.cread + r.cwrite; return d > 0 ? r.cread / d : 0; }
    case 'avg': return r.calls > 0 ? (r.tin + r.tout) / r.calls : 0;
  }
};

// Only these splits have a server-side Requests filter (the ledger columns
// account and model), so only their names are links.
const REQUEST_FILTER: Partial<Record<SplitKey, 'account' | 'model' | 'client' | 'alias'>> = { account: 'account', model: 'model', client: 'client', alias: 'alias' };

export default function Stats() {
  const [split, setSplit] = useState<SplitKey>('account');
  const [focus, setFocus] = useState<FocusKey>('tokens');
  const [range, setRange] = useRange();
  const [data, setData] = useState<UsageResp | null>(null);
  const [dayRows, setDayRows] = useState<UsageRow[]>([]);
  const [double, setDouble] = useState<UsageResp['totals'] | null>(null);
  const [sort, setSort] = useState<{ col: SortCol; dir: 'asc' | 'desc' } | null>(null);
  const [loading, setLoading] = useState(true);
  const [err, setErr] = useState<string | null>(null);

  // Only the newest load may write state: an older selection's response that
  // lands late is dropped instead of overwriting the current one.
  const loadGen = useRef(0);
  const load = useCallback(async () => {
    const gen = ++loadGen.current;
    setLoading(true);
    setErr(null);
    try {
      const hours = RANGE_HOURS[range];
      // The two extras are decoration on top of the report: a failure leaves
      // the trend / the comparison out rather than failing the page.
      const [r, days, dbl] = await Promise.all([
        usage(split, range),
        split === 'global' ? usage('day', range).catch(() => null) : Promise.resolve(null),
        hours * 2 <= MAX_SPAN_H ? usageHours('global', hours * 2).catch(() => null) : Promise.resolve(null),
      ]);
      if (gen === loadGen.current) {
        setData(r);
        setDayRows(days?.groups ?? []);
        setDouble(dbl ? dbl.totals : null);
      }
    } catch (e) {
      if (gen === loadGen.current) setErr(e instanceof Error ? e.message : String(e));
    } finally {
      if (gen === loadGen.current) setLoading(false);
    }
  }, [split, range]);

  useEffect(() => { load(); }, [load]);

  const rows = data?.groups ?? [];
  const totals = data?.totals;
  const fmt = focusFormat(focus);
  const series = seriesOf(focus);
  const isTime = split === 'day';

  // The Combo split shows ONLY combos. Direct model routes are recorded with
  // an alias of "ns/model" (contains '/') or the '(direct)' placeholder, and
  // combo names can never contain '/' — so the exact filter is defenseless.
  // Direct traffic stays visible in the totals cards and the Every-column
  // table is combo-scoped too; the ranked panel aside says what share of the
  // total the displayed rows are.
  const rawRows = useMemo(() => {
    if (split !== 'alias') return rows;
    return rows.filter((r) => !r.k.includes('/') && r.k !== '(direct)');
  }, [rows, split]);

  // Ranked rows. Split day → latest date first (a time listing reads newest
  // at top; the chart below reverses this into chronological order). Every
  // other split → focus-metric descending, biggest first — EXCEPT latency,
  // where "smallest is best" and the ranked table/chart read ascending.
  const ranked = useMemo(() => {
    const copy = [...rawRows];
    if (isTime) return copy.sort((a, b) => b.k.localeCompare(a.k));
    if (focus === 'latency') return copy.sort((a, b) => focusValue(focus, a) - focusValue(focus, b));
    return copy.sort((a, b) => focusValue(focus, b) - focusValue(focus, a));
  }, [rawRows, focus, isTime]);

  // Bars only exist when there is something to measure: a group whose focus
  // value is 0 draws no bar and no list row. (The Every-column table keeps
  // every row — zeros there render as '–', which is data.)
  const barRows = useMemo(() => ranked.filter((r) => focusValue(focus, r) > 0), [ranked, focus]);

  // Chart rows. Bar charts read barRows (zero groups dropped). The day area
  // chart trims only LEADING and TRAILING zero days: an interior zero day
  // must stay on a time axis, because dropping it compresses the line and
  // lies about when the neighbours happened.
  const chartRows = useMemo(() => {
    if (!isTime) return barRows;
    let start = 0;
    let end = ranked.length; // ranked is newest-first; trim both ends
    while (start < end && focusValue(focus, ranked[start]) === 0) start++;
    while (end > start && focusValue(focus, ranked[end - 1]) === 0) end--;
    return ranked.slice(start, end);
  }, [ranked, barRows, focus, isTime]);

  // The ranked panel's aside said "of total" next to a fixed 100% — the
  // share of the SUM of displayed rows (post-filter) vs the window total,
  // which is the number that actually moves when a filter applies.
  const rankedFocusSum = ranked.reduce((a, r) => a + focusValue(focus, r), 0);
  const totalFocus = totals ? focusValue(focus, totals) : 0;
  const isExpanded = data?.group_by != null && data.group_by !== '';
  const windowWord = { '24h': '24 hours', '7d': '7 days', '30d': '30 days', '365d': '365 days' }[range];
  const prior = totals && double ? priorFrom(totals, double) : null;
  const cmp = (cur: number, prev: number | undefined, bad = false) => (prior ? deltaNote(cur, prev, windowWord, bad) : undefined);

  // Real time series for the Everything view: one point per calendar day.
  const dayTrend = useMemo(() => [...dayRows].sort((a, b) => a.k.localeCompare(b.k)), [dayRows]);

  // The Every-column table: focus order by default, any column on request.
  const tableRows = useMemo(() => {
    if (!sort) return ranked;
    const sgn = sort.dir === 'asc' ? 1 : -1;
    return [...ranked].sort((a, b) => {
      const x = sortValue(a, sort.col); const y = sortValue(b, sort.col);
      return (typeof x === 'string' ? x.localeCompare(y as string) : x - (y as number)) * sgn;
    });
  }, [ranked, sort]);
  const sortBy = (col: SortCol) => setSort((cur) => (cur?.col === col ? { col, dir: cur.dir === 'asc' ? 'desc' : 'asc' } : { col, dir: col === 'k' ? 'asc' : 'desc' }));
  const linkField = REQUEST_FILTER[split];
  // '(none)' and '(direct)' are placeholders for an empty column, not values a
  // filter can match.
  const reqLink = (k: string) => (linkField && k !== '(none)' && k !== '(direct)' ? `/requests?${new URLSearchParams({ [linkField]: k, range })}` : undefined);

  return (
    <div className="space-y-5">
      {/* ── controls ─────────────────────────────────────────────────────── */}
      <div className="flex flex-col gap-3 rounded-xl border border-line bg-surface px-5 py-4">
        <div className="flex flex-wrap items-end justify-between gap-x-6 gap-y-3">
          <div>
            <SectionLabel>Split by</SectionLabel>
            <div className="mt-1.5">
              <Segmented
                label="Split the report by"
                options={SPLITS.map((s) => ({ key: s, label: SPLIT_LABEL[s], title: SPLIT_HINT[s] }))}
                value={split} onChange={setSplit} />
            </div>
          </div>
          <div>
            <SectionLabel>Focus</SectionLabel>
            <div className="mt-1.5">
              <Segmented
                label="Which metric to emphasise"
                options={FOCI.map((f) => ({ key: f, label: FOCUS_LABEL[f], title: FOCUS_HINT[f] }))}
                value={focus} onChange={setFocus} />
            </div>
          </div>
          <div>
            <SectionLabel>Range</SectionLabel>
            <div className="mt-1.5">
              <Segmented
                label="Time range"
                options={RANGES.map((r) => ({ key: r, label: RANGE_LABEL[r] }))}
                value={range} onChange={setRange} />
            </div>
          </div>
        </div>
      </div>

      {err && (
        <div role="alert" className="rounded-xl border border-bad/30 bg-bad-dim px-5 py-4 text-[13px] text-bad">
          {err}
          <button type="button" onClick={() => void load()} className="ml-3 underline underline-offset-2 hover:text-ink">retry</button>
        </div>
      )}

      {/* ── totals ──────────────────────────────────────────────────────── */}
      {totals && (
        <Stagger className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-4 xl:grid-cols-7">
          <StaggerItem>
            <StatCard label="Calls" value={nfmt(totals.calls)} sub={`${RANGE_LABEL[range]} window`} delta={cmp(totals.calls, prior?.calls)} />
          </StaggerItem>
          <StaggerItem>
            <StatCard label="Tokens in" value={formatTokens(totals.tin)} sub="not served from cache" delta={cmp(totals.tin, prior?.tin)} />
          </StaggerItem>
          <StaggerItem>
            <StatCard label="Tokens out" value={formatTokens(totals.tout)} sub={`${pct(totals.tout, totals.tin + totals.tout)} of volume`} delta={cmp(totals.tout, prior?.tout)} />
          </StaggerItem>
          {/* Share of ALL prompt tokens (in + cache reads + cache writes); the
              old sub divided by tokens in alone and printed "3033%". */}
          <StaggerItem>
            <StatCard label="Cache reads" value={formatTokens(totals.cread)}
              sub={`${pct(totals.cread, totals.tin + totals.cread + totals.cwrite)} of prompt tokens`} delta={cmp(totals.cread, prior?.cread)} />
          </StaggerItem>
          <StaggerItem>
            <StatCard label="Reasoning" value={formatTokens(totals.reasoning)}
              sub="billed as output, never shown" />
          </StaggerItem>
          <StaggerItem>
            <StatCard label="Removed by compression" value={formatTokens(totals.applied_saved)}
              tone={totals.applied_saved > 0 ? 'text-ok' : undefined}
              sub={totals.context_saved > 0 ? `+${formatTokens(totals.context_saved)} context budget` : 'shipped rewrites only'} />
          </StaggerItem>
          <StaggerItem>
            <StatCard
              label="Median first token"
              value={fmtMs(totals.p50_ttft_ms)}
              tone={totals.p50_ttft_ms > 0 ? undefined : 'text-mute'}
              sub={totals.p50_ttft_ms > 0 ? 'streaming calls only' : 'not measured yet'} />
          </StaggerItem>
        </Stagger>
      )}

      {/* ── chart ───────────────────────────────────────────────────────── */}
      {loading && !data && (
        <Panel label={<SectionLabel>loading…</SectionLabel>}>
          <div className="h-72 animate-pulse-soft rounded-lg bg-inset" />
        </Panel>
      )}

      {totals && data && !isExpanded && (
        <Panel
          label={<SectionLabel>Everything · last {RANGE_LABEL[range]}</SectionLabel>}
          aside={<Chip><Mono className="text-[11px]">totals only</Mono></Chip>}>
          <div className="grid gap-5 lg:grid-cols-[minmax(0,1fr)_minmax(0,1.1fr)]">
            <div>
              <p className="text-[13px] leading-relaxed text-dim">
                The totals above cover everything in this range. Pick an option
                under <span className="text-ink">Split by</span> to break them down.
              </p>
              <div className="mt-5">
                <SectionLabel>Token composition</SectionLabel>
                <div className="mt-2.5">
                  <CompositionBar parts={[
                    { key: 'tin', label: 'tokens in', value: totals.tin, color: VIZ.in },
                    { key: 'tout', label: 'tokens out', value: totals.tout, color: VIZ.out },
                    { key: 'cread', label: 'cached read', value: totals.cread, color: VIZ.cached },
                    { key: 'reasoning', label: 'reasoning', value: totals.reasoning, color: VIZ.reasoning },
                  ]} height={12} />
                </div>
                <ul className="mt-3 space-y-1.5">
                  {[
                    { key: 'tin', label: 'tokens in', value: totals.tin, color: VIZ.in },
                    { key: 'tout', label: 'tokens out', value: totals.tout, color: VIZ.out },
                    { key: 'cread', label: 'cached read', value: totals.cread, color: VIZ.cached },
                    { key: 'reasoning', label: 'reasoning', value: totals.reasoning, color: VIZ.reasoning },
                  ].map((p) => (
                    <li key={p.key} className="flex items-center gap-2 text-[13px]">
                      <span className="h-2 w-2 shrink-0 rounded-full" style={{ background: p.color }} />
                      <span className="text-dim">{p.label}</span>
                      <span className="tnum ml-auto font-mono text-ink">{formatTokens(p.value)}</span>
                      <span className="tnum w-12 text-right font-mono text-mute">
                        {pct(p.value, totals.tin + totals.tout + totals.cread + totals.reasoning)}
                      </span>
                    </li>
                  ))}
                </ul>
              </div>
            </div>
            <div>
              <SectionLabel>Trend · {FOCUS_LABEL[focus]} per day</SectionLabel>
              {dayTrend.length >= 2 ? (
                <>
                  <div className="mt-2.5"><Sparkline data={dayTrend.map((r) => focusValue(focus, r))} color={focusColor(focus)} height={64} /></div>
                  <div className="mt-1 flex justify-between text-[12px] text-mute">
                    <span>{dayTrend[0].k}</span><span>{dayTrend[dayTrend.length - 1].k}</span>
                  </div>
                </>
              ) : (
                <p className="mt-2.5 text-[13px] leading-relaxed text-mute">
                  There's less than two days of traffic in this range, so there's no trend to show yet.
                </p>
              )}
            </div>
          </div>
        </Panel>
      )}

      {data && isExpanded && ranked.length === 0 && (
        <Panel label={<SectionLabel>{SPLIT_LABEL[split]} · last {RANGE_LABEL[range]}</SectionLabel>}>
          {rows.length > 0 ? (
            // Rows exist for this split — the combo filter removed them all.
            <EmptyState
              title="No combo-routed calls in this window."
              hint="The calls left out went straight to a model rather than through a combo. Split by account or API to see them." />
          ) : (
            <EmptyState
              title={`No calls in the last ${RANGE_LABEL[range]}.`}
              hint="No calls in this period. Widen the range, or send a request through a combo." />
          )}
        </Panel>
      )}

      {totals && data && isExpanded && ranked.length > 0 && (
        <>
          <Panel
            label={
              <SectionLabel>
                {FOCUS_LABEL[focus]} by {SPLIT_LABEL[split].toLowerCase()} · last {RANGE_LABEL[range]}
              </SectionLabel>
            }
            aside={<Chip><Mono className="text-[11px]">{data.group_by}</Mono></Chip>}>
            <div className="h-72">
              {chartRows.length === 0 ? (
                <div className="flex h-full items-center justify-center px-6">
                  <p className="max-w-sm text-center text-[13px] leading-relaxed text-mute">
                    {FOCUS_LABEL[focus]} measured 0 across every {SPLIT_LABEL[split].toLowerCase()} group in this
                    range, so there's nothing to show. Change the Focus or widen the range.
                  </p>
                </div>
              ) : (
                <ResponsiveContainer width="100%" height="100%">
                  {isTime ? (
                    <AreaChart data={[...chartRows].reverse()} margin={{ top: 4, right: 8, bottom: 0, left: -8 }}>
                      <CartesianGrid {...chartGrid} vertical={false} />
                      <XAxis dataKey="k" {...axisProps} />
                      <YAxis {...axisProps} width={88} tickFormatter={(v: number) => fmt(v)} />
                      <Tooltip content={<ChartTooltip format={fmt} />} cursor={cursorFill} />
                      {series.map((s) => (
                        <Area
                          key={String(s.key)}
                          type="linear" dataKey={s.key as string} name={s.label}
                          stroke={s.color} strokeWidth={2} fill={s.color} fillOpacity={0.08}
                          dot={false} activeDot={{ r: 3, strokeWidth: 0 }} />
                      ))}
                    </AreaChart>
                  ) : (
                    <BarChart data={chartRows} margin={{ top: 4, right: 8, bottom: 0, left: -8 }} barCategoryGap="26%">
                      <CartesianGrid {...chartGrid} vertical={false} />
                      <XAxis dataKey="k" {...axisProps} interval={0}
                        tickFormatter={(v: string) => (v.length > 12 ? `${v.slice(0, 11)}…` : v)} />
                      <YAxis {...axisProps} width={88} tickFormatter={(v: number) => fmt(v)} />
                      <Tooltip content={<ChartTooltip format={fmt} />} cursor={cursorFill} />
                      {series.map((s, i) => (
                        <Bar
                          key={String(s.key)}
                          dataKey={s.key as string} name={s.label}
                          fill={s.color} maxBarSize={38}
                          radius={i === series.length - 1 ? [3, 3, 0, 0] : undefined} />
                      ))}
                    </BarChart>
                  )}
                </ResponsiveContainer>
              )}
            </div>
            {isTime && (
              <p className="mt-2 text-[12px] text-mute">
                Usage is grouped by day, so a 24-hour range only shows one or two points.
              </p>
            )}
          </Panel>

          {/* Ranked list and the raw rows behind it, side by side: the bar
              chart answers "who is biggest", the list gives the exact share,
              the table gives every column. Zero-value groups appear in the
              table (as '–') but draw no bar and no list row. */}
          <div className="grid gap-4 xl:grid-cols-[minmax(0,0.85fr)_minmax(0,1.15fr)]">
            <Panel
              label={<SectionLabel>Ranked · {FOCUS_LABEL[focus]}</SectionLabel>}
              aside={<span className="text-[12px] text-mute">{pct(rankedFocusSum, totalFocus)} of total</span>}>
              <BarList
                rows={barRows.map((r, i) => ({
                  key: r.k,
                  to: reqLink(r.k),
                  value: focusValue(focus, r),
                  // A categorical ramp per position is stable within a render
                  // but NOT across splits — the legend below the chart is the
                  // mapping of record; here the hue just separates neighbours.
                  color: series.length > 1 ? series[0].color : catColor(i),
                  hint: `${nfmt(r.calls)} calls · p50 ttft ${fmtMs(r.p50_ttft_ms)}`,
                }))}
                format={fmt} maxRows={12}
                order={focus === 'latency' ? 'asc' : 'desc'}
                emptyLabel={`No ${FOCUS_LABEL[focus].toLowerCase()} recorded in this window.`} />
            </Panel>

            <Panel label={<SectionLabel>Every column · {RANGE_LABEL[range]}</SectionLabel>} bodyClass="p-0">
              <div className="overflow-x-auto">
                <table className="w-full min-w-[980px] text-[13px]">
                  <thead>
                    <tr className="border-b border-line text-left text-[11px] text-mute">
                      {([
                        ['k', SPLIT_LABEL[split], 'px-5', 'left', undefined],
                        ['calls', 'calls', 'px-3', 'right', undefined],
                        ['tin', 'in', 'px-3', 'right', undefined],
                        ['tout', 'out', 'px-3', 'right', undefined],
                        ['cached', 'cached', 'px-3', 'right', undefined],
                        ['reasoning', 'reason', 'px-3', 'right', undefined],
                        ['saved', 'saved', 'px-3', 'right', undefined],
                        ['p50', 'p50', 'px-3', 'right', 'median time to first token'],
                        ['errors', 'err', 'px-3', 'right', undefined],
                        ['errRate', 'err %', 'px-3', 'right', 'errors as a share of calls'],
                        ['cacheHit', 'cache hit', 'px-3', 'right', 'cache reads as a share of all prompt tokens (in + cache reads + cache writes)'],
                        ['avg', 'avg tokens', 'px-5', 'right', 'tokens in + out, per call'],
                      ] as [SortCol, string, string, 'left' | 'right', string | undefined][]).map(([col, label, pad, align, title]) => (
                        <th key={col} className={cx(pad, 'py-2.5 font-medium', align === 'right' && 'text-right')}
                          aria-sort={sort?.col === col ? (sort.dir === 'asc' ? 'ascending' : 'descending') : 'none'}>
                          <button type="button" onClick={() => sortBy(col)} title={title ? `${title}. Click to sort.` : 'Click to sort'}
                            className={cx('hover:text-ink', sort?.col === col && 'text-ink')}>
                            {label}{sort?.col === col ? (sort.dir === 'asc' ? ' ↑' : ' ↓') : ''}
                          </button>
                        </th>
                      ))}
                    </tr>
                  </thead>
                  <tbody className="font-mono tnum">
                    {tableRows.map((r) => {
                      const to = reqLink(r.k);
                      const cacheDen = r.tin + r.cread + r.cwrite;
                      return (
                      <tr key={r.k} className="border-b border-line/50 transition-colors last:border-0 hover:bg-wash">
                        <td className="max-w-[240px] truncate px-5 py-2 font-sans text-ink" title={r.k}>
                          {to ? <Link to={to} className="underline-offset-2 hover:underline" title={`Open ${r.k} in Requests`}>{r.k}</Link> : r.k}
                        </td>
                        <td className="px-3 py-2 text-right text-ink">{nfmt(r.calls)}</td>
                        <td className="px-3 py-2 text-right text-dim">{formatTokens(r.tin)}</td>
                        <td className="px-3 py-2 text-right text-dim">{formatTokens(r.tout)}</td>
                        <td className="px-3 py-2 text-right text-dim">{formatTokens(r.cread + r.cwrite)}</td>
                        <td className={cx('px-3 py-2 text-right', r.reasoning > 0 ? 'text-warn' : 'text-mute')}>
                          {r.reasoning > 0 ? formatTokens(r.reasoning) : '–'}
                        </td>
                        <td className={cx('px-3 py-2 text-right', r.applied_saved > 0 ? 'text-ok' : 'text-mute')}>
                          {r.applied_saved > 0 ? formatTokens(r.applied_saved) : '–'}
                        </td>
                        <td className={cx('px-3 py-2 text-right', r.p50_ttft_ms > 0 ? 'text-[color:var(--color-viz-latency)]' : 'text-mute')}>
                          {fmtMs(r.p50_ttft_ms)}
                        </td>
                        <td className={cx('px-3 py-2 text-right', r.errors > 0 ? 'text-warn' : 'text-mute')}>
                          {r.errors > 0 ? nfmt(r.errors) : '–'}
                        </td>
                        <td className={cx('px-3 py-2 text-right', r.errors > 0 ? 'text-warn' : 'text-mute')}>
                          {r.calls > 0 && r.errors > 0 ? pct(r.errors, r.calls) : '–'}
                        </td>
                        <td className="px-3 py-2 text-right text-dim">{cacheDen > 0 && r.cread > 0 ? pct(r.cread, cacheDen) : '–'}</td>
                        <td className="px-5 py-2 text-right text-dim">{r.calls > 0 ? formatTokens((r.tin + r.tout) / r.calls) : '–'}</td>
                      </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            </Panel>
          </div>
        </>
      )}

      <TurnLengths range={range} />

      <Reveal>
        <RecentFeed />
      </Reveal>
    </div>
  );
}

// Fewer turns than this and the numbers say little; the row is dimmed.
const FEW_TURNS = 5;

// TurnLengths: how many requests each agent-loop turn took, per model. A turn
// is everything between two messages a person sends (tool calls and their
// results included), so a model that stops early — hands back "still
// unfinished" after a few steps — shows a low median and few long turns.
// Turns come from calls.turn_id (v37); older rows are not counted.
function TurnLengths({ range }: { range: RangeKey }) {
  const [data, setData] = useState<TurnsResp | null>(null);
  const [err, setErr] = useState<string | null>(null);
  useEffect(() => {
    let live = true;
    setErr(null);
    turns(range).then((d) => { if (live) setData(d); }).catch((e) => { if (live) setErr(e instanceof Error ? e.message : String(e)); });
    return () => { live = false; };
  }, [range]);
  const share = (v: number) => `${Math.round(v * 100)}%`;
  return (
    <Reveal>
      <Panel label={<SectionLabel>Requests per turn · {RANGE_LABEL[range]}</SectionLabel>} bodyClass="p-0">
        <p className="px-5 pt-3 text-[12px] text-mute">
          A turn is one message from a person plus every tool call the model made before it answered. Low numbers next to
          a model that should be doing long tasks mean it stops early. Counted from the 2.2.0 upgrade on.
        </p>
        {err && <p role="alert" className="px-5 py-3 text-[13px] text-bad">{err}</p>}
        {data && data.rows.length === 0 && (
          <div className="px-5 py-4"><EmptyState title="No turns recorded yet" hint="Turns are counted for requests made after the 2.2.0 upgrade." /></div>
        )}
        {data && data.rows.length > 0 && (
          <div className="overflow-x-auto">
            <table className="mt-2 w-full min-w-[760px] text-[13px]">
              <thead>
                <tr className="border-b border-line text-left text-[11px] text-mute">
                  <th className="px-5 py-2.5 font-medium">model</th>
                  <th className="px-3 py-2.5 font-medium">provider</th>
                  <th className="px-3 py-2.5 text-right font-medium">turns</th>
                  <th className="px-3 py-2.5 text-right font-medium" title="half of the turns took this many requests or fewer">median</th>
                  <th className="px-3 py-2.5 text-right font-medium" title="nine in ten turns took this many requests or fewer">p90</th>
                  <th className="px-3 py-2.5 text-right font-medium">longest</th>
                  <th className="px-3 py-2.5 text-right font-medium" title="turns answered in one request, with no tool calls">one request</th>
                  <th className="px-5 py-2.5 text-right font-medium" title={`turns that ran ${data.long_turn} requests or more`}>{data.long_turn}+ requests</th>
                </tr>
              </thead>
              <tbody className="font-mono tnum">
                {data.rows.map((r) => (
                  <tr key={`${r.account}|${r.model}`} title={r.turns < FEW_TURNS ? 'Too few turns to judge' : undefined}
                    className={cx('border-b border-line/50 last:border-0 hover:bg-wash', r.turns < FEW_TURNS && 'opacity-60')}>
                    <td className="max-w-[260px] truncate px-5 py-2 font-sans text-ink" title={r.model}>{r.model}</td>
                    <td className="max-w-[180px] truncate px-3 py-2 font-sans text-dim" title={r.account}>{r.account}</td>
                    <td className="px-3 py-2 text-right text-ink">{nfmt(r.turns)}</td>
                    <td className="px-3 py-2 text-right text-ink">{nfmt(r.median)}</td>
                    <td className="px-3 py-2 text-right text-dim">{nfmt(r.p90)}</td>
                    <td className="px-3 py-2 text-right text-dim">{nfmt(r.max)}</td>
                    <td className="px-3 py-2 text-right text-dim">{share(r.single_share)}</td>
                    <td className="px-5 py-2 text-right text-dim">{share(r.long_share)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Panel>
    </Reveal>
  );
}
