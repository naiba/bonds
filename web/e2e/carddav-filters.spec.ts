import { expect, test } from "@playwright/test";
import { apiUrl } from "./api-base-url";

test("vault CardDAV filters persist, hide contacts without archiving and can be cleared", async ({
  page,
  request,
}, testInfo) => {
  const email = `carddav-filters-${Date.now()}@example.com`;
  const password = "synthetic-password123";
  const registration = await request.post(apiUrl("/auth/register"), {
    data: { first_name: "CardDAV", last_name: "Tester", email, password },
  });
  expect(registration.ok()).toBeTruthy();
  const auth = (await registration.json()).data;
  const headers = { Authorization: `Bearer ${auth.token}` };
  const vaultResponse = await request.post(apiUrl("/vaults"), {
    headers,
    data: { name: "CardDAV filter demonstration" },
  });
  expect(vaultResponse.ok()).toBeTruthy();
  const vault = (await vaultResponse.json()).data;
  const contactResponse = await request.post(
    apiUrl(`/vaults/${vault.id}/contacts`),
    {
      headers,
      data: { first_name: "Name only" },
    },
  );
  expect(contactResponse.ok()).toBeTruthy();
  const contact = (await contactResponse.json()).data;
  await page.goto("/login");
  await page.evaluate(
    (token: string) => localStorage.setItem("token", token),
    auth.token,
  );
  await page.goto(`/vaults/${vault.id}/settings`);
  await expect(page.getByText("CardDAV sync filters")).toBeVisible();
  await page.locator("#carddav_filter_fields").click();
  await page.getByText("Last name", { exact: true }).click();
  await page.getByText("CardDAV sync filters").click();
  const saveResponse = page.waitForResponse(
    (response) =>
      response.url().endsWith(`/vaults/${vault.id}/settings`) &&
      response.request().method() === "PUT",
  );
  await page
    .locator("form")
    .first()
    .getByRole("button", { name: /Save$/ })
    .click();
  expect((await saveResponse).status()).toBe(200);
  await page.reload();
  await expect(
    page.locator(".ant-select-selection-item").filter({ hasText: "Last name" }),
  ).toBeVisible();
  const davURL = new URL(apiUrl(`/vaults`));
  davURL.pathname = `/dav/addressbooks/${auth.user.id}/${vault.id}/${contact.id}.vcf`;
  const davHeaders = {
    Authorization: `Basic ${Buffer.from(`${email}:${password}`).toString("base64")}`,
  };
  const hidden = await request.get(davURL.toString(), { headers: davHeaders });
  expect(hidden.status()).toBe(404);
  const stillPresent = await request.get(
    apiUrl(`/vaults/${vault.id}/contacts/${contact.id}`),
    { headers },
  );
  expect(stillPresent.status()).toBe(200);
  expect((await stillPresent.json()).data.listed).toBe(true);
  await page.setViewportSize({ width: 1440, height: 1200 });
  await page.evaluate(() => window.scrollTo(0, 0));
  await page
    .locator("form")
    .first()
    .screenshot({
      path: testInfo.outputPath("carddav-filters.png"),
    });
  await page
    .locator(".ant-select-selection-item")
    .filter({ hasText: "Last name" })
    .locator(".ant-select-selection-item-remove")
    .click();
  const clearResponse = page.waitForResponse(
    (response) =>
      response.url().endsWith(`/vaults/${vault.id}/settings`) &&
      response.request().method() === "PUT",
  );
  await page
    .locator("form")
    .first()
    .getByRole("button", { name: /Save$/ })
    .click();
  expect((await clearResponse).status()).toBe(200);
  const restored = await request.get(davURL.toString(), {
    headers: davHeaders,
  });
  expect(restored.status()).toBe(200);
  expect(await restored.text()).toContain("FN:Name only");
});

test("CardDAV label filter and synchronized fields publish only tagged contacts with selected fields", async ({
  page,
  request,
}, testInfo) => {
  const email = `carddav-label-sync-${Date.now()}@example.com`;
  const password = "synthetic-password123";
  const registration = await request.post(apiUrl("/auth/register"), {
    data: { first_name: "CardDAV", last_name: "Tester", email, password },
  });
  expect(registration.ok()).toBeTruthy();
  const auth = (await registration.json()).data;
  const headers = { Authorization: `Bearer ${auth.token}` };
  const vault = (
    await (
      await request.post(apiUrl("/vaults"), {
        headers,
        data: { name: "Family phone book" },
      })
    ).json()
  ).data;
  const labelResponse = await request.post(
    apiUrl(`/vaults/${vault.id}/settings/labels`),
    { headers, data: { name: "Phone Sync" } },
  );
  expect(labelResponse.ok()).toBeTruthy();
  const label = (await labelResponse.json()).data;
  const contactResponse = await request.post(
    apiUrl(`/vaults/${vault.id}/contacts`),
    {
      headers,
      data: { first_name: "Grace", last_name: "Hopper", nickname: "Amazing" },
    },
  );
  expect(contactResponse.ok()).toBeTruthy();
  const contact = (await contactResponse.json()).data;

  await page.goto("/login");
  await page.evaluate(
    (token: string) => localStorage.setItem("token", token),
    auth.token,
  );
  await page.goto(`/vaults/${vault.id}/settings`);
  await page.locator("#carddav_filter_label_id").click();
  await page.getByTitle("Phone Sync").click();
  await page.locator("#carddav_filter_sync_fields").click();
  await page.getByText("Birthday", { exact: true }).click();
  await page.getByText("Postal addresses", { exact: true }).click();
  await page.getByText("CardDAV sync filters").click();
  const saveResponse = page.waitForResponse(
    (response) =>
      response.url().endsWith(`/vaults/${vault.id}/settings`) &&
      response.request().method() === "PUT",
  );
  await page
    .locator("form")
    .first()
    .getByRole("button", { name: /Save$/ })
    .click();
  expect((await saveResponse).status()).toBe(200);
  await page.reload();
  await expect(
    page
      .locator(".ant-select-selection-item")
      .filter({ hasText: "Postal addresses" }),
  ).toBeVisible();
  await page.setViewportSize({ width: 1440, height: 1400 });
  await page
    .locator("form")
    .first()
    .screenshot({ path: testInfo.outputPath("carddav-label-sync-fields.png") });

  const davURL = new URL(apiUrl("/vaults"));
  davURL.pathname = `/dav/addressbooks/${auth.user.id}/${vault.id}/${contact.id}.vcf`;
  const davHeaders = {
    Authorization: `Basic ${Buffer.from(`${email}:${password}`).toString("base64")}`,
  };
  expect(
    (await request.get(davURL.toString(), { headers: davHeaders })).status(),
  ).toBe(404);
  const tagged = await request.post(
    apiUrl(`/vaults/${vault.id}/contacts/${contact.id}/labels`),
    { headers, data: { label_id: label.id } },
  );
  expect(tagged.ok()).toBeTruthy();
  const visible = await request.get(davURL.toString(), { headers: davHeaders });
  expect(visible.status()).toBe(200);
  const card = await visible.text();
  expect(card).toContain("FN:Grace Hopper");
  expect(card).not.toContain("NICKNAME");
  const stored = await request.get(
    apiUrl(`/vaults/${vault.id}/contacts/${contact.id}`),
    { headers },
  );
  expect((await stored.json()).data.nickname).toBe("Amazing");
});
