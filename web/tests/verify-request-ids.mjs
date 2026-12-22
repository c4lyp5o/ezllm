// A request's detail shows the provider's request id with a copy button; a
// subscription bridge row says it has none, rather than a bare dash.
import { start, json, check, finish, requestsBody } from './mockdash.mjs';
const t = await start();
const base = requestsBody('x');
const row = (over) => ({ ...base.rows[0], ...over });
const asked = [];
const page = await t.page(async (route, url) => {
  if (url.pathname === '/admin/requests') {
    asked.push(url.searchParams);
    if (url.searchParams.has('id')) {
      const found = url.searchParams.get('id') === 'c_0123456789abcdef0123';
      await json(route, { ...base, summary: { ...base.summary, count: found ? 1 : 0 }, rows: found
        ? [row({ model: 'found-model', call_id: 'c_0123456789abcdef0123', error: 'the provider said no' })] : [] });
      return true;
    }
    await json(route, { ...base, rows: [
      row({ ts: '2026-10-23T00:00:02Z', account: 'remote', model: 'remote-model', upstream_request_id: 'req_abc123', bridge: false,
        call_id: 'c_0123456789abcdef0123', app: 'ezharness/1.4.0' }),
      row({ ts: '2026-10-23T00:00:01Z', account: 'claude-sub', model: 'bridge-model', upstream_request_id: '', bridge: true, slot_wait_ms: 0 }),
    ] });
    return true;
  }
  return false;
});
await page.goto(`${t.base}/requests`);
const open = async (model) => {
  await page.locator('tr[aria-expanded]').filter({ hasText: model }).first().click();
  await page.getByText('provider request id').first().waitFor();
};

await open('remote-model');
check('remote row shows the provider id', await page.getByText('req_abc123').count() === 1);
check('remote row offers to copy the id', await page.getByRole('button', { name: 'Copy request id' }).count() === 1);
check('remote row shows the ezllm call id', await page.getByText('c_0123456789abcdef0123').count() === 1);
check('remote row names the app', await page.getByText('ezharness/1.4.0').count() === 1);

await open('bridge-model');
check('bridge row says bridges have no provider id', await page.getByText('none: subscription bridges have no provider id').count() === 1);
check('bridge row has nothing to copy', await page.getByRole('button', { name: 'Copy request id' }).count() === 0);
// Only rows that carry a call id show the line: one per open remote row.
const openRemote = await page.getByText('req_abc123').count();
check('a row without a call id shows no call id line', await page.getByText('ezllm call id').count() === openRemote);

// Search by id: the id is taken out of a pasted error, the range and filters
// are left out, and the request opens by itself.
await page.goto(`${t.base}/requests?range=7d&account=remote`);
await page.locator('tr[aria-expanded]').first().waitFor();
const box = page.getByLabel('Request id', { exact: true });
await box.fill('HTTP 502: refused (ezllm call c_0123456789abcdef0123)');
await box.press('Enter');
await page.getByText('the provider said no').waitFor();
let last = asked.at(-1);
check('search sends only the id', last.get('id') === 'c_0123456789abcdef0123' && !last.has('from') && !last.has('account'), last.toString());
check('the found request is open', await page.locator('tr[aria-expanded="true"]').count() === 1);
check('the search is in the link', new URL(page.url()).search === '?id=c_0123456789abcdef0123', page.url());
check('the page says the filters are off', await page.getByText('The filters and range below are off.').count() === 1);
if (process.env.SHOTS_DIR) await page.screenshot({ path: `${process.env.SHOTS_DIR}/request-id-search.png`, fullPage: true });

await box.fill('req_unknown');
await page.getByRole('button', { name: 'Find' }).click();
await page.getByText('No request has this id.').waitFor();
check('an unknown id says so', true);

await page.getByRole('button', { name: 'Show all requests' }).click();
await page.getByText('remote-model').first().waitFor();
last = asked.at(-1);
check('back to all requests', !last.has('id') && last.has('from') && new URL(page.url()).search === '', last.toString());

// Choosing a filter leaves the search.
await page.goto(`${t.base}/requests?id=c_0123456789abcdef0123`);
await page.getByText('the provider said no').waitFor();
await page.getByText('Hide zero-token steps').click();
await page.getByText('remote-model').first().waitFor();
last = asked.at(-1);
check('a filter ends the search', !last.has('id') && last.get('hide_empty') === '1', last.toString());
await t.close();
finish();
