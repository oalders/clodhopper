import type { Page } from '@playwright/test';
import { test, expect } from './fixtures';

declare global {
  interface Window {
    __polls: number;
    __pending: number;
  }
}

// serve.sh seeds the aggregator and its peer alike; peer-proxy.cjs makes the peer report this name.
const peerLabel = 'e2e-peer';
const peerEntry = '127.0.0.1:9327';

const chips = (page: Page) => page.locator('table.roster tbody tr span.machinechip');

test('rows from two machines share a branch group, each with its machine chip and board link', async ({ page }) => {
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();

  const groups = await page.locator('table.roster tbody tr').evaluateAll((rows) => {
    const byGroup: Record<string, string[]> = {};
    for (const r of rows) {
      (byGroup[r.getAttribute('data-group')!] ??= []).push(r.querySelector('.machinechip')!.textContent!);
    }
    return byGroup;
  });
  expect(Object.values(groups).some((m) => m.includes(peerLabel) && m.some((c) => c !== peerLabel))).toBe(true);

  // Local rows link to this machine's own board; the peer's to the configured entry.
  const hrefs = await page.locator('td.link a').evaluateAll((as) => [...new Set(as.map((a) => a.getAttribute('href')))]);
  expect(hrefs.sort()).toEqual(['/', `http://${peerEntry}/`]);
  await expect(page.locator('.ck-notices .notice')).toHaveCount(0);
});

test('the machine filter narrows the roster to one machine', async ({ page }) => {
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  const all = await chips(page).count();

  await page.locator('#machine').selectOption(peerEntry);
  await expect(page).toHaveURL(/machine=/);
  await expect(chips(page).first()).toBeVisible();
  const mine = await chips(page).allTextContents();
  expect(mine.length).toBeGreaterThan(0);
  expect(mine.length).toBeLessThan(all);
  expect(new Set(mine)).toEqual(new Set([peerLabel]));
});

const setHidden = (page: Page, hidden: boolean) =>
  page.evaluate((h) => {
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => h });
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => (h ? 'hidden' : 'visible') });
    document.dispatchEvent(new Event('visibilitychange'));
  }, hidden);

// A hidden tab skips its polls (each fans out to every peer) and polls once on return.
test('a hidden tab stops polling and polls once on return', async ({ page }) => {
  const t0 = new Date('2026-01-01T00:00:00Z').getTime();
  await page.clock.install({ time: t0 });
  // A tick is skipped while a poll is in flight, so track completion as well as calls.
  await page.addInitScript(() => {
    window.__polls = 0;
    window.__pending = 0;
    const orig = window.fetch;
    window.fetch = (input, init) => {
      if (!String(input).startsWith('/api/overview')) return orig(input, init);
      window.__polls++;
      window.__pending++;
      const p = orig(input, init);
      p.then((r) => r.clone().text()).finally(() => window.__pending--);
      return p;
    };
  });
  await page.goto('/overview?refresh=5');
  await expect(chips(page).first()).toBeVisible();

  // After pending reaches 0 the page's own handler has run; the extra round trip lets it clear its in-flight flag.
  const settled = async () => {
    await expect.poll(() => page.evaluate(() => window.__pending)).toBe(0);
    await page.evaluate(() => 0);
  };
  const polls = () => page.evaluate(() => window.__polls);

  await page.clock.pauseAt(t0 + 60 * 60_000);
  await settled();
  const base = await polls();

  await page.clock.runFor(5_000);
  expect(await polls()).toBe(base + 1); // the interval runs while visible
  await settled();

  await setHidden(page, true);
  await page.clock.runFor(20_000);
  expect(await polls()).toBe(base + 1);

  await setHidden(page, false);
  expect(await polls()).toBe(base + 2);
});
