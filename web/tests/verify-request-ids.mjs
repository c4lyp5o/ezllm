// A request's detail shows the provider's request id with a copy button; a
// subscription bridge row says it has none, rather than a bare dash.
import { start, json, check, finish, requestsBody } from './mockdash.mjs';
const t = await start();
const base = requestsBody('x');
const row = (over) => ({ ...base.rows[0], ...over });
const page = await t.page(async (route, url) => {
  if (url.pathname === '/admin/requests') {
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
await t.close();
finish();
