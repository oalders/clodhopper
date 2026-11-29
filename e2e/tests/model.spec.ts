import { test, expect } from './fixtures';

const working = '#row-e2e-working-0000-1111-2222-333333333333';
const needs = '#row-e2e-needs-0000-1111-2222-333333333333';
const waiting = '#row-e2e-waiting-0000-1111-2222-333333333333';

// The phone card has no session column, so the chips are a table-width thing; the heading tally shows at every width.
test('a row shows its model as a chip tinted by tier', async ({ page }) => {
  test.skip(page.viewportSize()!.width <= 640, 'the phone card hides the session column');
  await page.goto('/?refresh=0');
  const top = page.locator(`${working} td.tmux .modelchip`);
  await expect(top).toBeVisible();
  await expect(top).toHaveText('Fable 5.2');
  await expect(top).toHaveClass(/tier-top/);
  await expect(top).toHaveAttribute('title', 'claude-fable-5-2[1m]');

  const std = page.locator(`${needs} td.tmux .modelchip`);
  await expect(std).toHaveText('Haiku 5.5');
  await expect(std).toHaveClass(/tier-std/);
  // The expensive tier is tinted apart from the muted cheap one.
  const color = (l: typeof top) => l.evaluate((el) => getComputedStyle(el).color);
  expect(await color(top)).not.toBe(await color(std));

  // A session that never reported a model gets no chip.
  await expect(page.locator(`${waiting} .modelchip`)).toHaveCount(0);
});

test('the chip is not clipped by its session column', async ({ page }) => {
  test.skip(page.viewportSize()!.width <= 640, 'the phone card hides the session column');
  await page.goto('/?refresh=0');
  for (const row of [working, needs]) {
    const [chip, cell] = await Promise.all(
      ['td.tmux .modelchip', 'td.tmux'].map((s) =>
        page.locator(`${row} ${s}`).evaluate((el) => el.getBoundingClientRect().right),
      ),
    );
    expect(chip).toBeLessThanOrEqual(cell);
  }
});

test('the heading tallies agents per model and adds up to the agent count', async ({ page }) => {
  await page.goto('/?refresh=0');
  const tally = page.locator('.modeltally');
  await expect(tally).toContainText('1 Fable 5.2');
  await expect(tally).toContainText('1 Haiku 5.5');
  await expect(tally).toContainText('unknown');
  await expect(tally.locator('.tier-top')).toHaveText('1 Fable 5.2');

  const counts = (await tally.locator('span').allTextContents()).map((t) => parseInt(t, 10));
  const heading = await page.getByRole('heading', { name: /Agents? \(live/ }).textContent();
  expect(counts.reduce((a, b) => a + b, 0)).toBe(parseInt(heading ?? '', 10));
});
