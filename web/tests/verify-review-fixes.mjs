// Dashboard review, 2026-12-22: copy buttons without a secure address, a
// server refusal in its own words, a failed switch that says why, credentials
// that stay with their provider type, budget windows, an empty chat answer,
// profiles used by app keys and the Stats breakdown. Runs against the built
// web/dist with fixtures (see mockdash.mjs).
import { start, json, check, finish, account, models } from './mockdash.mjs';

const t = await start();
const posts = [];
let failModels = false;
let running = false;
const page = await t.page(async (route, url) => {
  const req = route.request(); const p = url.pathname; const m = req.method();
  if (m !== 'GET') posts.push({ m, p, body: req.postData() ?? '' });
  if (p === '/admin/accounts' && m === 'GET') { await json(route, [{ ...account, rate_limit: 40, rate_window: '60s' }]); return true; }
  if (p === '/admin/accounts/1/models') {
    if (failModels) { await json(route, { error: { message: 'database is locked', type: 'server_error' } }, 500); return true; }
    await json(route, models); return true;
  }
  if (p === '/admin/accounts/1/sync') { await json(route, m === 'GET' ? { running } : { synced: 2, probing: 2, surfaces: ['chat'], ms: 1 }); return true; }
  if (p === '/admin/accounts' && m === 'POST') { await json(route, { error: { message: 'stop here', type: 'invalid_request_error' } }, 422); return true; }
  if (p === '/admin/bridges') {
    await json(route, [{ id: 'claude-sub', label: 'Claude Pro/Max', kind: 'anthropic-compatible', base_url: 'http://127.0.0.1:8790/v1', usage_convention: 'anthropic', enabled: true, env: 'X', setup: 's', runbook: 'r', docs: 'https://example.com/' }]);
    return true;
  }
  if (p === '/admin/combos' && m === 'GET') { await json(route, [{ id: 5, name: 'daily', strategy: 'failover', enabled: true, block_size: 1, context_size: 200000, hops: [{ account_id: 1, model_id: 'model-a', weight: 1, enabled: true }] }]); return true; }
  if (p === '/admin/combos/5' && m === 'PATCH') { await json(route, { error: { message: 'cross-origin request refused', type: 'forbidden', code: 403 } }, 403); return true; }
  if (p === '/admin/chat') { await route.fulfill({ status: 200, contentType: 'text/event-stream', body: 'data: {"choices":[{"delta":{"reasoning_content":"hm"}}]}\n\ndata: {"choices":[{"delta":{},"finish_reason":"length"}]}\n\ndata: [DONE]\n\n' }); return true; }
  if (p === '/admin/compression-profiles') { await json(route, [{ id: 3, name: 'laptop', enabled: true, stages: [{ engine: 'lite' }], exempt_last_turn: true, min_compress_ratio: 0.05, fail_open: true, auto_trigger_tokens: 0, fresh_tool_output: 'keep', notes: '' }]); return true; }
  if (p === '/admin/tokens') { await json(route, [{ id: 9, name: 'my-laptop', hint: 'ez…1', roles: ['infer'], enabled: true, cap_window: 'monthly', cap_tokens: 0, cap_usd: 0, allowed_models: '', expires_at: '', created_at: '', compression_profile_id: 3 }]); return true; }
  if (p === '/admin/usage') { const row = { k: 'mock', calls: 1, tin: 100, tout: 400, cread: 300, cwrite: 200, reasoning: 300, saved: 0, errors: 0, context_pre: 0, context_saved: 0, p50_ttft_ms: 1, applied_saved: 0 }; await json(route, { from: '', to: '', group_by: url.searchParams.get('group_by') ?? '', groups: [row], totals: row }); return true; }
  return false;
});
// A plain http:// address has no clipboard API: only the fallback works there.
await page.addInitScript(() => {
  Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
  window.copied = [];
  document.execCommand = () => { window.copied.push(document.activeElement?.value ?? ''); return true; };
});
const dialog = () => page.getByRole('dialog');

try {
  // ── Combos ──
  await page.goto(`${t.base}/combos`);
  await page.getByRole('button', { name: 'Copy name daily' }).click();
  await page.getByText('Copied').waitFor({ timeout: 2000 }).catch(() => {});
  check('combo name copies without the clipboard API', (await page.evaluate(() => window.copied)).includes('daily'));
  await page.getByRole('switch', { name: 'Disable combo daily' }).click();
  await page.waitForTimeout(700);
  check('a refused switch keeps its reason on screen, in the server\'s words', (await page.getByText('cross-origin request refused').count()) === 1);

  // ── Providers ──
  await page.goto(`${t.base}/providers?edit=1`);
  await dialog().waitFor();
  check('a 60s window reads as 60s', (await page.locator('#ea-window').evaluate((s) => s.options[s.selectedIndex].text)) === '60s');
  await dialog().getByRole('button', { name: 'Close', exact: true }).first().click();
  await dialog().waitFor({ state: 'detached' });

  await page.goto(`${t.base}/providers?add=1`);
  await dialog().waitFor();
  await page.locator('#ap-kind').selectOption('commandcode');
  await page.locator('#ap-key').fill('sk-commandcode');
  await page.locator('#ap-extra').fill('cookie-commandcode');
  await page.locator('#ap-kind').selectOption('deepseek');
  await page.locator('#ap-name').fill('DeepSeek');
  await dialog().getByRole('button', { name: 'Save & validate key' }).click();
  await dialog().getByText('stop here').waitFor();
  check('a cookie pasted for another type is not sent', !posts.some((x) => x.body.includes('cookie-commandcode')), posts);
  await page.locator('#ap-kind').selectOption('cloudflare-workers-ai');
  check('Cloudflare needs its account ID', await dialog().getByRole('button', { name: 'Save & validate key' }).isDisabled());

  // A key typed first, then a subscription: the bridge's own key is used.
  posts.length = 0;
  await page.route('**/admin/accounts', async (route) => {
    if (route.request().method() !== 'POST') return route.fallback();
    return json(route, { ...account, id: 7 });
  });
  await page.route('**/admin/accounts/7/keys', async (route) => { posts.push({ p: 'keys', body: route.request().postData() }); return json(route, { error: { message: 'stopped', type: 'x' } }, 422); });
  await page.locator('#ap-kind').selectOption('claude-sub');
  await dialog().getByRole('button', { name: 'Save & validate key' }).click();
  await dialog().getByText('stopped').waitFor();
  const keyPost = posts.find((x) => x.p === 'keys')?.body ?? '';
  check('a subscription links its bridge, not the key typed before', keyPost.includes('"bridge":"claude-sub"') && !keyPost.includes('sk-commandcode'), keyPost);

  // ── a refresh that fails while a test runs ──
  running = true;
  await page.goto(`${t.base}/providers?open=1`);
  await page.getByText('model-a', { exact: true }).waitFor();
  failModels = true;
  await page.getByText(/The list could not refresh/).waitFor({ timeout: 15000 }).catch(() => {});
  check('a failed refresh keeps the model list', (await page.getByText('model-a', { exact: true }).count()) === 1 && (await page.getByText(/The list could not refresh/).count()) === 1);
  failModels = false; running = false;
  await page.getByText(/The list could not refresh/).waitFor({ state: 'detached', timeout: 15000 }).catch(() => {});
  check('the next refresh clears the message', (await page.getByText(/The list could not refresh/).count()) === 0);

  // ── Chat ──
  await page.goto(`${t.base}/chat`);
  const box = page.locator('textarea').last();
  await box.fill('hello');
  await box.press('Enter');
  await page.getByText(/finished without writing an answer/).waitFor({ timeout: 5000 }).catch(() => {});
  check('an answer with no text says so', (await page.getByText(/finished without writing an answer/).count()) > 0);
  await page.getByText('hello', { exact: true }).first().hover();
  await page.getByRole('button', { name: 'Copy', exact: true }).first().click();
  check('a chat turn copies without the clipboard API', (await page.evaluate(() => window.copied)).includes('hello'));

  // ── Compression ──
  await page.goto(`${t.base}/compression`);
  await page.locator('article').first().waitFor();
  await page.getByRole('link', { name: 'app key my-laptop' }).waitFor({ timeout: 3000 }).catch(() => {});
  check('a profile only an app key uses is shown as used', (await page.getByRole('link', { name: 'app key my-laptop' }).count()) === 1 && (await page.getByText(/not used by any combo/).count()) === 0);
  await page.locator('article').getByRole('button', { name: 'Delete' }).click();
  check('deleting it names the key', (await page.getByText(/still used by the app key my-laptop/).count()) === 1);

  // ── Stats ──
  await page.goto(`${t.base}/stats`);
  await page.getByRole('button', { name: 'Everything', exact: true }).or(page.getByRole('radio', { name: 'Everything', exact: true })).or(page.getByRole('tab', { name: 'Everything', exact: true })).first().click();
  const shown = page.getByText('visible output', { exact: true });
  await shown.waitFor({ timeout: 3000 }).catch(() => {});
  const line = await shown.locator('xpath=..').innerText().catch(() => '');
  check('Stats counts thinking once: 100 of 1,000 tokens were visible output', /100/.test(line) && /10%/.test(line), line);
} finally { await t.close(); }
finish();
