// Minimal markdown renderer for assistant chat replies — bold, italic, strike,
// inline/fenced code, headings, lists, quotes and links. Hand-rolled (zero
// deps): React nodes only, never dangerouslySetInnerHTML, so provider output
// can't inject markup. Single newlines render as line breaks (chat habit),
// blank lines separate paragraphs.
import { Fragment, useState, type ReactNode } from 'react';
import { safeHref } from '../utils/lib';
import { copyText } from './ui';

// One alternation, scanned left to right: code wins over emphasis so `**x**`
// inside backticks stays literal. Kept as a SOURCE string, not a /g RegExp:
// inline() recurses into itself, and a shared regex object would let the inner
// call reset lastIndex mid-scan, so the outer loop re-matches the same token
// forever — that is the hang that froze the Chat tab on the first bold reply.
const INLINE_SRC = '(`[^`\\n]+`)|(\\*\\*[^*\\n]+\\*\\*)|(__[^_\\n]+__)|(~~[^~\\n]+~~)|(\\*[^*\\n]+\\*)|(_[^_\\n]+_)|(\\[[^\\]\\n]+\\]\\([^)\\s]+\\))';

// snake_case_name and 2 * 3 * 4 are text, not emphasis: an underscore inside a
// word never marks, and a mark never has a space on its inner side.
function isEmphasis(src: string, at: number, tok: string): boolean {
  const c = tok[0];
  if (c !== '_' && c !== '*') return true;
  const inner = tok.slice(tok[1] === c ? 2 : 1, tok[1] === c ? -2 : -1);
  if (inner !== inner.trim()) return false;
  return c === '*' || !(/[\p{L}\p{N}_]/u.test(src[at - 1] ?? '') || /[\p{L}\p{N}_]/u.test(src[at + tok.length] ?? ''));
}

function inline(src: string, key: string): ReactNode[] {
  const out: ReactNode[] = [];
  const re = new RegExp(INLINE_SRC, 'g'); // fresh scan state per call — never shared
  let last = 0;
  let i = 0;
  for (let m = re.exec(src); m !== null; m = re.exec(src)) {
    if (m[0].length === 0) { re.lastIndex++; continue; } // never spin on a zero-length match
    if (!isEmphasis(src, m.index, m[0])) { re.lastIndex = m.index + 1; continue; } // plain text
    if (m.index > last) out.push(src.slice(last, m.index));
    const tok = m[0];
    const k = `${key}-${i++}`;
    if (tok.startsWith('`')) {
      out.push(<code key={k} className="rounded border border-line bg-raised px-1 py-0.5 font-mono text-[13px] text-ink">{tok.slice(1, -1)}</code>);
    } else if (tok.startsWith('**') || tok.startsWith('__')) {
      out.push(<strong key={k} className="font-semibold text-ink">{inline(tok.slice(2, -2), k)}</strong>);
    } else if (tok.startsWith('~~')) {
      out.push(<del key={k} className="text-mute">{inline(tok.slice(2, -2), k)}</del>);
    } else if (tok.startsWith('*') || tok.startsWith('_')) {
      out.push(<em key={k}>{inline(tok.slice(1, -1), k)}</em>);
    } else {
      const mm = /^\[([^\]]+)\]\(([^)\s]+)\)$/.exec(tok);
      const label = mm ? mm[1] : tok;
      const href = mm ? safeHref(mm[2]) : '#';
      out.push(
        <a key={k} href={href} target="_blank" rel="noreferrer noopener" className="text-accent underline decoration-accent/40 underline-offset-2 hover:decoration-accent">
          {label}
        </a>,
      );
    }
    last = m.index + tok.length;
  }
  if (last < src.length) out.push(src.slice(last));
  return out;
}

type Block =
  | { kind: 'code'; lang: string; body: string }
  | { kind: 'heading'; level: number; text: string }
  | { kind: 'quote'; text: string }
  | { kind: 'ul'; items: string[] }
  | { kind: 'ol'; start: number; items: string[] }
  | { kind: 'p'; lines: string[] };

const FENCE = /^(`{3,}|~{3,})(.*)$/;

function parse(src: string): Block[] {
  const lines = src.replace(/\r\n/g, '\n').split('\n');
  const blocks: Block[] = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (line.trim() === '') { i++; continue; }
    const trimmed = line.trim();
    // Any line that starts a fence opens a code block, whatever follows it. It
    // ends at a bare fence of the same mark, at least as long: a ```` block can
    // hold a ``` one.
    const fence = FENCE.exec(trimmed);
    if (fence) {
      const [, mark, info] = fence;
      const ends = (l: string) => { const f = FENCE.exec(l.trim()); return !!f && f[1][0] === mark[0] && f[1].length >= mark.length && f[2].trim() === ''; };
      const body: string[] = [];
      i++;
      while (i < lines.length && !ends(lines[i])) body.push(lines[i++]);
      i++; // closing fence (or EOF)
      blocks.push({ kind: 'code', lang: info.trim(), body: body.join('\n') });
      continue;
    }
    const h = /^(#{1,6})\s+(.*)$/.exec(line);
    if (h) { blocks.push({ kind: 'heading', level: h[1].length, text: h[2] }); i++; continue; }
    if (/^\s*>\s?/.test(line)) {
      const q: string[] = [];
      while (i < lines.length && /^\s*>\s?/.test(lines[i])) q.push(lines[i++].replace(/^\s*>\s?/, ''));
      blocks.push({ kind: 'quote', text: q.join('\n') });
      continue;
    }
    if (/^\s*[-*+]\s+/.test(line)) {
      const items: string[] = [];
      while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) items.push(lines[i++].replace(/^\s*[-*+]\s+/, ''));
      blocks.push({ kind: 'ul', items });
      continue;
    }
    if (/^\s*\d+[.)]\s+/.test(line)) {
      const items: string[] = [];
      const start = Number.parseInt(line.trim(), 10); // a list goes on after a code block or a blank line
      while (i < lines.length && /^\s*\d+[.)]\s+/.test(lines[i])) items.push(lines[i++].replace(/^\s*\d+[.)]\s+/, ''));
      blocks.push({ kind: 'ol', start, items });
      continue;
    }
    const p: string[] = [];
    while (
      i < lines.length && lines[i].trim() !== '' &&
      !FENCE.test(lines[i].trim()) && !/^(#{1,6})\s+/.test(lines[i]) &&
      !/^\s*>\s?/.test(lines[i]) && !/^\s*[-*+]\s+/.test(lines[i]) && !/^\s*\d+[.)]\s+/.test(lines[i])
    ) p.push(lines[i++]);
    if (p.length === 0) { i++; continue; } // last-resort progress guarantee: never leave i stuck
    blocks.push({ kind: 'p', lines: p });
  }
  return blocks;
}

const HEADCLS: Record<number, string> = {
  1: 'text-[17px]',
  2: 'text-[16px]',
  3: 'text-[14.5px]',
  4: 'text-[13px]',
};

// A fenced block's copy button: shown on hover or keyboard focus, always
// available on touch screens (no hover there).
function CodeCopy({ text }: { text: string }) {
  const [done, setDone] = useState(false);
  const copy = async () => {
    if (!(await copyText(text))) return;
    setDone(true);
    setTimeout(() => setDone(false), 1500);
  };
  return (
    <button type="button" onClick={() => void copy()} aria-label="Copy code"
      className="absolute right-2 top-2 rounded border border-line bg-surface px-2 py-0.5 text-[11px] text-mute opacity-0 transition-opacity hover:text-ink focus:opacity-100 group-hover/code:opacity-100 [@media(hover:none)]:opacity-100">
      {done ? 'Copied' : 'Copy'}
    </button>
  );
}

export function Markdown({ text, className }: { text: string; className?: string }) {
  const blocks = parse(text);
  return (
    <div className={className ?? 'space-y-2.5 text-[13px] leading-relaxed'}>
      {blocks.map((b, bi) => {
        const k = `b${bi}`;
        switch (b.kind) {
          case 'code':
            return (
              <div key={k} className="group/code relative">
                <pre className="overflow-x-auto rounded-lg border border-line bg-raised px-3 py-2.5 text-[13px]">
                  <code className="font-mono text-dim">{b.body}</code>
                </pre>
                <CodeCopy text={b.body} />
              </div>
            );
          case 'heading':
            return <div key={k} className={`font-semibold text-ink ${HEADCLS[b.level] ?? 'text-[13px]'}`}>{inline(b.text, k)}</div>;
          case 'quote':
            return (
              <blockquote key={k} className="border-l-2 border-accent/50 pl-3 text-mute italic">
                {/* biome-ignore lint/suspicious/noArrayIndexKey: parsed lines of one block, rebuilt whole on every render */}
                {b.text.split('\n').map((l, li) => <div key={`${k}-${li}`}>{inline(l, `${k}-${li}`)}</div>)}
              </blockquote>
            );
          case 'ul':
            return (
              <ul key={k} className="list-disc space-y-1 pl-5">
                {/* biome-ignore lint/suspicious/noArrayIndexKey: parsed lines of one block, rebuilt whole on every render */}
                {b.items.map((it, ii) => <li key={`${k}-${ii}`}>{inline(it, `${k}-${ii}`)}</li>)}
              </ul>
            );
          case 'ol':
            return (
              <ol key={k} start={b.start} className="list-decimal space-y-1 pl-5">
                {/* biome-ignore lint/suspicious/noArrayIndexKey: parsed lines of one block, rebuilt whole on every render */}
                {b.items.map((it, ii) => <li key={`${k}-${ii}`}>{inline(it, `${k}-${ii}`)}</li>)}
              </ol>
            );
          default:
            return (
              <p key={k} className="whitespace-pre-wrap">
                {b.lines.map((l, li) => (
                  // biome-ignore lint/suspicious/noArrayIndexKey: parsed lines of one block, rebuilt whole on every render
                  <Fragment key={`${k}-${li}`}>
                    {li > 0 && <br />}
                    {inline(l, `${k}-${li}`)}
                  </Fragment>
                ))}
              </p>
            );
        }
      })}
    </div>
  );
}
