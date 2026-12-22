import { useReducedMotion } from '../utils/preferences';
// Tiny shared UI primitives — hand-built with Tailwind, no component library.
import { AnimatePresence, motion,} from 'motion/react';
import { createPortal } from 'react-dom';
import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from 'react';
import { DUR, SelectionLine, spring } from './motion';
import { cx, fmtDuration, fmtMs, fmtUptime, formatTokens, nfmt, pct } from '../utils/lib';

// formatTokens / fmtMs / fmtDuration / fmtUptime / cx / nfmt / pct are
// re-exported here because existing pages already import them from './ui'.
// Their home is lib.ts (the import-free leaf); keep these aliases until those
// call sites are touched, then drop them.
export { cx, fmtDuration, fmtMs, fmtUptime, formatTokens, nfmt, pct };

// ── labels ──────────────────────────────────────────────────────────────

// A panel's title: sentence case, the text face, readable size. (It was a
// 10.5px tracked-capitals label; at that size the operator read the figure
// before knowing what it counted.)
export function SectionLabel({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div className={cx('text-[13px] font-semibold text-ink', className)}>
      {children}
    </div>
  );
}

/** Where an Advanced fold keeps its open state between visits. */
export const ADVANCED_KEY = (id: string) => `ezllm.advanced.${id}`;

/**
 * The one fold for settings most people never need. Closed by default; with
 * an `id` it remembers being opened, per section, in this browser.
 */
export function Advanced({ id, label = 'Advanced', hint, children, className, forceOpen }: {
  id?: string; label?: string; hint?: string; children: ReactNode; className?: string;
  /** Open regardless of the saved state, e.g. while a field inside needs fixing. */
  forceOpen?: boolean;
}) {
  const [open, setOpen] = useState(() => {
    if (!id) return false;
    try { return localStorage.getItem(ADVANCED_KEY(id)) === '1'; } catch { return false; }
  });
  const shown = open || forceOpen === true;
  return (
    <details open={shown} data-advanced={id ?? ''}
      className={cx('rounded-lg border border-line bg-raised/40 px-4 py-3', className)}
      onToggle={(e) => {
        const el = e.currentTarget as HTMLDetailsElement;
        // A field inside needs fixing: the fold stays open. React won't put
        // the attribute back (its prop didn't change), so do it here.
        if (forceOpen && !el.open) { el.open = true; return; }
        const next = el.open;
        setOpen(next);
        if (id) { try { localStorage.setItem(ADVANCED_KEY(id), next ? '1' : '0'); } catch { /* private mode */ } }
      }}>
      <summary className="cursor-pointer select-none text-[13px] font-medium text-dim marker:text-mute">
        {label}
        {hint && <span className="ml-2 text-[12px] font-normal text-mute">{hint}</span>}
      </summary>
      {shown && <div className="mt-4 space-y-4">{children}</div>}
    </details>
  );
}

export function Mono({ children, className }: { children: ReactNode; className?: string }) {
  return <span className={cx('font-mono text-[13px]', className)}>{children}</span>;
}

// ── error-cause chip ────────────────────────────────────────────────────────
// The Go classifier (provider.ErrorCause) prefixes the ledger err column with
// `[<cause>]`. Render it as a typed badge; the hover carries the full
// upstream text. Rows written before that deploy carry no marker, so no chip
// renders for them (the raw status still tells the story).
export const CAUSE_TONES: Record<string, 'bad' | 'warn' | 'neutral'> = {
  // The request itself is wrong for this model — not transient.
  bad_request: 'bad', bad_credentials: 'bad', permission_denied: 'bad',
  chat_tools_unsupported: 'bad', protocol_unsupported: 'bad',
  context_too_long: 'bad', too_large: 'bad', not_found: 'bad',
  content_filter: 'bad', quota_exhausted: 'bad', provider_error: 'bad',
  // Transient — retry/failover is the right response.
  rate_limited: 'warn', upstream_capacity: 'warn', overloaded: 'warn',
  timeout: 'warn', automation_gate: 'warn',
};

export function CauseChip({ err, status }: { err?: string; status: number }) {
  if (status < 400 || !err) return null;
  const m = /^\[([a-z_]+)\]:\s?/.exec(err);
  if (!m) return null;
  return (
    <Chip tone={CAUSE_TONES[m[1]] ?? 'neutral'} title={err}>
      {m[1].replace(/_/g, ' ')}
    </Chip>
  );
}

// ── chips & badges ──────────────────────────────────────────────────────

// `satisfies`, not a Record<string, …> annotation: the keys stay literal, so a
// tone that does not exist (tone="good") fails the type check.
const chipTones = {
  // Pale pairs: a tint of the status with text of the same hue; no border.
  neutral: 'border-transparent bg-raised text-dim',
  accent: 'border-transparent bg-accent-dim text-accent',
  ok: 'border-transparent bg-ok-dim text-ok',
  warn: 'border-transparent bg-warn-dim text-warn',
  bad: 'border-transparent bg-bad-dim text-bad',
} satisfies Record<string, string>;

export function Chip({ tone = 'neutral', children, className, title }: {
  tone?: keyof typeof chipTones; children: ReactNode; className?: string; title?: string;
}) {
  return (
    <span title={title} className={cx(
      'inline-flex flex-none items-center gap-1 whitespace-nowrap rounded-full border px-2 py-[3px] text-[12px] font-medium leading-none',
      chipTones[tone], className,
    )}>
      {children}
    </span>
  );
}

// The screen header's right-hand slot (App renders #page-aside beside the
// h1). A page portals its status pills there; they mount and unmount with
// the page. The target is looked up after mount — on a first render it is
// created in the same commit as the page.
export function HeaderAside({ children }: { children: ReactNode }) {
  const [el, setEl] = useState<HTMLElement | null>(null);
  useEffect(() => { setEl(document.getElementById('page-aside')); }, []);
  return el ? createPortal(children, el) : null;
}

// ── skeleton shimmers ───────────────────────────────────────────────────

export function Skeleton({ className }: { className?: string }) {
  // A flat block at the value's real size: the final layout with the figure
  // missing, so nothing shifts when the data lands. No sweep, no gradient.
  return <div aria-hidden className={cx('rounded bg-shade', className)} />;
}

export function SkeletonRows({ rows = 5, cols = 6, height = 'h-4' }: { rows?: number; cols?: number; height?: string }) {
  return (
    <div className="space-y-3.5">
      {Array.from({ length: rows }).map((_, i) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: placeholder skeleton rows have no identity
        <div key={i} className="flex items-center gap-4">
          {Array.from({ length: cols }).map((_, j) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: placeholder skeleton rows have no identity
            <Skeleton key={j} className={cx(height, j === 0 ? 'w-28' : j === cols - 1 ? 'ml-auto block h-4 w-10' : 'block h-4 w-20')} />
          ))}
        </div>
      ))}
    </div>
  );
}

export function SkeletonCards({ n = 3 }: { n?: number }) {
  return (
    <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3">
      {Array.from({ length: n }).map((_, i) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: placeholder skeleton rows have no identity
        <div key={i} className="rounded-xl border border-line bg-surface p-4">
          <div className="flex items-center justify-between">
            <Skeleton className="h-5 w-36" />
            <Skeleton className="h-5 w-14" />
          </div>
          <Skeleton className="mt-3 h-3.5 w-48" />
          <div className="mt-4 flex gap-2"><Skeleton className="h-5 w-16" /><Skeleton className="h-5 w-16" /><Skeleton className="h-5 w-16" /></div>
        </div>
      ))}
    </div>
  );
}

// ── modal ───────────────────────────────────────────────────────────────

// Only the topmost dialog handles focus and Escape when dialogs are nested.
const modalStack: HTMLElement[] = [];

// Opt-in behaviours (a modal that passes none of them behaves as it always has):
//   busy     - a save or validation is in flight: Escape, the backdrop, the ✕
//              and the form all refuse, so a half-finished request cannot be
//              abandoned by a stray click.
//   dirty    - there are unsaved edits: closing asks "Discard unsaved changes?"
//              first instead of throwing them away.
//   onSubmit - the body and footer become one <form>, so Enter submits; the
//              footer's primary button must be type="submit".
// The page behind never scrolls while any modal is open.
let savedBodyOverflow = '';
export function Modal({ open, onClose, title, subtitle, children, footer, wide, busy, dirty, onSubmit }: {
  open: boolean; onClose: () => void; title: string; subtitle?: string;
  /** A function receives requestClose, so a Cancel button honours the busy and unsaved-changes guards. */
  children: ReactNode; footer?: ReactNode | ((requestClose: () => void) => ReactNode); wide?: boolean;
  busy?: boolean; dirty?: boolean; onSubmit?: () => void;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const body = useRef<HTMLDivElement>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);
  // Latest props for the document-level key handler, without re-subscribing
  // per render: callers pass an inline `() => setOpen(false)`, a new identity
  // every time their state changes.
  const live = useRef({ busy, dirty, onClose, confirmDiscard });
  // Assigned during render, not in an effect: a keystroke landing between the
  // commit and the effect must already see that a save is in flight.
  live.current = { busy, dirty, onClose, confirmDiscard };

  const requestClose = useCallback(() => {
    const g = live.current;
    if (g.busy) return;
    if (g.dirty) { setConfirmDiscard(true); return; }
    g.onClose();
  }, []);

  useEffect(() => { if (!open) setConfirmDiscard(false); }, [open]);

  // deps are [open] ONLY. It used to be [open, onClose], so every parent
  // re-render re-ran the autofocus and yanked focus to the FIRST field in the
  // dialog — typing one character in any modal (the Rules note field above all)
  // re-rendered and dropped the caret back onto the account select. Focus
  // belongs to the closed -> open transition; after that the operator owns it.
  useEffect(() => {
    if (!open || !ref.current) return;
    const dialog = ref.current;
    const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    if (modalStack.length === 0) {
      savedBodyOverflow = document.body.style.overflow;
      document.body.style.overflow = 'hidden';
    }
    modalStack.push(dialog);
    const top = () => modalStack[modalStack.length - 1] === dialog;
    const focusable = () => Array.from(dialog.querySelectorAll<HTMLElement>(
      'a[href],button,input,select,textarea,[tabindex]:not([tabindex="-1"])',
    )).filter(el => !el.matches(':disabled,[hidden],[aria-hidden="true"]') && el.tabIndex >= 0 && el.getClientRects().length > 0);
    // Land on the first FIELD in the body, not on the close button that
    // happens to come first in tab order; fall back to the first control.
    const focusFirst = () => {
      const field = body.current?.querySelector<HTMLElement>('input:not([type=hidden]):not(:disabled),select:not(:disabled),textarea:not(:disabled)');
      (field && field.getClientRects().length > 0 ? field : focusable()[0] ?? dialog).focus();
    };
    focusFirst();
    const onKey = (e: KeyboardEvent) => {
      if (!top()) return;
      if (e.key === 'Escape') {
        e.preventDefault();
        if (live.current.confirmDiscard) setConfirmDiscard(false); else requestClose();
        return;
      }
      if (e.key !== 'Tab') return;
      const items = focusable();
      if (!items.length) { e.preventDefault(); dialog.focus(); return; }
      const index = items.indexOf(document.activeElement as HTMLElement);
      if (e.shiftKey && index <= 0) { e.preventDefault(); items[items.length - 1].focus(); }
      else if (!e.shiftKey && (index < 0 || index === items.length - 1)) { e.preventDefault(); items[0].focus(); }
    };
    const onFocus = (e: FocusEvent) => {
      if (top() && !dialog.contains(e.target as Node)) focusFirst();
    };
    document.addEventListener('keydown', onKey);
    document.addEventListener('focusin', onFocus);
    return () => {
      document.removeEventListener('keydown', onKey);
      document.removeEventListener('focusin', onFocus);
      const index = modalStack.lastIndexOf(dialog);
      if (index >= 0) modalStack.splice(index, 1);
      if (modalStack.length === 0) document.body.style.overflow = savedBodyOverflow;
      const activeDialog = modalStack[modalStack.length - 1];
      if (opener?.isConnected && (!activeDialog || activeDialog.contains(opener))) opener.focus();
      else if (activeDialog) activeDialog.focus();
    };
  }, [open, requestClose]);

  const overlay = (e: React.MouseEvent) => { if (e.target === e.currentTarget) requestClose(); };

  // The two bars carry distinct keys on purpose. Without them React reuses the
  // button the operator just clicked ("Keep editing") as the form's submit
  // button once the bar swaps back, and the browser then runs the click's
  // submit behaviour on it: "Keep editing" would save the form.
  const footerNode = confirmDiscard ? (
    <div key="discard" className="flex items-center justify-end gap-3 border-t border-line bg-surface px-6 py-4" role="alertdialog" aria-label="Discard unsaved changes?">
      <span className="mr-auto text-[13px] text-dim">Discard unsaved changes?</span>
      {/* biome-ignore lint/a11y/noAutofocus: the discard prompt focuses the safe choice */}
      <button type="button" autoFocus className={cx(btn.base, btn.ghost)} onClick={() => setConfirmDiscard(false)}>Keep editing</button>
      <button type="button" className={cx(btn.base, btn.danger)} onClick={() => { setConfirmDiscard(false); onClose(); }}>Discard</button>
    </div>
  ) : footer ? (
    <div key="footer" className="sticky bottom-0 flex items-center justify-end gap-3 border-t border-line bg-surface px-6 py-4">
      {typeof footer === 'function' ? footer(requestClose) : footer}
    </div>
  ) : null;

  const inner = (
    <>
      <div ref={body} className="min-h-0 flex-1 overflow-y-auto px-6 py-5">{children}</div>
      {footerNode}
    </>
  );

  // No early return on !open: AnimatePresence needs the subtree mounted to
  // PLAY the exit. Returning null instead would snap the dialog away and the
  // `exit` props below would be dead code.
  //
  // The DIRECT child of AnimatePresence must be the motion element that
  // carries the exit, or nothing animates out: AnimatePresence only keeps a
  // removed child alive if that child is a motion component. The dialog was
  // nested one level too deep (a plain <div> wrapper), so its exit never
  // fired and the dialog vanished in a single frame.
  return createPortal((
    <AnimatePresence>
      {open && (
        <motion.div
          className="fixed inset-0 z-50 flex items-center justify-center p-4 sm:p-6"
          onMouseDown={overlay}
          initial={{ opacity: 0 }}
          animate={{ opacity: 1 }}
          exit={{ opacity: 0 }}
          transition={{ duration: DUR.fast }}
        >
          <div className="absolute inset-0 bg-overlay" />
          <motion.div
            ref={ref} role="dialog" aria-modal="true" aria-label={title} aria-busy={busy || undefined} tabIndex={-1}
            className="relative z-10 flex max-h-[90dvh] w-full flex-col overflow-hidden rounded-xl border border-line-strong bg-surface shadow-2xl shadow-black/60"
            style={{ maxWidth: wide ? '56rem' : '44rem' }}
            initial={{ opacity: 0, y: 8, scale: 0.985 }}
            animate={{ opacity: 1, y: 0, scale: 1 }}
            exit={{ opacity: 0, y: 4, scale: 0.99 }}
            transition={spring}>
            <div className="flex items-start justify-between gap-6 border-b border-line px-6 py-4">
              <div>
                <h2 className="text-[15px] font-semibold">{title}</h2>
                {subtitle && <p className="mt-0.5 text-xs text-mute">{subtitle}</p>}
              </div>
              <button type="button" onClick={requestClose} aria-label="Close" disabled={busy}
                className="-mr-1 rounded-md p-1 text-mute transition-colors hover:bg-hover hover:text-ink disabled:opacity-40">✕</button>
            </div>
            {onSubmit ? (
              <form noValidate className="flex min-h-0 flex-1 flex-col"
                onSubmit={(e) => { e.preventDefault(); if (!live.current.busy) onSubmit(); }}>
                {inner}
              </form>
            ) : inner}
          </motion.div>
        </motion.div>
      )}
    </AnimatePresence>
  ), document.body);
}

// Destructive-action gate. Replaces window.confirm so every delete looks and
// behaves the same. Escape / backdrop / Cancel all dismiss without acting.
export function ConfirmModal({ open, title, body, confirmLabel = 'Delete', tone = 'danger', busy, onConfirm, onClose }: {
  open: boolean; title: string; body: ReactNode; confirmLabel?: string; busy?: boolean;
  /** 'primary' for a confirmation that is not destructive (spending quota, sending). */
  tone?: 'danger' | 'primary';
  onConfirm: () => void; onClose: () => void;
}) {
  return (
    <Modal open={open} onClose={onClose} title={title}
      footer={<>
        <button type="button" className={cx(btn.base, btn.ghost)} onClick={onClose} disabled={busy}>Cancel</button>
        <button type="button" className={cx(btn.base, tone === 'primary' ? btn.primary : btn.danger)} onClick={onConfirm} disabled={busy}>
          {busy ? 'Working…' : confirmLabel}
        </button>
      </>}>
      <div className="text-[13px] text-dim">{body}</div>
    </Modal>
  );
}

// ── form controls ───────────────────────────────────────────────────────

export const inputCls = 'w-full rounded-lg border border-line bg-raised px-3 py-2 text-[13px] transition-colors placeholder:text-mute hover:border-line-strong focus:border-accent focus:outline-none focus:ring-0 disabled:cursor-not-allowed disabled:opacity-60';
export const labelCls = 'mb-1.5 block text-[12px] font-medium text-mute';

// ── searchable combobox ──────────────────────────────────────────────────
// Shared by Chat (model picker) and Services (per-card binding picker). The
// old <select> forced a scroll through every synced model (dozens once several
// providers are connected). Typing filters by value OR label, Enter picks the
// highlighted match, Escape closes, and clicking outside closes without losing
// the selection. Keyboard: ↑/↓ highlight, Enter confirm.
export type ComboOption = { value: string; label: string };

export function Combobox({ options, value, onChange, disabled, loadingText, placeholder, idPrefix, label, id }: {
  options: ComboOption[];
  value: string;
  onChange: (v: string) => void;
  disabled?: boolean;
  loadingText: string;
  placeholder?: string;
  label: string;
  id?: string;
  /** Unique DOM id prefix so aria-controls never collides across cards. */
  idPrefix?: string;
}) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState('');
  const [active, setActive] = useState(0);
  const wrapRef = useRef<HTMLDivElement>(null);
  const listRef = useRef<HTMLUListElement>(null);
  const listId = `${idPrefix ?? 'combo'}-listbox`;

  const selected = options.find((o) => o.value === value);
  // Closed → show the current selection; open → show the query being typed.
  const shown = open ? query : (selected?.label ?? '');

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return options;
    return options.filter(
      (o) => o.value.toLowerCase().includes(q) || o.label.toLowerCase().includes(q),
    );
  }, [options, query]);

  const close = useCallback(() => { setOpen(false); setQuery(''); }, []);
  const pick = useCallback((v: string) => { onChange(v); close(); }, [onChange, close]);

  // Click (or tap) outside closes; a click INSIDE the list is handled by the
  // option itself and must not race this listener.
  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (wrapRef.current && !wrapRef.current.contains(e.target as Node)) close();
    };
    document.addEventListener('mousedown', onDown);
    return () => document.removeEventListener('mousedown', onDown);
  }, [open, close]);

  // Keep the highlighted row visible while arrowing through a long list.
  // biome-ignore lint/correctness/useExhaustiveDependencies: active and filtered move the highlighted row in the DOM
  useEffect(() => {
    if (!open || !listRef.current) return;
    const el = listRef.current.querySelector('[data-active="true"]') as HTMLElement | null;
    el?.scrollIntoView({ block: 'nearest' });
  }, [open, active, filtered]);

  if (options.length === 0) {
    return <div className={cx(inputCls, 'mt-0 flex w-full items-center font-mono')}>{loadingText}</div>;
  }

  return (
    // biome-ignore lint/a11y/noStaticElementInteractions: onBlur only closes the list when focus leaves the combobox
    <div ref={wrapRef} className="relative w-full"
      // Tabbing past the field closes the list. The list is focusable
      // (tabIndex -1), so clicking or scrolling it keeps focus inside.
      onBlur={(e) => { if (open && !wrapRef.current?.contains(e.relatedTarget as Node | null)) close(); }}>
      <input
        type="text"
        id={id}
        role="combobox"
        aria-label={label}
        aria-expanded={open}
        aria-controls={listId}
        aria-activedescendant={open && filtered.length > 0 ? `${listId}-option-${Math.min(active, filtered.length - 1)}` : undefined}
        aria-autocomplete="list"
        autoComplete="off"
        spellCheck={false}
        disabled={disabled}
        value={shown}
        placeholder={placeholder ?? 'Search models…'}
        onFocus={() => { if (!disabled) { setOpen(true); setQuery(''); setActive(0); } }}
        onChange={(e) => { setQuery(e.target.value); setOpen(true); setActive(0); }}
        onKeyDown={(e) => {
          if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
            if (!open) { setOpen(true); setActive(0); e.preventDefault(); return; }
            if (filtered.length === 0) return;
            e.preventDefault();
            setActive((i) => e.key === 'ArrowDown'
              ? (i + 1) % filtered.length
              : (i - 1 + filtered.length) % filtered.length);
          } else if (e.key === 'Enter') {
            if (!open) return;
            e.preventDefault();
            if (filtered.length > 0) pick(filtered[Math.min(active, filtered.length - 1)].value);
          } else if (e.key === 'Escape' && open) {
            e.preventDefault(); e.stopPropagation();
            close();
          }
        }}
        className={cx(inputCls, 'mt-0 w-full font-mono')}
      />
      {open && (
        <ul
          id={listId}
          // biome-ignore lint/a11y/noNoninteractiveElementToInteractiveRole: a listbox with aria-activedescendant: the input keeps focus and drives the keys
          role="listbox"
          ref={listRef}
          tabIndex={-1}
          className="absolute z-20 mt-1 max-h-64 w-full overflow-y-auto rounded-lg border border-line bg-raised shadow-lg"
        >
          {filtered.length === 0 && (
            <li className="px-3 py-2 text-[13px] text-mute">
              No model matches “{query.trim()}”
            </li>
          )}
          {filtered.map((o, i) => {
            const isActive = i === Math.min(active, Math.max(filtered.length - 1, 0));
            const isSel = o.value === value;
            return (
              // biome-ignore lint/a11y/useKeyWithClickEvents: a listbox with aria-activedescendant: the input keeps focus and drives the keys
              // biome-ignore lint/a11y/useFocusableInteractive: a listbox with aria-activedescendant: the input keeps focus and drives the keys
              <li
                key={o.value}
                // biome-ignore lint/a11y/noNoninteractiveElementToInteractiveRole: a listbox with aria-activedescendant: the input keeps focus and drives the keys
                role="option"
                id={`${listId}-option-${i}`}
                aria-selected={isSel}
                data-active={isActive || undefined}
                onClick={() => pick(o.value)}
                className={cx(
                  'cursor-pointer px-3 py-1.5 font-mono text-[13px]',
                  isActive && 'bg-hover',
                  isSel ? 'text-ink' : 'text-dim',
                )}
                title={o.value}
              >
                <span className="block truncate">{o.label}</span>
                {o.label !== o.value && (
                  <span className="block truncate text-[11px] text-mute">{o.value}</span>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}

// On is the semantic green, never the accent: a switch states a fact.
// The knob SLIDES with a spring rather than jumping the `left` offset: a
// switch that teleports reads as a redraw, one that slides reads as a switch.
export function Toggle({ checked, onChange, label, disabled }: { checked: boolean; onChange: (v: boolean) => void; label?: string; disabled?: boolean }) {
  const reduce = useReducedMotion();
  return (
    <button type="button" role="switch" aria-checked={checked} aria-label={label} disabled={disabled}
      onClick={() => !disabled && onChange(!checked)}
      className={cx('relative h-[18px] w-8 shrink-0 rounded-full transition-colors disabled:cursor-not-allowed disabled:opacity-60',
        checked ? 'bg-ok' : 'bg-line-strong')}>
      <motion.span
        className="absolute top-[3px] left-[3px] h-3 w-3 rounded-full bg-white"
        animate={{ x: checked ? 14 : 0 }}
        transition={reduce ? { duration: 0 } : spring}
      />
    </button>
  );
}

// ── buttons ─────────────────────────────────────────────────────────────

// One filled primary per screen, and it is the INK colour inverted (near-white
// on dark, near-black on light) — never the accent, which belongs to data.
export const btn = {
  base: 'inline-flex h-[34px] items-center justify-center gap-2 rounded-full px-4 text-[13px] font-medium transition-colors duration-150 active:translate-y-px disabled:cursor-not-allowed disabled:opacity-60',
  primary: 'border border-ink bg-ink text-bg hover:border-dim hover:bg-dim',
  ghost: 'border border-line-strong bg-transparent text-ink hover:bg-hover',
  danger: 'border border-bad/50 bg-transparent text-bad hover:bg-bad-dim',
};

/**
 * A credential field: masked by default with a Show/Hide switch, whitespace
 * trimmed off the ends of anything pasted (a trailing newline is the classic
 * reason a copied key "doesn't work"), and a character count so the operator
 * can see that the paste landed without revealing it. `multiline` is for
 * cookie jars and session JSON, which cannot be masked in a textarea.
 */
export function SecretInput({ id, value, onChange, placeholder, multiline, rows = 4, onEnter, disabled }: {
  id?: string; value: string; onChange: (v: string) => void; placeholder?: string;
  multiline?: boolean; rows?: number; disabled?: boolean;
  /** Enter inside the field (single-line only): for fields that sit outside the modal's own form. */
  onEnter?: () => void;
}) {
  const [shown, setShown] = useState(false);
  const paste = (e: React.ClipboardEvent<HTMLInputElement | HTMLTextAreaElement>) => {
    const text = e.clipboardData.getData('text');
    if (text === text.trim()) return; // nothing to trim: let the browser paste natively
    e.preventDefault();
    const el = e.currentTarget;
    const start = el.selectionStart ?? value.length;
    const end = el.selectionEnd ?? value.length;
    onChange(value.slice(0, start) + text.trim() + value.slice(end));
  };
  return (
    <div>
      <div className="relative">
        {multiline ? (
          <textarea id={id} rows={rows} autoComplete="off" spellCheck={false} disabled={disabled}
            className={cx(inputCls, 'resize-y font-code leading-5')}
            placeholder={placeholder} value={value} onPaste={paste}
            onChange={(e) => onChange(e.target.value)} />
        ) : (
          <>
            <input id={id} type={shown ? 'text' : 'password'} autoComplete="off" spellCheck={false} disabled={disabled}
              className={cx(inputCls, 'font-code pr-16')}
              placeholder={placeholder} value={value} onPaste={paste}
              onChange={(e) => onChange(e.target.value)}
              onKeyDown={onEnter ? (e) => { if (e.key === 'Enter') { e.preventDefault(); onEnter(); } } : undefined} />
            <button type="button" aria-pressed={shown} aria-label={shown ? 'Hide value' : 'Show value'} tabIndex={-1}
              onClick={() => setShown((v) => !v)}
              className="absolute right-2 top-1/2 -translate-y-1/2 rounded px-1.5 py-0.5 text-[12px] text-mute transition-colors hover:bg-hover hover:text-ink">
              {shown ? 'Hide' : 'Show'}
            </button>
          </>
        )}
      </div>
      {value.length > 0 && <p className="tnum mt-1 text-[12px] text-mute">{value.length.toLocaleString('en-US')} characters</p>}
    </div>
  );
}

/** Copy to the clipboard with a fallback: a non-secure context (the dashboard
 *  opened over plain HTTP on a LAN) has no navigator.clipboard, and failing
 *  silently there would make every copy button useless on exactly the
 *  phone-on-Wi-Fi setup the Connect page exists for. */
export async function copyText(s: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(s);
    return true;
  } catch {
    try {
      const ta = document.createElement('textarea');
      ta.value = s;
      ta.setAttribute('readonly', '');
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      const ok = document.execCommand('copy');
      document.body.removeChild(ta);
      return ok;
    } catch {
      return false;
    }
  }
}

/** Copies `text` to the clipboard; the label flips to "Copied" for a moment.
 *  If every route to the clipboard is blocked it does nothing. */
export function CopyButton({ text, label }: { text: string; label: string }) {
  const [done, setDone] = useState(false);
  const copy = async () => {
    if (await copyText(text)) {
      setDone(true);
      setTimeout(() => setDone(false), 1500);
    }
  };
  return (
    <button type="button" onClick={() => void copy()} className={cx(btn.base, btn.ghost, '!h-7 !px-3 !text-[12px]')}>
      {done ? 'Copied' : label}
    </button>
  );
}

export function Spinner({ className }: { className?: string }) {
  return (
    <svg className={cx('animate-spin', className ?? 'h-3.5 w-3.5')} viewBox="0 0 24 24" fill="none" aria-hidden="true">
      <circle className="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" strokeWidth="3" />
      <path className="opacity-90" d="M22 12A10 10 0 0 0 12 2" stroke="currentColor" strokeWidth="3" strokeLinecap="round" />
    </svg>
  );
}

// ── misc ────────────────────────────────────────────────────────────────

export function relTime(iso: string | null | undefined): string {
  if (!iso) return '–';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '–';
  const s = Math.round((Date.now() - t) / 1000);
  if (s < 60) return `${s}s ago`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ago`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ago`;
  return `${Math.floor(h / 24)}d ago`;
}

/** A time still to come, as "in 6d"; one already past reads as relTime. */
export function untilTime(iso: string | null | undefined): string {
  const t = iso ? Date.parse(iso) : NaN;
  const m = Math.ceil((t - Date.now()) / 60_000);
  if (Number.isNaN(t) || m <= 0) return relTime(iso);
  if (m < 60) return `in ${m}m`;
  const h = Math.floor(m / 60);
  return h < 24 ? `in ${h}h` : `in ${Math.floor(h / 24)}d`;
}

export function clockTime(iso: string): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  const d = new Date(t);
  const time = d.toLocaleTimeString([], { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' });
  return time;
}

// ── segmented control ──────────────────────────────────────────────────────
// Stats, Economics and Requests each grew their own copy of this inline
// (three identical 15-line components). One generic version, typed on the
// option key so a typo in the value is a compile error, not a blank toggle.
export function Segmented<T extends string>({
  options, value, onChange, label, size = 'md',
}: {
  options: { key: T; label: string; title?: string }[];
  value: T;
  onChange: (v: T) => void;
  label?: string;
  size?: 'sm' | 'md';
}) {
  const lineId = `seg-${useId()}`;
  return (
    // The selection is the style's one mark: a 1px accent line exactly as
    // wide as the chosen label, on its baseline. No filled pill.
    // biome-ignore lint/a11y/useSemanticElements: role="group" labels a set of controls; a fieldset brings its own box model
    <div role="group" aria-label={label} className="inline-flex flex-wrap items-center gap-1">
      {options.map((o) => (
        <button
          key={o.key}
          type="button"
          title={o.title}
          aria-pressed={o.key === value}
          onClick={() => onChange(o.key)}
          className={cx(
            'rounded font-medium transition-colors hover:bg-hover',
            size === 'sm' ? 'px-1.5 py-0.5 text-[12px]' : 'px-2 py-1 text-[13px]',
            o.key === value ? 'text-ink' : 'text-mute hover:text-ink',
          )}
        >
          <span className="relative inline-block pb-px">
            {o.label}
            {o.key === value && <SelectionLine layoutId={lineId} />}
          </span>
        </button>
      ))}
    </div>
  );
}

// ── empty state ────────────────────────────────────────────────────────────
// A blank region with no explanation is the most common dashboard bug: the
// operator cannot tell "no data" from "the query failed" from "I broke it".
export function EmptyState({
  title, hint, action,
}: { title: string; hint?: string; action?: ReactNode }) {
  return (
    // The frame stays, one dashed box with the sentence in it: an empty block
    // reads as "nothing yet", never as a broken or unfinished screen.
    <div className="flex flex-col items-start gap-1 rounded border border-dashed border-line-strong px-4 py-3">
      <p className="text-[13px] text-dim">{title}</p>
      {hint && <p className="max-w-prose text-[12px] leading-relaxed text-mute">{hint}</p>}
      {action && <div className="mt-3">{action}</div>}
    </div>
  );
}
