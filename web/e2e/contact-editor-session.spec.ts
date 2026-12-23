import { expect, test, type Page } from "@playwright/test";

test.afterEach(async ({ page }) => {
  expect(await page.pageErrors()).toEqual([]);
});

async function setupEditor(page: Page) {
  const registration = await page.request.post("/api/auth/register", {
    data: {
      first_name: "Calendar",
      last_name: "Editor",
      email: `editor-${crypto.randomUUID()}@example.com`,
      password: "synthetic-password123",
    },
  });
  expect(registration.ok()).toBe(true);
  const { token } = (await registration.json()).data;
  await page.addInitScript(
    (value) => localStorage.setItem("token", value),
    token,
  );
  async function api(path: string, data?: object) {
    const response = await page.request.fetch("/api" + path, {
      method: data ? "POST" : "GET",
      headers: { Authorization: "Bearer " + token },
      data,
    });
    expect(response.ok(), path).toBe(true);
    return (await response.json()).data;
  }

  const vault = "/vaults/" + (await api("/vaults", { name: "Garden" })).id;
  const types = await api(vault + "/settings/dateTypes");
  const birthdate = types.find(
    (type: { internal_type: string }) => type.internal_type === "birthdate",
  );
  const contacts = vault + "/contacts";
  async function createContact(name: string, day: number, introducer?: string) {
    const { id } = await api(contacts, {
      first_name: name,
      last_name: "Garden",
      first_met_through_contact_id: introducer,
    });
    const path = contacts + "/" + id;
    await api(path + "/dates", {
      year: 2025,
      month: 1,
      day,
      remind_me: true,
      label: "Birthdate",
      date_precision: "full",
      calendar_type: "gregorian",
      contact_important_date_type_id: birthdate.id,
    });
    return { id, path, name, day };
  }

  const modal = page.getByRole("dialog", { name: "Edit Contact" });
  const firstName = modal.locator("#first_name");
  const yearly = modal
    .locator(".ant-space")
    .filter({ hasText: "Remind me yearly" })
    .getByRole("switch")
    .first();
  async function open(contact: Awaited<ReturnType<typeof createContact>>) {
    await page
      .getByRole("button", { name: "edit Edit", exact: true })
      .first()
      .click();
    await expect(firstName).toHaveValue(contact.name);
    const birthday = modal
      .locator(".ant-form-item")
      .filter({
        has: page.locator("label").filter({ hasText: /^Birthdate$/ }),
      })
      .last();
    await expect(birthday.locator(".ant-space-compact .ant-select")).toHaveText(
      ["2025", "January", String(contact.day)],
    );
    await expect(yearly).toBeChecked();
  }
  const save = modal.getByRole("button", { name: "Save", exact: true });
  return { api, contacts, createContact, modal, firstName, yearly, open, save };
}

test("history navigation discards each contact's unsaved birthday draft", async ({
  page,
}, testInfo) => {
  const { api, createContact, modal, firstName, yearly, open } =
    await setupEditor(page);
  const orchid = await createContact("Orchid", 1);
  const juniper = await createContact("Juniper", 11, orchid.id);
  const writes: string[] = [];
  page.on("request", (request) => {
    if (request.method() === "PUT" && request.url().includes("/contacts/")) {
      writes.push(request.url());
    }
  });
  await page.goto(juniper.path);
  await page.getByRole("button", { name: "Profile and contact" }).click();
  await page.locator(`a[href="${orchid.path}"]`).first().click();
  await expect(page).toHaveURL(orchid.path);
  await open(orchid);
  await yearly.click();
  await page.goBack();
  await expect(page).toHaveURL(juniper.path);
  await expect(
    page.getByText("Juniper Garden", { exact: true }).first(),
  ).toBeVisible();
  await expect(modal).toBeHidden();
  await page.screenshot({ path: testInfo.outputPath("after-back.png") });
  await open(juniper);
  await firstName.fill("Draft");
  await page.goForward();
  await expect(page).toHaveURL(orchid.path);
  await expect(
    page.getByText("Orchid Garden", { exact: true }).first(),
  ).toBeVisible();
  await expect(modal).toBeHidden();
  await open(orchid);
  expect(writes).toEqual([]);
  for (const contact of [orchid, juniper]) {
    expect(await api(contact.path + "/dates")).toMatchObject([
      { day: contact.day, remind_me: true },
    ]);
  }
});

for (const stage of ["PUT", "GET"]) {
  test(`a late ${stage} during save keeps the reopened birthday draft`, async ({
    page,
  }, testInfo) => {
    const { api, createContact, modal, firstName, yearly, open, save } =
      await setupEditor(page);
    const contact = await createContact("Orchid", 1);
    await page.goto(contact.path);
    await open(contact);

    // Delay the response after the server has saved, or the ensuing profile refetch.
    const endpoint = "**/api" + contact.path;
    const received = Promise.withResolvers<number>();
    const release = Promise.withResolvers<void>();
    await page.route(endpoint, async (route) => {
      if (route.request().method() !== stage) return route.continue();
      const response = await route.fetch();
      received.resolve(response.status());
      await release.promise;
      await route.fulfill({ response });
    });
    try {
      await save.click();
      expect(await received.promise).toBe(200);
      await modal.getByRole("button", { name: "Cancel", exact: true }).click();
      await expect(modal).toBeHidden();
      await open(contact);
      await firstName.fill("Blossom");
      await yearly.click();
      await expect(yearly).not.toBeChecked();
    } finally {
      release.resolve();
    }
    // A closing dialog can still contain the draft during its exit animation.
    const completion = page.getByText("Contact updated", { exact: true });
    await expect(completion).toBeVisible();
    await expect(completion).toBeHidden();
    await expect(modal).toBeVisible();
    await expect(firstName).toHaveValue("Blossom");
    await expect(yearly).not.toBeChecked();
    await page.unroute(endpoint);
    await modal.screenshot({
      path: testInfo.outputPath("reopened-draft.png"),
      animations: "disabled",
    });
    const saved = page.waitForResponse(
      (response) =>
        response.url().endsWith(contact.path) &&
        response.request().method() === "PUT",
    );
    await save.click();
    expect((await saved).status()).toBe(200);
    await expect(modal).toBeHidden();
    expect((await api(contact.path)).first_name).toBe("Blossom");
    expect(await api(contact.path + "/dates")).toMatchObject([
      { day: contact.day, remind_me: false },
    ]);
  });
}

test("deleting the last linked reminder stays effective through reload and rename", async ({
  page,
}, testInfo) => {
  const { api, contacts } = await setupEditor(page);
  const { id } = await api(contacts, { first_name: "Orchid" });
  const path = contacts + "/" + id;
  const date = await api(path + "/dates", {
    label: "Anniversary",
    day: 15,
    month: 8,
    year: 2025,
    calendar_type: "gregorian",
    date_precision: "full",
    remind_me: true,
  });
  const before = await api(path + "/reminders");
  expect(before).toHaveLength(1);
  const nav = page.getByRole("navigation", { name: "Contact sections" });
  const profile = nav.getByRole("button", { name: "Profile and contact" });
  const dates = page
    .locator(".ant-card")
    .filter({ hasText: "Important Dates" });
  const modal = page.locator(".ant-modal:visible");
  const toggle = modal.getByRole("switch");
  async function edit(label: string) {
    await expect(dates.getByText(label, { exact: true })).toBeVisible();
    await dates.getByRole("button", { name: /edit/i }).click();
    await expect(toggle).toBeVisible();
  }
  async function save(enabled: boolean) {
    const saved = page.waitForResponse(
      (r) =>
        r.request().method() === "PUT" &&
        r.url().endsWith(path + "/dates/" + date.id),
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    const response = await saved;
    expect(response.status()).toBe(200);
    expect((await response.json()).data).toMatchObject({
      id: date.id,
      label: "Renamed anniversary",
      remind_me: enabled,
    });
    await expect(modal).toBeHidden();
    return response.request().postDataJSON();
  }

  await page.goto(path);
  // Populate the date cache before deleting through the other section.
  await profile.click();
  await edit("Anniversary");
  await expect(toggle).toBeChecked();
  await modal.getByRole("button", { name: "Cancel" }).click();
  await expect(modal).toBeHidden();
  await nav
    .getByRole("button", { name: "Notes and records", exact: true })
    .click();
  const reminders = page.locator(".ant-card").filter({ hasText: "Reminders" });
  await expect(
    reminders.getByText("Anniversary", { exact: true }),
  ).toBeVisible();
  await reminders.locator('[aria-label="delete"]').click();
  const deleted = page.waitForResponse(
    (r) =>
      r.request().method() === "DELETE" &&
      r.url().endsWith(path + "/reminders/" + before[0].id),
  );
  await page
    .locator(".ant-popconfirm")
    .getByRole("button", { name: /ok|yes/i })
    .click();
  expect((await deleted).status()).toBe(204);
  await expect(
    reminders.getByText("Anniversary", { exact: true }),
  ).toBeHidden();
  await profile.click();
  await edit("Anniversary");
  await expect(toggle).not.toBeChecked();
  await page.reload();
  await profile.click();
  await edit("Anniversary");
  await expect(toggle).not.toBeChecked();
  const label = modal.locator("input#label");
  // Wait for the opening animation to settle before capturing the switch.
  await label.click();
  await expect(label).toHaveValue("Anniversary");
  await modal.screenshot({
    path: testInfo.outputPath("removed-reminder.png"),
    animations: "disabled",
  });
  await label.fill("Renamed anniversary");
  expect(await save(false)).not.toHaveProperty("remind_me");
  expect(await api(path + "/reminders")).toEqual([]);
  await edit("Renamed anniversary");
  await expect(toggle).not.toBeChecked();
  await toggle.click();
  expect(await save(true)).toHaveProperty("remind_me", true);
  const restored = await api(path + "/reminders");
  expect(restored).toMatchObject([{ label: "Renamed anniversary" }]);
  expect(restored[0].id).not.toBe(before[0].id);
});
