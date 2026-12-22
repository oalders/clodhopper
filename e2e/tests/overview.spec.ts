import type { Page } from '@playwright/test';
import { test, expect, fontsReady } from './fixtures';

declare global {
  interface Window {
    __polls: number;
    __pending: number;
    __samePage?: boolean;
  }
}

// A window property survives an in-place repaint but not a navigation.
const markPage = (page: Page) => page.evaluate(() => (window.__samePage = true));
const stillSamePage = (page: Page) => page.evaluate(() => window.__samePage === true);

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

test('the machine filter narrows the roster to one machine without a reload', async ({ page }) => {
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  const all = await chips(page).count();
  await markPage(page);

  await page.locator('#machine').selectOption(peerEntry);
  await expect.poll(() => new URL(page.url()).searchParams.get('machine')).toBe(peerEntry);
  await expect.poll(async () => new Set(await chips(page).allTextContents())).toEqual(new Set([peerLabel]));
  expect(await chips(page).count()).toBeLessThan(all);
  expect(await stillSamePage(page)).toBe(true);
});

// The first reply is held until the filter changes; the re-poll is then held until the stale reply is shown dropped.
test('a poll in flight when a filter changes is discarded and re-polled', async ({ page }) => {
  const urls: string[] = [];
  let releaseStale!: () => void;
  let releaseFresh!: () => void;
  const stale = new Promise<void>((r) => (releaseStale = r));
  const fresh = new Promise<void>((r) => (releaseFresh = r));
  await page.route('**/api/overview*', async (route) => {
    urls.push(route.request().url());
    await (urls.length === 1 ? stale : fresh);
    await route.continue();
  });
  await page.goto('/overview');
  await expect.poll(() => urls.length).toBe(1);
  await markPage(page);

  const machine = page.locator('#machine');
  await machine.selectOption(peerEntry); // its poll() no-ops while the first is in flight
  await expect.poll(() => new URL(page.url()).searchParams.get('machine')).toBe(peerEntry);
  releaseStale();

  // The stale reply ends in a re-poll for the new query, and is neither painted nor allowed to reset the select.
  await expect.poll(() => urls.length).toBe(2);
  expect(new URL(urls[1]).searchParams.get('machine')).toBe(peerEntry);
  await expect(page.locator('.ck-empty[data-loading]')).toBeVisible();
  await expect(chips(page)).toHaveCount(0);
  await expect(machine).toHaveValue(peerEntry);

  releaseFresh();
  await expect.poll(async () => new Set(await chips(page).allTextContents())).toEqual(new Set([peerLabel]));
  await expect(machine).toHaveValue(peerEntry);
  expect(await stillSamePage(page)).toBe(true);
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

test('every sort header and launcher cell shows whole on a desktop table', async ({ page }) => {
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  await fontsReady(page);
  // Click CI so its header carries an arrow of the arrow's real width, not the narrower ↕.
  await sortBtn(page, 'ci').click();
  await expect(sortBtn(page, 'ci').locator('.sortarrow')).toHaveText('▼');
  const clipped = await page
    .locator('table.roster thead th[data-sort], table.roster td[data-label="launcher"]')
    .evaluateAll((els) => els.filter((e) => e.scrollWidth > e.clientWidth).map((e) => e.textContent!.trim()));
  expect(clipped).toEqual([]);
  // The seed always has a marked CI cell, so the table is ci-m1/ci-m2; a board with none
  // drops that class and the CI column falls back to its narrowest width. Check that too.
  const bare = await page.locator('table.roster').evaluate((t) => {
    const th = t.querySelector('thead th[data-sort="ci"]')!;
    const before = th.getBoundingClientRect().width;
    t.classList.remove('ci-m1', 'ci-m2');
    t.classList.add('ci-m0');
    return { before, after: th.getBoundingClientRect().width, clipped: th.scrollWidth > th.clientWidth };
  });
  expect(bare.after).toBeLessThan(bare.before); // the narrower unmarked width really applied
  expect(bare.clipped).toBe(false);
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
  // The launcher cell shares the link's card row: it must sit whole to the link's left.
  const launchers = await page.locator('table.roster tbody tr[data-group]').evaluateAll((trs) => {
    // A hidden cell has a zero rect and would pass trivially, so count only shown ones.
    const shown = trs.filter((tr) => tr.querySelector('td[data-label="launcher"]')!.getBoundingClientRect().width > 0);
    const bad = shown.filter((tr) => {
      const l = tr.querySelector('td[data-label="launcher"]')!;
      const k = tr.querySelector('td.link')!.getBoundingClientRect();
      return l.scrollWidth > l.clientWidth || l.getBoundingClientRect().right > k.left + 1;
    });
    return { shown: shown.length, bad: bad.map((tr) => tr.id) };
  });
  expect(launchers.shown).toBeGreaterThan(0);
  expect(launchers.bad).toEqual([]);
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
test('the source_app and branch selects fill from the poll and narrow the roster without a reload', async ({ page }) => {
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();

  const source = page.locator('#source_app');
  const branch = page.locator('#branch');
  // The shell ships just the "all" option; the first poll adds the real ones.
  await expect.poll(() => source.locator('option').count()).toBeGreaterThan(1);
  await expect.poll(() => branch.locator('option').count()).toBeGreaterThan(1);
  await markPage(page);
  const rows = page.locator('table.roster tbody tr');
  const unfiltered = await rows.count();

  const pick = (await source.locator('option').evaluateAll((os) => os.map((o) => (o as HTMLOptionElement).value).filter((v) => v)))[0];
  await source.selectOption(pick);
  await expect.poll(() => new URL(page.url()).searchParams.get('source_app')).toBe(pick);
  await expect
    .poll(() =>
      page
        .locator('table.roster tbody tr td[data-label="app"]')
        .evaluateAll((tds, want) => tds.length > 0 && tds.every((td) => td.textContent!.trim() === want), pick),
    )
    .toBe(true);
  expect(await rows.count()).toBeLessThan(unfiltered);
  expect(await stillSamePage(page)).toBe(true);

  // The branch select narrows too. The branch cell holds the name plus a worktree
  // / session / claude-name suffix, so match by containment. The branch list is not
  // narrowed by the source app, so drop that filter first: any listed branch then has a row.
  await page.goto('/overview');
  await expect(chips(page).first()).toBeVisible();
  await expect.poll(() => branch.locator('option').count()).toBeGreaterThan(1);
  await markPage(page);
  const unfilteredBranch = await rows.count();
  const wantBranch = (await branch.locator('option').evaluateAll((os) => os.map((o) => (o as HTMLOptionElement).value).filter((v) => v)))[0];
  await branch.selectOption(wantBranch);
  await expect.poll(() => new URL(page.url()).searchParams.get('branch')).toBe(wantBranch);
  await expect
    .poll(() =>
      page
        .locator('table.roster tbody tr td[data-label="branch"]')
        .evaluateAll((tds, want) => tds.length > 0 && tds.every((td) => td.textContent!.includes(want)), wantBranch),
    )
    .toBe(true);
  expect(await rows.count()).toBeLessThan(unfilteredBranch);
  expect(await stillSamePage(page)).toBe(true);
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

// The roster's sort keys for col: status by data-rank, idle by data-since (least idle
// first), CI by passed checks, model and launcher by data-sort-key ("" = none), any
// other column by its trimmed text.
const sortKeys = (page: Page, col: string) =>
  page.locator('table.roster tbody tr[data-group]').evaluateAll(
    (trs, c) =>
      trs.map((tr) => {
        const td = tr.querySelector(`td[data-label="${c === 'ci' ? 'CI' : c}"]`)!;
        if (c === 'ci') return Number(td.getAttribute('data-passes'));
        if (td.hasAttribute('data-sort-key')) return td.getAttribute('data-sort-key')!; // model, launcher
        if (c === 'status') return Number(td.getAttribute('data-rank'));
        if (c === 'idle') return -Number(td.getAttribute('data-since'));
        return td.textContent!.trim();
      }),
    col,
  );
// Compared in the page, so text orders by the browser's own localeCompare.
const sortedBy = (page: Page, col: string, dir: number) =>
  sortKeys(page, col).then((keys) =>
    page.evaluate(
      ({ keys, dir }) =>
        keys.every((k, i) => {
          if (i === 0) return true;
          const p = keys[i - 1];
          if (p === '') return k === ''; // a blank key sinks to the bottom in either direction
          if (k === '') return true;
          const c = typeof k === 'string' ? (p as string).localeCompare(k) : (p as number) - k;
          return dir * c <= 0;
        }),
      { keys, dir },
    ),
  );
const sortBtn = (page: Page, col: string) => page.locator(`#content button.sortbtn[data-sort="${col}"]`);

for (const col of ['app', 'branch', 'status', 'machine', 'model', 'launcher', 'doing', 'ci', 'idle']) {
  test(`clicking the ${col} header sorts the roster, and again reverses it`, async ({ page }) => {
    await page.goto('/overview');
    await expect(chips(page).first()).toBeVisible();
    // An order check over one repeated key would pass vacuously.
    const keys = await sortKeys(page, col);
    expect(new Set(keys).size).toBeGreaterThan(1);
    // Blank keys must sink in both directions; with none in the fixture that check is vacuous.
    if (col === 'model' || col === 'launcher') expect(keys).toContain('');
    // CI opens most passes first; every other column opens ascending.
    const first = col === 'ci' ? -1 : 1;
    const arrow = (dir: number) => (dir === 1 ? '▲' : '▼');

    await sortBtn(page, col).click();
    await expect(sortBtn(page, col).locator('.sortarrow')).toHaveText(arrow(first));
    expect(await sortedBy(page, col, first)).toBe(true);
    if (col === 'model' || col === 'launcher') expect((await sortKeys(page, col))[0]).not.toBe('');

    await sortBtn(page, col).click();
    await expect(sortBtn(page, col).locator('.sortarrow')).toHaveText(arrow(-first));
    expect(await sortedBy(page, col, -first)).toBe(true);
    if (col === 'model' || col === 'launcher') expect((await sortKeys(page, col))[0]).not.toBe('');
  });
}

test('a sort and the text filter survive a poll swap, and the sort button keeps focus', async ({ page }) => {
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

  const all = await shown(page).count();
  const box = page.locator('#ck-q');
  await box.fill(peerLabel);
  await expect.poll(() => shown(page).count()).toBeLessThan(all);
  const narrowed = await shown(page).count();

  // Descending, so the server's urgent-first order cannot pass for it.
  const btn = sortBtn(page, 'status');
  await btn.click();
  await btn.click();
  await expect(btn.locator('.sortarrow')).toHaveText('▼');
  await expect(btn).toBeFocused();
  expect(await shown(page).count()).toBe(narrowed);

  await page.locator('#content').evaluate((el) => el.appendChild(document.createElement('span')).setAttribute('id', 'swap-sentinel'));
  await expect(page.locator('#swap-sentinel')).toHaveCount(0); // a repaint happened
  await expect(btn).toBeFocused(); // the swapped-in button, not the detached one
  await expect(btn.locator('.sortarrow')).toHaveText('▼');
  expect(await sortedBy(page, 'status', -1)).toBe(true);
  await expect.poll(() => shown(page).count()).toBe(narrowed);
  await expect(box).toHaveValue(peerLabel);
});

test('sort ties fall back to server order, not the previous sort', async ({ page }) => {
  await page.goto('/overview?refresh=0');
  await expect(chips(page).first()).toBeVisible();
  // Both servers share one seed, so a session id repeats across machines: key rows by machine too.
  const ids = () =>
    page
      .locator('table.roster tbody tr[data-group]')
      .evaluateAll((trs) => trs.map((tr) => tr.querySelector('.machinechip')!.textContent + '/' + tr.id));
  const server = await ids();
  expect(server.every((id) => !id.endsWith('/'))).toBe(true);
  expect(new Set(server).size).toBe(server.length);

  // Machine descending, so the previous sort disagrees with server order for some app ties.
  const machineBtn = sortBtn(page, 'machine');
  const appBtn = sortBtn(page, 'app');
  await machineBtn.click();
  await machineBtn.click();
  await expect(machineBtn.locator('.sortarrow')).toHaveText('▼');
  const prev = await ids();
  await appBtn.click();
  await expect(appBtn.locator('.sortarrow')).toHaveText('▲');

  const keys = await sortKeys(page, 'app');
  expect(new Set(keys).size).toBeLessThan(keys.length); // the fixture has app ties to break
  const order = await ids();
  let compared = 0;
  let contested = 0; // tied pairs the previous sort would have ordered the other way
  for (let i = 1; i < order.length; i++) {
    if (keys[i] !== keys[i - 1]) continue;
    compared++;
    if (prev.indexOf(order[i]) < prev.indexOf(order[i - 1])) contested++;
    expect(server.indexOf(order[i])).toBeGreaterThan(server.indexOf(order[i - 1]));
  }
  expect(compared).toBeGreaterThan(0);
  expect(contested).toBeGreaterThan(0);
});
