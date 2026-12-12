import { expect, test, type Page } from "@playwright/test";
import { apiUrl } from "./api-base-url";
import { E2E_ADMIN_EMAIL, E2E_ADMIN_PASSWORD } from "./admin-test-account";

// The tile URL is an instance-wide setting, so these tests run in order and
// switch tiles off again when they finish.
test.describe.configure({ mode: "serial" });

const TILE_HOST = "https://tiles.e2e.example";
const TILE_URL_TEMPLATE = `${TILE_HOST}/{z}/{x}/{y}.svg`;

// A synthetic street grid, so no request leaves the test machine.
const SYNTHETIC_TILE = `<svg xmlns="http://www.w3.org/2000/svg" width="256" height="256">
<rect width="256" height="256" fill="#eef2e6"/>
<path d="M0 64H256M0 192H256M64 0V256M192 0V256" stroke="#ffffff" stroke-width="10"/>
<path d="M0 128H256M128 0V256" stroke="#f6d58e" stroke-width="14"/>
</svg>`;

type ApiEnvelope<T> = { data?: T };

async function adminToken(page: Page): Promise<string> {
  const response = await page.request.post(apiUrl("/auth/login"), {
    data: { email: E2E_ADMIN_EMAIL, password: E2E_ADMIN_PASSWORD },
  });
  expect(response.ok()).toBeTruthy();
  const body = (await response.json()) as ApiEnvelope<{ token?: string }>;
  if (!body.data?.token) throw new Error("login response missing token");
  return body.data.token;
}

async function setTileURL(page: Page, token: string, value: string) {
  const response = await page.request.put(apiUrl("/admin/settings"), {
    headers: { Authorization: `Bearer ${token}` },
    data: {
      settings: [
        { key: "map.tile_url", value },
        { key: "map.tile_attribution", value: value ? "© Synthetic Tiles" : "" },
      ],
    },
  });
  expect(response.ok()).toBeTruthy();
}

// Ten households within about a kilometre: the case where the country map
// shows nothing but one shaded polygon.
async function createNeighbourhoodVault(page: Page, token: string): Promise<string> {
  const headers = { Authorization: `Bearer ${token}` };
  const vaultResponse = await page.request.post(apiUrl("/vaults"), {
    headers,
    data: { name: `Street Map ${Date.now()}`, description: "Synthetic neighbourhood" },
  });
  expect(vaultResponse.ok()).toBeTruthy();
  const vaultId = ((await vaultResponse.json()) as ApiEnvelope<{ id: string }>).data!.id;

  for (let index = 0; index < 10; index++) {
    const contactResponse = await page.request.post(apiUrl(`/vaults/${vaultId}/contacts`), {
      headers,
      data: { first_name: "Neighbour", last_name: String(index + 1) },
    });
    expect(contactResponse.ok()).toBeTruthy();
    const contactId = ((await contactResponse.json()) as ApiEnvelope<{ id: string }>).data!.id;
    const addressResponse = await page.request.post(
      apiUrl(`/vaults/${vaultId}/contacts/${contactId}/addresses`),
      {
        headers,
        data: {
          line_1: `${index + 1} Synthetic Street`,
          city: "Example City",
          country: "United Kingdom",
          latitude: 51.5 + (index % 5) * 0.002,
          longitude: -0.12 + Math.floor(index / 5) * 0.004,
        },
      },
    );
    expect(addressResponse.ok()).toBeTruthy();
  }
  return vaultId;
}

async function openReports(page: Page, token: string, vaultId: string) {
  await page.goto("/login");
  await page.evaluate((authToken: string) => window.localStorage.setItem("token", authToken), token);
  await page.goto(`/vaults/${vaultId}/reports`);
  await expect(page.getByRole("img", { name: "Map of contact addresses" })).toBeVisible({ timeout: 20000 });
}

test.describe("Reports street map", () => {
  test.afterAll(async ({ browser }) => {
    const page = await browser.newPage();
    await setTileURL(page, await adminToken(page), "");
    await page.close();
  });

  test("shows pins on configured street tiles with clusters and popups", async ({ page }) => {
    const token = await adminToken(page);
    await setTileURL(page, token, TILE_URL_TEMPLATE);
    const vaultId = await createNeighbourhoodVault(page, token);

    const tileRequests: string[] = [];
    await page.route(`${TILE_HOST}/**`, async (route) => {
      tileRequests.push(route.request().url());
      await route.fulfill({ contentType: "image/svg+xml", body: SYNTHETIC_TILE });
    });

    await openReports(page, token, vaultId);
    // The country overview is the default; no tile is fetched until asked for.
    expect(tileRequests).toHaveLength(0);

    await page.getByText("Street map", { exact: true }).click();
    const streetMap = page.getByRole("region", { name: "Street map of contact addresses" });
    await expect(streetMap).toBeVisible();
    await expect.poll(() => tileRequests.length).toBeGreaterThan(0);
    expect(tileRequests.every((url) => /^https:\/\/tiles\.e2e\.example\/\d+\/\d+\/\d+\.svg$/.test(url))).toBe(true);
    await expect(streetMap.locator(".leaflet-control-attribution")).toContainText("© Synthetic Tiles");

    // Zoom out until the neighbourhood collapses into one cluster of ten.
    // Leaflet ignores zoom clicks while an animation runs, so each poll checks
    // the settled state and zooms one more step only when needed.
    const clusters = streetMap.locator(".marker-cluster");
    const zoomOut = streetMap.getByRole("button", { name: "Zoom out" });
    await expect
      .poll(
        async () => {
          const labels = await clusters.allTextContents();
          if (labels.length === 1 && labels[0] === "10") return labels;
          await zoomOut.click();
          return labels;
        },
        { timeout: 20000, intervals: [600] },
      )
      .toEqual(["10"]);
    const screenshotPath = test.info().outputPath("reports-street-map.png");
    await page.locator(".ant-card", { has: streetMap }).screenshot({ path: screenshotPath });

    // Zooming back in splits the cluster into pins; a pin lists its residents.
    const pins = streetMap.locator(".leaflet-marker-icon:not(.marker-cluster)");
    const zoomIn = streetMap.getByRole("button", { name: "Zoom in" });
    await expect
      .poll(
        async () => {
          const count = await pins.count();
          if (count === 0) await zoomIn.click();
          return count;
        },
        { timeout: 20000, intervals: [600] },
      )
      .toBeGreaterThan(0);
    await pins.first().click();
    const popupContact = streetMap.locator(".leaflet-popup").getByRole("button", { name: /Neighbour \d+/ });
    await expect(popupContact).toBeVisible();
    await popupContact.click();
    await expect(page).toHaveURL(new RegExp(`/vaults/${vaultId}/contacts/[a-f0-9-]{36}`));
  });

  test("falls back to the country map when the tile server is unreachable", async ({ page }) => {
    const token = await adminToken(page);
    await setTileURL(page, token, TILE_URL_TEMPLATE);
    const vaultId = await createNeighbourhoodVault(page, token);
    await page.route(`${TILE_HOST}/**`, (route) => route.abort());

    await openReports(page, token, vaultId);
    await page.getByText("Street map", { exact: true }).click();

    await expect(page.getByText("Street map tiles could not be loaded. Showing the country overview.")).toBeVisible();
    await expect(page.getByRole("img", { name: "Map of contact addresses" })).toBeVisible();
    await expect(page.getByRole("region", { name: "Street map of contact addresses" })).toHaveCount(0);
  });
});
