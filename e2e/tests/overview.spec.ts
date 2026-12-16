import type { Page } from '@playwright/test';
import { test, expect, fontsReady } from './fixtures';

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
// Rows the type-to-filter has not hidden (apply() toggles the .ck-qhide class).
const shown = (page: Page) => page.locator('table.roster tbody tr:not(.ck-qhide)');

// Count every /api/overview poll on window.__polls, settling with .catch so a
// cancelled fetch (navigation, abort) never leaves an unhandled rejection.
const instrumentPolls = (page: Page) =>
  page.addInitScript(() => {
    window.__polls = 0;
    const orig = window.fetch;
    window.fetch = (input, init) => {
      if (String(input).startsWith('/api/overview')) window.__polls++;
      return orig(input, init);
    };
  });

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
  // This machine's own name is in the footer; a cross-machine group holds both it
  // and the peer (not just "some chip that isn't the peer").
  const localName = (await page.locator('.ck-footer .host').textContent())!.trim();
  expect(localName).not.toBe(peerLabel);
  expect(Object.values(groups).some((m) => m.includes(peerLabel) && m.includes(localName))).toBe(true);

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
      p.then((r) => r.clone().text())
        .catch(() => {})
        .finally(() => window.__pending--);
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

// Layout at the widths the shared stylesheet breaks on. The project's viewport is 1440, so each test sets its own.
test('the model pill shows its whole label on a desktop table', async ({ page }) => {
  await page.goto('/overview');
  const pills = page.locator('table.roster td[data-label="model"] .modelchip');
  await expect(pills.first()).toBeVisible();
  await fontsReady(page);
  // .modelchip is inline (its own scrollWidth/clientWidth are always 0), so compare it to its cell's content box.
  const clipped = await pills.evaluateAll((els) =>
    els
      .filter((e) => {
        const td = e.parentElement!;
        const cs = getComputedStyle(td);
        const edge = td.getBoundingClientRect().right - parseFloat(cs.paddingRight) - parseFloat(cs.borderRightWidth);
        return td.scrollWidth > td.clientWidth || e.getBoundingClientRect().right > edge + 0.5;
      })
      .map((e) => e.textContent),
  );
  expect(clipped).toEqual([]);
});

test('the doing column keeps real width on a medium window and the wrapper scrolls instead', async ({ page }) => {
  await page.setViewportSize({ width: 800, height: 900 });
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  await fontsReady(page);
  const doing = await page.locator('table.roster td.summary').first().evaluate((e) => e.getBoundingClientRect().width);
  expect(doing).toBeGreaterThan(150);
  const wrap = page.locator('.ck-tablewrap');
  expect(await wrap.evaluate((e) => e.scrollWidth > e.clientWidth)).toBe(true);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
});

test('the phone card does not overflow sideways and keeps a 44px board link', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 800 });
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  await fontsReady(page);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  const rows = await page.locator('table.roster tbody tr').evaluateAll((trs) =>
    trs.map((tr) => {
      const r = tr.getBoundingClientRect();
      return [...tr.querySelectorAll('td')].filter((td) => td.getBoundingClientRect().right > r.right + 1).length;
    }),
  );
  expect(rows.every((n) => n === 0)).toBe(true);
  const box = await page.locator('td.link a').first().boundingBox();
  expect(box!.width).toBeGreaterThanOrEqual(44);
  expect(box!.height).toBeGreaterThanOrEqual(44);
});

// (a) The page's own script and stylesheet source must live in <script>/<style>,
// never leak into the rendered text (innerText skips those elements and hidden nodes).
test('no script or stylesheet source shows up as visible page text', async ({ page }) => {
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  const text = await page.evaluate(() => document.body.innerText);
  for (const marker of ['function ', 'addEventListener(', 'getElementById(', 'color-mix(', '@media ']) {
    expect(text, `"${marker}" must not appear as visible text`).not.toContain(marker);
  }
});

// (f) The dashboard advertises the overview when peers are configured.
test('the dashboard links to the overview', async ({ page }) => {
  await page.goto('/');
  await expect(page.locator('a[href="/overview"]')).toHaveCount(1);
});

// (b) Type-to-filter narrows the roster, shows a no-match line, and Escape clears it.
test('the text filter narrows rows, shows no-match, and Escape clears it', async ({ page }) => {
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  const all = await shown(page).count();
  expect(all).toBeGreaterThan(1);

  const box = page.locator('#ck-q');
  await box.fill(peerLabel);
  await expect.poll(() => shown(page).count()).toBeLessThan(all);
  const chipTexts = await shown(page).locator('span.machinechip').allTextContents();
  expect(new Set(chipTexts)).toEqual(new Set([peerLabel]));

  await box.fill('zzz-no-such-row-zzz');
  await expect(page.locator('#ck-qnone')).toBeVisible();
  await expect.poll(() => shown(page).count()).toBe(0);

  await box.press('Escape');
  await expect(page.locator('#ck-qnone')).toBeHidden();
  await expect(box).toHaveValue('');
  await expect.poll(() => shown(page).count()).toBe(all);
});

// (c) The source_app and branch selects fill from the first poll and narrow the roster.
test('the source_app and branch selects fill from the poll and narrow the roster', async ({ page }) => {
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();

  const source = page.locator('#source_app');
  const branch = page.locator('#branch');
  // The shell ships just the "all" option; the first poll adds the real ones.
  await expect.poll(() => source.locator('option').count()).toBeGreaterThan(1);
  await expect.poll(() => branch.locator('option').count()).toBeGreaterThan(1);

  const pick = (await source.locator('option').evaluateAll((os) => os.map((o) => (o as HTMLOptionElement).value).filter((v) => v)))[0];
  await source.selectOption(pick);
  await expect.poll(() => new URL(page.url()).searchParams.get('source_app')).toBe(pick);
  await expect(chips(page).first()).toBeVisible();
  const narrowed = await page
    .locator('table.roster tbody tr')
    .evaluateAll((trs, want) => trs.every((tr) => tr.querySelector('td[data-label="app"]')?.textContent?.trim() === want), pick);
  expect(narrowed).toBe(true);

  // The branch select narrows too. The branch cell holds the name plus a worktree
  // / session / claude-name suffix, so match by containment. The branch list is not
  // narrowed by the source app, so drop that filter first: any listed branch then has a row.
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  await expect.poll(() => branch.locator('option').count()).toBeGreaterThan(1);
  const wantBranch = (await branch.locator('option').evaluateAll((os) => os.map((o) => (o as HTMLOptionElement).value).filter((v) => v)))[0];
  await branch.selectOption(wantBranch);
  await expect.poll(() => new URL(page.url()).searchParams.get('branch')).toBe(wantBranch);
  await expect(chips(page).first()).toBeVisible();
  const cells = await page.locator('table.roster tbody tr td[data-label="branch"]').allTextContents();
  expect(cells.length).toBeGreaterThan(0);
  expect(cells.filter((t) => !t.includes(wantBranch))).toEqual([]);
});

// (d) The auto-refresh select drives the poll cadence, and "0" stops the interval.
test('the auto-refresh select changes the cadence and 0 stops polling', async ({ page }) => {
  await instrumentPolls(page);
  await page.clock.install();
  await page.goto('/overview?refresh=5');
  await expect(chips(page).first()).toBeVisible();
  await expect(page.locator('.ck-meta')).toContainText('checks every 5s');
  const before = await page.evaluate(() => window.__polls);
  await page.clock.runFor(5_000);
  await expect.poll(() => page.evaluate(() => window.__polls)).toBeGreaterThan(before);

  await page.locator('#refresh').selectOption('0');
  await expect(page).toHaveURL(/refresh=0/);
  await expect(chips(page).first()).toBeVisible();
  await expect(page.locator('.ck-meta')).toContainText('auto-refresh off');
  // One unconditional poll fires on load even with auto-refresh off; after that the
  // interval is never armed, so advancing the clock adds no further polls.
  await expect.poll(() => page.evaluate(() => window.__polls)).toBeGreaterThanOrEqual(1);
  const base = await page.evaluate(() => window.__polls);
  await page.clock.runFor(60_000);
  expect(await page.evaluate(() => window.__polls)).toBe(base);
});

// (e) A changed signature repaints #content in place (no navigation) and the live
// text filter re-applies to the fresh rows the swap brought in.
test('a changed signature repaints in place and the text filter survives it', async ({ page }) => {
  let polls = 0;
  await page.route('**/api/overview*', async (route) => {
    const resp = await route.fetch();
    const json = await resp.json();
    polls++;
    // From the second poll on, hand back a fresh signature so each poll repaints.
    await route.fulfill({ response: resp, json: polls >= 2 ? { ...json, signature: `forced-${polls}` } : json });
  });
  await page.goto('/overview?refresh=1');
  await expect(chips(page).first()).toBeVisible();

  const content = page.locator('#content');
  const all = await shown(page).count();
  expect(all).toBeGreaterThan(1);

  await page.locator('#ck-q').fill(peerLabel);
  await expect.poll(() => shown(page).count()).toBeLessThan(all);
  const narrowed = await shown(page).count();

  const url = page.url();
  // A child sentinel inside #content is wiped when the poller swaps its innerHTML.
  await content.evaluate((el) => {
    const s = document.createElement('span');
    s.id = 'swap-sentinel';
    el.appendChild(s);
  });
  await expect(page.locator('#swap-sentinel')).toHaveCount(0); // a repaint happened
  expect(page.url()).toBe(url); // and it was not a navigation
  // The filter re-applied to the swapped-in rows: still narrowed, term still set.
  await expect.poll(() => shown(page).count()).toBe(narrowed);
  await expect(page.locator('#ck-q')).toHaveValue(peerLabel);
});
