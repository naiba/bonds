import { test, expect, type Page } from '@playwright/test';

// A vault large enough to spread far beyond the canvas at zoom 1.
function graphPayload(contacts: number) {
  const nodes = Array.from({ length: contacts }, (_, i) => ({ id: 'c' + i, label: 'Contact ' + i, is_center: false }));
  const edges = nodes.slice(1).map((node, i) => ({ source: 'c' + Math.floor(i / 6), target: node.id, type: 'friend', inferred: false }));
  return {
    success: true,
    data: {
      nodes, edges, components: 1, isolated_contacts: 0, external_relationships: 0, filtered_out: 0, truncated: false,
      facets: [{ key: 'label', values: [{ value: '1', label: 'Family', count: 12 }, { value: '2', label: 'Work', count: 3 }] }],
    },
  };
}

async function openLargeGraph(page: Page): Promise<string[]> {
  // Each drawing clears the graph SVG and appends a fresh top-level <g>.
  await page.addInitScript(() => {
    const win = window as unknown as { graphDrawings: number };
    win.graphDrawings = 0;
    new MutationObserver((records) => {
      for (const record of records) {
        const target = record.target as Element;
        if (target.tagName !== 'svg' || target.hasAttribute('data-icon')) continue;
        for (const added of Array.from(record.addedNodes)) {
          if ((added as Element).tagName === 'g') win.graphDrawings += 1;
        }
      }
    }).observe(document, { childList: true, subtree: true });
  });

  await page.goto('/register');
  await page.getByPlaceholder('First name').fill('Graph');
  await page.getByPlaceholder('Last name').fill('Canvas');
  await page.getByPlaceholder('Email').fill(`graph-canvas-${Date.now()}@example.com`);
  await page.getByPlaceholder(/password/i).fill('password123');
  await page.getByRole('button', { name: /create account/i }).click();
  await expect(page).toHaveURL(/\/vaults/);
  await page.getByRole('button', { name: /new vault/i }).click();
  await page.getByPlaceholder(/e\.g\. family/i).fill('Graph Canvas Vault');
  await page.getByRole('button', { name: /create vault/i }).click();
  await expect(page).toHaveURL(/\/vaults\/[a-f0-9-]{36}$/);

  const graphRequests: string[] = [];
  await page.route('**/api/vaults/*/relationships/graph?*', (route) => {
    graphRequests.push(route.request().url());
    return route.fulfill({ json: graphPayload(300) });
  });
  await page.goto(page.url() + '/graph');
  await expect(page.locator('svg circle')).toHaveCount(300);
  return graphRequests;
}

function graphSvg(page: Page) {
  return page.locator('svg:has(circle)');
}

// Every node must be inside the visible canvas once the auto-fit has run.
async function expectAllNodesVisible(page: Page) {
  await expect
    .poll(() =>
      graphSvg(page).evaluate((svg) => {
        const box = svg.getBoundingClientRect();
        return Array.from(svg.querySelectorAll('circle')).filter((circle) => {
          const node = circle.getBoundingClientRect();
          return node.left < box.left - 1 || node.right > box.right + 1 || node.top < box.top - 1 || node.bottom > box.bottom + 1;
        }).length;
      }),
    )
    .toBe(0);
}

async function pageOverflow(page: Page) {
  return page.evaluate(() => document.documentElement.scrollHeight - document.documentElement.clientHeight);
}

test('a large vault graph fills the viewport and stays drawn across resizes', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await openLargeGraph(page);

  await expectAllNodesVisible(page);
  const box = await graphSvg(page).boundingBox();
  expect(box!.width).toBeGreaterThan(1300);
  expect(await pageOverflow(page)).toBeLessThanOrEqual(0);
  expect(await page.evaluate(() => (window as unknown as { graphDrawings: number }).graphDrawings)).toBe(1);

  // Resizing moves the viewport; redrawing would restart the layout and drop the reader's view.
  const drawing = await graphSvg(page).evaluateHandle((svg) => svg.querySelector(':scope > g'));
  // Tall enough that the canvas stays above its 420px minimum.
  await page.setViewportSize({ width: 1100, height: 1000 });
  await expect.poll(() => graphSvg(page).getAttribute('viewBox')).toMatch(/^0 0 \d+ \d+$/);
  await expect.poll(async () => (await graphSvg(page).boundingBox())?.width ?? 0).toBeLessThan(1100);
  await expect.poll(async () => (await graphSvg(page).boundingBox())?.height ?? 0).toBeGreaterThan(box!.height);
  await expect.poll(() => pageOverflow(page)).toBeLessThanOrEqual(0);
  await expectAllNodesVisible(page);
  expect(await graphSvg(page).evaluate((svg, previous) => svg.querySelector(':scope > g') === previous, drawing)).toBe(true);
  expect(await page.evaluate(() => (window as unknown as { graphDrawings: number }).graphDrawings)).toBe(1);
});

test('graph controls stay usable in full screen', async ({ page }) => {
  await page.setViewportSize({ width: 1300, height: 800 });
  const graphRequests = await openLargeGraph(page);

  await page.getByRole('button', { name: 'Full screen' }).click();
  await expect.poll(() => page.evaluate(() => document.fullscreenElement !== null)).toBe(true);
  await expect(page.getByRole('button', { name: 'Exit full screen' })).toBeVisible();
  await expect
    .poll(() => page.evaluate(() => {
      const card = document.fullscreenElement as HTMLElement;
      return card.scrollHeight - card.clientHeight;
    }))
    .toBeLessThanOrEqual(0);
  await expectAllNodesVisible(page);

  // Only the full screen element is painted: the dropdown must render inside it.
  await page.getByLabel('Labels').click();
  const option = page.getByTitle('Family (12)');
  await expect(option).toBeVisible();
  expect(
    await option.evaluate((element) => {
      const box = element.getBoundingClientRect();
      const hit = document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2);
      return !!hit && element.contains(hit) && !!document.fullscreenElement?.contains(element);
    }),
  ).toBe(true);
  await option.click();
  await expect.poll(() => graphRequests.some((url) => /[?&]label=1(&|$)/.test(url))).toBe(true);
  const labelSelect = page.getByLabel('Labels').locator('xpath=ancestor::div[contains(concat(" ", normalize-space(@class), " "), " ant-select ")][1]');
  await expect(labelSelect).toContainText('Family (12)');

  await page.getByRole('button', { name: 'Exit full screen' }).click();
  await expect.poll(() => page.evaluate(() => document.fullscreenElement)).toBeNull();
  await expect(page.getByRole('button', { name: 'Full screen' })).toBeVisible();
});
