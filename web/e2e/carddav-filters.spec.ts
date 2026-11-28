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

test("members label contacts in bulk and choose their own CardDAV label and fields", async ({
  page,
  request,
}, testInfo) => {
  const email = `carddav-member-sync-${Date.now()}@example.com`;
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
  const createContact = async (data: Record<string, string>) => {
    const response = await request.post(
      apiUrl(`/vaults/${vault.id}/contacts`),
      { headers, data },
    );
    expect(response.ok()).toBeTruthy();
    return (await response.json()).data;
  };
  const grace = await createContact({
    first_name: "Grace",
    last_name: "Hopper",
    nickname: "Amazing",
  });
  const ada = await createContact({ first_name: "Ada", last_name: "Lovelace" });
  const untagged = await createContact({
    first_name: "Charles",
    last_name: "Babbage",
  });

  await page.goto("/login");
  await page.evaluate(
    (token: string) => localStorage.setItem("token", token),
    auth.token,
  );
  await page.goto(`/vaults/${vault.id}/contacts`);
  for (const name of ["Grace Hopper", "Ada Lovelace"]) {
    await page
      .getByRole("row", { name: new RegExp(name) })
      .getByRole("checkbox")
      .check();
  }
  await page.getByRole("button", { name: "Label 2 selected" }).click();
  await page.getByTestId("bulk-label-select").click();
  await page.getByTitle("Phone Sync").click();
  const bulkResponse = page.waitForResponse(
    (response) =>
      response.url().includes(`/vaults/${vault.id}/contacts/labels/`) &&
      response.request().method() === "POST",
  );
  await page.getByRole("button", { name: "Add label", exact: true }).click();
  expect((await bulkResponse).status()).toBe(200);
  await expect(page.getByText("Label added to 2 contacts")).toBeVisible();

  await page.goto("/settings");
  const form = page.getByTestId(`carddav-sync-form-${vault.id}`);
  await expect(
    page.getByText(/only change what your own phones and computers receive/),
  ).toBeVisible();
  await form.locator(`#carddav-sync-${vault.id}_label_id`).click();
  await page.getByTitle("Phone Sync").click();
  await form.locator(`#carddav-sync-${vault.id}_sync_fields`).click();
  await page.getByTitle("Birthday").click();
  await page.getByTitle("Postal addresses").click();
  await form.getByText("Synchronized fields").click();
  await form.getByRole("button", { name: /Save/ }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toContainText("Limit your devices to one label?");
  await page.setViewportSize({ width: 1280, height: 1400 });
  await page.screenshot({
    path: testInfo.outputPath("carddav-member-sync-warning.png"),
  });
  const saveResponse = page.waitForResponse(
    (response) =>
      response.url().endsWith(`/vaults/${vault.id}/carddav-sync`) &&
      response.request().method() === "PUT",
  );
  await dialog.getByRole("button", { name: /Save/ }).click();
  expect((await saveResponse).status()).toBe(200);
  await page.reload();
  await expect(
    form
      .locator(".ant-select-selection-item")
      .filter({ hasText: "Postal addresses" }),
  ).toBeVisible();
  await form.screenshot({
    path: testInfo.outputPath("carddav-member-sync-settings.png"),
  });

  const davURL = (contactID: string) => {
    const url = new URL(apiUrl("/vaults"));
    url.pathname = `/dav/addressbooks/${auth.user.id}/${vault.id}/${contactID}.vcf`;
    return url.toString();
  };
  const davHeaders = {
    Authorization: `Basic ${Buffer.from(`${email}:${password}`).toString("base64")}`,
  };
  expect(
    (await request.get(davURL(untagged.id), { headers: davHeaders })).status(),
  ).toBe(404);
  expect(
    (await request.get(davURL(ada.id), { headers: davHeaders })).status(),
  ).toBe(200);
  const visible = await request.get(davURL(grace.id), { headers: davHeaders });
  expect(visible.status()).toBe(200);
  const card = await visible.text();
  expect(card).toContain("FN:Grace Hopper");
  expect(card).not.toContain("NICKNAME");
  const stored = await request.get(
    apiUrl(`/vaults/${vault.id}/contacts/${grace.id}`),
    { headers },
  );
  expect((await stored.json()).data.nickname).toBe("Amazing");
});
