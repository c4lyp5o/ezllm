// Dashboard review, second pass, 2026-12-22: switches under reduced motion, the
// quick jump list, a late route answer, an out-of-date compression sample, a
// count cut short, speech without a type, reports of another time range, a
// resume that fails and the bell. Runs against the built web/dist with
// fixtures (see mockdash.mjs).
import { start, json, check, finish, account, activeDialog } from './mockdash.mjs';

const t = await start();
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const row = (k, calls, o = {}) => ({ k, calls, tin: 100, tout: 100, cread: 100, cwrite: 100, reasoning: 0, saved: 0, errors: 0, context_pre: 0, context_saved: 0, p50_ttft_ms: 1, applied_saved: 0, ...o });
let failReports = false; let read = false; let notes = 0; let turnsFail = false; let calls24h = 20000;
const hop = (model) => ({ account_id: 1, namespace: 'mock', model, status: 'candidate' });
const handler = async (route, url) => {
  const req = route.request(); const p = url.pathname; const m = req.method();
  const ok = async (body, status) => { await json(route, body, status); return true; };
  if (p === '/admin/combos' && m === 'GET') return ok([{ id: 5, name: 'daily', strategy: 'failover', enabled: true, block_size: 1, context_size: 200000, hops: [{ account_id: 1, model_id: 'model-a', weight: 1, enabled: true }] }]);
  if (p === '/admin/route-explain') {
    const surface = JSON.parse(req.postData()).surface;
    if (surface === 'chat') await sleep(900);
    return ok({ requested: 'daily', kind: 'combo', surface, hops: [hop(`answer-${surface}`)], usable: 1 });
  }
  if (p === '/admin/cooldowns') return m === 'DELETE' ? ok({ error: { message: 'database is locked', type: 'server_error' } }, 500)
    : ok({ cooldowns: [{ namespace: 'mock', model: 'model-a', until: new Date(Date.now() + 600000).toISOString(), strikes: 0, probe_active: false, reason: 'rate limited', key_id: 1 }] });
  if (p === '/admin/compression-profiles/preview' || p === '/admin/compression/preview' || (p.includes('compression') && p.includes('preview'))) return ok({ applied: true, tokens_before: 100, tokens_after: 50, saved_notional: 0, stages: [], after: 'short', note: '' });
  if (p === '/admin/compression-profiles') return ok([]);
  if (p === '/admin/overview') return ok({
    health: { status: 'ok', version: 'test', schema_version: 1, accounts: 1, provider_keys: 1, models: 2, combos: 1, ledger_rows: 10, dropped_rows: 0, uptime_s: 100 },
    usage: [row('mock', calls24h)], usage_by_surface: [], accounts: [account], recent_calls: [], block_cursors: [],
  });
  if (p === '/admin/usage') {
    const group = url.searchParams.get('group_by') ?? '';
    if (failReports && group === 'model') return ok({ error: { message: 'busy', type: 'server_error' } }, 500);
    const r = row(group === 'model' ? 'day-model' : 'mock', 20000);
    return ok({ from: '', to: '', group_by: group, groups: [r], totals: r });
  }
  if (p === '/admin/turns') return turnsFail ? ok({ error: { message: 'turns are busy', type: 'server_error' } }, 500)
    : ok({ rows: [{ account: 'mock', model: 'turn-model', turns: 9, median: 1, p90: 2, max: 3, single_share: 0.5, long_share: 0 }], long_turn: 20 });
  if (p === '/admin/notifications/read') { read = true; return ok({ ok: true }); }
  if (p === '/admin/notifications') {
    const unread = read ? 0 : 1; const n = ++notes;
    if (n === 2) await sleep(900); // this answer was read before the click, and lands after it
    return ok({ items: [{ id: 1, kind: 'balance_low', severity: 'warn', title: 'Balance is low', body: '', count: 1, updated_at: new Date().toISOString(), read_at: unread ? null : 'x' }], unread });
  }
  if (p === '/admin/services') return ok({ services: [{ surface: 'audio_tts', endpoint: '/v1/audio/speech', label: 'Speech', description: '', mode: 'manual', model_target: 'mock/model-a', resolved_target: 'mock/model-a', target_exists: true, verified_models: 0, accounts: 1, verdict: null, probes: [] }] });
  if (p === '/admin/services/audio_tts/generate') { await route.fulfill({ status: 200, contentType: 'application/octet-stream', body: 'ID3bytes' }); return true; }
  return false;
};

try {
  // ── reduced motion: a switch that is on looks on ──
  {
    const page = await t.page(handler, { reducedMotion: 'reduce' });
    await page.goto(`${t.base}/combos`);
    const sw = page.getByRole('switch', { name: 'Disable combo daily' });
    await sw.waitFor();
    await page.waitForTimeout(300);
    const [box, knob] = [await sw.boundingBox(), await sw.locator('span').boundingBox()];
    check('with reduced motion the knob of a switch that is on sits right', knob.x - box.x > box.width / 2 - 2, { at: knob.x - box.x });
    await page.close();
  }

  const page = await t.page(handler);

  // ── combos: the newest question wins; a failed resume says so ──
  await page.goto(`${t.base}/combos`);
  await page.getByRole('button', { name: 'Resume' }).first().click();
  await page.getByText(/Couldn't resume: database is locked/).first().waitFor({ timeout: 3000 }).catch(() => {});
  check('a resume that fails says why', (await page.getByText(/Couldn't resume: database is locked/).count()) > 0);
  await page.getByRole('button', { name: 'Explain', exact: true }).first().click();
  await activeDialog(page).getByRole('button', { name: 'Anthropic', exact: true }).click();
  await page.waitForTimeout(1500);
  check('a late answer for the API chosen before is dropped', (await activeDialog(page).getByText('answer-anthropic').count()) === 1 && (await activeDialog(page).getByText('answer-chat').count()) === 0);
  await page.keyboard.press('Escape');

  // ── quick jump ──
  await page.keyboard.press('Control+k');
  await page.locator('#palette-list').waitFor();
  for (let i = 0; i < 20; i++) await page.keyboard.press('ArrowDown');
  await page.waitForTimeout(100);
  const seen = await page.locator('#palette-list [aria-selected=true]').evaluate((el) => {
    const a = el.getBoundingClientRect(), b = el.parentElement.getBoundingClientRect();
    return a.top >= b.top - 1 && a.bottom <= b.bottom + 1;
  });
  check('the highlighted row stays in view', seen);
  await page.keyboard.press('Escape');

  // ── bell ──
  notes = 0; read = false;
  await page.goto(`${t.base}/combos`);
  await page.getByRole('button', { name: 'Notifications, 1 unread' }).click(); // opening reads again: the slow answer
  await page.getByRole('button', { name: 'Mark all read' }).click();
  await page.waitForTimeout(1600);
  check('marking read is not undone by an older answer', (await page.getByRole('button', { name: 'Notifications', exact: true }).count()) === 1);

  // ── compression sample ──
  await page.goto(`${t.base}/compression?new=1`);
  await activeDialog(page).getByRole('button', { name: /Safe default/ }).click();
  await activeDialog(page).getByRole('button', { name: /Agent tool output/ }).click();
  check('the name follows the starting point', (await page.locator('#cp-name').inputValue()) === 'agent-output', await page.locator('#cp-name').inputValue());
  await activeDialog(page).getByText('Try it on a sample').click();
  await page.locator('#cp-sample').fill('some output');
  await activeDialog(page).getByRole('button', { name: 'Run on sample' }).click();
  await activeDialog(page).getByText('Would ship shorter').waitFor();
  const changed = activeDialog(page).getByText(/You changed something since this run/);
  check('a fresh result carries no note', (await changed.count()) === 0);
  await page.locator('#cp-name').fill('renamed');
  check('a new name does not make it old', (await changed.count()) === 0);
  await activeDialog(page).getByRole('button', { name: 'Remove stage 1' }).click();
  check('a changed pipeline does', (await changed.count()) === 1);

  // ── dashboard: another range's rows never stand in ──
  await page.goto(`${t.base}/`);
  // A count still running when a new reading lands must not finish on the old one.
  const head = page.getByText('Calls', { exact: true }).first().locator('xpath=..');
  await head.waitFor();
  calls24h = 777;
  await page.getByRole('button', { name: /refresh/i }).first().click();
  await page.waitForTimeout(2500);
  check('a count cut short shows the new number', /\b777\b/.test(await head.innerText()), await head.innerText());
  await page.getByText('day-model').first().waitFor();
  check('cache writes are part of what the tokens were', (await page.getByText('cache writes', { exact: true }).count()) === 1);
  failReports = true;
  await page.getByRole('button', { name: '7d', exact: true }).first().click();
  await page.getByText(/Some usage reports didn't refresh/).waitFor();
  check('a failed report does not show the last range\'s rows', (await page.getByRole('link', { name: 'day-model' }).count()) === 0);
  failReports = false;

  // ── stats: turns ──
  await page.goto(`${t.base}/stats`);
  await page.getByText('turn-model').waitFor();
  turnsFail = true;
  await page.getByRole('button', { name: '30d', exact: true }).first().click();
  await page.getByText('turns are busy').waitFor();
  check('turns of the last range go when the new ones fail', (await page.getByText('turn-model').count()) === 0);

  // ── services: speech with no type ──
  await page.goto(`${t.base}/services`);
  await page.getByRole('button', { name: /Try it/ }).first().click();
  await page.locator('#try-prompt-audio_tts').fill('hi');
  await page.getByRole('button', { name: 'Generate', exact: true }).click();
  await activeDialog(page).getByRole('button', { name: 'Send request' }).click();
  await page.locator('audio').waitFor({ timeout: 3000 }).catch(() => {});
  check('speech sent without a type plays', (await page.locator('audio').count()) === 1);
} finally { await t.close(); }
finish();
